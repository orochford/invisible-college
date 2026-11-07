"""Model-checked link sorting on catch-all entities."""
import json

from dixie import link_assign as la
from tests.test_analysis import _setup


def test_page_window():
    page = "A " * 600 + "I have met with Travis Walton. I am satisfied they are telling the truth. " + "B " * 600
    w = la.page_window(page, "I am satisfied they are telling the truth")
    assert ">>I am satisfied they are telling the truth<<" in w and w.startswith("…")
    assert la.page_window("short page", "not there") == "short page"


async def test_plan_and_apply_assign(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async with db.acquire() as c:
            pilot = await c.fetchval("INSERT INTO entities(name,type) VALUES('Navy pilot','person') RETURNING id")
            vallee = await c.fetchval("INSERT INTO entities(name,type,aliases) VALUES('J. Vallee','person', "
                                      "ARRAY['Jacques Vallée']) RETURNING id")
            hop = await c.fetchval("INSERT INTO entities(name,type) VALUES('Budd Hopkins','person') RETURNING id")
            case = await c.fetchval("INSERT INTO entities(name,type) VALUES('Copper Medic','event') RETURNING id")
            doc = await c.fetchval("INSERT INTO documents(title,source,author) VALUES('Confrontations','s',"
                                   "'Jacques Vallee') RETURNING id")
            await c.execute("INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,0,'1',$2)", doc,
                            "I became frustrated with the case, now christened Copper Medic. Budd Hopkins called.")
            rels = []
            for rel, q in (("investigated", "I became frustrated with the case"), ("met", "Budd Hopkins called"),
                           ("saw", "a light")):
                rid = await c.fetchval("INSERT INTO relations(src_id,dst_id,rel) VALUES($1,$2,$3) RETURNING id",
                                       pilot, case, rel)
                await c.execute("INSERT INTO evidence(relation_id,document_id,page_idx,quote) VALUES($1,$2,0,$3)",
                                rid, doc, q)
                rels.append(rid)
        (tmp_path / "graph").mkdir(exist_ok=True)
        (tmp_path / "graph" / "fix-plan-1.json").write_text(json.dumps(
            [{"id": pilot, "groups": [{"name": "Budd Hopkins", "aliases": ["Budd Hopkins"]}]}]))
        seen = {}

        async def fake(ref, messages, **kw):
            text = messages[0]["content"]
            seen["prompt"] = text
            ans = {}
            for n in range(1, 4):
                block = text.split(f"\n{n}. Source:")[1].split("\n\n")[0] if f"\n{n}. Source:" in text else ""
                if "frustrated" in block.split("Page:")[0]:
                    ans[str(n)] = {"x": "name: Jacques Vallée", "c": "high"}
                elif "Budd Hopkins called" in block.split("Page:")[0]:
                    ans[str(n)] = {"x": 1, "c": "high"}
                else:
                    ans[str(n)] = {"x": "unclear", "c": "high"}
            return json.dumps(ans)
        monkeypatch.setattr(llm, "complete", fake)
        p = await la.plan_assign(repo, tmp_path, pilot)
        assert '"Confrontations" by Jacques Vallee' in seen["prompt"] and "1. Budd Hopkins" in seen["prompt"]
        s = la.summarize(p)
        assert s["move"] == 2 and s["unclear"] == 1
        res = await la.apply_assign(repo, json.loads(json.dumps(p, default=str)))
        assert res["relations_moved"] == 2
        async with db.acquire() as c:
            owners = {r["rel"]: r["src_id"] for r in await c.fetch("SELECT rel, src_id FROM relations")}
        assert owners == {"investigated": vallee, "met": hop, "saw": pilot}
        # applying again changes nothing
        assert (await la.apply_assign(repo, p))["relations_moved"] == 0
    finally:
        await db.close()


async def test_ground_holds_back_unnamed_targets(dsn, monkeypatch, tmp_path):
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async with db.acquire() as c:
            cometa = await c.fetchval("INSERT INTO entities(name,type) VALUES('COMETA Report','document') RETURNING id")
            smith = await c.fetchval("INSERT INTO entities(name,type) VALUES('Louise Smith','person') RETURNING id")
            vallee = await c.fetchval("INSERT INTO entities(name,type) VALUES('J. Vallee','person') RETURNING id")
        item = lambda t, q, ctx_, book="?": {"move": True, "target": t, "quotes": [q], "context": ctx_, "book": book}
        p = {"items": [item(cometa, "these beings came from a nearby system", "Howe was shown papers that said >>…<<"),
                       item(smith, "the car was moving at 85 mph", "Smith was horrified to discover"),
                       item(vallee, "I became frustrated with the case", "", '"Confrontations" by Jacques Vallee')]}
        assert await la.ground(repo, p) == 1
        assert [it["move"] for it in p["items"]] == [False, True, True] and p["items"][0]["held"]
    finally:
        await db.close()
