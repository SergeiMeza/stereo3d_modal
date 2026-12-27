"""The test server's key: nothing but /health answers without it."""

import pytest
from fastapi import FastAPI
from fastapi.testclient import TestClient

from app.api.server_key import require_key


def client(monkeypatch, key="id", secret="s3"):
    monkeypatch.setenv("WORKER_KEY_ID", key)
    monkeypatch.setenv("WORKER_KEY_SECRET", secret)
    web = FastAPI()
    web.get("/health")(lambda: {"status": "ok"})
    web.get("/v1/jobs/a")(lambda: {"ran": True})
    require_key(web)
    return TestClient(web)


@pytest.mark.parametrize("headers,want", [
    ({"Modal-Key": "id", "Modal-Secret": "s3"}, 200),
    ({}, 401),
    ({"Modal-Key": "id"}, 401),
    ({"Modal-Key": "id", "Modal-Secret": "no"}, 401),
    ({"Modal-Key": "no", "Modal-Secret": "s3"}, 401),
])
def test_needs_the_key(monkeypatch, headers, want):
    c = client(monkeypatch)
    assert c.get("/v1/jobs/a", headers=headers).status_code == want
    assert c.get("/health").status_code == 200


def test_no_key_set_refuses_everything(monkeypatch):
    c = client(monkeypatch, "", "")
    assert c.get("/v1/jobs/a").status_code == 401
    assert c.get("/v1/jobs/a", headers={"Modal-Key": "", "Modal-Secret": ""}).status_code == 401
