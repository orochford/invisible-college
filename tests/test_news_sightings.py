"""Sightings from the news: classify relevant items, save the article (or the feed's text), extract, idempotence."""
import json

from tests.test_analysis import _setup

ARTICLE = ("Residents of Bend, Oregon reported a triangle of three white lights hovering over Pilot Butte "
           "on 2 November 2026 at about 9 pm. The lights hovered silently for ten minutes before moving east.")


async def _items(db):
    async with db.acquire() as c:
        fid = await c.fetchval("INSERT INTO rss_feeds(url,title) VALUES('https://ex.org/feed','Ex') RETURNING id")
        ids = []
        for guid, title, text, rel in (
                ("a1", "Lights over Bend reported by residents", ARTICLE, 3),
                ("a2", "Senate hearing on UAP funding", "The committee discussed the budget.", 3),
                ("a3", "Cooking tips", "Nothing to see.", 0)):
            ids.append(await c.fetchval(
                "INSERT INTO rss_items(feed_id,guid,title,link,summary,content,relevance) "
                "VALUES($1,$2,$3,$4,$5,$5,$6) RETURNING id", fid, guid, title, f"https://ex.org/{guid}", text, rel))
    return ids


async def test_news_sightings_pipeline(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    from dixie import news_sightings as ns
    from dixie import rss
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        await ns.ensure_tables(repo)
        bend, hearing, cooking = await _items(db)
        calls = {"classify": 0, "extract": 0}

        async def fake(ref, messages, **kw):
            text = messages[0]["content"]
            if "For each numbered news item" in text:
                calls["classify"] += 1
                assert "Cooking tips" not in text                    # relevance 0 is never asked
                ans = {}
                for n in (1, 2):
                    block = text.split(f"\n{n}. ")[1][:60] if f"\n{n}. " in text else ""
                    ans[str(n)] = ({"kind": "new", "why": "specific sighting"} if "Bend" in block
                                   else {"kind": "none", "why": "hearing"})
                return json.dumps(ans)
            calls["extract"] += 1
            return json.dumps({"sightings": [{"date": "2026-11-02", "location": "Bend", "region": "Oregon",
                                              "country": "United States", "shape": "triangle",
                                              "summary": "Three white lights hovered over Pilot Butte",
                                              "quote": "a triangle of three white lights hovering over Pilot Butte",
                                              "page": 1}]})
        monkeypatch.setattr(llm, "complete", fake)

        async def blocked(*a, **kw):                                  # the site refuses: use the feed's text
            raise ValueError("403")
        monkeypatch.setattr(rss, "save_item", blocked)
        monkeypatch.setattr(ns, "place_rows", lambda repo, progress=None: _none())

        res = await ns.run(repo, rag)
        assert res["classified"] == 2 and res["processed"] == 1 and res["rows"] == 1
        async with db.acquire() as c:
            row = await c.fetchrow("SELECT s.*, d.collection_id, d.url FROM sightings s JOIN documents d "
                                   "ON d.id=s.document_id")
            coll = await c.fetchval("SELECT name FROM collections WHERE id=$1", row["collection_id"])
            item = await c.fetchrow("SELECT * FROM rss_items WHERE id=$1", bend)
            kinds = {r["id"]: r["sighting_kind"] for r in await c.fetch("SELECT id, sighting_kind FROM rss_items")}
        assert coll == "News reports" and row["source_class"] == "news report" and row["quote_located"]
        assert row["url"] == "https://ex.org/a1" and item["sightings_text"] == "feed text"
        assert kinds == {bend: "new", hearing: "none", cooking: None}
        assert [s["id"] for s in await ns.for_item(repo, bend)] == [row["id"]]
        assert "Bend" in ns.describe(res)

        # nothing new: no model calls at all
        before = dict(calls)
        again = await ns.run(repo, rag)
        assert again["processed"] == 0 and calls == before
        # redo replaces the item's rows rather than adding to them
        await ns.run(repo, rag, [bend], redo=True)
        async with db.acquire() as c:
            assert await c.fetchval("SELECT count(*) FROM sightings") == 1
        # the refresh hook respects the setting
        await repo.set_setting(ns.SETTING, "off")
        assert not await ns.enabled(repo)
    finally:
        await db.close()


async def _none():
    return {}


async def test_stale_saved_copy_is_refetched(dsn, monkeypatch, tmp_path):
    from dixie import news_sightings as ns
    from dixie import rss
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        await ns.ensure_tables(repo)
        bend, _, _ = await _items(db)
        async with db.acquire() as c:
            await c.execute("UPDATE rss_items SET document_id=999999 WHERE id=$1", bend)   # deleted since

        async def blocked(*a, **kw):
            raise ValueError("403")
        monkeypatch.setattr(rss, "save_item", blocked)
        it = dict(await rss.get_item(repo, bend))
        doc, how = await ns._document(repo, rag, it)
        assert doc != 999999 and how == "feed text"
    finally:
        await db.close()


async def test_google_news_item_uses_the_direct_feeds_copy(dsn, monkeypatch, tmp_path):
    from dixie import news_sightings as ns
    from dixie import rss
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        await ns.ensure_tables(repo)
        bend, _, _ = await _items(db)
        async with db.acquire() as c:
            gn = await c.fetchval("INSERT INTO rss_feeds(url,title) VALUES('https://news.google.com/rss/search?q=x',"
                                  "'Google News') RETURNING id")
            gid = await c.fetchval(
                "INSERT INTO rss_items(feed_id,guid,title,link,relevance) VALUES($1,'g1',$2,$3,3) RETURNING id",
                gn, "Lights Over Bend reported by residents! - Ex", "https://news.google.com/rss/articles/CBMi123")
            other = await c.fetchval(
                "INSERT INTO rss_items(feed_id,guid,title,link,relevance) VALUES($1,'g2',$2,$3,3) RETURNING id",
                gn, "Something nobody else carried today - Ex", "https://news.google.com/rss/articles/CBMi456")

        async def blocked(*a, **kw):
            raise ValueError("403")
        monkeypatch.setattr(rss, "save_item", blocked)
        doc, how = await ns._document(repo, rag, dict(await rss.get_item(repo, gid)))
        async with db.acquire() as c:
            assert await c.fetchval("SELECT document_id FROM rss_items WHERE id=$1", bend) == doc
        assert how == "feed text via Ex"                         # the direct feed's article text, not a headline
        import pytest
        with pytest.raises(ValueError, match="no text"):        # no twin: unchanged, a bare headline isn't kept
            await ns._document(repo, rag, dict(await rss.get_item(repo, other)))
    finally:
        await db.close()
