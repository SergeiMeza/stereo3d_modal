"""Video analysis orchestrator (pro step pipeline): probe + crop detect +
scene detect + filmstrip thumbnails. CPU-only and cheap — the funnel entry
for the web client (free upfront, credited against the first paid
conversion; see web/DESIGN.md).

Single-container by design: the source is decoded ONCE into a small H.264
proxy, and scene detection + all thumbnails run from the proxy inside this
container. Two reasons:
- robustness: PySceneDetect/OpenCV silently finds nothing on some sources
  (observed: 4K AV1 webm → 0 cuts on a 79-shot video); ffmpeg decodes
  everything, so the proxy is the reliable substrate;
- cost accuracy: one container under one stage_timer — no idle orchestrator
  blocking on a remote worker the estimate can't see.

All frame indices in the result are SOURCE-frame space (the proxy is a
frame-exact 1:1 transcode — verified, job fails loudly on any mismatch), so
the web scene editor round-trips indices straight into ``scene_cuts`` of
POST /v1/videos.
"""

import subprocess
import modal

from pathlib import Path

from app.common import jobs
from app.common.debug import get_logger
from app.common.storage import PIPELINE_VOLUMES, slack_secret
from app.images import media_image
from app.modal_app import app

logger = get_logger(__name__)

PROXY_SHORT_SIDE = 480    # proxy resolution (short side); also scene-thumb height
STRIP_HEIGHT = 90         # filmstrip tile height (timeline scrubber)
DEFAULT_STRIP_COUNT = 100
MAX_STRIP_COUNT = 300
MIN_SCENE_SECONDS = 0.5   # detector floor — avoids sub-second over-segmentation
MAX_SCENES = 300          # hard cap; shortest scenes merged into predecessors
SELECT_BATCH = 80         # max eq() terms per select expression — ffmpeg 8's
                          # expression parser caps recursion at 100 terms
                          # (verified: 100 OK, 101 fails on the 8.1 build)


def _strip_indices(num_frames: int, count: int) -> list[int]:
    """``count`` evenly spaced frame indices across [0, num_frames),
    always including frame 0 and the last frame, deduped and sorted."""
    if num_frames <= 0:
        return []
    count = max(1, min(count, num_frames))
    if count == 1:
        return [0]
    return sorted({round(i * (num_frames - 1) / (count - 1)) for i in range(count)})


POSTER_MIN_LUMA = 0.08    # mean luma (0–1) a poster frame must pass …
POSTER_MIN_SPREAD = 0.03  # … and its luma spread (std): not a near-uniform frame


def _luma_stats(path: Path) -> tuple[float, float] | None:
    """Mean and std of a JPEG's luma, 0–1 (None when unreadable)."""
    import cv2

    img = cv2.imread(str(path), cv2.IMREAD_GRAYSCALE)
    if img is None or img.size == 0:
        return None
    return float(img.mean()) / 255.0, float(img.std()) / 255.0


def _pick_poster_frame(samples: list[tuple[int, Path]], num_frames: int,
                       stats=_luma_stats) -> int:
    """The project's poster frame (thumbnail, black-bars before/after):
    the first sampled frame, in time order, that isn't black or flat
    (mean luma > POSTER_MIN_LUMA and spread > POSTER_MIN_SPREAD), else the
    middle of the video. A video that opens on black (an end roll, a fade
    in) otherwise shows an all-black card (3DS QA 2026-11-05)."""
    for frame, path in samples:
        st = stats(path)
        if st is not None and st[0] > POSTER_MIN_LUMA and st[1] > POSTER_MIN_SPREAD:
            return frame
    return max(0, num_frames // 2)


def _make_proxy(src: Path, dest: Path, short_side: int) -> None:
    """Frame-exact 1:1 proxy transcode (scale only — no fps/trim filters, so
    proxy frame n IS source frame n). Audio rides along (AAC) when the source
    has a track — review with sound in the web player; ``0:a:0?`` keeps
    silent sources valid. faststart fronts the moov atom so playback starts
    before the whole file arrives."""
    subprocess.run(
        [
            "ffmpeg", "-y", "-v", "error", "-i", str(src),
            "-map", "0:v:0", "-map", "0:a:0?",
            "-vf", f"scale=-2:{short_side}",
            # every decoded frame once: ffmpeg 5.1 (this image) otherwise fills
            # an uneven frame rate up to its clock, 120 frames of a screen
            # recording becoming 300 (2026-12, 6 good uploads refused)
            "-fps_mode", "passthrough",
            "-c:v", "libx264", "-preset", "veryfast", "-crf", "23",
            "-c:a", "aac", "-b:a", "128k",
            "-movflags", "+faststart",
            str(dest),
        ],
        check=True,
    )


def _check_frame_count(src: Path, claimed: int, decoded: int) -> None:
    """Fails when the proxy decoded fewer (or more) frames than the source
    holds. ``claimed`` is the header's count, or duration × rate without one
    (webm, mkv), which an uneven frame rate makes wrong. Fewer frames than a
    real header count is a cut-off file (its packets are missing too, so
    counting them can't tell); any other mismatch is settled by the packets."""
    from app.stages.media import header_frame_count, packet_count

    if decoded <= 0:
        raise RuntimeError("proxy decode produced no frames")

    def close(a: int, b: int) -> bool:
        return abs(a - b) <= max(2, b // 100)

    if close(decoded, claimed):
        return
    packets = packet_count(src)
    cut_off = decoded < claimed and header_frame_count(src) is not None
    if cut_off or not close(decoded, packets):
        raise RuntimeError(
            f"proxy decoded {decoded} frames but the source claims {claimed} "
            f"and holds {packets} — decode truncated?"
        )


def _detect_scenes_inline(path: Path) -> list[dict]:
    from scenedetect import AdaptiveDetector, SceneManager, open_video

    video = open_video(str(path))
    fps = video.frame_rate or 24.0
    manager = SceneManager()
    # min_scene_len keeps high-motion/noisy footage from over-segmenting
    # into hundreds of sub-second "scenes" (bad editor UX downstream).
    manager.add_detector(
        AdaptiveDetector(min_scene_len=max(2, round(MIN_SCENE_SECONDS * fps)))
    )
    manager.detect_scenes(video=video)
    scenes = [
        {"start": start.get_frames(), "end": end.get_frames(),
         "start_sec": start.get_seconds(), "end_sec": end.get_seconds()}
        for start, end in manager.get_scene_list()
    ]
    # Hard cap: merge the shortest scenes into their predecessor until we
    # fit. Keeps boundaries of the longest (most significant) scenes.
    while len(scenes) > MAX_SCENES:
        i = min(range(1, len(scenes)),
                key=lambda k: scenes[k]["end"] - scenes[k]["start"])
        scenes[i - 1]["end"] = scenes[i]["end"]
        scenes[i - 1]["end_sec"] = scenes[i]["end_sec"]
        del scenes[i]
    return scenes


COPY_WORKERS = 16         # parallel thumbnail copies to the bucket mount


def _publish(files: list[Path], dest_dir: Path) -> None:
    """Copy local files into the bucket mount, in parallel. Each new object
    on the mount costs a round trip (observed 2026-11-05: ~3.5 s apiece on
    a 6 s clip, 100 strip tiles = 5.7 min when ffmpeg wrote them there one
    by one)."""
    import shutil
    from concurrent.futures import ThreadPoolExecutor

    dest_dir.mkdir(parents=True, exist_ok=True)
    with ThreadPoolExecutor(max_workers=COPY_WORKERS) as pool:
        list(pool.map(lambda f: shutil.copyfile(f, dest_dir / f.name), files))


def _extract_frames(src: Path, indices: list[int], height: int,
                    out_dir: Path, prefix: str, with_paths: bool = False,
                    publish_dir: Path | None = None) -> list[dict]:
    """ffmpeg passes over the proxy: keep exactly the frames in
    ``indices``, scale to ``height``. Batched (SELECT_BATCH eq() terms per
    pass) — one giant select expression overflows ffmpeg's expression
    parser. Output files number 1..k in ascending frame order (select
    preserves order), so file n maps to indices[n-1]. With ``publish_dir``
    the frames are written to ``out_dir`` (local) and copied there in
    parallel; the urls are the published ones.
    Returns [{"frame", "url"}, …] (with the local "path" when ``with_paths``)."""
    from app.common.storage import public_url

    if not indices:
        return []
    out_dir.mkdir(parents=True, exist_ok=True)
    for base in range(0, len(indices), SELECT_BATCH):
        batch = indices[base:base + SELECT_BATCH]
        expr = "+".join(f"eq(n\\,{i})" for i in batch)
        subprocess.run(
            [
                "ffmpeg", "-y", "-v", "error", "-i", str(src),
                "-vf", f"select='{expr}',scale=-2:{height}",
                "-vsync", "0", "-q:v", "4",
                "-start_number", str(base + 1),
                str(out_dir / f"{prefix}_%05d.jpg"),
            ],
            check=True,
        )
    made = [(frame, out_dir / f"{prefix}_{n:05d}.jpg") for n, frame in enumerate(indices, start=1)]
    made = [(frame, f) for frame, f in made if f.exists()]  # tail indices past a short container count may miss
    if publish_dir is not None:
        _publish([f for _, f in made], publish_dir)
    thumbs = []
    for frame, f in made:
        t = {"frame": frame, "url": public_url(publish_dir / f.name if publish_dir is not None else f)}
        if with_paths:
            t["path"] = f
        thumbs.append(t)
    return thumbs


@app.function(
    image=media_image,
    volumes=PIPELINE_VOLUMES,
    secrets=[slack_secret],
    cpu=4,
    memory=(2 * 1024, 8 * 1024),
    timeout=2 * 3600,
    nonpreemptible=True,
)
def process_analyze_job(job_id: str, request: dict) -> dict:
    """request: {"input_path": ..., "remove_black_bars"?: bool,
    "strip_count"?: int}. Results land in job metadata:
    probe (fps_rational!), crop, scenes, scene_cuts (source frames),
    thumbnails {strip: [{frame,url}], scenes: [{scene,frame,url}]}."""
    from app.common.debug import job_logger
    from app.common.storage import bucket_path, job_cache_dir, job_output_dir, public_url
    from app.stages.media import detect_crop, probe_video

    jlog = job_logger(job_id)
    try:
        input_path = request["input_path"]
        src = bucket_path(input_path)
        if not src.exists():
            raise FileNotFoundError(f"input video not found: {input_path}")

        jobs.update_job(job_id, status=jobs.IN_PROGRESS, stage="analyze", progress=0.05)
        with jobs.stage_timer(job_id, "analyze"):
            probe = probe_video(src)
            jlog.info(f"🎯 analyze: {probe['width']}x{probe['height']} "
                      f"{probe['num_frames']}f @ {probe['fps_rational']}")
            crop = detect_crop(src, probe) if request.get("remove_black_bars", True) else None

            # single decode of the source → frame-exact proxy; everything
            # below reads the proxy
            jobs.update_job(job_id, progress=0.15, stage="proxy")
            proxy = job_cache_dir(job_id) / "analyze_proxy.mp4"
            _make_proxy(src, proxy, PROXY_SHORT_SIDE)
            proxy_probe = probe_video(proxy)
            # The proxy is a full 1:1 decode, so ITS frame count is the
            # source's true decodable count. Container metadata can only
            # estimate (webm has no nb_frames; duration×fps rounds up —
            # observed: 3588 estimated vs 3587 real). Adopt the decoded
            # count; fail only when the decode is truly truncated.
            _check_frame_count(src, probe["num_frames"], proxy_probe["num_frames"])
            if proxy_probe["num_frames"] != probe["num_frames"]:
                jlog.info(f"📐 frame count corrected: container metadata said "
                          f"{probe['num_frames']}, decode says {proxy_probe['num_frames']}")
                probe["num_frames"] = proxy_probe["num_frames"]

            jobs.update_job(job_id, progress=0.45, stage="scene_detect")
            scenes = _detect_scenes_inline(proxy) or [
                {"start": 0, "end": probe["num_frames"],
                 "start_sec": 0.0, "end_sec": probe["duration"]}
            ]
            cuts = [s["start"] for s in scenes[1:]]
            jlog.info(f"🎬 {len(scenes)} scene(s), crop={crop}")

            jobs.update_job(job_id, progress=0.7, stage="thumbnails")
            strip_count = int(request.get("strip_count", DEFAULT_STRIP_COUNT))
            strip_count = max(10, min(strip_count, MAX_STRIP_COUNT))
            # written locally, then copied to the bucket in parallel
            thumbs_dir = job_output_dir(job_id) / "thumbs"
            import tempfile

            local_thumbs = Path(tempfile.mkdtemp(prefix=f"thumbs_{job_id}_"))  # container disk
            strip = _extract_frames(
                proxy, _strip_indices(probe["num_frames"], strip_count),
                STRIP_HEIGHT, local_thumbs, "strip", with_paths=True, publish_dir=thumbs_dir,
            )
            poster_frame = _pick_poster_frame(
                [(t["frame"], t.pop("path")) for t in strip], probe["num_frames"])
            poster = _extract_frames(proxy, [poster_frame], PROXY_SHORT_SIDE, local_thumbs, "poster",
                                     publish_dir=thumbs_dir)
            # per-scene keyframe: the middle frame is more representative
            # than the first (cuts often land on transitions/black frames)
            mids = [(s["start"] + max(s["start"], s["end"] - 1)) // 2 for s in scenes]
            keyframes = _extract_frames(proxy, mids, PROXY_SHORT_SIDE, local_thumbs, "scene",
                                        publish_dir=thumbs_dir)

            # Publish the proxy as a browser-playable preview: h264/mp4 plays
            # everywhere (the SOURCE may be AV1/HEVC and unplayable in the
            # client), and it's frame-exact 1:1 with the source, so the web
            # editor can scrub/seek it and trust frame identity.
            import shutil

            preview_path = job_output_dir(job_id) / "preview.mp4"
            shutil.copyfile(proxy, preview_path)
            proxy.unlink(missing_ok=True)
            shutil.rmtree(local_thumbs, ignore_errors=True)

        jobs.update_job(
            job_id,
            status=jobs.COMPLETED,
            stage=None,
            progress=1.0,
            error=None,
            metadata={
                "probe": probe,
                "crop": crop,
                # frame-exact 1:1 h264 proxy for in-browser playback/scrub
                "preview": {
                    "url": public_url(preview_path),
                    "short_side": PROXY_SHORT_SIDE,
                },
                "scenes": scenes,          # [{start, end, start_sec, end_sec}]
                "scene_cuts": cuts,        # source-frame indices, /v1/videos-ready
                "thumbnails": {
                    "strip": strip,
                    # the project's picture: a non-black frame (h=480)
                    "poster": poster[0] if poster else None,
                    "scenes": [
                        {"scene": i, **t} for i, t in enumerate(keyframes)
                    ],
                },
            },
        )
        jlog.info(f"🏁 analyze completed: {len(scenes)} scene(s), "
                  f"{len(strip)} strip + {len(keyframes)} scene thumb(s), poster frame {poster_frame}")
        return {"job_id": job_id, "status": jobs.COMPLETED, "scenes": len(scenes)}

    except Exception as exc:
        logger.exception(f"❌ analyze job {job_id} failed")
        jobs.update_job(job_id, status=jobs.FAILED, error=str(exc))
        raise


@app.function(
    image=media_image,
    volumes=PIPELINE_VOLUMES,
    secrets=[slack_secret],
    cpu=2,
    memory=(2 * 1024, 8 * 1024),
    # Waits on the GPU ShotProfiler, whose three tries at 20 min plus
    # backoff and queueing pass 30 min.
    timeout=3600,
    nonpreemptible=True,
)
# Several jobs per container: it waits on the GPU ShotProfiler, and its only
# local work is ffprobe and job-record calls, so one waiting container per
# job only fills the workspace's container ceiling.
@modal.concurrent(max_inputs=20)
def process_profile_job(job_id: str, request: dict) -> dict:
    """Standalone shot-profiling job (no paid conversion needed): run the
    adaptive ShotProfiler over the ANALYZE PROXY and return the depth script
    as metadata — the gateway folds it into project.scene_profile so the
    per-scene stereo editors have measured defaults before the first render.

    request: {"input_path": <frame-exact 1:1 proxy key>, "scene_cuts"?: [int],
    "profiler"?: "da3-metric"|"depth-pro", "depth_scale"?: float,
    "auto_comfort"?: bool, "comfort_budget"?: float}.

    The proxy is 1:1 with the source (analyze pipeline invariant), so work
    space == SOURCE space here: scene_cuts are used as boundaries directly
    and the script's first_src/last_src are identities. Profiling reads
    statistics (medians, near fractions) at input_size=518 — the 480p proxy
    is plenty for that, and being h264 it always decodes."""
    from app.common.debug import job_logger
    from app.common.storage import bucket_path
    from app.stages.media import probe_video
    from app.stages.video_depth_models import ShotProfiler

    jlog = job_logger(job_id)
    try:
        input_path = request["input_path"]
        src = bucket_path(input_path)
        if not src.exists():
            raise FileNotFoundError(f"input video not found: {input_path}")

        jobs.update_job(job_id, status=jobs.IN_PROGRESS, stage="profile_scenes", progress=0.05)
        probe = probe_video(str(src))
        num_frames = probe["num_frames"]

        cuts = [int(c) for c in (request.get("scene_cuts") or [])]
        if any(c <= 0 or c >= num_frames for c in cuts) or cuts != sorted(set(cuts)):
            raise ValueError(f"scene_cuts must be strictly increasing in (0, {num_frames})")
        starts = [0, *cuts]
        scene_ranges = [
            (s, e) for s, e in zip(starts, [*cuts, num_frames]) if e > s
        ]

        profiler = request.get("profiler", "da3-metric")
        depth_scale = float(request.get("depth_scale", 1.0))
        auto_comfort = bool(request.get("auto_comfort", True))
        comfort_budget = float(request.get("comfort_budget", 0.025))
        jlog.info(
            f"🎛  profile-only: {len(scene_ranges)} shot(s) with {profiler} "
            f"(depth_scale={depth_scale}, auto_comfort={auto_comfort})"
        )
        from app.common.gpu_wait import gpu_call

        depth_script = gpu_call(
            job_id, ShotProfiler(model_name=profiler).profile_scenes,
            job_id, str(src), scene_ranges, input_size=518,
            auto_comfort=auto_comfort, comfort_budget=comfort_budget,
            depth_scale=depth_scale,
        )
        from app.common.errors import check_worker_result

        check_worker_result(depth_script, "profile_scenes")
        # identity mapping: the proxy is 1:1 with the source (no trim, no
        # decimation), so work-space spans ARE source-space spans
        for shot in depth_script:
            shot["first_src"] = int(shot["first"])
            shot["last_src"] = int(shot["last"])

        jobs.update_job(
            job_id,
            status=jobs.COMPLETED,
            stage=None,
            progress=1.0,
            error=None,
            depth_script=depth_script,
            metadata={"probe": probe, "depth_script": depth_script},
        )
        jlog.info(f"🏁 profile completed: {len(depth_script)} shot(s)")
        return {"job_id": job_id, "status": jobs.COMPLETED, "shots": len(depth_script)}

    except Exception as exc:
        logger.exception(f"❌ profile job {job_id} failed")
        jobs.update_job(job_id, status=jobs.FAILED, error=str(exc))
        raise
