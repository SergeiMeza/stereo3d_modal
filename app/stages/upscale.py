"""Makes a sharper, larger copy of an upload before any 3D work.

One GPU worker, frame-exact: frame n of the copy is frame n of the source, so
scenes, trims and previews keep their numbers. Sound is copied, not
re-encoded. The model doubles the picture; the copy is brought to the asked
short side afterwards, and everything coarse (tone, colour) is taken from the
upload, because the model shifts contrast a little.

Colour: the model's reader and writer assume BT.601 for every file, so frames
go in and come out as BT.601 and only the published copy is tagged BT.709.
"""

import json
import re
import subprocess
from pathlib import Path

import modal

from app.common import jobs
from app.common.debug import get_logger
from app.common.errors import fail_fast
from app.common.storage import GPU_VOLUMES, hf_secret, slack_secret
from app.images.upscale import LIGHTX2V_DIR, upscale_image
from app.modal_app import app

logger = get_logger(__name__)

UPSCALE_GPU = "H100"
MODEL_REPO, MODEL_REVISION = "lightx2v/RelayVSR_X2", "bdaba6f33b6ec0b7f8a7d0c32c871e2539d1193b"
LEVELS = ("enhance",)  # "restore" (paid) comes beside it
MIN_SHORT_SIDE = 360   # below this there is too little to work from
DEFAULT_SHORT_SIDE = 1080
MAX_SHORT_SIDE = 2160
_WROTE = re.compile(r"(\d+) frames written")


def even(v: float) -> int:
    return max(2, round(v / 2) * 2)


def target_size(width: int, height: int, short_side: int) -> tuple[int, int]:
    """The copy's size: the asked short side, the source's shape, even."""
    k = short_side / min(width, height)
    if width <= height:
        return short_side, even(height * k)
    return even(width * k), short_side


def _run(cmd: list[str], **kw) -> str:
    r = subprocess.run(cmd, capture_output=True, text=True, **kw)
    if r.returncode:
        raise RuntimeError(f"{cmd[0]} failed: {(r.stderr or r.stdout)[-1500:]}")
    return r.stdout


def _picture(path: Path) -> tuple[int, int, int]:
    """Width, height and frame count of an upright file we wrote."""
    q = json.loads(_run(["ffprobe", "-v", "error", "-count_packets", "-select_streams", "v:0", "-show_entries",
                         "stream=width,height,nb_read_packets", "-of", "json", str(path)]))["streams"][0]
    return q["width"], q["height"], int(q["nb_read_packets"])


def _to_model(src: Path, dst: Path) -> None:
    """Every decoded frame once, upright (ffmpeg applies the rotation)."""
    _run(["ffmpeg", "-y", "-v", "error", "-i", str(src), "-map", "0:v:0", "-an", "-sn", "-fps_mode", "passthrough",
          "-vf", "scale=trunc(iw/2)*2:trunc(ih/2)*2:out_color_matrix=bt601:out_range=tv,setsar=1,format=yuv420p",
          "-c:v", "libx264", "-preset", "veryfast", "-crf", "6", str(dst)])


def _run_model(model_dir: Path, src: Path, dst: Path, frames: int, on_progress) -> None:
    import os

    cfg = json.loads(Path(f"{LIGHTX2V_DIR}/configs/relayvsr/relayvsr_x2.json").read_text())
    cfg_path = dst.with_suffix(".json")
    # no warm-up: it compiles for two sizes this run doesn't use
    cfg_path.write_text(json.dumps({**cfg, "video_crf": 8, "warmup": False}))
    env = {**os.environ, "PYTHONPATH": LIGHTX2V_DIR, "DTYPE": "BF16", "SENSITIVE_LAYER_DTYPE": "None", "PROFILING_DEBUG_LEVEL": "1"}
    p = subprocess.Popen(
        ["python", "-m", "lightx2v.infer", "--model_cls", "relayvsr_x2", "--task", "sr", "--model_path", str(model_dir),
         "--config_json", str(cfg_path), "--video_path", str(src), "--sr_ratio", "2", "--save_result_path", str(dst), "--seed", "42"],
        env=env, cwd=LIGHTX2V_DIR, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, errors="replace")
    tail: list[str] = []
    for line in p.stdout:
        tail = (tail + [line.rstrip()])[-40:]
        if m := _WROTE.search(line):
            on_progress(min(int(m[1]), frames))
    if p.wait():
        raise RuntimeError("upscaler failed: " + "\n".join(tail)[-1800:])


# The guard: how far a pixel may leave the range of the upload's pixels around
# it, a fixed step plus a share of that range. Flat areas (white captions,
# skies) stay as they were, textured ones keep the new detail. Without it the
# model mottled white letters; with it every test clip scored closer to its
# original (2026-12-27, research/upscaler).
GUARD_BASE, GUARD_SHARE, GUARD_WINDOW = 8.0, 0.5, 7


def _guard(up, y):
    """y kept near the resized upload ``up`` where the upload is flat."""
    import torch
    import torch.nn.functional as F

    pad = GUARD_WINDOW // 2
    hi = F.max_pool2d(up, GUARD_WINDOW, 1, pad)
    lo = -F.max_pool2d(-up, GUARD_WINDOW, 1, pad)
    room = GUARD_BASE + GUARD_SHARE * (hi - lo)
    return torch.minimum(torch.maximum(y, lo - room), hi + room)


def _finish(small: Path, big: Path, source: Path, dst: Path, size: tuple[int, int], fps: str) -> int:
    """big + blur(small) - blur(big), guarded, at the delivered size and with
    the source's sound. Returns the frames written."""
    import torch
    import torch.nn.functional as F

    (sw, sh, _), (bw, bh, _) = _picture(small), _picture(big)
    w, h = size

    def frames_of(path):
        return subprocess.Popen(["ffmpeg", "-v", "error", "-i", str(path), "-vf", "scale=in_color_matrix=bt601", "-fps_mode", "passthrough",
                                 "-f", "rawvideo", "-pix_fmt", "rgb24", "-"], stdout=subprocess.PIPE)

    a, b = frames_of(small), frames_of(big)
    out = subprocess.Popen(
        ["ffmpeg", "-y", "-v", "error", "-f", "rawvideo", "-pix_fmt", "rgb24", "-s", f"{w}x{h}", "-r", fps, "-i", "-", "-i", str(source),
         "-map", "0:v:0", "-map", "1:a?", "-c:a", "copy",
         "-vf", "scale=out_color_matrix=bt709:out_range=tv,setsar=1,format=yuv420p",
         "-c:v", "libx264", "-preset", "fast", "-crf", "14", "-color_primaries", "bt709", "-color_trc", "bt709", "-colorspace", "bt709",
         "-movflags", "+faststart", str(dst)], stdin=subprocess.PIPE, stderr=subprocess.PIPE)
    coarse = (max(1, bh // 16), max(1, bw // 16))
    n = 0

    def tensor(raw, hh, ww):
        return torch.frombuffer(bytearray(raw), dtype=torch.uint8).cuda().view(1, hh, ww, 3).permute(0, 3, 1, 2).float()

    try:
        while True:
            x, y = a.stdout.read(sw * sh * 3), b.stdout.read(bw * bh * 3)
            if len(x) < sw * sh * 3 or len(y) < bw * bh * 3:
                break
            x, y = tensor(x, sh, sw), tensor(y, bh, bw)
            d = F.interpolate(x, coarse, mode="area") - F.interpolate(y, coarse, mode="area")
            d = F.avg_pool2d(F.pad(d, (1, 1, 1, 1), mode="replicate"), 3, 1)
            y = y + F.interpolate(d, (bh, bw), mode="bicubic", align_corners=False)
            y = F.interpolate(y, (h, w), mode="bicubic", align_corners=False, antialias=True)
            up = F.interpolate(x, (h, w), mode="bicubic", align_corners=False).clamp(0, 255)
            y = _guard(up, y).round().clamp(0, 255).byte()
            out.stdin.write(y[0].permute(1, 2, 0).contiguous().cpu().numpy().tobytes())
            n += 1
        out.stdin.close()
    except BrokenPipeError:
        pass  # the encoder's own message follows
    err = out.stderr.read().decode(errors="replace")
    if out.wait() or a.wait() or b.wait():
        raise RuntimeError("writing the enhanced copy failed: " + err[-1500:])
    return n


@app.function(
    image=upscale_image,
    gpu=UPSCALE_GPU,
    volumes=GPU_VOLUMES,
    secrets=[slack_secret, hf_secret],
    cpu=8,
    memory=(8 * 1024, 64 * 1024),
    timeout=2 * 3600,
    retries=modal.Retries(max_retries=1, initial_delay=10.0),
)
@fail_fast
def upscale_source(job_id: str, input_path: str, short_side: int = DEFAULT_SHORT_SIDE) -> dict:
    import shutil
    import tempfile
    import time

    import torch
    from huggingface_hub import snapshot_download

    from app.common.storage import WEIGHTS_DIR, bucket_path, job_output_dir, weights_volume
    from app.stages.media import probe_video

    model_dir = WEIGHTS_DIR / "upscaler" / MODEL_REVISION[:12]
    if not (model_dir / "flash_x2.safetensors").exists():
        snapshot_download(MODEL_REPO, revision=MODEL_REVISION, allow_patterns=["*.safetensors", "*.json"], local_dir=model_dir)
        weights_volume.commit()

    gpu = torch.cuda.get_device_name(0).replace("NVIDIA ", "")
    tmp = Path(tempfile.mkdtemp(prefix=f"up_{job_id}_"))
    try:
        with jobs.stage_timer(job_id, "upscale", gpu=gpu):
            src = tmp / f"source{Path(input_path).suffix}"
            shutil.copyfile(bucket_path(input_path), src)
            small, big, done = tmp / "small.mp4", tmp / "big.mp4", tmp / "enhanced.mov"
            _to_model(src, small)
            w, h, frames = _picture(small)
            size = target_size(w, h, short_side)
            started = time.time()

            def progress(n):
                jobs.report_progress(job_id, "upscale", n, frames, rate_per_s=n / max(time.time() - started, 1e-6), band=(0.1, 0.85))

            _run_model(model_dir, small, big, frames, progress)
            jobs.update_job(job_id, progress=0.88)
            wrote = _finish(small, big, src, done, size, probe_video(src)["fps_rational"])
            if wrote != frames:
                raise RuntimeError(f"enhanced copy has {wrote} frames, the source {frames}")
            out = job_output_dir(job_id) / f"enhanced_{short_side}.mov"
            shutil.copyfile(done, out)
            return {"path": str(out), "width": size[0], "height": size[1], "frames": frames, "bytes": done.stat().st_size}
    finally:
        shutil.rmtree(tmp, ignore_errors=True)
