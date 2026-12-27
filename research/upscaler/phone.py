"""Real 720p phone clips (no original to score against): the free and the paid option.

    MODAL_PROFILE=stereo-crafter-dev modal run research/upscaler/phone.py --clips <dir> --out <dir> [--short 2160]
"""

import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).parent))
import bench  # noqa: E402
import kinds  # noqa: E402

app = bench.modal.App("upscaler-phone").include(bench.app).include(kinds.app)


@app.local_entrypoint()
def main(clips: str, out: str, short: int = 1080):
    src, dst = Path(clips), Path(out)
    dst.mkdir(parents=True, exist_ok=True)
    lq = {p.name.split(".")[0]: p.read_bytes() for p in sorted(src.glob("*.lq720.mp4"))}
    names = list(lq)
    relay = [bench.relay2x.spawn({n: lq[n] for n in names[i::4]}) for i in range(4)]
    seed = {n: kinds.seed3.spawn(n, lq[n], short) for n in names}
    for c in relay:
        for n, r in c.get().items():
            (dst / f"{n}.relay.mp4").write_bytes(r["video_tone"])
            print("ok relay", n, flush=True)
    for n, c in seed.items():
        (dst / f"{n}.seed3.mp4").write_bytes(c.get())
        print("ok seed3", n, flush=True)
