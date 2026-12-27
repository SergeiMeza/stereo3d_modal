"""The enhanced copy's size and the /v1/upscale checks."""

import pytest
from fastapi.testclient import TestClient

from app.stages.upscale import target_size


@pytest.mark.parametrize("src,want", [
    ((1280, 720), (1920, 1080)),
    ((720, 1280), (1080, 1920)),
    ((854, 480), (1922, 1080)),
    ((640, 480), (1440, 1080)),
    ((1278, 720), (1916, 1080)),
    ((560, 720), (1080, 1388)),
    ((720, 720), (1080, 1080)),
])
def test_target_size(src, want):
    got = target_size(*src, 1080)
    assert got == want
    assert got[0] % 2 == 0 and got[1] % 2 == 0


def test_guard_keeps_flat_areas_and_frees_texture():
    torch = pytest.importorskip("torch")
    from app.stages.upscale import _guard

    white = torch.full((1, 3, 32, 32), 255.0)
    assert _guard(white, white - 60).min() >= 247  # a mottled caption is brought back
    texture = torch.zeros(1, 3, 32, 32)
    texture[..., ::2] = 200.0
    sharper = texture * 1.2
    assert torch.equal(_guard(texture, sharper), sharper)


@pytest.mark.parametrize("body", [
    {},
    {"input_path": "a.mp4", "level": "best"},
    {"input_path": "a.mp4", "short_side": 2160},
    {"input_path": "a.mp4", "short_side": 1081},
    {"input_path": "a.mp4", "short_side": "1080"},
])
def test_refuses(body):
    from app.api.main import web_app

    assert TestClient(web_app).post("/v1/upscale", json=body).status_code in (400, 422)
