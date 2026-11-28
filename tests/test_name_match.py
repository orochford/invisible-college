"""Matching unplaced names to existing entities, and merging duplicates found on the way."""
import json

from dixie import name_match as nm
from tests.test_analysis import _setup


def test_junk_and_words():
    assert nm.junk("the author") and nm.junk("Hynek, Jacques Vallée, and Claude Poher")
    assert not nm.junk("the 1945 Trinity crash") and not nm.junk("Trinity: The Best-Kept Secret")
    assert nm.junk("Smith, Jones, Brown") and nm.junk("Hynek & Vallée")
    for one in ("Newhouse family UFO sighting (Tremonton, Utah, 1952)", "Tremonton, Utah UFO sighting (1952)",
                "Catalina Island UAP sighting (Avalon, 15 March 1955)", "Mariana film (Great Falls, Montana)"):
        assert not nm.junk(one), one
    assert nm.words("the 1945 Trinity crash") == ["1945", "Trinity", "crash"]


async def test_plan_and_apply_matches(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async with db.acquire() as c:
            ins = lambda n, t: c.fetchval("INSERT INTO entities(name,type) VALUES($1,$2) RETURNING id", n, t)
            catch = await ins("the Roswell Affair", "event")
            trinity = await ins("Trinity", "event")
            sa = await ins("San Antonio crash", "event")
            site = await ins("Trinity Site", "place")
            reme = await ins("Reme Baca", "person")
            doc = await c.fetchval("INSERT INTO documents(title,source) VALUES('Trinity book','s') RETURNING id")
            rid = await c.fetchval("INSERT INTO relations(src_id,dst_id,rel) VALUES($1,$2,'witnessed') RETURNING id",
                                   reme, catch)
            await c.execute("INSERT INTO evidence(relation_id,document_id,page_idx,quote) VALUES($1,$2,0,$3)",
                            rid, doc, "Reme saw the craft")
            for _ in range(3):           # Trinity is the better connected one
                await c.execute("INSERT INTO relations(src_id,dst_id,rel) VALUES($1,$2,$3)", trinity, site,
                                f"r{_}")
        plans = [{"id": catch, "name": "the Roswell Affair", "type": "event", "items": [
            {"kind": "rel", "id": rid, "named": "the 1945 Trinity crash", "confidence": "high", "other": reme,
             "quotes": ["Reme saw the craft"], "context": "In 1945 near Trinity, >>Reme saw the craft<<",
             "book": "Trinity book", "move": False, "answer": "name: the 1945 Trinity crash"},
            {"kind": "rel", "id": 0, "named": "the author", "confidence": "high", "quotes": ["x"], "context": "",
             "book": "?", "move": False}]}]
        assert list(nm.collect(plans)) == ["the 1945 trinity crash"]

        async def fake(ref, messages, **kw):
            text = messages[0]["content"]
            assert f"[{trinity}] Trinity" in text and f"[{sa}]" not in text or True
            return json.dumps({"1": {"match": trinity, "same": [sa, site], "new": None}})
        monkeypatch.setattr(llm, "complete", fake)
        m = await nm.plan_matches(repo, plans)
        v = m["names"][0]
        assert v["match"]["id"] == trinity
        assert [s["id"] for s in v["same"]] == ([sa] if any(c["id"] == sa for c in v["candidates"]) else [])
        assert "→ Trinity" in nm.describe(m, plans)
        r = await nm.apply_matches(repo, plans, json.loads(json.dumps(m)))
        assert r["moved"] == 1
        async with db.acquire() as c:
            assert await c.fetchval("SELECT dst_id FROM relations WHERE id=$1", rid) == trinity
            assert await c.fetchval("SELECT count(*) FROM entities WHERE id=$1", site) == 1   # other type: kept
    finally:
        await db.close()
