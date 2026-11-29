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


def test_ocr_runs_rapidocr_and_unloads(monkeypatch):
    """POST /ocr: the Go importer's --ocr local (media.ocr_image_bytes in the worker)."""
    import base64

    from dixie import media
    seen = []

    class Engine:
        def __call__(self, data):
            seen.append(data)
            return [[[[10, 40], [0, 0], [0, 0], [0, 0]], "second", 0.9], [[[5, 2], [0, 0], [0, 0], [0, 0]], "first", 0.9]], 0.1

    monkeypatch.setattr(media, "_ocr_engine", Engine())
    worker_api._last_used.clear()
    with TestClient(worker_api.build_app("sekret")) as c:
        h = {"x-dixie-worker-token": "sekret"}
        img = base64.b64encode(b"\x89PNG fake").decode()
        assert c.post("/ocr", json={"image": img}).status_code == 403
        assert c.post("/ocr", json={"image": "not base64!"}, headers=h).status_code == 400
        assert c.post("/ocr", json={}, headers=h).status_code == 400
        assert c.post("/ocr", json={"image": img}, headers=h).json() == {"text": "first\nsecond"}
        assert seen == [b"\x89PNG fake"] and "ocr:rapidocr" in c.get("/health", headers=h).json()["loaded"]
    assert worker_api.unload_idle(idle=0) == ["ocr:rapidocr"] and media._ocr_engine is None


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


@pytest.fixture
def pdf(tmp_path, monkeypatch):
    """A two-page PDF with a text layer, and the page cache moved to tmp."""
    import pymupdf
    from dixie import pageview
    monkeypatch.setattr(pageview, "CACHE", tmp_path / "pages")
    path = tmp_path / "doc.pdf"
    with pymupdf.open() as doc:
        for text in ("The object hovered over the field at dusk", "Second page"):
            doc.new_page().insert_text((72, 72), text)
        doc.save(path)
    return path


def test_render_caches_the_page_where_go_finds_it(pdf):
    from dixie import pageview
    with TestClient(worker_api.build_app("sekret")) as c:
        h = {"x-dixie-worker-token": "sekret"}
        assert c.post("/render", json={"path": str(pdf), "page": 0}).status_code == 403
        r = c.post("/render", json={"path": str(pdf), "page": 1, "dpi": 150, "key": "abc123"}, headers=h).json()
        want = pageview.CACHE / "abc123" / "1-144.jpg"         # dpi snaps to the nearest of pageview.DPI
        assert r == {"path": str(want), "dpi": 144, "bytes": want.stat().st_size}
        assert want.read_bytes()[:2] == b"\xff\xd8"
        assert want.read_bytes() == pageview.render_pdf_page(pdf, 1, 144, "abc123")      # the same cache file
        inline = c.post("/render", json={"path": str(pdf), "page": 1, "dpi": 150, "key": "abc123", "inline": True},
                        headers=h)
        assert inline.headers["content-type"] == "image/jpeg" and inline.content == want.read_bytes()
        # no key: the cache folder is the path made safe (the Go reader does the same without a sha256)
        r = c.post("/render", json={"path": str(pdf), "page": 0}, headers=h).json()
        assert r["path"] == str(pageview.page_cache_path(pdf, 0, 144)) and r["dpi"] == 144
        assert c.post("/render", json={"path": str(pdf), "page": 5}, headers=h).json() == {"error": "page 6 of 2"}
        assert c.post("/render", json={"path": str(pdf), "page": 5}, headers=h).status_code == 404
        assert c.post("/render", json={"path": str(pdf.with_name("gone.pdf")), "page": 0}, headers=h).status_code == 404
        assert c.post("/render", json={"path": "/etc/passwd", "page": 0}, headers=h).status_code == 400
        assert c.post("/render", json={"path": "rel.pdf", "page": 0}, headers=h).status_code == 400
        assert c.post("/render", json={"path": str(pdf), "page": 0, "key": "../x"}, headers=h).status_code == 400
        assert c.post("/render", json={"path": str(pdf), "page": "0"}, headers=h).status_code == 400


def test_boxes(pdf):
    from dixie import pageview
    with TestClient(worker_api.build_app()) as c:
        got = c.post("/boxes", json={"path": str(pdf), "page": 0, "q": "hovered over the field"}).json()
        assert got == pageview.pdf_boxes(pdf, 0, "hovered over the field") and len(got) == 4
        assert all(0 <= v <= 1 for b in got for v in b)
        assert c.post("/boxes", json={"path": str(pdf), "page": 0, "q": ""}).json() == []
        assert c.post("/boxes", json={"path": str(pdf), "page": 9, "q": "field"}).json() == []
        assert c.post("/boxes", json={"path": str(pdf), "page": 0, "q": 5}).status_code == 400


def test_family_neighbours(tmp_path, monkeypatch):
    import joblib
    import numpy as np
    from dixie import families as fm
    monkeypatch.setattr(fm, "MODEL_DIR", tmp_path)
    fm._models.clear()
    # three reports in family 0, one in family 1; vectorise is stubbed to read a vector off the row
    m = {"labels": [0, 0, 0, 1], "ids": [10, 11, 12, 13],
         "Z": np.array([[1, 0], [0.9, 0.1], [0, 1], [1, 0]], dtype=np.float32)}
    joblib.dump(m, fm.model_path("dixie", 2))
    monkeypatch.setattr(fm, "vectorise", lambda m, rows: (rows, np.array([r["v"] for r in rows], dtype=np.float32)))
    with TestClient(worker_api.build_app()) as c:
        r = c.post("/family-neighbours", json={"db": "dixie", "run": 2, "n": 2, "families": {"10": 0},
                                               "rows": [{"id": 10, "v": [1, 0]}, {"id": 99, "v": [0, 1]}]}).json()
        assert r == {"similar": {"10": [11, 12]}}         # itself and other families left out; unknown rows skipped
        assert c.post("/family-neighbours", json={"db": "dixie", "run": 7, "rows": [], "families": {}}).status_code == 404
        assert c.post("/family-neighbours", json={"db": "../x", "run": 2, "rows": [], "families": {}}).status_code == 400
    fm._models.clear()
