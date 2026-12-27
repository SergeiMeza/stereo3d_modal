"""Deployment entrypoint.

    modal deploy -m app.main          # deploy (workspace: stereo-crafter-test)
    modal serve -m app.main           # live-reload dev server

Importing the stage/pipeline modules registers every worker on the
shared modal.App.
"""

import modal

from app.env import API_LABEL, APP_ENV
from app.images import web_image
from app.modal_app import app
from app.pipelines import analyze as _analyze_pipeline  # noqa: F401
from app.pipelines import image as _image_pipeline  # noqa: F401
from app.pipelines import upscale as _upscale_pipeline  # noqa: F401
from app.pipelines import video as _video_pipeline  # noqa: F401
from app.stages import image_stereo as _image_stereo  # noqa: F401
from app.stages import media as _media  # noqa: F401
from app.stages import mvhevc as _mvhevc  # noqa: F401
from app.stages import upscale as _upscale  # noqa: F401
from app.stages import video_depth as _video_depth  # noqa: F401
from app.stages import video_depth_models as _video_depth_models  # noqa: F401
from app.stages import video_stereo as _video_stereo  # noqa: F401
from app.stages import video_stereo_m2svid as _video_stereo_m2svid  # noqa: F401


from app.api.server_key import SECRET_NAME, require_key
from app.common.storage import slack_secret

_web_secrets = [slack_secret]
if APP_ENV == "test":
    _web_secrets.append(modal.Secret.from_name(SECRET_NAME))


# Prod is reachable only through the gateway (gateway/): proxy auth makes
# Modal reject requests without a Modal-Key/Modal-Secret proxy-auth token.
# Test checks its own X-Worker-Key instead (app/api/server_key.py).
# An hour (2026-10-03): a request may wait that long for the API under a
# burst; the gateway's Modal client allows the same (gateway/internal/modalapi).
@app.function(image=web_image, secrets=_web_secrets, timeout=3600)
@modal.concurrent(max_inputs=100)
@modal.asgi_app(label=API_LABEL, requires_proxy_auth=(APP_ENV == "prod"))
def fastapi_app():
    from app.api.main import web_app

    if APP_ENV == "test":
        require_key(web_app)
    return web_app
