"""720p uploads made at 1080p directly, on several GPUs: quality and cost.

    MODAL_PROFILE=stereo-crafter-dev modal run research/upscaler/direct1080.py --clips <dir> --long <720p file> --out <dir>

Cost per minute comes from a long and a short run on the same GPU: the
difference is pure processing, the rest is start-up.
"""

import json
import os
import subprocess
import sys
import time
from pathlib import Path

import modal

sys.path.insert(0, str(Path(__file__).parent))
from bench import W, X264, flash_image, match_tone, seed_image, sh, to_bt709, weights  # noqa: E402

app = modal.App("upscaler-direct1080")
flash_i = flash_image.add_local_python_source("bench")
seed_i = seed_image.add_local_python_source("bench")
PRICE = {"H100": 0.001192, "H200": 0.001386, "A100-80GB": 0.000747, "L40S": 0.000553, "RTX-PRO-6000": 0.000942}


def run_flash(jobs, tone=True):
    from huggingface_hub import snapshot_download

    ck = snapshot_download("ruchangyao/FlashVSR_plus", allow_patterns=["turbo/*", "TCDecoder.ckpt"], local_dir=f"{W}/flashplus")
    sh(["bash", "-c", f"rm -rf /opt/flash/ckpts && ln -s {ck} /opt/flash/ckpts"])
    res = {}
    for name, data in jobs.items():
        src, pad, mid, dst = (f"/tmp/{name}.{x}.mp4" for x in ("in", "pad", "mid", "out"))
        Path(src).write_bytes(data)
        # 1280x768 becomes 1920x1152, both multiples of 128
        sh(["ffmpeg", "-v", "error", "-y", "-i", src, "-vf", "pad=1280:768:0:0,fillborders=bottom=48:mode=mirror",
            "-c:v", "libx264", "-crf", "4", "-preset", "veryfast", pad])
        t0 = time.time()
        log = sh(["python", "-m", "inference.run_stream", "--input", pad, "--mode", "turbo", "--output", mid, "--height", "1152",
                  "--width", "1920", "--attn-kernel", "triton_block_sparse", "--decode-every", "28"], cwd="/opt/flash")
        wall = time.time() - t0
        res[name] = {"wall_s": wall, "log": log[-800:]}
        if tone:
            sh(["ffmpeg", "-v", "error", "-y", "-i", mid, "-vf", "crop=1920:1080:0:0,scale=in_color_matrix=bt601:out_color_matrix=bt709,format=yuv420p", *X264, dst])
            tone_same(src, dst, "/tmp/t.mp4")
            res[name]["video"] = Path("/tmp/t.mp4").read_bytes()
    return res


def tone_same(lq, sr, dst):
    """match_tone expects an exact doubling: hand it the upload at half the output size."""
    sh(["ffmpeg", "-v", "error", "-y", "-i", lq, "-vf", "scale=960:540:flags=area", *X264, "/tmp/half.mp4"])
    match_tone("/tmp/half.mp4", sr, dst, "bt709")


def run_seed(jobs, model, tone=True):
    res = {}
    for name, data in jobs.items():
        src, dst = f"/tmp/{name}.mp4", f"/tmp/{name}.out.mp4"
        Path(src).write_bytes(data)
        t0 = time.time()
        log = sh(["python", "inference_cli.py", src, "--output", dst, "--resolution", "1080", "--dit_model", model, "--model_dir", f"{W}/seedvr2",
                  "--batch_size", "33", "--uniform_batch_size", "--temporal_overlap", "3", "--chunk_size", "165",
                  "--vae_encode_tiled", "--vae_decode_tiled", "--video_backend", "ffmpeg", "--10bit"], cwd="/opt/seedvr2")
        weights.commit()
        res[name] = {"wall_s": time.time() - t0, "log": log[-800:]}
        if tone:
            to_bt709(dst, "/tmp/a.mp4")
            tone_same(src, "/tmp/a.mp4", "/tmp/t.mp4")
            res[name]["video"] = Path("/tmp/t.mp4").read_bytes()
    return res


opts = dict(volumes={W: weights}, timeout=3000)


@app.function(image=flash_i, gpu="H100", **opts)
def flash_h100(jobs, tone=True):
    return run_flash(jobs, tone)


@app.function(image=flash_i, gpu="A100-80GB", **opts)
def flash_a100(jobs, tone=True):
    return run_flash(jobs, tone)


@app.function(image=flash_i, gpu="L40S", **opts)
def flash_l40s(jobs, tone=True):
    return run_flash(jobs, tone)


@app.function(image=seed_i, gpu="H100", **opts)
def seed3_h100(jobs, tone=True):
    return run_seed(jobs, "seedvr2_ema_3b_fp16.safetensors", tone)


@app.function(image=seed_i, gpu="L40S", **opts)
def seed3_l40s(jobs, tone=True):
    return run_seed(jobs, "seedvr2_ema_3b_fp16.safetensors", tone)


@app.function(image=seed_i, gpu="H100", **opts)
def seed7_h100(jobs, tone=True):
    return run_seed(jobs, "seedvr2_ema_7b_fp16.safetensors", tone)


@app.local_entrypoint()
def main(clips: str, long: str, out: str):
    src, dst = Path(clips), Path(out)
    dst.mkdir(parents=True, exist_ok=True)
    names = [p.name.split(".")[0] for p in sorted(src.glob("*.gt4k.mp4"))]
    jobs = {f"{n}.lq720": (src / f"{n}.lq720.mp4").read_bytes() for n in names}

    def cut(n):
        p = f"/tmp/up_cut_{os.getpid()}_{n}.mp4"
        subprocess.run(["ffmpeg", "-v", "error", "-y", "-i", long, "-frames:v", str(n), "-c:v", "libx264", "-crf", "16", "-preset", "veryfast", p], check=True)
        return Path(p).read_bytes()

    a, b = 99, 429  # 330 frames apart: two of SeedVR2's 165-frame chunks
    timing = {"short": cut(a), "long": cut(b)}
    speed = {"flash_h100": (flash_h100, "H100"), "flash_a100": (flash_a100, "A100-80GB"), "flash_l40s": (flash_l40s, "L40S"),
             "seed3_h100": (seed3_h100, "H100"), "seed3_l40s": (seed3_l40s, "L40S"), "seed7_h100": (seed7_h100, "H100")}
    calls = {k: f.spawn(timing, False) for k, (f, _) in speed.items()}
    quality = {"flash1080": flash_h100.spawn(jobs), "seed3_1080": seed3_h100.spawn(jobs), "seed7_1080": seed7_h100.spawn(jobs)}
    rep = {}
    for k, call in calls.items():
        try:
            r = call.get()
            s = (r["long"]["wall_s"] - r["short"]["wall_s"]) / (b - a)
            rep[k] = {"fps": round(1 / s, 2), "start_s": round(r["short"]["wall_s"] - a * s, 1),
                      "usd_per_min_24fps": round(1440 * s * PRICE[speed[k][1]], 3), "walls": [round(r[x]["wall_s"], 1) for x in ("short", "long")]}
        except Exception as e:  # noqa: BLE001
            rep[k] = {"error": str(e)[-700:]}
        print(k, rep[k], flush=True)
    (dst / "speed.json").write_text(json.dumps(rep, indent=1))
    for m, call in quality.items():
        try:
            for key, r in call.get().items():
                (dst / f"{key}.{m}.mp4").write_bytes(r["video"])
            print(m, "done", flush=True)
        except Exception as e:  # noqa: BLE001
            print("FAILED", m, str(e)[-1200:], flush=True)
