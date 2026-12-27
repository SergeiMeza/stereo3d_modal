"""One clip through the fast model, with and without the tone step."""
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).parent))
import bench  # noqa: E402

app = bench.modal.App("upscaler-raw").include(bench.app)


@app.local_entrypoint()
def main(clip: str, out: str):
    r = bench.relay2x.remote({"x": Path(clip).read_bytes()})["x"]
    Path(out + ".raw.mp4").write_bytes(r["video"])
    Path(out + ".tone.mp4").write_bytes(r["video_tone"])
