"""The test server's key (owner 2026-12-27: staging is open to the web, so
the workers behind it can't be). Prod has Modal's own proxy auth in front;
here the same two headers, ``Modal-Key`` and ``Modal-Secret``, are checked by
the app against the workspace secret ``worker-key``. ``/health`` stays open.
"""

import hmac
import os

SECRET_NAME = "worker-key"
ID, SECRET = "WORKER_KEY_ID", "WORKER_KEY_SECRET"
OPEN_PATHS = ("/health",)


def require_key(web) -> None:
    """Refuse every request without the key. A missing or empty key in the
    environment refuses everything: it never opens the server."""

    from fastapi.responses import JSONResponse

    want = os.environ.get(ID, ""), os.environ.get(SECRET, "")

    @web.middleware("http")
    async def _check(request, call_next):
        got = request.headers.get("modal-key", ""), request.headers.get("modal-secret", "")
        ok = all(want) and all([hmac.compare_digest(g.encode(), w.encode()) for g, w in zip(got, want)])
        if not ok and request.url.path not in OPEN_PATHS:
            return JSONResponse({"detail": "missing or wrong server key"}, status_code=401)
        return await call_next(request)
