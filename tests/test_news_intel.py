"""News triage: relevance scores from the model, entity links by name, watchlist matches."""
from tests.test_analysis import _setup
from tests.test_rss import RSS, _resp


async def test_triage(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    from dixie import news_intel, rss
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async with db.acquire() as c:
            grusch = await c.fetchval("INSERT INTO entities(name,type,aliases) VALUES('David Grusch','person', "
                                      "ARRAY['David Charles Grusch']) RETURNING id")
            aaro = await c.fetchval("INSERT INTO entities(name,type) VALUES('AARO','org') RETURNING id")
            noise = await c.fetchval("INSERT INTO entities(name,type) VALUES('New Files','concept') RETURNING id")
            other = await c.fetchval("INSERT INTO entities(name,type) VALUES('Senate','org') RETURNING id")
            for e in (grusch, aaro, noise):
                for _ in range(3):  # three distinct links each
                    await c.execute("INSERT INTO relations(src_id,dst_id,rel) VALUES($1,$2,'related_to' || $3)", e, other, str(_))
        news_intel._index["phrases"] = {}

        async def fake_get(url, etag=None, modified=None):
            body = RSS.replace(b"<description>Older item</description>",
                               b"<description>David Grusch spoke about aaro and AARO budgets.</description>")
            return _resp(url, body)
        monkeypatch.setattr(rss, "_get", fake_get)
        prompts = []

        async def fake_complete(ref, messages, **kw):
            prompts.append(messages[0]["content"])
            return '{"scores": [{"n": 1, "score": 3, "why": "AARO release"}, {"n": 2, "score": 1, "why": "FOIA"}]}'
        monkeypatch.setattr(llm, "complete", fake_complete)

        await rss.ensure_tables(repo)
        w = await news_intel.add_watch(repo, "aaro")
        assert w["entity_id"] == aaro
        f = await rss.subscribe(repo, "https://ex.org/feed.xml")
        tri = f["triage"]
        assert tri["scored"] == 2 and "Score each item 0-3" in prompts[0]
        items = {i["guid"]: i for i in await rss.list_items(repo)}
        assert items["a1"]["relevance"] == 3 and items["a1"]["relevance_why"] == "AARO release"
        assert items["a2"]["relevance"] == 1
        ents = {e["id"] for e in await news_intel.entities_for(repo, items["a2"]["id"])}
        assert ents == {grusch, aaro}                     # phrase + capitalised acronym; concepts not linked
        assert [i["guid"] for i in await rss.list_items(repo, min_relevance=2)] == ["a1"]
        assert {i["guid"] for i in await rss.list_items(repo, entity_id=grusch)} == {"a2"}
        assert {i["guid"] for i in await rss.list_items(repo, watched=True)} == {"a1", "a2"}   # term in title, entity
        assert {it["id"] for _, it in tri["hits"]} == {items["a1"]["id"], items["a2"]["id"]}
        again = await news_intel.match_watch(repo, list(items.values()))
        assert again == []                                 # hits are reported once
        assert "**aaro**" in news_intel.describe_hits(tri["hits"])
        from dixie.tools import REGISTRY
        out = await REGISTRY["news_search"].handler(ctx, min_relevance=2)
        assert "relevance 3/3" in out and "FOIA update" not in out
        out = await REGISTRY["news_watch"].handler(ctx, action="add", term="Skinwalker Ranch")
        assert "watching 'Skinwalker Ranch'" in out and "aaro · 2 match(es)" in out
    finally:
        await db.close()


def test_find_entities_rules():
    from dixie import news_intel as ni
    index = {"phrases": {"bob lazar": (1, 9)}, "acronyms": {"AARO": (2, 9), "^Roswell": (3, 9)}}
    assert ni.find_entities("Bob Lazar and AARO near Roswell", index) == {1, 2, 3}
    assert ni.find_entities("bob-lazar said aaro near roswell", index) == {1}     # lowercase words don't count
