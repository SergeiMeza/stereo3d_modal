"""Upscaler comparison: candidates against a true 4K original. Research only.

    MODAL_PROFILE=stereo-crafter-dev modal run research/upscaler/bench.py \
        --clips <dir> --out <dir> [--models relay2x,seed7b,flashplus] [--cases lq1080,lq720]

<dir> holds <name>.gt4k.mp4 with <name>.lq1080.mp4 and <name>.lq720.mp4 made
from it. Every model doubles its input; the 720p case is scored against the
original scaled to 1440p. Ephemeral app: nothing is deployed.
"""

import json
import subprocess
import time
from pathlib import Path

import modal

app = modal.App("upscaler-bench")
weights = modal.Volume.from_name("upscaler-research-weights", create_if_missing=True)
W = "/weights"
LIGHTX2V = "f6682c1384a131681ee961df50ee0f6982fc9831"
FLASHPLUS = "b515ffc6dba57fdc9ad84c66cadd87d05f27590a"
SEEDVR2 = "f7362118d67db1045f4374428a0f5c814c7d0b7a"

base = (
    modal.Image.debian_slim(python_version="3.12")
    .apt_install("git", "ffmpeg", "build-essential", "libgl1", "libglib2.0-0")
    .pip_install("torch==2.11.0", "torchvision", "torchaudio", index_url="https://download.pytorch.org/whl/cu130")
    .env({"HF_HOME": f"{W}/hf", "PYTORCH_ALLOC_CONF": "expandable_segments:True", "TOKENIZERS_PARALLELISM": "false"})
)
relay_image = base.run_commands(
    "git clone https://github.com/ModelTC/LightX2V /opt/lightx2v",
    f"cd /opt/lightx2v && git checkout {LIGHTX2V}",
    "cd /opt/lightx2v && grep -viE '^(torch|torchvision|torchaudio|alibabacloud.*|modelscope|swanlab)([>=<].*)?$' requirements.txt > /tmp/r.txt"
    " && pip install -r /tmp/r.txt 'huggingface_hub[hf_transfer]'",
)
seed_image = base.run_commands(
    "git clone https://github.com/numz/ComfyUI-SeedVR2_VideoUpscaler /opt/seedvr2",
    f"cd /opt/seedvr2 && git checkout {SEEDVR2} && pip install -r requirements.txt",
)
flash_image = base.run_commands(
    "git clone https://github.com/OpenImagingLab/FlashVSR_Plus /opt/flash",
    f"cd /opt/flash && git checkout {FLASHPLUS} && grep -viE '^(torch|torchvision|torchaudio)([>=<].*)?$' requirements.txt > /tmp/r.txt"
    " && pip install -r /tmp/r.txt huggingface_hub && pip install -e . --no-deps",
    "cd /opt/flash && pip install -e operators/flashvsr_attn --no-deps",
)
score_image = base.pip_install("lpips", "scikit-image", "av")


def sh(cmd, **kw):
    r = subprocess.run(cmd, capture_output=True, text=True, **kw)
    if r.returncode:
        raise RuntimeError(f"{' '.join(map(str, cmd))[:300]}\n{(r.stdout + r.stderr)[-6000:]}")
    return r.stdout + r.stderr


def peak_memory(stop, out):
    while not stop.is_set():
        q = subprocess.run(["nvidia-smi", "--query-gpu=memory.used", "--format=csv,noheader,nounits"],
                           capture_output=True, text=True).stdout.split()
        if q:
            out[0] = max(out[0], int(q[0]))
        stop.wait(0.5)


def to_bt709(src, dst):
    """The models write BT.601 YUV without tags; players read HD as BT.709."""
    sh(["ffmpeg", "-v", "error", "-y", "-i", src, "-vf", "scale=in_color_matrix=bt601:out_color_matrix=bt709,format=yuv420p",
        *X264, dst])


X264 = ["-c:v", "libx264", "-crf", "10", "-preset", "fast", "-color_primaries", "bt709", "-color_trc", "bt709", "-colorspace", "bt709"]


def match_tone(lq, sr, dst, matrix="bt601"):
    """Keep the model's detail, take everything coarser from the upload:
    sr + blur(lq resized) - blur(sr). Blur at 1/16 size."""
    import json as j

    import torch
    import torch.nn.functional as F

    q = j.loads(sh(["ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width,height,r_frame_rate", "-of", "json", sr]))["streams"][0]
    w, h = q["width"], q["height"]
    lw, lh = w // 2, h // 2
    rd = lambda f, m: subprocess.Popen(["ffmpeg", "-v", "error", "-i", f, "-vf", f"scale=in_color_matrix={m}", "-f", "rawvideo", "-pix_fmt", "rgb24", "-"], stdout=subprocess.PIPE)  # noqa: E731
    a, b = rd(lq, "bt709"), rd(sr, matrix)
    o = subprocess.Popen(["ffmpeg", "-v", "error", "-y", "-f", "rawvideo", "-pix_fmt", "rgb24", "-s", f"{w}x{h}", "-r", q["r_frame_rate"], "-i", "-",
                          "-vf", "scale=out_color_matrix=bt709,format=yuv420p", *X264, dst], stdin=subprocess.PIPE)
    small = (max(1, h // 16), max(1, w // 16))
    while True:
        x, y = a.stdout.read(lw * lh * 3), b.stdout.read(w * h * 3)
        if len(x) < lw * lh * 3 or len(y) < w * h * 3:
            break
        x, y = (torch.frombuffer(bytearray(v), dtype=torch.uint8).cuda().view(1, hh, ww, 3).permute(0, 3, 1, 2).float()
                for v, hh, ww in ((x, lh, lw), (y, h, w)))
        d = F.interpolate(x, small, mode="area") - F.interpolate(y, small, mode="area")
        d = F.avg_pool2d(F.pad(d, (1, 1, 1, 1), mode="replicate"), 3, 1)
        y = (y + F.interpolate(d, (h, w), mode="bicubic", align_corners=False)).round().clamp(0, 255).byte()
        o.stdin.write(y[0].permute(1, 2, 0).contiguous().cpu().numpy().tobytes())
    o.stdin.close()
    if o.wait() or a.wait() or b.wait():
        raise RuntimeError("tone match failed")


@app.function(image=relay_image, gpu="H100", volumes={W: weights}, timeout=3000, max_containers=4)
def relay2x(jobs: dict[str, bytes]) -> dict:
    import os
    import threading

    from huggingface_hub import snapshot_download

    model = snapshot_download("lightx2v/RelayVSR_X2", allow_patterns=["*.safetensors", "*.json"], local_dir=f"{W}/relay2x")
    weights.commit()
    env = {**os.environ, "PYTHONPATH": "/opt/lightx2v", "DTYPE": "BF16", "SENSITIVE_LAYER_DTYPE": "None", "PROFILING_DEBUG_LEVEL": "2"}
    cfg = json.loads(Path("/opt/lightx2v/configs/relayvsr/relayvsr_x2.json").read_text())
    Path("/tmp/relay.json").write_text(json.dumps({**cfg, "video_crf": 8}))
    res = {}
    for name, data in jobs.items():
        src, dst = f"/tmp/{name}.mp4", f"/tmp/{name}.out.mp4"
        Path(src).write_bytes(data)
        stop, mem = threading.Event(), [0]
        t = threading.Thread(target=peak_memory, args=(stop, mem)); t.start()
        t0 = time.time()
        try:
            log = sh(["python", "-m", "lightx2v.infer", "--model_cls", "relayvsr_x2", "--task", "sr", "--model_path", model,
                      "--config_json", "/tmp/relay.json", "--video_path", src,
                      "--sr_ratio", "2", "--save_result_path", dst, "--seed", "42"], env=env, cwd="/opt/lightx2v")
        finally:
            stop.set(); t.join()
        wall = time.time() - t0
        to_bt709(dst, "/tmp/a.mp4")
        match_tone(src, dst, "/tmp/b.mp4")
        res[name] = {"video": Path("/tmp/a.mp4").read_bytes(), "video_tone": Path("/tmp/b.mp4").read_bytes(), "wall_s": wall, "peak_mb": mem[0], "log": log[-3500:]}
    return res


@app.function(image=seed_image, gpu="H200", volumes={W: weights}, timeout=7000, max_containers=4)
def seed7b(jobs: dict[str, bytes]) -> dict:
    import threading

    res = {}
    for name, data in jobs.items():
        src, dst = f"/tmp/{name}.mp4", f"/tmp/{name}.out.mp4"
        Path(src).write_bytes(data)
        short = "2160" if "1080" in name else "1440"
        stop, mem = threading.Event(), [0]
        t = threading.Thread(target=peak_memory, args=(stop, mem)); t.start()
        t0 = time.time()
        try:
            log = sh(["python", "inference_cli.py", src, "--output", dst, "--resolution", short,
                      "--dit_model", "seedvr2_ema_7b_fp16.safetensors", "--model_dir", f"{W}/seedvr2",
                      "--batch_size", "33", "--uniform_batch_size", "--temporal_overlap", "3",
                      "--vae_encode_tiled", "--vae_decode_tiled", "--video_backend", "ffmpeg", "--10bit"], cwd="/opt/seedvr2")
        finally:
            stop.set(); t.join()
        weights.commit()
        wall = time.time() - t0
        to_bt709(dst, "/tmp/a.mp4")
        res[name] = {"video": Path("/tmp/a.mp4").read_bytes(), "wall_s": wall, "peak_mb": mem[0], "log": log[-3500:]}
    return res


flash_app = modal.App("upscaler-bench-flash")


@flash_app.function(image=flash_image, gpu="H100", volumes={W: weights}, timeout=5000, max_containers=2)
def flashplus(jobs: dict[str, bytes]) -> dict:
    """Sizes must be multiples of 128: pad the input, crop the result."""
    import threading

    from huggingface_hub import snapshot_download

    ck = snapshot_download("ruchangyao/FlashVSR_plus", allow_patterns=["turbo/*", "TCDecoder.ckpt"], local_dir=f"{W}/flashplus")
    weights.commit()
    sh(["bash", "-c", f"rm -rf /opt/flash/ckpts && ln -s {ck} /opt/flash/ckpts"])
    res = {}
    for name, data in jobs.items():
        src, pad, mid, dst = (f"/tmp/{name}.{x}.mp4" for x in ("in", "pad", "mid", "out"))
        Path(src).write_bytes(data)
        w, h = (1920, 1080) if "1080" in name else (1280, 720)
        ph = -(-h // 64) * 64
        sh(["ffmpeg", "-v", "error", "-y", "-i", src, "-vf", f"pad={w}:{ph}:0:0,fillborders=bottom={ph - h}:mode=mirror",
            "-c:v", "libx264", "-crf", "4", "-preset", "fast", pad])
        stop, mem = threading.Event(), [0]
        t = threading.Thread(target=peak_memory, args=(stop, mem)); t.start()
        t0 = time.time()
        try:
            log = sh(["python", "-m", "inference.run_stream", "--input", pad, "--mode", "turbo", "--output", mid,
                      "--height", str(ph * 2), "--width", str(w * 2), "--attn-kernel", "triton_block_sparse"], cwd="/opt/flash")
        finally:
            stop.set(); t.join()
        wall = time.time() - t0
        sh(["ffmpeg", "-v", "error", "-y", "-i", mid, "-vf", f"crop={w * 2}:{h * 2}:0:0,scale=in_color_matrix=bt601:out_color_matrix=bt709,format=yuv420p", *X264, dst])
        match_tone(src, dst, "/tmp/b.mp4", "bt709")
        res[name] = {"video": Path(dst).read_bytes(), "video_tone": Path("/tmp/b.mp4").read_bytes(), "wall_s": wall,
                     "peak_mb": mem[0], "log": log[-3500:]}
    return res


@app.function(image=score_image, gpu="A10G", timeout=3000)
def score(gt: bytes, outs: dict[str, bytes], short: int = 0) -> dict:
    """PSNR and SSIM on luma, LPIPS on RGB, and motion error: how far each
    frame-to-frame change is from the original's (flicker shows up here)."""
    import lpips
    import numpy as np
    import torch
    from skimage.metrics import structural_similarity

    def read(data, w, h, tag):
        p = f"/tmp/{tag}.mp4"
        Path(p).write_bytes(data)
        raw = subprocess.run(["ffmpeg", "-v", "error", "-i", p, "-vf", f"scale={w}:{h}:flags=lanczos:in_color_matrix=bt709",
                              "-f", "rawvideo", "-pix_fmt", "rgb24", "-"], capture_output=True, check=True).stdout
        return np.frombuffer(raw, np.uint8).reshape(-1, h, w, 3)

    net = lpips.LPIPS(net="alex").cuda().eval()
    k = np.array([0.2126, 0.7152, 0.0722], np.float32)
    res = {}
    for name, data in outs.items():
        w, h = (short * 16 // 9, short) if short else (2560, 1440) if "720" in name else (3840, 2160)
        g, o = read(gt, w, h, "gt"), read(data, w, h, "o")
        n = min(len(g), len(o))
        psnr, ssim, lp, mo, col = [], [], [], [], []
        pg = po = None
        for i in range(n):
            yg, yo = (g[i] @ k).astype(np.float32), (o[i] @ k).astype(np.float32)
            psnr.append(10 * np.log10(255**2 / max(1e-6, float(((yg - yo) ** 2).mean()))))
            if pg is not None:
                mo.append(float(np.abs((yo - po) - (yg - pg)).mean()))
            pg, po = yg, yo
            if i % 8 == 0:
                ssim.append(structural_similarity(yg, yo, data_range=255))
                col.append(np.abs(g[i].mean((0, 1)) - o[i].mean((0, 1))).max())
                a, b = (torch.from_numpy(x[i].copy()).cuda().permute(2, 0, 1)[None].float() / 127.5 - 1 for x in (g, o))
                with torch.no_grad():
                    s = [float(net(a[..., y:y + 720, x:x + 1280], b[..., y:y + 720, x:x + 1280]))
                         for y in range(0, h, 720) for x in range(0, w, 1280) if min(h - y, 720) >= 64 and min(w - x, 1280) >= 64]
                lp.append(float(np.mean(s)))
        res[name] = {"frames": [len(g), len(o)], "psnr": np.mean(psnr), "ssim": np.mean(ssim), "lpips": np.mean(lp),
                     "motion_err": np.mean(mo), "colour_shift": np.mean(col)}
        res[name] = {a: (b if isinstance(b, list) else round(float(b), 4)) for a, b in res[name].items()}
    return res


kandy_app = modal.App("upscaler-bench-kandy")
kandy_image = base.pip_install("diffusers>=0.42.0", "transformers", "accelerate", "safetensors", "sentencepiece", "ftfy",
                               "huggingface_hub", "imageio", "imageio-ffmpeg", "numpy", "pillow")


@kandy_app.function(image=kandy_image, gpu="H200", volumes={W: weights}, timeout=5000, max_containers=4)
def kandy(jobs: dict[str, bytes]) -> dict:
    """Frames go in as they are: clips have 97 = 1 + 8 x 12 frames, which the model needs."""
    import numpy as np
    import torch
    from diffusers import Kandinsky6SRPipeline
    from PIL import Image

    torch._inductor.config.max_autotune = True
    t0 = time.time()
    pipe = Kandinsky6SRPipeline.from_pretrained("kandinskylab/Kandinsky-6.0-VSR-2.0-distilled2steps-Diffusers", torch_dtype=torch.bfloat16)
    weights.commit()
    pipe.to("cuda")
    pipe.transformer.set_attention_backend("flex")
    pipe.transformer.compile_repeated_blocks(fullgraph=True)
    load_s = time.time() - t0
    res = {}
    for name, data in jobs.items():
        src, dst = f"/tmp/{name}.mp4", f"/tmp/{name}.out.mp4"
        Path(src).write_bytes(data)
        w, h = (1920, 1080) if "1080" in name else (1280, 720)
        raw = subprocess.run(["ffmpeg", "-v", "error", "-i", src, "-vf", "scale=in_color_matrix=bt709", "-f", "rawvideo", "-pix_fmt", "rgb24", "-"],
                             capture_output=True, check=True).stdout
        frames = [Image.fromarray(f) for f in np.frombuffer(raw, np.uint8).reshape(-1, h, w, 3)]
        rate = sh(["ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=r_frame_rate", "-of", "csv=p=0", src]).strip()
        torch.cuda.reset_peak_memory_stats()
        t0 = time.time()
        out = pipe(video=frames, resolution_scale=2, num_inference_steps=2, generator=torch.Generator("cuda").manual_seed(42), output_type="np").frames[0]
        wall = time.time() - t0
        out = np.asarray(out)
        ow, oh = out.shape[2], out.shape[1]
        print(name, out.shape, round(wall, 1))
        o = subprocess.Popen(["ffmpeg", "-v", "error", "-y", "-f", "rawvideo", "-pix_fmt", "rgb24", "-s", f"{ow}x{oh}", "-r", rate, "-i", "-",
                              "-vf", f"scale={w * 2}:{h * 2}:flags=lanczos:out_color_matrix=bt709,format=yuv420p", *X264, dst], stdin=subprocess.PIPE)
        for f in out:
            o.stdin.write((f * 255).round().clip(0, 255).astype(np.uint8).tobytes())
        o.stdin.close()
        if o.wait():
            raise RuntimeError("encode failed")
        match_tone(src, dst, "/tmp/b.mp4", "bt709")
        res[name] = {"video": Path(dst).read_bytes(), "video_tone": Path("/tmp/b.mp4").read_bytes(), "wall_s": wall, "load_s": load_s,
                     "peak_mb": torch.cuda.max_memory_allocated() // 2**20, "size": [ow, oh], "log": ""}
    return res


@kandy_app.local_entrypoint()
def kandy_run(clips: str, out: str, cases: str = "lq1080,lq720", only: str = ""):
    src, dst = Path(clips), Path(out)
    dst.mkdir(parents=True, exist_ok=True)
    names = [n for n in sorted({p.name.split(".")[0] for p in src.glob("*.gt4k.mp4")}) if not only or n in only.split(",")]
    calls = [kandy.spawn({f"{n}.{c}": (src / f"{n}.{c}.mp4").read_bytes() for c in cases.split(",")}) for n in names]
    info = {}
    for call in calls:
        try:
            for key, r in call.get().items():
                (dst / f"{key}.kandy.mp4").write_bytes(r.pop("video"))
                (dst / f"{key}.kandy_tone.mp4").write_bytes(r.pop("video_tone"))
                info[f"{key}.kandy"] = r
                print(key, {k: v for k, v in r.items() if k != "log"})
        except Exception as e:  # noqa: BLE001
            print("FAILED", str(e)[-2500:])
    (dst / "kandy.json").write_text(json.dumps(info, indent=1))


@flash_app.local_entrypoint()
def flash(clips: str, out: str, cases: str = "lq1080,lq720", only: str = ""):
    """Its own app: this image is the fragile one. Score afterwards with main --models ''."""
    src, dst = Path(clips), Path(out)
    dst.mkdir(parents=True, exist_ok=True)
    names = [n for n in sorted({p.name.split(".")[0] for p in src.glob("*.gt4k.mp4")}) if not only or n in only.split(",")]
    calls = [flashplus.spawn({f"{n}.{c}": (src / f"{n}.{c}.mp4").read_bytes() for c in cases.split(",")}) for n in names]
    info = {}
    for call in calls:
        for key, r in call.get().items():
            (dst / f"{key}.flashplus.mp4").write_bytes(r.pop("video"))
            (dst / f"{key}.flashplus_tone.mp4").write_bytes(r.pop("video_tone"))
            info[f"{key}.flashplus"] = r
            print(key, round(r["wall_s"], 1), r["peak_mb"])
    (dst / "flash.json").write_text(json.dumps(info, indent=1))


@app.local_entrypoint()
def at(clips: str, out: str, short: int = 1080, case: str = "lq720"):
    """Score finished files at the delivered size (720p uploads delivered at 1080p)."""
    src, dst = Path(clips), Path(out)
    names = [p.name.split(".")[0] for p in sorted(src.glob("*.gt4k.mp4"))]
    calls = []
    for n in names:
        outs = {f.name[:-4]: f.read_bytes() for f in dst.glob(f"{n}.{case}.*.mp4") if "lanczos" not in f.name}
        outs[f"{n}.{case}.resize"] = (src / f"{n}.{case}.mp4").read_bytes()
        calls.append(score.spawn((src / f"{n}.gt4k.mp4").read_bytes(), outs, short))
    res = {k: v for c in calls for k, v in c.get().items()}
    (dst / f"at{short}.{case}.json").write_text(json.dumps(res, indent=1))


@app.local_entrypoint()
def main(clips: str, out: str, models: str = "relay2x,seed7b", cases: str = "lq1080,lq720", only: str = "", scores: bool = True):
    src, dst = Path(clips), Path(out)
    dst.mkdir(parents=True, exist_ok=True)
    names = [p.name.split(".")[0] for p in sorted(src.glob("*.gt4k.mp4"))]
    if only:
        names = [n for n in names if n in only.split(",")]
    jobs = {f"{n}.{c}": (src / f"{n}.{c}.mp4").read_bytes() for n in names for c in cases.split(",")}
    for key in jobs:  # the baseline: a plain resize, on this machine
        f = dst / f"{key}.lanczos.mp4"
        if not f.exists():
            sh(["ffmpeg", "-v", "error", "-y", "-i", str(src / f"{key}.mp4"), "-vf", "scale=iw*2:ih*2:flags=lanczos",
                "-c:v", "libx264", "-crf", "12", "-preset", "fast", "-pix_fmt", "yuv420p", str(f)])
    fns = {"relay2x": relay2x, "seed7b": seed7b}
    runs = [(m, fns[m].spawn({k: v for k, v in jobs.items() if k.startswith(n + ".")})) for m in models.split(",") if m for n in names]
    info = {}
    for m, call in runs:
        try:
            for key, r in call.get().items():
                (dst / f"{key}.{m}.mp4").write_bytes(r.pop("video"))
                if "video_tone" in r:
                    (dst / f"{key}.{m}_tone.mp4").write_bytes(r.pop("video_tone"))
                info[f"{key}.{m}"] = r
        except Exception as e:  # noqa: BLE001  one model's failure must not lose the others
            print("FAILED", m, str(e)[-3500:])
    calls = {n: score.spawn((src / f"{n}.gt4k.mp4").read_bytes(),
                            {f.name[:-4]: f.read_bytes() for f in dst.glob(f"{n}.*.mp4")}) for n in names if scores}
    for n, call in calls.items():
        for key, s in call.get().items():
            info.setdefault(key, {}).update(s)
    old = json.loads((dst / "results.json").read_text()) if (dst / "results.json").exists() else {}
    for k, v in info.items():
        old.setdefault(k, {}).update(v)
    (dst / "results.json").write_text(json.dumps(old, indent=1))
    for k in sorted(info):
        print(k, {a: (round(b, 1) if a == "wall_s" else b) for a, b in old[k].items() if a != "log"})
