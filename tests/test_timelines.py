"""Entity timelines: dated facts with their provenance, warnings, the CLI-facing text, the tool and the web page."""
import httpx

from dixie import timelines as tl
from tests.test_analysis import _setup


def test_category_and_life_dates():
    assert tl.category("works_for", "org") == "role" and tl.category("investigated", "event") == "case"
    assert tl.category("reported", "event") == "case" and tl.category("reported", "claim") == "statement"
    assert tl.category("related_to", "org") is None and tl.category("authored", "document") == "publication"
    assert tl.life_dates({"description": "American astronomer (1910–1986)"}) == (1910, 1986)
    assert tl.life_dates({"description": "born in Pontoise in 1939"}) == (1939, None)
    assert tl.life_dates({"attrs": {"born": "1910-05-01", "died": "1986-04-27"}}) == (1910, 1986)
    assert tl._quote_year("in 1952 and again in 1952", 1977) == 1952
    assert tl._quote_year("between 1952 and 1966", 1977) is None          # two years: not one date
    assert tl._quote_year("in 1999", 1977) is None                          # after the source: not a date for it


async def _graph(db):
    async with db.acquire() as c:
        ins = lambda n, t, d="": c.fetchval("INSERT INTO entities(name,type,description) VALUES($1,$2,$3) RETURNING id",
                                            n, t, d)
        hy = await ins("Allen Hynek", "person", "Astronomer (1910–1986)")
        bb = await ins("Project Blue Book", "program")
        soc = await ins("Socorro landing 1964", "event")
        mag = await ins("Magdalen College", "org")
        claim = await ins("Swamp gas explains Michigan", "claim")
        book = await c.fetchval("INSERT INTO documents(title,source,published) VALUES('The Hynek UFO Report','s','1977') "
                                "RETURNING id")
        await c.execute("INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,0,'12','x')", book)
        rows = [(hy, "works_for", bb, "1952", "1969", "Hynek consulted for Blue Book"),
                (hy, "investigated", soc, None, None, "Hynek went to Socorro"),
                (hy, "supports", claim, None, None, "In 1966 I said swamp gas"),
                (hy, "authored", book, None, None, "")]
        for _ in range(8):                                  # enough firmly dated acts for the era check
            r = await c.fetchval("INSERT INTO entities(name,type) VALUES($1,'org') RETURNING id", f"Panel {_}")
            rows.append((hy, "member_of", r, str(1953 + _), None, "member"))
        rows.append((hy, "works_for", mag, "1660", None, "Allen saw a man dressed as a bishop"))   # a bad link
        lab = await ins("Later Lab", "org")
        rows.append((hy, "works_for", lab, "1990", None, "after death"))
        for s, rel, d, f, t, q in rows:
            if rel == "authored":
                dst = await ins("The Hynek UFO Report (book)", "document")
            else:
                dst = d
            rid = await c.fetchval("INSERT INTO relations(src_id,rel,dst_id,date_from,date_to) VALUES($1,$2,$3,$4,$5) "
                                   "ON CONFLICT DO NOTHING RETURNING id", s, rel, dst, f, t)
            if rid is None:
                rid = await c.fetchval("SELECT id FROM relations WHERE src_id=$1 AND rel=$2 AND dst_id=$3", s, rel, dst)
            await c.execute("INSERT INTO evidence(relation_id,document_id,page_idx,quote) VALUES($1,$2,0,$3)",
                            rid, book, q)
    return hy, bb, soc, book


async def test_timeline_facts_and_warnings(dsn, monkeypatch, tmp_path):
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        hy, bb, soc, book = await _graph(db)
        tl._cache.clear()
        t = await tl.timeline(repo, "Allen Hynek")
        by = {f["text"]: f for f in t["facts"]}
        assert by["Allen Hynek works_for Project Blue Book"]["basis"] == "explicit"
        assert (by["Allen Hynek works_for Project Blue Book"]["start"], by["Allen Hynek works_for Project Blue Book"]["end"]) == (1952, 1969)
        assert by["Allen Hynek investigated Socorro landing 1964"]["basis"] == "case"
        assert by["Allen Hynek investigated Socorro landing 1964"]["start"] == 1964
        assert by["Allen Hynek supports Swamp gas explains Michigan"]["basis"] == "quote"
        assert by["Allen Hynek supports Swamp gas explains Michigan"]["start"] == 1966
        pub = by["Allen Hynek authored The Hynek UFO Report (book)"]
        assert pub["basis"] == "source" and pub["start"] == 1977 and pub["confidence"] == "low"
        kinds = {w["kind"] for w in t["warnings"]}
        assert {"out of era", "after death", "before birth"} <= kinds
        era = next(w for w in t["warnings"] if w["kind"] == "out of era")
        assert any(f["start"] == 1660 for f in era["facts"])
        assert next(w for w in t["warnings"] if w["kind"] == "after death")["facts"][0]["start"] == 1990
        assert "implausible span" in kinds                                      # 1660 to 1990
        assert t["active"] and 1952 <= t["active"][0] <= 1960
        text = tl.describe(t, 10)
        assert "WARNING out of era" in text and "explicit" in text
        # the agent tool, with a second entity to compare
        from dixie import tools as T
        ctx.agent.tools = list(ctx.agent.tools) + ["entity_timeline"]
        ok, out, _ = await T.execute(ctx, "entity_timeline", {"entity": str(hy), "with": "Project Blue Book"})
        assert ok and "Allen Hynek" in out and "Project Blue Book [program]" in out
        ok, out, _ = await T.execute(ctx, "entity_timeline", {"entity": "no such person anywhere"})
        assert not ok
    finally:
        await db.close()


async def test_timeline_page(dsn, monkeypatch, tmp_path):
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        hy, bb, soc, book = await _graph(db)
        tl._cache.clear()
        w = WebUI(dsn, "tok", port=8823)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8823", timeout=30) as h:
                assert (await h.get("/timelines", params={"e": hy})).status_code == 403
                page = await h.get("/timelines", params=[("t", "tok"), ("e", str(hy)), ("e", str(bb))])
                assert page.status_code == 200
                assert "Allen Hynek" in page.text and "Project Blue Book" in page.text and "out of era" in page.text
                assert f'/doc/{book}?' in page.text and "d3.min.js" in page.text
                found = await h.get("/timelines", params={"t": "tok", "q": "Hynek"})
                assert "Allen Hynek" in found.text and "dated facts" in found.text   # one match: added at once
                none = await h.get("/timelines", params={"t": "tok", "q": "zzzz nobody"})
                assert "nothing matches" in none.text
                assert "/timelines?t=tok" in (await h.get("/", params={"t": "tok"})).text      # listed on the index
                ent = await h.get(f"/graph/entity/{hy}", params={"t": "tok"})
                assert f"/timelines?t=tok&amp;e={hy}" in ent.text                              # link on the graph page
        finally:
            w.stop()
    finally:
        await db.close()
