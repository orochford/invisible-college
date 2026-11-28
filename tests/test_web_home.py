"""Front page (groups, live counts, attention list, theme toggle) and the site-wide search."""
import httpx

from tests.test_analysis import _setup


async def test_front_page_and_search(dsn, monkeypatch, tmp_path):
    from dixie import web_home
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        doc, _ = await rag.ingest_text_id("Socorro landing file", "mem://soc", "Zamora saw it", ["x"], "test")
        async with db.acquire() as c:
            s1 = await c.fetchval("INSERT INTO sightings(document_id, date, location) VALUES($1, '1964-04-24', "
                                  "'Socorro') RETURNING id", doc)
            ev = await c.fetchval("INSERT INTO events(date, place, country, summary, n_reports, n_documents, "
                                  "n_collections) VALUES('1964-04-24', 'Socorro', 'US', 'egg-shaped craft', 1, 1, 1) "
                                  "RETURNING id")
            await c.execute("INSERT INTO event_sightings(event_id, sighting_id) VALUES($1, $2)", ev, s1)
            ent = await c.fetchval("INSERT INTO entities(name, type, aliases) VALUES('Lonnie Zamora', 'person', "
                                   "ARRAY['Officer Zamora']) RETURNING id")
        s = await web_home.status(repo)
        assert s["docs"] == 1 and s["sightings"] == 1 and s["new_incidents"] == 1 and s["joined"] == 0
        r = await web_home.search(repo, "socorro")
        assert [d["id"] for d in r["docs"]] == [doc] and [i["id"] for i in r["incidents"]] == [ev]
        assert [e["id"] for e in (await web_home.search(repo, "zamora"))["entities"]] == [ent]
        assert (await web_home.search(repo, "x"))["docs"] == []                     # too short: no query run
        w = WebUI(dsn, "tok", port=8794)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8794", timeout=30) as h:
                assert (await h.get("/search", params={"q": "socorro"})).status_code == 403
                home = (await h.get("/", params={"t": "tok"})).text
                for bit in ("dx-side", 'data-active="home"', 'id="dx-theme"', 'action="/search"', "Dashboard",
                            "Needs attention", "Recent jobs", "waiting for review", "/whatsnew?t=tok",
                            "/retellings?t=tok", 'data-count="review"'):
                    assert bit in home, bit
                assert home.index("Research") < home.index("Explore") < home.index("Evidence")   # menu groups
                page = (await h.get("/search", params={"t": "tok", "q": "zamora"})).text
                assert f"/graph/entity/{ent}?t=tok" in page and "Search the full text" in page
                assert "&lt;b&gt;" in (await h.get("/search", params={"t": "tok", "q": "<b>"})).text
        finally:
            w.stop()
    finally:
        await db.close()
