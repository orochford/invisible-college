"""Communities and brokers on a small made-up graph."""
import json

import httpx

from dixie import graph_analysis as gx
from tests.test_analysis import _setup


def test_exclusions_and_stability():
    ex = lambda name, t="person", aliases=(): gx.exclusion_reason({"name": name, "type": t, "aliases": list(aliases)})
    assert ex("U.S. Navy F/A-18F pilot") == "known catch-all"
    assert ex("the committee", "org") and ex("Subject (interrogated pilot)") and ex("Al")
    assert ex("Project Blue Book", "program") is None and ex("NICAP", "org") is None
    assert ex("J. Allen Hynek") is None and ex("Keyhoe") is None and ex("The Pentagon", "org") is None
    a, b = {1, 2, 3}, {4, 5}
    overall, per = gx.stability([a, b], [[{1, 2, 3}, {4, 5}], [{1, 2}, {3, 4, 5}]])
    assert per[0] == (1 + 2 / 3) / 2 and 0.6 < overall < 1


async def test_build_and_pages(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async with db.acquire() as c:
            doc = await c.fetchval("INSERT INTO documents(title,source) VALUES('Memo','m') RETURNING id")
            ins = lambda n, t="person": c.fetchval("INSERT INTO entities(name,type) VALUES($1,$2) RETURNING id", n, t)
            left = [await ins(n) for n in ("Alice Archer", "Bob Baker", "Carol Clark", "Dan Dawson")]
            right = [await ins(n) for n in ("Erin Evans", "Frank Foster", "Gina Grant", "Hank Hughes")]
            bridge = await ins("Ivan Ingram")
            junk = await ins("the committee", "org")
            async def link(a, b, rel="knows"):
                rid = await c.fetchval("INSERT INTO relations(src_id,dst_id,rel) VALUES($1,$2,$3) RETURNING id", a, b, rel)
                await c.execute("INSERT INTO evidence(relation_id,document_id,page_idx,quote) VALUES($1,$2,0,$3)",
                                rid, doc, f"q {a} {b}")
            for grp in (left, right):
                for i, a in enumerate(grp):
                    for b in grp[i + 1:]:
                        await link(a, b)
            await link(bridge, left[0]); await link(bridge, right[0])
            for a in left + right:
                await link(junk, a, "member_of")              # a catch-all would glue everything together

        async def fake(ref, messages, **kw):
            return json.dumps({"1": {"name": "Group one", "summary": "s1"}, "2": {"name": "Group two", "summary": "s2"}})
        monkeypatch.setattr(llm, "complete", fake)
        monkeypatch.setattr(gx, "MIN_NAMED", 3)
        r = await gx.build(repo, k=50)
        assert r["communities"] == 2 and r["nodes"] == 9 and r["excluded"] == 1
        assert r["brokers"] and r["brokers"][0]["name"] == "Ivan Ingram"
        async with db.acquire() as c:
            info = await gx.entity_info(c, bridge)
            o = await gx.overview(c)
        assert info["role"] == "bridge" and info["bridges"] and info["bridges"][0]["evidence"]["quote"].startswith("q ")
        assert {cm["name"] for cm in o["communities"]} == {"Group one", "Group two"}
        assert o["run"]["excluded"][0]["name"] == "the committee"
        w = WebUI(dsn, "tok", port=8794)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8794", timeout=30) as h:
                assert (await h.get("/graph/communities")).status_code == 403
                page = (await h.get("/graph/communities", params={"t": "tok"})).text
                assert "Group one" in page and "Ivan Ingram" in page and "the committee" in page
                ent = (await h.get(f"/graph/entity/{bridge}", params={"t": "tok"})).text
                assert "<h2>Community <span class=\"pill h3\">" in ent and "a bridge to other communities" in ent
        finally:
            w.stop()
    finally:
        await db.close()
