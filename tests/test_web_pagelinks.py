"""The page view's "On this page" list: graph entities cited on a document page."""
import httpx
import pymupdf

from tests.test_analysis import _setup


def _pdf(path):
    doc = pymupdf.open()
    for text in ("Hynek and Vallee met at Wright-Patterson", "Second page about Socorro"):
        doc.new_page().insert_text((72, 100), text, fontsize=14)
    doc.save(path)


async def _graph(db, doc_id):
    async with db.acquire() as c:
        ids = [await c.fetchval("INSERT INTO entities(name, type) VALUES($1, $2) RETURNING id", n, t)
               for n, t in (("J. Allen Hynek", "person"), ("Jacques Vallee", "person"), ("Socorro", "place"))]
        hy, va, so = ids
        rel = await c.fetchval("INSERT INTO relations(src_id, rel, dst_id) VALUES($1, 'met', $2) RETURNING id", hy, va)
        await c.execute("INSERT INTO evidence(entity_id, document_id, page_idx, quote) VALUES"
                        "($1, $3, 0, 'Hynek'), ($2, $3, 1, 'Socorro')", hy, so, doc_id)
        await c.execute("INSERT INTO evidence(relation_id, document_id, page_idx, quote) "
                        "VALUES($1, $2, 0, 'Hynek and Vallee met at Wright-Patterson')", rel, doc_id)
    return ids


async def test_page_entities(dsn, monkeypatch, tmp_path):
    from dixie import web_pagelinks as wp
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        pdf = tmp_path / "r.pdf"
        _pdf(pdf)
        doc_id, _, _ = await rag.ingest_target(str(pdf))
        hy, va, so = await _graph(db, doc_id)
        p0 = await wp.page_entities(repo, doc_id, 0)
        assert p0["total"] == 2 and [e["id"] for e in p0["entities"]] == [hy, va]
        assert p0["entities"][0]["cites"] == 2 and p0["entities"][0]["relations"] == 1
        assert p0["entities"][0]["quote"].startswith("Hynek and Vallee")
        p1 = await wp.page_entities(repo, doc_id, 1)
        assert [e["name"] for e in p1["entities"]] == ["Socorro"]
        assert (await wp.page_entities(repo, doc_id, 5))["total"] == 0
        assert (await wp.page_entities(repo, doc_id, 0, limit=1))["total"] == 2
    finally:
        await db.close()


async def test_page_entities_web(dsn, monkeypatch, tmp_path):
    from dixie import pageview as pv
    from dixie.webui import WebUI
    monkeypatch.setattr(pv, "CACHE", tmp_path / "cache")
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        pdf = tmp_path / "r.pdf"
        _pdf(pdf)
        doc_id, _, _ = await rag.ingest_target(str(pdf))
        hy, va, so = await _graph(db, doc_id)
        w = WebUI(dsn, "tok", port=8794)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8794", timeout=30) as h:
                assert (await h.get(f"/doc/{doc_id}/entities/0")).status_code == 403
                r = await h.get(f"/doc/{doc_id}/entities/0", params={"t": "tok"})
                assert r.status_code == 200 and [e["name"] for e in r.json()["entities"]] == ["J. Allen Hynek", "Jacques Vallee"]
                page = await h.get(f"/doc/{doc_id}", params={"t": "tok"})
                assert page.status_code == 200 and "/xref/" in page.text and "Named on this page" in page.text   # chips in the panel
                assert (await h.get(f"/graph/entity/{hy}", params={"t": "tok"})).status_code == 200
        finally:
            w.stop()
    finally:
        await db.close()
