"""Image of the source upscaler (app/stages/upscale.py).

The model code is Apache 2.0 (LightX2V, RelayVSR; see
app/vendor/UPSCALER_NOTICE.md). Its name never reaches a customer.
"""

import modal

from app.env import APP_ENV
from app.images.common import CUDA_BASE, PYTHON_VERSION

LIGHTX2V_COMMIT = "f6682c1384a131681ee961df50ee0f6982fc9831"
LIGHTX2V_DIR = "/opt/lightx2v"

upscale_image = (
    # the CUDA base the other GPU images use: debian_slim follows each
    # workspace's image builder, and the test one is a Debian 11 whose
    # packages are gone (2026-12-27)
    modal.Image.from_registry(CUDA_BASE, add_python=PYTHON_VERSION)
    .apt_install("libglib2.0-0", "libgl1", "ffmpeg", "git")
    .uv_pip_install("torch==2.11.0", "torchvision", "torchaudio", index_url="https://download.pytorch.org/whl/cu130")
    .run_commands(
        f"git clone https://github.com/ModelTC/LightX2V {LIGHTX2V_DIR}",
        f"cd {LIGHTX2V_DIR} && git checkout {LIGHTX2V_COMMIT}",
        # training, cloud and model-hub clients aren't needed to run it
        f"cd {LIGHTX2V_DIR} && grep -viE '^(torch|torchvision|torchaudio|alibabacloud.*|modelscope|swanlab)([>=<].*)?$'"
        " requirements.txt > /tmp/r.txt && pip install -r /tmp/r.txt huggingface_hub",
        # an older image builder puts pydantic 1 there first, which satisfies
        # their unpinned line and then can't build the command line's models
        "pip install 'pydantic>=2.11,<3' 'fastapi>=0.115' && python -c 'import pydantic; assert pydantic.VERSION[0] == \"2\"'",
    )
    .env({"APP_ENV": APP_ENV, "PYTORCH_ALLOC_CONF": "expandable_segments:True", "TOKENIZERS_PARALLELISM": "false"})
    .add_local_python_source("app")
)
