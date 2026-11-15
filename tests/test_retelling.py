"""Retelling chains: shared wording and citations between documents that tell one incident."""
import httpx

from dixie import retelling as rt
from tests.test_analysis import _setup

STORY = ("On the night of July 2 the farmer saw a glowing oval object hover silently over the barn for ten minutes "
         "before it shot away to the north at tremendous speed leaving a faint smell of sulphur.")


def test_rule_and_compare():
    assert rt.is_shared(12, 0.0) and not rt.is_shared(11, 0.01) and rt.is_shared(9, 0.05)
    assert not rt.is_shared(8, 0.9)                        # stock phrases are short
    a = "Report: " + STORY + " Nothing else."
    b = "As told later, " + STORY.replace("tremendous", "tremen-\ndous").upper() + " End."
    c = compare = rt.compare(a, b)
    assert compare["words"] >= 30 and c["score"] > 0.5        # case, hyphenation and line breaks don't matter
    assert rt.compare("the object appeared to be a bright light", "the object appeared to be a balloon")["words"] == 6
    assert rt.window("x " * 2000 + "the quote is right here, see" + " y" * 2000, "the quote is right here, see", 50).count("x") < 40


async def _incident(db):
    async with db.acquire() as c:
        ids = {}
        for key, title, author, pub, text in (
                ("orig", "Farm report", "A. Clerk", "1952", "Teletype. " + STORY + " Signed, the sheriff."),
                ("copy", "Flying Saucers from Outer Space", "Donald Keyhoe", "1953",
                 "Keyhoe writes: " + STORY + " The Air Force was silent."),
                ("cite", "UFO Encyclopedia", "Jerome Clark", "1998",
                 "The barn case (Keyhoe, 1953) remains a classic of the farm reports genre, Clark notes."),
                ("indep", "Local diary", "B. Neighbour", "1952",
                 "My neighbour says a light came down over the fields last week; I saw nothing myself.")):
            d = await c.fetchval("INSERT INTO documents(title,source,author,published) VALUES($1,$2,$3,$4) RETURNING id",
                                 title, f"test://{key}", author, pub)
            await c.execute("INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,0,'1',$2)", d, text)
            s = await c.fetchval("INSERT INTO sightings(document_id,page_idx,date,year,location,summary,quote) "
                                 "VALUES($1,0,'1952-07-02',1952,'farm','barn light',$2) RETURNING id", d, text[:80])
            ids[key] = (d, s)
        ev = await c.fetchval("INSERT INTO events(date,year,place,n_reports,n_documents,n_collections,summary) "
                              "VALUES('1952-07-02',1952,'the farm',4,4,1,'glowing oval over a barn') RETURNING id")
        await c.executemany("INSERT INTO event_sightings(event_id,sighting_id) VALUES($1,$2)",
                            [(ev, s) for _, s in ids.values()])
    return ev, ids


async def test_build_and_pages(dsn, monkeypatch, tmp_path):
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        ev, ids = await _incident(db)
        res = await rt.build(repo)
        assert res["incidents"] == 1 and res["edges"].get("shared wording") == 1 and res["edges"].get("cites") == 1
        async with db.acquire() as c:
            e = await c.fetchrow("SELECT * FROM retell_edges WHERE kind='shared wording'")
            ind = await c.fetchrow("SELECT * FROM incident_independence WHERE event_id=$1", ev)
        assert (e["from_doc"], e["to_doc"], e["directed"]) == (ids["orig"][0], ids["copy"][0], True)
        assert "glowing oval object" in e["passage_from"].lower() and e["words"] >= 30
        assert ind["n_documents"] == 4 and ind["n_independent"] == 2 and ind["earliest_year"] == 1952
        assert (await rt.independence(repo, [ev, 999]))[ev]["n_independent"] == 2
        top = await rt.top(repo)
        assert top[0]["event_id"] == ev and top[0]["n_shared"] == 1 and top[0]["n_cites"] == 1
        # re-running replaces, never duplicates
        await rt.build(repo, [ev])
        async with db.acquire() as c:
            assert await c.fetchval("SELECT count(*) FROM retell_edges") == 2
        w = WebUI(dsn, "tok", port=8796)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8796", timeout=30) as h:
                assert (await h.get("/retellings")).status_code == 403
                assert (await h.get(f"/retellings/{ev}")).status_code == 403
                page = await h.get("/retellings", params={"t": "tok"})
                assert page.status_code == 200 and f"/retellings/{ev}?t=tok" in page.text
                one = await h.get(f"/retellings/{ev}", params={"t": "tok"})
                assert one.status_code == 200 and "Account 2" in one.text and "Farm report" in one.text
                assert one.text.count('class="edge"') == 2 and "<svg" in one.text
                assert (await h.get("/retellings/424242", params={"t": "tok"})).status_code == 404
        finally:
            w.stop()
        # rebuilding the incidents drops stale results
        async with db.acquire() as c:
            await c.execute("DELETE FROM events")
            assert await c.fetchval("SELECT count(*) FROM incident_independence") == 0
    finally:
        await db.close()
