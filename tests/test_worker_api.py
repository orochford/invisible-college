"""The worker API (embed, rerank, warm, health), idle unloading, and the app routing local models to it."""
import pytest
from starlette.testclient import TestClient

from dixie import local_embed, rerank, worker_api


@pytest.fixture
def fake_models(monkeypatch):
    class Enc:
        def rerank(self, q, ps, batch_size=8):
            return [float(len(p)) for p in ps]

    class Emb:
        def embed(self, texts, batch_size=8):
            import numpy as np
            return [np.array([float(len(t)), 1.0]) for t in texts]

    def emb_model(name):
        with local_embed._lock:
            return local_embed._models.setdefault(name, Emb())

    def enc_model(name):
        with rerank._lock:
            return rerank._encoders.setdefault(name, Enc())

    monkeypatch.setattr(local_embed, "_model", emb_model)
    monkeypatch.setattr(rerank, "_encoder", enc_model)
    local_embed._models.clear()
    rerank._encoders.clear()
    worker_api._last_used.clear()
    yield
    local_embed._models.clear()
    rerank._encoders.clear()
    worker_api._last_used.clear()


def test_embed_rerank_health_and_unload(fake_models):
    with TestClient(worker_api.build_app("sekret")) as c:
        h = {"x-dixie-worker-token": "sekret"}
        assert c.post("/embed", json={"model": "fastembed/x", "texts": ["ab"]}).status_code == 403
        r = c.post("/embed", json={"model": "fastembed/x", "texts": ["ab", "abcd"]}, headers=h).json()
        assert r["dim"] == 2 and r["vectors"] == [[2.0, 1.0], [4.0, 1.0]]
        assert c.post("/embed", json={"model": "huggingface/x", "texts": ["a"]}, headers=h).status_code == 400
        assert c.post("/embed", json={"model": "fastembed/x", "texts": "a"}, headers=h).status_code == 400
        s = c.post("/rerank", json={"model": "m", "query": "q", "passages": ["a", "abc"]}, headers=h).json()
        assert s["scores"][1] > s["scores"][0]
        health = c.get("/health", headers=h).json()
        assert set(health["loaded"]) == {"embed:x", "rerank:m"} and health["version"] == worker_api.VERSION
    # nothing is unloaded while in use; everything idle past the limit is
    assert worker_api.unload_idle(idle=3600) == []
    assert sorted(worker_api.unload_idle(idle=0)) == ["embed:x", "rerank:m"]
    assert worker_api.loaded() == []


async def test_app_routes_local_models_to_worker(monkeypatch):
    calls = []

    async def post(path, payload, timeout=120.0):
        calls.append((path, payload))
        if path == "/embed":
            return {"vectors": [[0.5, 0.5] for _ in payload["texts"]]}
        return {"scores": [0.9 for _ in payload["passages"]]}

    monkeypatch.setenv("DIXIE_WORKER_URL", "http://127.0.0.1:1")
    monkeypatch.setattr(local_embed, "worker_post", post)
    monkeypatch.setattr(local_embed, "embed_sync", lambda *a: pytest.fail("loaded the model in-process"))
    monkeypatch.setattr(rerank, "score_sync", lambda *a: pytest.fail("loaded the reranker in-process"))
    assert await local_embed.embed("fastembed/BAAI/bge-m3", ["a"] * 70) == [[0.5, 0.5]] * 70
    assert [c[0] for c in calls] == ["/embed", "/embed"]            # split into bounded requests
    assert await rerank.score("m", "q", ["p1", "p2"]) == [0.9, 0.9]


async def test_worker_down_is_reported_not_hidden(monkeypatch):
    monkeypatch.setenv("DIXIE_WORKER_URL", "http://127.0.0.1:9")       # nothing listens there
    with pytest.raises(Exception):
        await local_embed.embed("fastembed/BAAI/bge-m3", ["a"])
    assert await rerank.score("m", "q", ["p"]) is None and rerank.last_error
