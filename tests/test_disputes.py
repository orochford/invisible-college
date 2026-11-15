"""Disputes: contested claims, rival claims, verdict disagreements; checked summaries; the tool and the pages."""
import json

import httpx

from tests.test_analysis import _setup


async def _graph(db):
    """Two people assert a claim in two books; a third contradicts it in a third book; a rival claim says the
    opposite in a fourth."""
    async with db.acquire() as c:
        ins = lambda n, t: c.fetchval("INSERT INTO entities(name,type) VALUES($1,$2) RETURNING id", n, t)
        claim = await ins("The object was a weather balloon", "claim")
        rival = await ins("The object was a craft of unknown origin", "claim")
        a, b, x = await ins("Alice Smith", "person"), await ins("Bob Jones", "person"), await ins("Carl Ward", "person")
        docs = []
        for i, (title, year, text) in enumerate([
                ("Balloon Book", "1960", "Alice Smith said the object was a weather balloon launched that morning."),
                ("Second Look", "1975", "Bob Jones agreed it was a weather balloon from the base."),
                ("Doubts", "1990", "Carl Ward denied it was a balloon: it moved against the wind."),
                ("Craft Theory", "2020", "The object was a craft of unknown origin, as many witnesses said.")]):
            d = await c.fetchval("INSERT INTO documents(title,source,published,author) VALUES($1,$2,$3,$4) RETURNING id",
                                 title, f"memo://{i}", year, ["Alice Smith", "Bob Jones", "Carl Ward", "Dana Lee"][i])
            await c.execute("INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,0,'1',$2)", d, text)
            docs.append((d, text))

        async def rel(src, r, dst, doc, quote):
            rid = await c.fetchval("INSERT INTO relations(src_id,rel,dst_id) VALUES($1,$2,$3) RETURNING id", src, r, dst)
            await c.execute("INSERT INTO evidence(relation_id,document_id,page_idx,quote) VALUES($1,$2,0,$3)",
                            rid, doc, quote)
        await rel(a, "reported", claim, docs[0][0], "the object was a weather balloon launched that morning")
        await rel(b, "supports", claim, docs[1][0], "it was a weather balloon from the base")
        await rel(x, "contradicts", claim, docs[2][0], "Carl Ward denied it was a balloon")
        await c.execute("INSERT INTO evidence(entity_id,document_id,page_idx,quote) VALUES($1,$2,0,$3)",
                        rival, docs[3][0], "The object was a craft of unknown origin")
        # a critic who only quotes the claim: on neither side
        crit = await c.fetchval("INSERT INTO documents(title,source,published) VALUES('Critique','memo://9','1999') "
                                "RETURNING id")
        await c.execute("INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,0,'1','They say it was a weather "
                        "balloon; nonsense.')", crit)
        await c.execute("INSERT INTO evidence(entity_id,document_id,page_idx,quote) VALUES($1,$2,0,$3)",
                        claim, crit, "They say it was a weather balloon")
        await rel(rival, "contradicts", claim, docs[3][0], "The object was a craft of unknown origin")
    return claim, rival, a, b, x, docs


async def test_build_and_check(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    from dixie import disputes as dp
    from dixie import tools as T
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        claim, rival, a, b, x, docs = await _graph(db)
        seen = {}

        async def fake(ref, messages, **kw):
            seen["prompt"] = messages[0]["content"]
            return json.dumps({"title": "Was the object a weather balloon?", "positions": [
                {"n": 1, "summary": ["Alice Smith and Bob Jones say it was a weather balloon [1, 2].",
                                     "Smith says it was launched from Mars [1]."]},
                {"n": 2, "summary": ["Carl Ward denied it was a balloon [3]."]},
                {"n": 3, "summary": ["One source calls it a craft of unknown origin [4]."]}]})
        monkeypatch.setattr(llm, "complete", fake)
        r = await dp.build(repo, min_sources=2)
        assert r["kinds"] == {"contested": 1} and r["disputes"] == 1      # the rival joins the contested claim
        assert "Position 1" in seen["prompt"] and "Carl Ward" in seen["prompt"]
        rows = await dp.list_disputes(repo)
        d = await dp.get(repo, rows[0]["id"])
        assert d["title"] == "Was the object a weather balloon?" and d["n_sources"] == 4
        assert [p["stance"] for p in d["positions"]] == ["for", "against", "rival"]
        pro = d["positions"][0]
        assert pro["n_sources"] == 2 and pro["independent"] == 2 and (pro["first_year"], pro["last_year"]) == (1960, 1975)
        assert [s["text"][:12] for s in pro["summary"]] == ["Alice Smith "]          # "Mars" isn't in the quotes
        assert pro["dropped"] and "Mars" in pro["dropped"][0]["why"]
        assert d["positions"][1]["assertions"][0]["actor"] == "Carl Ward"
        assert d["live"] is True and d["first_year"] == 1960 and d["last_year"] == 2020
        assert "Alice Smith" in dp.describe(d)
        # the Curator's tool
        ctx.agent.tools = list(ctx.agent.tools) + ["disputes"]
        ok, out, _ = await T.execute(ctx, "disputes", {"query": "balloon"})
        assert ok and "weather balloon" in out
        ok, out, _ = await T.execute(ctx, "disputes", {"id": d["id"]})
        assert ok and "Position 2" in out and "Carl Ward" in out
        ok, out, _ = await T.execute(ctx, "disputes", {"id": 999999})
        assert not ok
        # rebuilding replaces, not duplicates
        await dp.build(repo, summaries=False)
        assert len(await dp.list_disputes(repo)) == 1
    finally:
        await db.close()


async def test_rival_and_verdicts(dsn, monkeypatch, tmp_path):
    from dixie import disputes as dp
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async with db.acquire() as c:
            ins = lambda n, t: c.fetchval("INSERT INTO entities(name,type) VALUES($1,$2) RETURNING id", n, t)
            p1, p2 = await ins("It was Venus", "claim"), await ins("It was a spacecraft", "claim")
            d1 = await c.fetchval("INSERT INTO documents(title,source,published) VALUES('A','m://a','1970') RETURNING id")
            d2 = await c.fetchval("INSERT INTO documents(title,source,published) VALUES('B','m://b','1980') RETURNING id")
            for e, d, q in ((p1, d1, "it was Venus low in the west"), (p2, d2, "it was a spacecraft")):
                await c.execute("INSERT INTO evidence(entity_id,document_id,page_idx,quote) VALUES($1,$2,0,$3)", e, d, q)
            rid = await c.fetchval("INSERT INTO relations(src_id,rel,dst_id) VALUES($1,'contradicts',$2) RETURNING id",
                                   p2, p1)
            await c.execute("INSERT INTO evidence(relation_id,document_id,page_idx,quote) VALUES($1,$2,0,'no')", rid, d2)
            # an incident with an explained verdict in one collection and an unexplained one in another
            c1 = await c.fetchval("INSERT INTO collections(name, slug) VALUES('Blue Book', 'blue-book') RETURNING id")
            c2 = await c.fetchval("INSERT INTO collections(name, slug) VALUES('Books', 'books') RETURNING id")
            await c.execute("UPDATE documents SET collection_id=$1 WHERE id=$2", c1, d1)
            await c.execute("UPDATE documents SET collection_id=$1 WHERE id=$2", c2, d2)
            ev = await c.fetchval("INSERT INTO events(date, place, n_reports, n_documents, n_collections) "
                                  "VALUES('1966-03-20','Dexter, Michigan (swamp)',2,2,2) RETURNING id")
            for d, outc in ((d1, "resolved"), (d2, "unresolved")):
                sid = await c.fetchval("INSERT INTO sightings(document_id,page_idx,outcome,summary,quote) "
                                       "VALUES($1,0,$2,'lights','lights over the swamp') RETURNING id", d, outc)
                await c.execute("INSERT INTO event_sightings(event_id,sighting_id) VALUES($1,$2)", ev, sid)
        r = await dp.build(repo, summaries=False)
        assert r["kinds"] == {"rival": 1, "verdicts": 1}
        rows = {d["kind"]: d for d in await dp.list_disputes(repo)}
        assert rows["verdicts"]["title"] == "Verdicts disagree: Dexter, Michigan, 1966-03-20"
        v = await dp.get(repo, rows["verdicts"]["id"])
        assert sorted(p["label"].split(":")[0] for p in v["positions"]) == ["explained", "unexplained"]
        assert v["event_id"] == ev
        assert len(await dp.list_disputes(repo, kind="rival")) == 1
    finally:
        await db.close()


async def test_pages(dsn, monkeypatch, tmp_path):
    from dixie import disputes as dp
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        await _graph(db)
        await dp.build(repo, summaries=False)
        did = (await dp.list_disputes(repo))[0]["id"]
        w = WebUI(dsn, "tok", port=8794)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8794", timeout=30) as h:
                assert (await h.get("/disputes")).status_code == 403
                assert (await h.get(f"/disputes/{did}")).status_code == 403
                assert "/disputes?t=tok" in (await h.get("/", params={"t": "tok"})).text      # listed on the index
                page = await h.get("/disputes", params={"t": "tok", "q": "balloon", "live": "1"})
                assert page.status_code == 200 and f"/disputes/{did}?t=tok" in page.text
                assert "sources per side: 2 vs 1 vs 1" in page.text
                one = await h.get(f"/disputes/{did}", params={"t": "tok"})
                assert one.status_code == 200 and "Position 2" in one.text and "Carl Ward" in one.text
                assert "/claims/e/" in one.text and "/doc/" in one.text and "Timeline" in one.text
                assert "<script" not in one.text.split("</style>", 1)[1]                    # no script on this page
                assert (await h.get("/disputes/999999", params={"t": "tok"})).status_code == 404
        finally:
            w.stop()
    finally:
        await db.close()
