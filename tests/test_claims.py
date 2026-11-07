"""Claim lineage: threads of reworded claims, sources in time, citation edges, cycles, independence."""
import json

import httpx

from dixie import claims as cl
from tests.test_analysis import _setup


def test_tokens_and_candidates():
    assert cl.tokens("Ridicule is not part of the scientific method") == {"ridicule", "part", "scientific", "method"}
    claims = [{"id": 1, "name": "Ridicule is not a part of the scientific method", "n": 1},
              {"id": 2, "name": "Ridicule is not part of the scientific method", "n": 1},
              {"id": 3, "name": "The object was a weather balloon", "n": 1}]
    pairs = cl.candidate_pairs(claims)
    assert [(a["id"], b["id"]) for _, a, b in pairs] == [(1, 2)]
    g = cl.components([(claims[0], claims[1])])
    assert len(g) == 1 and {x["id"] for x in g[0]} == {1, 2}
    assert cl.year_of("2012-05-28") == 2012 and cl.year_of(None) is None
    assert cl._surname("Morris K. Jessup") == "Jessup" and cl._surname("Jacques Vallee; Paola Harris") == "Vallee"


async def _world(db):
    async with db.acquire() as c:
        books = await c.fetchval("INSERT INTO collections(name,slug,kind) VALUES('UFO books','ufo-books','books') RETURNING id")
        recs = await c.fetchval("INSERT INTO collections(name,slug,kind) VALUES('PURSUE releases','pursue','records') "
                                "RETURNING id")
        ins_doc = lambda t, a, y, coll: c.fetchval(
            "INSERT INTO documents(title,source,author,published,collection_id) VALUES($1,$2,$3,$4,$5) RETURNING id",
            t, f"x://{t}", a, y, coll)
        jessup = await ins_doc("The Case for the UFO", "Morris K. Jessup", "1955", books)
        bible = await ins_doc("UFO and the Bible", "Morris K. Jessup", "1956", books)
        clark = await ins_doc("The UFO Encyclopedia", "Jerome Clark", "2018", books)
        memo = await ins_doc("CIA-UAP-019", None, "2026", recs)
        pages = {jessup: "Ancient men developed space flight before the flood.",
                 bible: "As I argued earlier (Jessup, 1955), a race built space-craft before the Flood.",
                 clark: "Jessup wrote in The Case for the UFO that ancients developed space flight.",
                 memo: "Approved for Release 2026. Memorandum, 14 January 1953. Panel minutes 1953."}
        for d, t in pages.items():
            await c.execute("INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,0,'1',$2)", d, t)
        ent = lambda n, t: c.fetchval("INSERT INTO entities(name,type) VALUES($1,$2) RETURNING id", n, t)
        a = await ent("Mankind developed space-flight before the flood", "claim")
        b = await ent("Space flight was developed before the Flood", "claim")
        person = await ent("M. K. Jessup", "person")
        skeptic = await ent("Donald Menzel", "person")
        for claim, doc, rel, who, quote in ((a, jessup, "supports", person, "developed space flight before the flood"),
                                            (b, bible, "supports", person, "built space-craft before the Flood"),
                                            (a, clark, "reported", person, "ancients developed space flight"),
                                            (b, memo, "contradicts", skeptic, "Panel minutes 1953")):
            rid = await c.fetchval("INSERT INTO relations(src_id,dst_id,rel) VALUES($1,$2,$3) "
                                   "ON CONFLICT (src_id,rel,dst_id) DO UPDATE SET rel=EXCLUDED.rel RETURNING id",
                                   who, claim, rel)
            await c.execute("INSERT INTO evidence(relation_id,document_id,page_idx,quote) VALUES($1,$2,0,$3)",
                            rid, doc, quote)
    return {"a": a, "b": b, "jessup": jessup, "bible": bible, "clark": clark, "memo": memo}


async def test_threads_lineage_citations(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        w = await _world(db)

        async def fake(ref, messages, **kw):
            assert "SAME claim" in messages[0]["content"]
            return json.dumps({"same": [1]})
        monkeypatch.setattr(llm, "complete", fake)
        r = await cl.build_threads(repo)
        assert r["threads"] == 1
        tid, members = await cl.resolve(repo, w["a"])
        assert set(members) == {w["a"], w["b"]}
        lin = await cl.lineage(repo, tid)
        years = [s["year"] for s in lin["sources"]]
        assert years == sorted(years) and lin["earliest_year"] == 1953          # the record's own date, not 2026
        memo = next(s for s in lin["sources"] if s["doc"] == w["memo"])
        assert "released 2026" in memo["date_basis"] and memo["disputes"] == 1
        how = {(e["from"], e["to"]): e["how"] for e in lin["edges"]}
        assert how[(w["bible"], w["jessup"])] == "a reference on the page"          # "(Jessup, 1955)"
        assert how[(w["clark"], w["jessup"])] == "the title named on the page"
        assert lin["independent"] == 2                         # Jessup 1955 and the memo cite nothing else here
        assert lin["cycles"] == [] and lin["counts"]["disputes"] == 1
        text = cl.describe(lin)
        assert "Earliest attestation: 1953" in text and "cites doc" in text
        async with db.acquire() as c:
            t = await c.fetchrow("SELECT * FROM claim_threads WHERE id=$1", tid)
        assert t["n_sources"] == 4 and t["earliest_year"] == 1953 and t["n_disputes"] == 1
        # a cycle: Jessup 1955 "citing" the 2018 encyclopedia is flagged as circular and as citing a later source
        lin["edges"].append({"from": w["jessup"], "to": w["clark"], "how": "test", "confidence": "low", "detail": ""})
        cl._analyse(lin)
        assert lin["cycles"] and any(e["to"] == w["clark"] and e["from"] == w["jessup"] for e in lin["anachronisms"])
        # the agent tool
        from dixie import tools as T
        ctx.agent.tools = list(ctx.agent.tools) + ["claim_lineage"]
        ok, out, _ = await T.execute(ctx, "claim_lineage", {"claim": "before the flood"})
        assert ok and "Independent attestations" in out
    finally:
        await db.close()


async def test_claims_pages(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        w = await _world(db)

        async def fake(ref, messages, **kw):
            return json.dumps({"same": [1]})
        monkeypatch.setattr(llm, "complete", fake)
        await cl.build_threads(repo)
        tid, _ = await cl.resolve(repo, w["a"])
        web = WebUI(dsn, "tok", port=8817)
        web.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8817", timeout=30) as h:
                t = {"t": "tok"}
                assert (await h.get("/claims")).status_code == 403
                assert (await h.get(f"/claims/{tid}")).status_code == 403
                index = await h.get("/claims", params=t)
                assert index.status_code == 200 and f"/claims/{tid}?t=tok" in index.text
                found = await h.get("/claims", params={**t, "q": "flood"})
                assert f"/claims/{tid}?t=tok" in found.text
                page = await h.get(f"/claims/{tid}", params=t)
                assert page.status_code == 200 and "Who cites whom" in page.text and "1953" in page.text
                assert f'/doc/{w["jessup"]}?t=tok' in page.text
                assert (await h.get(f"/claims/e/{w['a']}", params=t)).status_code == 200
                assert (await h.get("/claims/999999", params=t)).status_code == 404
                assert "/claims?t=tok" in (await h.get("/", params=t)).text
        finally:
            web.stop()
    finally:
        await db.close()
