"""The test server's key (owner 2026-12-27: staging is open to the web, so
the workers behind it can't be). Prod has Modal's own proxy auth in front;
here the app checks ``X-Worker-Key`` against the workspace secret
``worker-key``. (Not Modal's ``Modal-Key``/``Modal-Secret``: Modal removes
those before the app sees them.) ``/health`` stays open.
"""

import hmac
import os

SECRET_NAME, SECRET = "worker-key", "WORKER_KEY_SECRET"
HEADER = "x-worker-key"
OPEN_PATHS = ("/health",)


def require_key(web) -> None:
    """Refuse every request without the key. A missing or empty key in the
    environment refuses everything: it never opens the server."""

    from fastapi.responses import JSONResponse

    want = os.environ.get(SECRET, "")

    @web.middleware("http")
    async def _check(request, call_next):
        ok = bool(want) and hmac.compare_digest(request.headers.get(HEADER, "").encode(), want.encode())
        if not ok and request.url.path not in OPEN_PATHS:
            return JSONResponse({"detail": "missing or wrong server key"}, status_code=401)
        return await call_next(request)
