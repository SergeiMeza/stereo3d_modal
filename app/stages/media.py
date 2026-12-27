"""CPU media stage: probing, black-bar removal, scene detection,
output encoding/muxing. No GPU — runs on the cheap media_image.
"""

import json
import subprocess
import tempfile
from fractions import Fraction
from pathlib import Path

import modal

from app.common import jobs
from app.common.debug import get_logger
from app.common.storage import (
    slack_secret,
    PIPELINE_VOLUMES,
    bucket_path,
    cache_volume,
    job_cache_dir,
    job_output_dir,
    public_url,
)
from app.images import media_image
from app.modal_app import app

logger = get_logger(__name__)


def probe_video(path: Path) -> dict:
    """ffprobe summary of the first video stream."""
    raw = subprocess.run(
        [
            "ffprobe", "-v", "error", "-select_streams", "v:0",
            "-show_entries",
            "stream=width,height,r_frame_rate,avg_frame_rate,duration,nb_frames,codec_name,pix_fmt",
            "-show_entries", "format=duration",
            "-of", "json", str(path),
        ],
        capture_output=True, text=True, check=True,
    ).stdout
    data = json.loads(raw)
    stream = data["streams"][0]
    fps = float(Fraction(stream["avg_frame_rate"]))  # no eval() — parse as a fraction
    duration = float(stream.get("duration") or data.get("format", {}).get("duration") or 0)
    return {
        "width": stream["width"],
        "height": stream["height"],
        "fps": fps,
        # exact rational ("24000/1001") — floats drift against audio
        # over long durations, so writers get this string instead
        "fps_rational": stream["avg_frame_rate"],
        "duration": duration,
        "num_frames": int(stream.get("nb_frames") or round(duration * fps)),
        "codec": stream.get("codec_name"),
        "pix_fmt": stream.get("pix_fmt"),
    }


def _decoded_frame_count(path: Path) -> int:
    """EXACT number of decodable video frames (ffprobe -count_frames). Use
    when the cheap probe_video num_frames (header nb_frames) can't be
    trusted — e.g. the dual-res splat/work invariant, where a phantom-tail
    nb_frames off-by-one would otherwise hard-fail. Slower (decodes the
    stream) so reserved for that exactness-critical check, not the hot path."""
    raw = subprocess.run(
        ["ffprobe", "-v", "error", "-select_streams", "v:0", "-count_frames",
         "-show_entries", "stream=nb_read_frames", "-of", "csv=p=0", str(path)],
        capture_output=True, text=True, check=True,
    ).stdout.strip()
    return int(raw)


def header_frame_count(path: Path) -> int | None:
    """The frame count the file's header states (None: it states none)."""
    raw = subprocess.run(
        ["ffprobe", "-v", "error", "-select_streams", "v:0",
         "-show_entries", "stream=nb_frames", "-of", "csv=p=0", str(path)],
        capture_output=True, text=True, check=True,
    ).stdout.strip().splitlines()
    return int(raw[0].strip(",")) if raw and raw[0].strip(",").isdigit() else None


def packet_count(path: Path) -> int:
    """Video packets in the file (demuxed, not decoded): the frames it holds,
    whatever its header says."""
    raw = subprocess.run(
        ["ffprobe", "-v", "error", "-select_streams", "v:0", "-count_packets",
         "-show_entries", "stream=nb_read_packets", "-of", "csv=p=0", str(path)],
        capture_output=True, text=True, check=True,
    ).stdout.strip().splitlines()
    return int(raw[0].strip(",")) if raw and raw[0].strip(",").isdigit() else 0


def has_audio(path: Path) -> bool:
    raw = subprocess.run(
        ["ffprobe", "-v", "error", "-select_streams", "a", "-show_entries",
         "stream=index", "-of", "json", str(path)],
        capture_output=True, text=True, check=True,
    ).stdout
    return bool(json.loads(raw).get("streams"))


def detect_crop(path: Path, probe: dict, samples: int = 3, window: float = 2.0) -> str | None:
    """Detect black bars with ffmpeg cropdetect sampled at several
    points in the video. Returns "w:h:x:y" or None if no crop needed.

    The most conservative (largest) stable crop across samples wins, so
    a momentary dark scene can't trigger an over-crop.
    """
    duration = max(probe["duration"], window)
    crops: dict[str, int] = {}
    for k in range(samples):
        ts = duration * (k + 0.5) / samples
        out = subprocess.run(
            ["ffmpeg", "-hide_banner", "-ss", f"{ts:.2f}", "-i", str(path),
             # no mode=black: needs ffmpeg ≥6.1, debian_slim has 5.x; black is the default
             "-t", f"{window}", "-vf", "cropdetect=limit=24:round=2",
             "-an", "-f", "null", "-"],
            capture_output=True, text=True,
        ).stderr
        for line in out.splitlines():
            if "crop=" in line:
                crop = line.rsplit("crop=", 1)[1].strip()
                crops[crop] = crops.get(crop, 0) + 1
    if not crops:
        return None

    def crop_area(c: str) -> int:
        w, h, _, _ = (int(v) for v in c.split(":"))
        return w * h

    # keep the largest area among crops seen in at least two frames
    stable = [c for c, n in crops.items() if n >= 2] or list(crops)
    best = max(stable, key=crop_area)
    w, h, x, y = (int(v) for v in best.split(":"))
    if w >= probe["width"] and h >= probe["height"]:
        return None
    return best


def _resolve_trim_spec(spec: dict | None, num_frames: int, fps: float) -> tuple[int, int] | None:
    """Resolve a raw trim spec to a frame-exact (from_frame, to_frame)
    half-open range. ``from_frame``/``to_frame`` are canonical; if only
    ``from_sec``/``to_sec`` are given they convert via ``fps`` (round to
    nearest frame). Missing start ⇒ 0; missing end ⇒ num_frames."""
    if not spec:
        return None
    if "from_frame" in spec or "to_frame" in spec:
        first = int(spec.get("from_frame", 0))
        last = int(spec.get("to_frame", num_frames))
    else:
        first = round(float(spec.get("from_sec", 0.0)) * fps)
        last = round(float(spec["to_sec"]) * fps) if "to_sec" in spec else num_frames
    first = max(0, first)
    last = min(num_frames, last)
    if not (0 <= first < last <= num_frames):
        raise ValueError(
            f"trim resolves to [{first}, {last}) — out of range for {num_frames} frames"
        )
    return (first, last)


# Largest tolerance for snapping a requested fps to an exact divisor of
# the source fps. If target is within this fraction of a divisor, snap to
# the divisor (exact frame-select, no cadence artifacts); otherwise use
# ffmpeg's nearest-frame fps= resample. 4% ≈ 24→23/25 snaps to 24.
_FPS_SNAP_TOLERANCE = 0.04


def _fps_to_rational(fps: float) -> str:
    """A clean ffmpeg rate string for an fps value, as an exact rational so
    timestamps don't drift. A clean (near-)integer fps → ``N/1`` . An NTSC
    fractional rate (k/1001 ≈ 23.976/29.97/… and their integer divisions)
    → ``k/1001``. Otherwise a low-denominator fraction."""
    from fractions import Fraction

    # clean integer first (24, 15, 30, 8, 2, …) — don't dress it as /1001
    if abs(fps - round(fps)) < 1e-4:
        return f"{round(fps)}/1"
    # NTSC fractional family: k/1001 where k is a multiple of 1000
    k = round(fps * 1001)
    if k % 1000 == 0 and abs(fps - k / 1001) < 1e-3:
        return f"{k}/1001"
    frac = Fraction(fps).limit_denominator(1000)
    return f"{frac.numerator}/{frac.denominator}"


def _resolve_target_fps(target_fps: float | None, source_fps: float) -> dict | None:
    """Resolve a requested target fps against the source fps. Returns None
    (no decimation) when target is absent or ≥ source. Otherwise returns
    ``{"fps": <effective>, "divisor": int|None}``:

    - target divides source within _FPS_SNAP_TOLERANCE → EXACT frame select
      every Nth frame (``divisor`` = N, ``fps`` = source/N). Pixel-perfect,
      no cadence artifacts. The common case (60→15/30, 48→24/12, 24→8/4/3/2/1).
    - else → ffmpeg ``fps=`` NEAREST-FRAME resample (``divisor`` = None,
      ``fps`` = the requested value). Real frames, non-uniform cadence.

    NEVER interpolates up: target ≥ source is clamped to no-op (returns None).
    NEVER motion-interpolates."""
    if target_fps is None:
        return None
    target_fps = float(target_fps)
    if target_fps <= 0:
        raise ValueError(f"target_fps must be positive, got {target_fps}")
    if target_fps >= source_fps - 1e-6:
        return None  # can't add frames; no decimation
    # nearest integer divisor N such that source/N ≈ target
    n = max(1, round(source_fps / target_fps))
    snapped = source_fps / n
    if abs(snapped - target_fps) <= _FPS_SNAP_TOLERANCE * target_fps and n >= 2:
        return {"fps": snapped, "divisor": n}
    return {"fps": target_fps, "divisor": None}



# Scene detection floor and cap, as analyze uses (MIN_SCENE_SECONDS /
# MAX_SCENES in pipelines/analyze.py).
SCENE_MIN_SECONDS = 0.5
SCENE_MAX_COUNT = 300

@app.function(
    image=media_image,
    volumes=PIPELINE_VOLUMES,
    secrets=[slack_secret],
    retries=modal.Retries(max_retries=3, initial_delay=5.0, backoff_coefficient=2.0),
    cpu=4,
    memory=(2 * 1024, 16 * 1024),
    # decode + crop + rescale the whole source; scales with length, 2h
    # covers long 4K inputs
    timeout=2 * 3600,
)
def preprocess_video(
    job_id: str,
    input_path: str,
    remove_black_bars: bool = True,
    target_height: int | None = None,
    trim_spec: dict | None = None,
    target_fps: float | None = None,
    target_short_side: int | None = None,
    inpaint_short_side: int | None = None,
    crop_override: str | None = None,
) -> dict:
    """Stage 1: bring the input into the cache volume, removing black
    bars if present (they ruin depth + waste disparity budget).
    Returns the working path + probe metadata.

    ``trim_spec`` (optional) = a dict with ``from_frame``/``to_frame``
    (canonical, frame-exact) or ``from_sec``/``to_sec`` (convenience,
    converted to frames via this clip's fps). Resolved to a half-open
    [from_frame, to_frame) range. Trimming forces a re-encode so the work
    file is always clean H.264 (also sidesteps the raw-AV1/webm seek
    path). Applied BEFORE crop/scale; the returned probe reflects the
    trimmed clip (num_frames = kept span), so all downstream frame indices
    are clip-local [0, span).

    ``target_fps`` (optional) = decimate to fewer fps (v7). The biggest
    GPU-cost saver — every downstream stage (depth/splat/inpaint) scales
    with frame count, so 60→15 = 4× less GPU work. Resolved via
    _resolve_target_fps: a near-divisor target is EXACT frame select
    (pixel-perfect), else ffmpeg fps= nearest-frame resample (never
    interpolates up or motion-interpolates). Applied AFTER trim (decimate
    within the kept span). The returned probe reflects the decimated fps +
    frame count, so all downstream frame indices and the encoder's fps are
    clip-local and correct; audio is muxed from the pristine source
    untouched (full sample rate). Returns the resolved ``fps_decimation``.
    """
    src = bucket_path(input_path)
    if not src.exists():
        raise FileNotFoundError(f"input video not found: {input_path}")

    probe = probe_video(src)
    source_fps = probe["fps"]  # before any decimation re-probe (for audio_trim)
    work_dir = job_cache_dir(job_id)
    # crop_override (e.g. "1920:930:0:76") forces a specific crop, bypassing
    # auto-detect — for letterboxes that detect_crop's multi-sample
    # conservatism misses (a clip where the bars aren't present in every
    # sampled second). Wins over detection; remove_black_bars still gates it.
    if remove_black_bars and crop_override:
        # bare "W:H:X:Y" (same shape detect_crop returns); the filter chain
        # below prepends "crop=". Strip a leading "crop=" if the caller added one.
        crop = str(crop_override).removeprefix("crop=")
    else:
        crop = detect_crop(src, probe) if remove_black_bars else None

    # never upscale; scale applies after the crop.
    # target_short_side (v7, orientation-agnostic) scales the SHORT side to
    # the target (so "1080" means 1080 on the short edge whether landscape
    # or portrait); target_height (legacy) scales the height. short-side
    # wins when both given. scale_filter is the ffmpeg -vf scale expression.
    scale = None  # legacy height scale (kept for the metadata/back-compat)
    scale_filter = None
    src_short = min(probe["width"], probe["height"])
    if target_short_side and src_short > target_short_side:
        s = (int(target_short_side) // 2) * 2  # even
        # scale the short side to s, long side auto (-2 keeps even + aspect)
        if probe["width"] >= probe["height"]:  # landscape: height is short
            scale_filter = f"scale=-2:{s}"
        else:  # portrait: width is short
            scale_filter = f"scale={s}:-2"
        scale = s
    elif target_height and probe["height"] > target_height:
        scale = target_height
        scale_filter = f"scale=-2:{scale}"

    # resolve trim against THIS source's frame count + fps (frame-exact)
    trim = _resolve_trim_spec(trim_spec, probe["num_frames"], probe["fps"])
    trim_filter = None
    if trim is not None:
        first, last = trim
        # to-frame is half-open; ffmpeg's between() is inclusive on both
        trim_filter = f"select='between(n,{first},{last - 1})',setpts=PTS-STARTPTS"

    # fps decimation (v7): applied AFTER trim's select so frame indices in
    # mod() are within the trimmed span. divisor → exact select every Nth
    # frame; non-divisor → fps= nearest-frame resample.
    fps_dec = _resolve_target_fps(target_fps, probe["fps"])
    fps_filter = None
    if fps_dec is not None:
        if fps_dec["divisor"] is not None:
            # exact: keep every Nth frame, reset timestamps to the new rate
            fps_filter = (
                f"select='not(mod(n,{fps_dec['divisor']}))',"
                f"setpts=N/({_fps_to_rational(fps_dec['fps'])}*TB)"
            )
        else:
            fps_filter = f"fps={fps_dec['fps']:.6f}"

    with jobs.stage_timer(job_id, "preprocess", crop=crop, scale=scale, trim=trim,
                          fps=fps_dec,
                          **{k: probe[k] for k in ("width", "height", "num_frames")}):
        if crop or scale_filter or trim_filter or fps_filter:
            filters = ",".join(
                f for f in (
                    trim_filter or "",
                    fps_filter or "",
                    f"crop={crop}" if crop else "",
                    scale_filter or "",
                )
                if f
            )
            # force the output frame rate when decimating so the container
            # fps metadata matches the decimated stream (the encoder + all
            # downstream fps_rational reads come from this work file's probe)
            rate_args = (
                ["-r", f"{_fps_to_rational(fps_dec['fps'])}"] if fps_dec else []
            )
            # DUAL-RES (v7): this processed file is the SPLAT-res surface
            # (output_res). When a smaller inpaint_short_side is requested,
            # we ALSO derive a downscaled work file from it below — a pure
            # scale of the same frames, so frame counts are IDENTICAL (the
            # AV-sync invariant). Without dual-res this IS the work file.
            splat_path = work_dir / "source_processed.mp4"
            subprocess.run(
                ["ffmpeg", "-hide_banner", "-loglevel", "error", "-i", str(src),
                 "-vf", filters, *rate_args, "-an", "-c:v", "libx264",
                 "-preset", "fast", "-crf", "16", "-pix_fmt", "yuv420p",
                 "-y", str(splat_path)],
                check=True,
            )
            splat_probe = probe_video(splat_path)
        else:
            splat_path = work_dir / ("source" + src.suffix)
            splat_path.write_bytes(src.read_bytes())
            splat_probe = probe_video(splat_path)

        # dual-res: derive the (smaller) inpaint/depth work file by scaling
        # the splat file's SHORT side to inpaint_short_side. Pure scale →
        # identical frame count + fps. Only when it's actually smaller.
        splat_short = min(splat_probe["width"], splat_probe["height"])
        dual_res = bool(inpaint_short_side and splat_short > inpaint_short_side)
        if dual_res:
            iss = (int(inpaint_short_side) // 2) * 2
            if splat_probe["width"] >= splat_probe["height"]:
                wf_scale = f"scale=-2:{iss}"
            else:
                wf_scale = f"scale={iss}:-2"
            # The dual-res invariant is that splat and work decode to the
            # SAME number of frames (they're read in lockstep — the composite
            # pulls fill from the upscaled work into the splat's holes). The
            # cheap nb_frames probe can LIE by one here: this clip's splat
            # reports nb_frames=3327 but only 3326 frames actually decode,
            # while the work re-encode reports 3326 — a phantom-tail mismatch,
            # not a real one. So use the EXACT decoded count (authoritative),
            # pin the work output to it with -frames:v, and trust that as the
            # canonical length for both.
            splat_real = _decoded_frame_count(splat_path)
            work_path = work_dir / "source_work.mp4"
            subprocess.run(
                ["ffmpeg", "-hide_banner", "-loglevel", "error", "-i", str(splat_path),
                 "-vf", wf_scale, "-frames:v", str(splat_real),
                 "-an", "-c:v", "libx264", "-preset", "fast",
                 "-crf", "16", "-pix_fmt", "yuv420p", "-y", str(work_path)],
                check=True,
            )
            work_probe = probe_video(work_path)
            work_real = _decoded_frame_count(work_path)
            if work_real != splat_real:
                raise RuntimeError(
                    f"dual-res frame mismatch after -frames:v pin: splat "
                    f"{splat_real} vs work {work_real} (decoded counts)"
                )
            # canonicalize both probes to the true decoded length so every
            # downstream stage (depth/splat/composite) agrees frame-for-frame
            splat_probe["num_frames"] = splat_real
            work_probe["num_frames"] = work_real
        else:
            work_path, work_probe, splat_path = splat_path, splat_probe, None

    cache_volume.commit()
    # probe = the WORK file's probe (depth/inpaint run here; num_frames is
    # the canonical frame count — identical to splat by the invariant).
    # splat_path/splat_probe drive the splat+composite at output_res when
    # dual-res; None means single-res (splat == work, today's behavior).
    return {
        "work_path": str(work_path), "source_path": str(src),
        "probe": work_probe, "crop": crop, "trim": trim,
        "fps_decimation": fps_dec,
        # the SOURCE fps (pre-decimation) — trim indices are in source
        # frames, so audio_trim seconds must divide by THIS, not the
        # (possibly decimated) work-file probe fps.
        "source_fps": source_fps,
        # the SOURCE frame count (pre-trim/decimation) — the pipeline maps
        # scene spans back to source-frame space for the web client
        # (metadata first_src/last_src), and the LAST scene's source end is
        # the source clip length, which no work-file probe can recover.
        "source_num_frames": probe["num_frames"],
        # dual-res splat surface (v7): output-res work file for the splat +
        # composite. None when single-res (splat == work_path).
        "splat_path": str(splat_path) if splat_path else None,
        "splat_probe": splat_probe if dual_res else None,
    }


@app.function(
    image=media_image,
    volumes=PIPELINE_VOLUMES,
    secrets=[slack_secret],
    retries=modal.Retries(max_retries=3, initial_delay=5.0, backoff_coefficient=2.0),
    cpu=2,
    memory=(2 * 1024, 16 * 1024),
    # full-video scene scan (PySceneDetect); scales with length, 2h
    timeout=2 * 3600,
)
def detect_scenes(input_path: str) -> dict:
    """Standalone scene detection (the production video-depth worker
    detects scenes inline; this exists for testing/inspection)."""
    from scenedetect import AdaptiveDetector, SceneManager, open_video

    cache_volume.reload()
    path = bucket_path(input_path) if not Path(input_path).exists() else Path(input_path)
    logger.info(f"🎯 scene detection: {path.name}")
    video = open_video(str(path))
    fps = video.frame_rate or 24.0
    manager = SceneManager()
    # The same floor and cap as analyze (pipelines/analyze.py): the video
    # path profiles 3-12 keyframes per scene, and an uncapped cut-heavy clip
    # ran the profiler past its timeout three times and failed the job
    # (audit, 2026-10-03).
    manager.add_detector(
        AdaptiveDetector(min_scene_len=max(2, round(SCENE_MIN_SECONDS * fps)))
    )
    manager.detect_scenes(video=video)
    scenes = [
        {"start": start.get_frames(), "end": end.get_frames(),
         "start_sec": start.get_seconds(), "end_sec": end.get_seconds()}
        for start, end in manager.get_scene_list()
    ]
    while len(scenes) > SCENE_MAX_COUNT:
        i = min(range(1, len(scenes)),
                key=lambda k: scenes[k]["end"] - scenes[k]["start"])
        scenes[i - 1]["end"] = scenes[i]["end"]
        scenes[i - 1]["end_sec"] = scenes[i]["end_sec"]
        del scenes[i]
    logger.info(
        f"🏁 {len(scenes)} scene(s): cuts at "
        f"{[s['start'] for s in scenes[1:]] or 'none'}"
    )
    return {"scenes": scenes, "count": len(scenes)}


@app.function(
    image=media_image,
    volumes=PIPELINE_VOLUMES,
    secrets=[slack_secret],
    # No retries: a retried orchestrator respawned every format encode while
    # the first ones were still writing the same output files (audit,
    # 2026-10-03); the per-format workers retry themselves.
    # ORCHESTRATOR ONLY: spawns one encode_one_format worker per format and
    # awaits them — does no ffmpeg itself, so it needs minimal cpu/mem. The
    # heavy transcode (cpu=4, mem=16G) lives in encode_one_format below.
    cpu=1,
    memory=(512, 2 * 1024),
    # just dispatch + gather; it must outlast the slowest format with all
    # its retries: 90 min x 4 tries = 6 h, plus queueing.
    timeout=7 * 3600,
)
# One job per container, unlike the pipeline coordinators: it must see the
# master another container just wrote, and a volume reload is refused while
# any other input here holds a file open (it probes audio), so a shared
# container failed a job with FileNotFoundError on the test burst
# (2026-10-03).
def encode_outputs(
    job_id: str,
    sbs_path: str,
    original_path: str | None = None,
    formats: list[str] | None = None,
    include_audio: bool = True,
    audio_trim: tuple[float, float] | None = None,
    output_bitrate_bps: int | None = None,
) -> dict:
    """Stage 3: derive deliverables from the full-width SBS master and
    publish them to the bucket.

    formats ⊆ {"sbs", "half_sbs", "tb", "half_tb", "anaglyph", "depth"}
    (the SBS master is always published; "depth" is handled by the
    caller since it lives in a separate file).

    output_bitrate_bps: target total video bitrate of every format (VBV:
    maxrate 1.5x, bufsize 2x); None keeps the CRF 17 default.
    """
    # VR-first default: no anaglyph unless explicitly requested
    formats = formats or ["sbs", "half_sbs"]
    cache_volume.reload()

    sbs = Path(sbs_path)
    if not sbs.exists():
        raise FileNotFoundError(sbs)

    out_dir = job_output_dir(job_id)
    outputs: dict[str, str] = {}

    audio_args: list[str] = []
    original = Path(original_path) if original_path else None
    if include_audio and original and original.exists() and has_audio(original):
        # trimmed clip: cut audio to the same window before muxing
        # (-ss/-t before the audio -i for a fast, frame-aligned seek)
        seek = []
        if audio_trim is not None:
            seek = ["-ss", f"{audio_trim[0]:.3f}", "-t", f"{audio_trim[1] - audio_trim[0]:.3f}"]
        audio_args = [*seek, "-i", str(original), "-map", "0:v", "-map", "1:a?", "-c:a", "aac", "-shortest"]

    # filter recipes from the full-width SBS master
    recipes = {
        "sbs": None,  # plain copy/transcode
        "half_sbs": "scale=iw/2:ih",
        "tb": "stereo3d=sbsl:abl",
        "half_tb": "stereo3d=sbsl:ab2l",
        "anaglyph": "stereo3d=sbsl:arcd",
    }

    from app.common.debug import job_logger

    jlog = job_logger(job_id)
    jlog.info(
        f"🎯 encoding {formats} from {sbs.name} "
        f"(audio={'yes' if audio_args else 'no'}, "
        f"bitrate={output_bitrate_bps or 'crf 17'})"
    )

    av_sync: dict[str, float | None] = {}
    # FAN OUT BY FORMAT: each SBS-family format is an independent ffmpeg pass
    # over the same master with NO cross-format state, so spawn one container
    # per format instead of looping here. Shrinks the preemption blast radius
    # (a spot reclaim kills ONE ~3min format, not the whole ~12min batch) and
    # runs them in parallel (wall-clock ≈ slowest single format). RESUME: a
    # format already published to outputs/<job>/<fmt>.mp4 is skipped, so a
    # restart redoes nothing already done.
    todo = []
    for fmt in formats:
        if fmt not in recipes:
            logger.warning(f"skipping unknown format {fmt!r}")
            continue
        dst = out_dir / f"{fmt}.mp4"
        if dst.exists():
            jlog.info(f"⏭  {fmt} already published — skipping (resume)")
            outputs[fmt] = public_url(dst)
            continue
        todo.append(fmt)

    with jobs.stage_timer(job_id, "encode_outputs", formats=formats):
        handles = [
            encode_one_format.spawn(
                job_id, str(sbs), fmt, original_path,
                include_audio=include_audio, audio_trim=audio_trim,
                output_bitrate_bps=output_bitrate_bps,
            )
            for fmt in todo
        ]
        for fmt, h in zip(todo, handles):
            res = h.get()
            outputs[fmt] = res["url"]
            av_sync[fmt] = res["av_sync_ms"]

    return {"outputs": outputs, "av_sync_ms": av_sync}


@app.function(
    image=media_image,
    volumes=PIPELINE_VOLUMES,
    secrets=[slack_secret],
    retries=modal.Retries(max_retries=3, initial_delay=5.0, backoff_coefficient=2.0),
    cpu=4,
    memory=(2 * 1024, 16 * 1024),
    # one format's ffmpeg pass over the SBS master; 90min covers a long 4K
    # transcode with margin
    timeout=90 * 60,
)
def encode_one_format(
    job_id: str,
    sbs_path: str,
    fmt: str,
    original_path: str | None = None,
    include_audio: bool = True,
    audio_trim: tuple[float, float] | None = None,
    output_bitrate_bps: int | None = None,
) -> dict:
    """Encode ONE SBS-family deliverable from the full-width SBS master and
    publish it. Fanned out by encode_outputs (one container per format) so a
    preemption only loses this format, not the whole batch. Self-contained:
    re-deriving audio_args + the per-format recipe here, no shared state."""
    cache_volume.reload()
    from app.common.debug import job_logger
    jlog = job_logger(job_id)

    sbs = Path(sbs_path)
    if not sbs.exists():
        raise FileNotFoundError(sbs)
    recipes = {
        "sbs": None, "half_sbs": "scale=iw/2:ih", "tb": "stereo3d=sbsl:abl",
        "half_tb": "stereo3d=sbsl:ab2l", "anaglyph": "stereo3d=sbsl:arcd",
    }
    if fmt not in recipes:
        raise ValueError(f"unknown format {fmt!r}")

    audio_args: list[str] = []
    original = Path(original_path) if original_path else None
    if include_audio and original and original.exists() and has_audio(original):
        seek = []
        if audio_trim is not None:
            seek = ["-ss", f"{audio_trim[0]:.3f}", "-t", f"{audio_trim[1] - audio_trim[0]:.3f}"]
        audio_args = [*seek, "-i", str(original), "-map", "0:v", "-map", "1:a?",
                      "-c:a", "aac", "-shortest"]

    out_dir = job_output_dir(job_id)
    with tempfile.TemporaryDirectory() as tmp:
        local = Path(tmp) / f"{fmt}.mp4"
        cmd = _format_cmd(sbs, local, recipes[fmt], audio_args, output_bitrate_bps)
        subprocess.run(cmd, check=True)
        dst = out_dir / f"{fmt}.mp4"
        dst.write_bytes(local.read_bytes())
        sync = _av_sync_ms(local)
        url = public_url(dst)
        jlog.info(f"✔ {fmt}: {local.stat().st_size / 1e6:.1f} MB, av_sync={sync} ms → {url}")
    return {"fmt": fmt, "url": url, "av_sync_ms": sync}


# Target-bitrate encoding (request ``output_bitrate_bps``): VBV-capped
# bitrate mode instead of the quality-based CRF default. The target is the
# file's TOTAL video bitrate; peaks may reach 1.5x it, over a 2x buffer.
VBV_MAXRATE_FACTOR = 1.5
VBV_BUFSIZE_FACTOR = 2.0


def bitrate_vbv(bitrate_bps: int) -> tuple[int, int, int]:
    """(target, maxrate, bufsize) in bit/s for a target video bitrate."""
    target = int(bitrate_bps)
    return target, int(target * VBV_MAXRATE_FACTOR), int(target * VBV_BUFSIZE_FACTOR)


def _h264_rate_args(bitrate_bps: int | None) -> list[str]:
    """libx264 rate control for an SBS-family deliverable: CRF 17 by
    default, or bitrate + VBV when a target bitrate is set."""
    if bitrate_bps is None:
        return ["-crf", "17"]
    target, maxrate, bufsize = bitrate_vbv(bitrate_bps)
    return ["-b:v", str(target), "-maxrate", str(maxrate), "-bufsize", str(bufsize)]


def _format_cmd(
    sbs: str | Path,
    dst: str | Path,
    vf: str | None,
    audio_args: list[str] | None = None,
    bitrate_bps: int | None = None,
) -> list[str]:
    """ffmpeg command for ONE SBS-family deliverable (H.264 yuv420p,
    faststart) from the full-width SBS master."""
    cmd = ["ffmpeg", "-hide_banner", "-loglevel", "error", "-i", str(sbs)]
    cmd += audio_args or []
    if vf:
        cmd += ["-vf", vf]
    cmd += ["-c:v", "libx264", "-preset", "fast", *_h264_rate_args(bitrate_bps),
            "-pix_fmt", "yuv420p", "-movflags", "+faststart", "-y", str(dst)]
    return cmd


def _av_sync_ms(path: Path) -> float | None:
    """Video-vs-audio duration delta in ms (None if no audio). Frame
    loss anywhere upstream surfaces here as a growing offset."""
    raw = subprocess.run(
        ["ffprobe", "-v", "error", "-show_entries", "stream=codec_type,duration",
         "-of", "json", str(path)],
        capture_output=True, text=True,
    ).stdout
    durations = {}
    for s in json.loads(raw).get("streams", []):
        if s.get("duration"):
            durations[s["codec_type"]] = float(s["duration"])
    if "audio" not in durations or "video" not in durations:
        return None
    delta_ms = (durations["video"] - durations["audio"]) * 1000
    if abs(delta_ms) > 25:  # more than ~half a frame at 24fps
        logger.warning(f"⚠️ A/V duration delta {delta_ms:.1f} ms in {path.name}")
    return round(delta_ms, 1)


@app.function(
    image=media_image,
    volumes=PIPELINE_VOLUMES,
    secrets=[slack_secret],
    # I/O-bound byte copy of a published work file (+splat); 1 core. mem max
    # 8G covers read_bytes of a large work file.
    cpu=1,
    memory=(512, 8 * 1024),
    timeout=1800,
)
def fetch_preprocess_reuse(
    job_id: str, gcs_relpath: str, splat_relpath: str | None = None
) -> dict:
    """Reuse a previously-published preprocess work file (content-addressed
    reuse). Copies the GCS-published work file (and the dual-res splat file
    if ``splat_relpath`` is given) into THIS job's cache dir and re-probes,
    returning the same dict shape preprocess_video does. The caller verified
    the key match; here we verify the files exist and probe them."""
    from app.common.debug import job_logger
    from app.common.storage import BUCKET_DIR

    jlog = job_logger(job_id)
    cache_volume.reload()
    src = BUCKET_DIR / gcs_relpath
    if not src.exists():
        raise FileNotFoundError(f"reuse work file missing on GCS: {gcs_relpath}")
    dst = job_cache_dir(job_id) / "source_work.mp4"
    dst.write_bytes(src.read_bytes())
    probe = probe_video(dst)
    out = {"work_path": str(dst), "probe": probe, "splat_path": None}
    if splat_relpath:
        ssrc = BUCKET_DIR / splat_relpath
        if not ssrc.exists():
            raise FileNotFoundError(f"reuse splat file missing on GCS: {splat_relpath}")
        sdst = job_cache_dir(job_id) / "source_processed.mp4"
        sdst.write_bytes(ssrc.read_bytes())
        sprobe = probe_video(sdst)
        # Compare EXACT decoded counts, not the header nb_frames — the latter
        # over-reports the splat by one on AV1/webm-derived files (e.g. splat
        # header 3327 vs 3326 real), which is the same phantom-tail off-by-one
        # the fresh-preprocess path handles (see _decoded_frame_count). The
        # files genuinely decode to the same length; canonicalize both probes
        # to it so downstream lockstep holds.
        work_real = _decoded_frame_count(dst)
        splat_real = _decoded_frame_count(sdst)
        if work_real != splat_real:
            raise RuntimeError(
                f"reuse dual-res frame mismatch (decoded): work {work_real} "
                f"vs splat {splat_real}"
            )
        probe["num_frames"] = work_real
        sprobe["num_frames"] = splat_real
        out["probe"] = probe
        out["splat_path"] = str(sdst)
        out["splat_probe"] = sprobe
    cache_volume.commit()
    jlog.info(f"♻️  reused preprocess from {gcs_relpath}: "
              f"{probe['width']}x{probe['height']} {probe['num_frames']}f"
              + (f" (+splat {out.get('splat_probe',{}).get('width')}px)" if splat_relpath else ""))
    return out


@app.function(
    image=media_image,
    volumes=PIPELINE_VOLUMES,
    secrets=[slack_secret],
    retries=modal.Retries(max_retries=3, initial_delay=5.0, backoff_coefficient=2.0),
    # I/O-bound byte copy cache→bucket (not CPU work): 1 core is plenty. mem
    # min low; max stays 8G because read_bytes() loads the whole file (a 4K
    # SBS can be ~1.5G) before the write.
    cpu=1,
    memory=(512, 8 * 1024),
    timeout=1800,
)
def publish_file(job_id: str, cache_file: str, name: str) -> str:
    """Copy a cache-volume artifact (e.g. the depth video) to the
    job's bucket output dir and return its public URL."""
    from app.common.debug import job_logger

    jlog = job_logger(job_id)
    cache_volume.reload()
    src = Path(cache_file)
    dst = job_output_dir(job_id) / name
    jlog.info(f"⬆️  publishing {src.name} → {dst} ({src.stat().st_size / 1e6:.1f} MB)")
    dst.write_bytes(src.read_bytes())
    url = public_url(dst)
    jlog.info(f"✔ published {name}: {url}")
    return url


# Browser depth preview: short-side cap in px. 720 keeps the preview cheap
# to transcode/stream while staying legible; NEVER upscaled past the depth
# file's own resolution (a preview can't add information).
DEPTH_VIS_SHORT_SIDE = 720


def _depth_vis_filter(width: int, height: int, cap: int = DEPTH_VIS_SHORT_SIDE) -> str:
    """ffmpeg -vf chain turning a gray16le depth video into a browser-
    playable 8-bit frame: ``format=gray`` maps the full 16-bit luminance
    range onto 8 bits (swscale keeps the high byte — a straight full-range
    remap, no level stretch), an optional aspect-preserving downscale caps
    the SHORT side at ``cap`` (``-2`` keeps the long side even, which
    yuv420p subsampling requires), and ``format=yuv420p`` lands on the one
    pixel format every browser decodes. Pure function so the decision
    logic (scale vs no-upscale) is testable offline."""
    parts = ["format=gray"]
    if min(width, height) > cap:
        # scale the SHORT side to the cap, long side aspect-derived
        parts.append(f"scale=-2:{cap}" if width >= height else f"scale={cap}:-2")
    parts.append("format=yuv420p")
    return ",".join(parts)


def _depth_vis_cmd(src: str | Path, dst: str | Path, vf: str) -> list[str]:
    """The single-pass CPU transcode command for the depth preview:
    H.264 yuv420p, crf 20 / veryfast (a preview, not a deliverable),
    +faststart so browsers can start playback before the download ends."""
    return [
        "ffmpeg", "-hide_banner", "-loglevel", "error", "-i", str(src),
        "-vf", vf, "-an", "-c:v", "libx264", "-preset", "veryfast",
        "-crf", "20", "-pix_fmt", "yuv420p", "-movflags", "+faststart",
        "-y", str(dst),
    ]


@app.function(
    image=media_image,
    volumes=PIPELINE_VOLUMES,
    secrets=[slack_secret],
    retries=modal.Retries(max_retries=3, initial_delay=5.0, backoff_coefficient=2.0),
    cpu=4,
    memory=(2 * 1024, 16 * 1024),
    # one ffmpeg pass over the depth video at ≤720p short side; 90min covers
    # a long clip with margin (same bound as encode_one_format)
    timeout=90 * 60,
)
def publish_depth_vis(job_id: str, depth_path: str) -> str:
    """Publish a BROWSER-PLAYABLE preview of the gray16le depth video as
    ``depth_vis.mp4``. ``outputs.depth`` stays the lossless-ish gray16le
    H.264 master (the reuse/artifact contract — browsers can't decode it);
    this derives an 8-bit yuv420p H.264 with the short side capped at
    720 (no upscale) in ONE CPU ffmpeg pass. Runs against THIS job's cache
    copy of the depth, so it works identically whether the depth was
    freshly computed or reused — and it never touches the content-addressed
    reuse registry (only depth.mp4 is registered)."""
    from app.common.debug import job_logger

    jlog = job_logger(job_id)
    cache_volume.reload()
    src = Path(depth_path)
    if not src.exists():
        raise FileNotFoundError(src)
    probe = probe_video(src)
    vf = _depth_vis_filter(probe["width"], probe["height"])
    with tempfile.TemporaryDirectory() as tmp:
        local = Path(tmp) / "depth_vis.mp4"
        subprocess.run(_depth_vis_cmd(src, local, vf), check=True)
        dst = job_output_dir(job_id) / "depth_vis.mp4"
        dst.write_bytes(local.read_bytes())
        url = public_url(dst)
        jlog.info(
            f"✔ depth_vis: {local.stat().st_size / 1e6:.1f} MB "
            f"({probe['width']}x{probe['height']} → vf '{vf}') → {url}"
        )
    return url


@app.function(
    image=media_image,
    volumes=PIPELINE_VOLUMES,
    secrets=[slack_secret],
    retries=modal.Retries(max_retries=3, initial_delay=5.0, backoff_coefficient=2.0),
    # writes a tiny text sidecar (KB) — minimal resources
    cpu=1,
    memory=(256, 1024),
    timeout=300,
)
def publish_text(job_id: str, text: str, name: str) -> str:
    """Write an in-memory text sidecar (e.g. depth_script.yaml) to the
    job's bucket output dir and return its public URL. Durable: unlike the
    jobs Dict, it survives Dict rotation, so a later re-run can read back
    the exact per-shot decisions."""
    from app.common.debug import job_logger

    jlog = job_logger(job_id)
    dst = job_output_dir(job_id) / name
    dst.write_text(text)
    url = public_url(dst)
    jlog.info(f"✔ published {name}: {url}")
    return url


@app.function(
    image=media_image,
    volumes=PIPELINE_VOLUMES,
    secrets=[slack_secret],
    # ffprobe frame-count check + byte copy of a prior depth.mp4 — I/O bound,
    # 1 core. mem max stays 8G (read_bytes loads the depth file to copy it).
    cpu=1,
    memory=(512, 8 * 1024),
    timeout=1800,
)
def probe_depth_reuse(job_id: str, source_job_id: str, expected_frames: int) -> dict:
    """Reuse a prior job's depth map for a stereo-only experiment.

    Source priority:
      1. the source job's cache-volume depth (same workspace, fastest);
      2. fallback to the PUBLISHED depth on GCS at
         ``outputs/<source_job_id>/depth.mp4`` — this is what enables
         CROSS-WORKSPACE reuse: the bucket prefix is shared across the
         R&D workspaces, so a job run on workspace A can reuse a depth
         map produced on workspace B (whose cache volume we can't see).
         Requires the source job ran with output_depth=true (default).

    We copy the chosen depth into THIS job's cache dir (so segment
    naming, concat, and the optional depth publish all work unchanged)
    and verify it matches this run's preprocess output: identical frame
    count (else audio would desync) and the depth dimensions the stereo
    stage will rescale from. Mismatches mean the source/crop/resolution
    differ — fail fast rather than warp against the wrong geometry.

    Returns the same dict shape as VideoDepthWorker.generate, except
    ``scene_cuts`` is unknown (the depth was decoded, not regenerated)
    and reported as empty — only the non-adaptive metadata uses it.
    """
    from app.common.debug import job_logger
    from app.common.ffmpeg_utils import count_frames
    from app.common.storage import job_output_dir

    jlog = job_logger(job_id)
    cache_volume.reload()
    src = job_cache_dir(source_job_id) / "depth.mp4"
    where = "cache volume"
    if not src.exists():
        # cross-workspace / evicted-cache fallback: the published depth on GCS
        gcs_src = job_output_dir(source_job_id) / "depth.mp4"
        if gcs_src.exists():
            src = gcs_src
            where = "GCS (published)"
        else:
            raise FileNotFoundError(
                f"reuse_depth_from={source_job_id}: no depth.mp4 in its cache dir "
                f"nor published on GCS (outputs/{source_job_id}/depth.mp4). The "
                f"source job must have run with output_depth=true, or its cache "
                f"has aged out."
            )
    frames = count_frames(src)
    if frames != expected_frames:
        raise RuntimeError(
            f"reuse_depth_from={source_job_id}: depth has {frames} frames but "
            f"this source preprocessed to {expected_frames} — different "
            f"source/crop/resolution, cannot reuse"
        )
    probe = probe_video(src)
    dst = job_cache_dir(job_id) / "depth.mp4"
    if dst.resolve() != src.resolve():
        dst.write_bytes(src.read_bytes())
    cache_volume.commit()
    jlog.info(f"♻️  reused depth from {source_job_id} via {where}: {frames}f at "
              f"{probe['width']}x{probe['height']}")
    return {
        "depth_path": str(dst),
        "num_frames": frames,
        "depth_shape": [probe["height"], probe["width"]],
        "scene_cuts": [],
    }


@app.function(
    image=media_image,
    volumes=PIPELINE_VOLUMES,
    secrets=[slack_secret],
    # ffprobe frame-count check + byte copy of the uploaded depth — I/O
    # bound, 1 core; mem max 8G (read_bytes loads the file to copy it).
    cpu=1,
    memory=(512, 8 * 1024),
    timeout=1800,
)
def probe_depth_upload(job_id: str, depth_source: str, expected_frames: int) -> dict:
    """Use a USER-PROVIDED depth video (``depth_source``: a bucket key the
    gateway validated and uploaded, e.g. ``uploads/<uid>/<id>.mp4``) in
    place of the depth stage entirely.

    Same contract as :func:`probe_depth_reuse`: the file must decode to
    EXACTLY this run's preprocessed frame count (else audio would desync /
    scenes would smear across the wrong frames) — the gateway pre-validates
    against the source probe, but the count here is post-trim/decimation
    truth, so re-verify. Dimensions may differ from the work file (the
    stereo stage rescales depth per frame); pixel format may be anything
    ffmpeg decodes — gray16le (our own exported ``depth`` output) keeps
    full precision, 8-bit grayscale/color degrade gracefully to their
    luma. The file is copied into THIS job's cache dir so segment naming,
    concat, and the depth publish work unchanged.

    NEVER registered for content-addressed reuse: the depth key describes
    AI-computed depth, and registering a user file under it would serve
    that file to unrelated runs.
    """
    from app.common.debug import job_logger
    from app.common.ffmpeg_utils import count_frames
    from app.common.storage import bucket_path

    jlog = job_logger(job_id)
    src = bucket_path(depth_source)
    if not src.exists():
        raise FileNotFoundError(
            f"depth_source={depth_source}: no such object under the bucket "
            f"mount — the upload may have expired or the key is wrong"
        )
    frames = count_frames(src)
    if frames != expected_frames:
        raise RuntimeError(
            f"depth_source={depth_source}: depth has {frames} frames but this "
            f"source preprocessed to {expected_frames} — the uploaded depth "
            f"must be frame-exact for this video at this frame rate"
        )
    probe = probe_video(src)
    dst = job_cache_dir(job_id) / "depth.mp4"
    dst.write_bytes(src.read_bytes())
    cache_volume.commit()
    jlog.info(
        f"🎞  user depth {depth_source}: {frames}f at "
        f"{probe['width']}x{probe['height']} — depth stage skipped"
    )
    return {
        "depth_path": str(dst),
        "num_frames": frames,
        "depth_shape": [probe["height"], probe["width"]],
        "scene_cuts": [],
    }


@app.function(
    image=media_image,
    volumes=PIPELINE_VOLUMES,
    secrets=[slack_secret],
    retries=modal.Retries(max_retries=3, initial_delay=5.0, backoff_coefficient=2.0),
    # lossless concat (STREAM COPY, no re-encode) — I/O bound, not CPU.
    # Dropped cpu 4→2; mem min 2G→1G (ffmpeg demux/remux buffers only).
    cpu=2,
    memory=(1024, 16 * 1024),
    timeout=2 * 3600,
)
def concat_cache_segments(job_id: str, segments: list, output_path: str, expected_frames: int) -> dict:
    """Lossless concat of worker-produced segment files (long-video
    fan-out), with the frame-count invariant enforced."""
    from app.common.ffmpeg_utils import concat_segments, count_frames

    cache_volume.reload()
    out = Path(output_path)
    concat_segments([Path(s) for s in segments], out)
    written = count_frames(out)
    if written != expected_frames:
        raise RuntimeError(
            f"concat frame count mismatch: {written} != {expected_frames} (audio would drift)"
        )
    cache_volume.commit()
    return {"path": str(out), "num_frames": written}
