"""The reader's side panel: cross-references for a page (same incident, entities named elsewhere, similar passages)."""
import httpx
import pymupdf

from tests.test_analysis import _setup


def _pdf(path, pages):
    doc = pymupdf.open()
    for text in pages:
        doc.new_page().insert_text((72, 100), text, fontsize=14)
    doc.save(path)


async def _library(db, rag, tmp_path):
    a, b, c_ = tmp_path / "a.pdf", tmp_path / "b.pdf", tmp_path / "c.pdf"
    _pdf(a, ["Lights over Socorro seen by Zamora in 1964", "A second page about something else"])
    _pdf(b, ["Zamora reported the Socorro landing to the police", "Unrelated page"])
    _pdf(c_, ["Lights over Socorro seen by Zamora in 1964", "duplicate copy"])     # same title as a? no: own title
    ids = [(await rag.ingest_target(str(p)))[0] for p in (a, b, c_)]
    async with db.acquire() as c:
        await c.execute("UPDATE documents SET title='Copy of A' WHERE id=$1", ids[2])
        s1 = await c.fetchval("INSERT INTO sightings(document_id, page_idx, date, location, quote) "
                              "VALUES($1, 0, '1964-04-24', 'Socorro', 'Lights over Socorro') RETURNING id", ids[0])
        s2 = await c.fetchval("INSERT INTO sightings(document_id, page_idx, date, location, quote) "
                              "VALUES($1, 0, '1964-04-24', 'Socorro, NM', 'Zamora reported the Socorro landing') "
                              "RETURNING id", ids[1])
        s3 = await c.fetchval("INSERT INTO sightings(document_id, page_idx, date, location, quote, review) "
                              "VALUES($1, 1, '1964-04-24', 'Socorro', 'dropped one', 'dropped') RETURNING id", ids[1])
        ev = await c.fetchval("INSERT INTO events(date, place, n_reports, n_documents, n_collections) "
                              "VALUES('1964-04-24', 'Socorro', 3, 2, 1) RETURNING id")
        await c.executemany("INSERT INTO event_sightings(event_id, sighting_id) VALUES($1, $2)",
                            [(ev, s1), (ev, s2), (ev, s3)])
        za = await c.fetchval("INSERT INTO entities(name, type) VALUES('Lonnie Zamora', 'person') RETURNING id")
        await c.execute("INSERT INTO evidence(entity_id, document_id, page_idx, quote) VALUES "
                        "($1, $2, 0, 'Zamora'), ($1, $3, 0, 'Zamora reported'), ($1, $3, 0, 'Zamora again')",
                        za, ids[0], ids[1])
    return ids, (s1, s2, s3), za


async def test_crossrefs(dsn, monkeypatch, tmp_path):
    from dixie import web_crossref as wx
    wx._cache.clear()
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        (a, b, cp), (s1, s2, s3), za = await _library(db, rag, tmp_path)
        x = await wx.crossrefs(repo, a, 0)
        # same incident: the other document's report, not this page's own, not the dropped one
        [ev] = x["incidents"]
        assert [r["sighting"] for r in ev["reports"]] == [s2] and ev["reports"][0]["doc"] == b
        assert ev["reports"][0]["quote"].startswith("Zamora reported") and ev["documents"] == 2
        # entity named here and in document b (direct citations, counted)
        [e] = x["entities"]
        assert e["id"] == za and e["documents"] == 1 and e["in"][0]["doc"] == b and e["in"][0]["cites"] == 2
        # similar passages: other documents only, never this one
        assert x["similar"] and all(s["doc"] != a for s in x["similar"])
        assert {s["doc"] for s in x["similar"]} <= {b, cp}
        # a page with nothing on it
        y = await wx.crossrefs(repo, a, 1)
        assert y["incidents"] == [] and y["entities"] == []
        assert (await wx.crossrefs(repo, a, 9)) == {"incidents": [], "entities": [], "similar": [], "families": []}
    finally:
        await db.close()


async def test_crossref_route_and_reader_panel(dsn, monkeypatch, tmp_path):
    from dixie import pageview as pv
    from dixie import web_crossref as wx
    from dixie.webui import WebUI
    wx._cache.clear()
    monkeypatch.setattr(pv, "CACHE", tmp_path / "cache")
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        (a, b, cp), (s1, _, _), _ = await _library(db, rag, tmp_path)
        async with db.acquire() as c:
            await c.execute("INSERT INTO sky_checks(sighting_id, time_basis, summary) VALUES($1, 'stated', "
                            "'Night. Venus low in the west.')", s1)
        w = WebUI(dsn, "tok", port=8795)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8795", timeout=30) as h:
                assert (await h.get(f"/doc/{a}/xref/0")).status_code == 403
                r = await h.get(f"/doc/{a}/xref/0", params={"t": "tok"})
                assert r.status_code == 200 and r.json()["incidents"][0]["reports"][0]["doc"] == b
                page = (await h.get(f"/doc/{a}", params={"t": "tok"})).text
                assert 'id="side"' in page and "Cross-references" in page and 'id="askf"' in page
                # links from the panel: open a page by label, highlight a passed quote
                lab = await h.get(f"/doc/{b}", params={"t": "tok", "label": "2"})
                assert ", START = 1," in lab.text
                hq = await h.get(f"/doc/{b}", params={"t": "tok", "p": 0, "hq": "Zamora reported"})
                assert '"quote": "Zamora reported"' in hq.text
                chat = (await h.get(f"/doc/{a}/chat", params={"t": "tok"})).json()
                assert chat == {"id": None, "messages": [], "running": False}
                assert 'class="topbar"' in page and 'href="/?t=tok"' in page         # the shared header, home link
                # the served atlas leaves the sky text out (1 = there is one) and the case card fetches it
                atlas = (await h.get("/atlas", params={"t": "tok"})).text
                assert "Venus low" not in atlas and "atlas-token-slot" in atlas and '"docs":{' in atlas
                assert (await h.get(f"/atlas/sky/{s1}")).status_code == 403
                assert (await h.get(f"/atlas/sky/{s1}", params={"t": "tok"})).json() == {"sky": "Night. Venus low in the west."}
        finally:
            w.stop()
    finally:
        await db.close()
