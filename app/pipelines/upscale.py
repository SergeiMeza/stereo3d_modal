"""POST /v1/upscale: the coordinator of the source upscaler."""

import modal

from app.common import jobs
from app.common.debug import get_logger
from app.common.storage import PIPELINE_VOLUMES, slack_secret
from app.images import media_image
from app.modal_app import app
from app.stages.upscale import DEFAULT_SHORT_SIDE, upscale_source

logger = get_logger(__name__)


@app.function(
    image=media_image,
    volumes=PIPELINE_VOLUMES,
    secrets=[slack_secret],
    cpu=1,
    memory=(512, 4 * 1024),
    timeout=3 * 3600,
    nonpreemptible=True,
)
@modal.concurrent(max_inputs=20)  # it only waits on the GPU worker
def process_upscale_job(job_id: str, request: dict) -> dict:
    """request: {"input_path", "level"?: "enhance", "short_side"?: int}.
    The copy lands in ``outputs.enhanced``; its size and frame count in
    ``metadata.enhanced``. Frame n of the copy is frame n of the source."""
    from app.common.errors import check_worker_result
    from app.common.gpu_wait import gpu_call
    from app.common.storage import bucket_path, public_url

    try:
        input_path = request["input_path"]
        if not bucket_path(input_path).exists():
            raise FileNotFoundError(f"input video not found: {input_path}")
        jobs.update_job(job_id, status=jobs.IN_PROGRESS, stage="upscale", progress=0.02)
        out = gpu_call(job_id, upscale_source, job_id, input_path, int(request.get("short_side") or DEFAULT_SHORT_SIDE))
        check_worker_result(out, "upscale")
        jobs.update_job(
            job_id, status=jobs.COMPLETED, stage=None, progress=1.0, error=None,
            outputs={"enhanced": public_url(out["path"])},
            metadata={"enhanced": {k: out[k] for k in ("width", "height", "frames", "bytes")}},
        )
        return {"job_id": job_id, "status": jobs.COMPLETED}
    except Exception as exc:
        logger.exception(f"❌ upscale job {job_id} failed")
        jobs.update_job(job_id, status=jobs.FAILED, error=str(exc))
        raise
