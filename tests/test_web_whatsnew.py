"""What's new: new incidents, old incidents with new accounts, documents and sightings added, news."""
import httpx

from tests.test_analysis import _setup


async def test_whatsnew(dsn, monkeypatch, tmp_path):
    from dixie import web_whatsnew as wn
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        old_doc, _ = await rag.ingest_text_id("Old file", "mem://old", "Socorro 1964", ["x"], "test")
        new_doc, _ = await rag.ingest_text_id("New file", "mem://new", "Socorro again and Rendlesham", ["x"], "test")
        async with db.acquire() as c:
            await c.execute("UPDATE documents SET created_at = now() - interval '60 days' WHERE id=$1", old_doc)
            s_old = await c.fetchval("INSERT INTO sightings(document_id, date, location, created_at) "
                                     "VALUES($1, '1964-04-24', 'Socorro', now() - interval '60 days') RETURNING id", old_doc)
            s_new = await c.fetchval("INSERT INTO sightings(document_id, date, location, model) "
                                     "VALUES($1, '1964-04-24', 'Socorro', 'haiku→anthropic/claude-haiku-5-5') RETURNING id", new_doc)
            s_ren = await c.fetchval("INSERT INTO sightings(document_id, date, location) "
                                     "VALUES($1, '1980-12-26', 'Rendlesham') RETURNING id", new_doc)
            e1 = await c.fetchval("INSERT INTO events(date, place, n_reports, n_documents, n_collections) "
                                  "VALUES('1964-04-24', 'Socorro', 2, 2, 1) RETURNING id")
            e2 = await c.fetchval("INSERT INTO events(date, place, n_reports, n_documents, n_collections) "
                                  "VALUES('1980-12-26', 'Rendlesham', 1, 1, 1) RETURNING id")
            await c.executemany("INSERT INTO event_sightings(event_id, sighting_id) VALUES($1, $2)",
                                [(e1, s_old), (e1, s_new), (e2, s_ren)])
        d = await wn.digest(repo, 7)
        assert [r["id"] for r in d["new"]] == [e2]                       # all of its reports are new
        [j] = d["joined"]
        assert j["id"] == e1 and j["new_titles"] == ["New file"] and j["old_titles"] == ["Old file"]
        assert sum(r["n"] for r in d["docs"]) == 1 and d["docs"][0]["titles"] == ["New file"]
        assert {r["model"] for r in d["sightings"]} == {"haiku", "?"}
        w = WebUI(dsn, "tok", port=8793)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8793", timeout=30) as h:
                assert (await h.get("/whatsnew")).status_code == 403
                page = await h.get("/whatsnew", params={"t": "tok", "days": "7"})
                assert page.status_code == 200 and "Older incidents with new accounts" in page.text and "Rendlesham" in page.text
                assert 'class="topbar"' in page.text and 'id="joined"' in page.text and 'class=on>7 days' in page.text
                assert "100vh" not in page.text                     # nothing pins the page to the viewport
                assert "What&#x27;s new" in (await h.get("/", params={"t": "tok"})).text or "What's new" in (await h.get("/", params={"t": "tok"})).text
        finally:
            w.stop()
    finally:
        await db.close()
