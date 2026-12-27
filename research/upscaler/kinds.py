"""Other kinds of video, any shape, made at a 1080 short side directly.

    MODAL_PROFILE=stereo-crafter-dev modal run research/upscaler/kinds.py --clips <dir> --out <dir>

<name>.lq720.mp4 is the upload; <name>.gt4k.mp4 its original where there is one.
"""

import json
import sys
from pathlib import Path

import modal

sys.path.insert(0, str(Path(__file__).parent))
from bench import W, X264, flash_image, match_tone, score_image, seed_image, sh, to_bt709, weights  # noqa: E402

app = modal.App("upscaler-kinds")
opts = dict(volumes={W: weights}, timeout=3000)


def out_size(path, short=1080):
    q = json.loads(sh(["ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width,height", "-of", "json", path]))["streams"][0]
    w, h = q["width"], q["height"]
    k = short / min(w, h)
    return tuple(round(v * k / 4) * 4 for v in (w, h))


def tone(src, sr, w, h):
    sh(["ffmpeg", "-v", "error", "-y", "-i", src, "-vf", f"scale={w // 2}:{h // 2}:flags=area", *X264, "/tmp/half.mp4"])
    match_tone("/tmp/half.mp4", sr, "/tmp/t.mp4", "bt709")
    return Path("/tmp/t.mp4").read_bytes()


@app.function(image=flash_image.add_local_python_source("bench"), gpu="H100", max_containers=4, **opts)
def flash(name, data):
    from huggingface_hub import snapshot_download

    ck = snapshot_download("ruchangyao/FlashVSR_plus", allow_patterns=["turbo/*", "TCDecoder.ckpt"], local_dir=f"{W}/flashplus")
    sh(["bash", "-c", f"rm -rf /opt/flash/ckpts && ln -s {ck} /opt/flash/ckpts"])
    Path("/tmp/in.mp4").write_bytes(data)
    w, h = out_size("/tmp/in.mp4")
    pw, ph = -(-w // 128) * 128, -(-h // 128) * 128  # the model's canvas; the extra is a mirror, cropped after
    sh(["ffmpeg", "-v", "error", "-y", "-i", "/tmp/in.mp4", "-vf",
        f"scale={w}:{h}:flags=bicubic,pad={pw}:{ph}:0:0,fillborders=right={pw - w}:bottom={ph - h}:mode=mirror",
        "-c:v", "libx264", "-crf", "4", "-preset", "veryfast", "/tmp/pad.mp4"])
    sh(["python", "-m", "inference.run_stream", "--input", "/tmp/pad.mp4", "--mode", "turbo", "--output", "/tmp/mid.mp4", "--height", str(ph),
        "--width", str(pw), "--attn-kernel", "triton_block_sparse"], cwd="/opt/flash")
    sh(["ffmpeg", "-v", "error", "-y", "-i", "/tmp/mid.mp4", "-vf",
        f"crop={w}:{h}:0:0,scale=in_color_matrix=bt601:out_color_matrix=bt709,format=yuv420p", *X264, "/tmp/out.mp4"])
    return tone("/tmp/in.mp4", "/tmp/out.mp4", w, h)


def seed(name, data, model, short=1080):
    Path("/tmp/in.mp4").write_bytes(data)
    w, h = out_size("/tmp/in.mp4", short)
    sh(["python", "inference_cli.py", "/tmp/in.mp4", "--output", "/tmp/o.mp4", "--resolution", str(short), "--dit_model", model,
        "--model_dir", f"{W}/seedvr2", "--batch_size", "33", "--uniform_batch_size", "--temporal_overlap", "3",
        "--vae_encode_tiled", "--vae_decode_tiled", "--video_backend", "ffmpeg", "--10bit"], cwd="/opt/seedvr2")
    to_bt709("/tmp/o.mp4", "/tmp/a.mp4")
    sh(["ffmpeg", "-v", "error", "-y", "-i", "/tmp/a.mp4", "-vf", f"scale={w}:{h}:flags=lanczos", *X264, "/tmp/b.mp4"])
    return tone("/tmp/in.mp4", "/tmp/b.mp4", w, h)


@app.function(image=seed_image.add_local_python_source("bench"), gpu="H100", max_containers=4, **opts)
def seed7(name, data):
    return seed(name, data, "seedvr2_ema_7b_fp16.safetensors")


@app.function(image=seed_image.add_local_python_source("bench"), gpu="H100", max_containers=4, **opts)
def seed3(name, data, short=1080):
    return seed(name, data, "seedvr2_ema_3b_fp16.safetensors", short)


@app.function(image=score_image.add_local_python_source("bench"), gpu="A10G", timeout=2000)
def lp(gt, outs):
    """LPIPS and motion error at the original's size."""
    import subprocess

    import lpips
    import numpy as np
    import torch

    def read(data, wh=None):
        Path("/tmp/x.mp4").write_bytes(data)
        wh = wh or out_size("/tmp/x.mp4")
        raw = subprocess.run(["ffmpeg", "-v", "error", "-i", "/tmp/x.mp4", "-vf", f"scale={wh[0]}:{wh[1]}:flags=lanczos:in_color_matrix=bt709",
                              "-f", "rawvideo", "-pix_fmt", "rgb24", "-"], capture_output=True, check=True).stdout
        return np.frombuffer(raw, np.uint8).reshape(-1, wh[1], wh[0], 3), wh

    net = lpips.LPIPS(net="alex").cuda().eval()
    g, wh = read(gt)
    res = {}
    for k, data in outs.items():
        o, _ = read(data, wh)
        n, v, m = min(len(g), len(o)), [], []
        for i in range(n):
            if i % 8 == 0:
                a, b = (torch.from_numpy(x[i].copy()).cuda().permute(2, 0, 1)[None].float() / 127.5 - 1 for x in (g, o))
                with torch.no_grad():
                    v.append(float(net(a, b)))
            if i:
                m.append(float(np.abs((o[i].astype(np.int16) - o[i - 1]) - (g[i].astype(np.int16) - g[i - 1])).mean()))
        res[k] = {"lpips": round(float(np.mean(v)), 4), "motion_err": round(float(np.mean(m)), 3), "frames": [len(g), len(o)]}
    return res


@app.local_entrypoint()
def main(clips: str, out: str):
    src, dst = Path(clips), Path(out)
    dst.mkdir(parents=True, exist_ok=True)
    names = [p.name.split(".")[0] for p in sorted(src.glob("*.lq720.mp4"))]
    lq = {n: (src / f"{n}.lq720.mp4").read_bytes() for n in names}
    fns = {"flash": flash, "seed7": seed7, "seed3": seed3}
    calls = {(n, m): f.spawn(n, lq[n]) for m, f in fns.items() for n in names}
    for (n, m), c in calls.items():
        try:
            (dst / f"{n}.{m}.mp4").write_bytes(c.get())
            print("ok", n, m, flush=True)
        except Exception as e:  # noqa: BLE001
            print("FAILED", n, m, str(e)[-900:], flush=True)
    sc = {n: lp.spawn((src / f"{n}.gt4k.mp4").read_bytes(), {"resize": lq[n], **{m: (dst / f"{n}.{m}.mp4").read_bytes() for m in fns if (dst / f"{n}.{m}.mp4").exists()}})
          for n in names if (src / f"{n}.gt4k.mp4").exists()}
    res = {n: c.get() for n, c in sc.items()}
    (dst / "scores.json").write_text(json.dumps(res, indent=1))
    for n, r in res.items():
        print("score", n, {k: v["lpips"] for k, v in r.items()}, {k: v["motion_err"] for k, v in r.items()})
