"""The fast 2x model on the other kinds of video, scored like kinds.py.

    MODAL_PROFILE=stereo-crafter-dev modal run research/upscaler/kinds_relay.py --clips <dir> --out <dir>
"""

import json
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).parent))
import bench  # noqa: E402
import kinds  # noqa: E402

app = bench.modal.App("upscaler-kinds-relay").include(bench.app).include(kinds.app)


@app.local_entrypoint()
def main(clips: str, out: str):
    src, dst = Path(clips), Path(out)
    names = [p.name.split(".")[0] for p in sorted(src.glob("*.lq720.mp4"))]
    lq = {n: (src / f"{n}.lq720.mp4").read_bytes() for n in names}
    calls = [bench.relay2x.spawn({n: lq[n] for n in names[i::4]}) for i in range(4)]
    for c in calls:
        for n, r in c.get().items():
            (dst / f"{n}.relay.mp4").write_bytes(r["video_tone"])
            print("ok", n, round(r["wall_s"]), flush=True)
    sc = {n: kinds.lp.spawn((src / f"{n}.gt4k.mp4").read_bytes(), {"relay": (dst / f"{n}.relay.mp4").read_bytes()})
          for n in names if (src / f"{n}.gt4k.mp4").exists()}
    res = json.loads((dst / "scores.json").read_text())
    for n, c in sc.items():
        res[n].update(c.get())
        print("score", n, {k: v["lpips"] for k, v in res[n].items()}, flush=True)
    (dst / "scores.json").write_text(json.dumps(res, indent=1))
