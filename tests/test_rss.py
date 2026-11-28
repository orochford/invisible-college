"""RSS reader: discovery from a page, parsing, new items only, conditional requests, read/star, save, OPML."""
from types import SimpleNamespace

from tests.test_analysis import _setup

RSS = b"""<?xml version="1.0"?><rss version="2.0"><channel><title>The Black Vault</title>
<link>https://ex.org/</link>
<item><title>AARO releases &amp; new files</title><link>https://ex.org/a1</link><guid>a1</guid>
<pubDate>Tue, 03 Nov 2026 10:00:00 GMT</pubDate>
<description>&lt;p&gt;First para.&lt;/p&gt;&lt;p&gt;Second &lt;b&gt;bold&lt;/b&gt;.&lt;/p&gt;</description></item>
<item><title>FOIA update</title><link>https://ex.org/a2</link><guid>a2</guid>
<pubDate>Mon, 02 Nov 2026 10:00:00 GMT</pubDate><description>Older item</description></item>
</channel></rss>"""
PAGE = b"""<html><head><link rel="alternate" type="application/rss+xml" title="Feed" href="/feed.xml">
</head><body>hi</body></html>"""


def _resp(url, body, status=200, headers=None):
    return SimpleNamespace(url=url, content=body, text=body.decode(), status_code=status,
                           headers=headers or {}, raise_for_status=lambda: None)


def test_to_text_and_links():
    from dixie import rss
    assert rss.to_text("<p>One</p><p>Two &amp; <b>three</b></p><script>x()</script>") == "One\nTwo & three"
    assert rss._feed_links(PAGE.decode(), "https://ex.org/blog/") == ["https://ex.org/feed.xml"]


def test_opml_roundtrip():
    from dixie import rss
    text = """<opml version="2.0"><body><outline text="UAP"><outline type="rss" text="Vault"
    xmlUrl="https://ex.org/feed.xml"/></outline><outline type="rss" text="Top" xmlUrl="https://top.org/rss"/>
    </body></opml>"""
    assert rss.read_opml(text) == [{"url": "https://ex.org/feed.xml", "title": "Vault", "folder": "UAP"},
                                   {"url": "https://top.org/rss", "title": "Top", "folder": ""}]


async def _no_score(repo, items, **kw):
    return 0


async def test_rss_cycle(dsn, monkeypatch, tmp_path):
    from dixie import news_intel, rss
    monkeypatch.setattr(news_intel, "score_items", _no_score)
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        body = {"v": RSS}
        calls = []

        async def fake_get(url, etag=None, modified=None):
            calls.append((url, etag))
            if url == "https://ex.org/blog/":
                return _resp(url, PAGE)
            if etag == "e2":
                return _resp(url, b"", 304)
            return _resp(url, body["v"], headers={"etag": "e1" if body["v"] == RSS else "e2"})
        monkeypatch.setattr(rss, "_get", fake_get)

        f = await rss.subscribe(repo, "https://ex.org/blog/", "UAP")      # a page that advertises its feed
        assert f["url"] == "https://ex.org/feed.xml" and f["title"] == "The Black Vault" and f["new"] == 2
        items = await rss.list_items(repo)
        assert [i["title"] for i in items] == ["AARO releases & new files", "FOIA update"]   # newest first
        assert items[0]["summary"] == "First para.\nSecond bold."
        res = await rss.refresh(repo)
        assert res["new"] == 0                                             # nothing new on the same feed
        body["v"] = RSS.replace(b"<item><title>FOIA", b"<item><title>New one</title><link>https://ex.org/a3"
                                                      b"</link><guid>a3</guid></item><item><title>FOIA")
        res = await rss.refresh(repo)
        assert res["new"] == 1 and res["by_feed"] == {"The Black Vault": 1}
        res = await rss.refresh(repo)                                      # ETag e2 -> 304, not parsed
        assert res["new"] == 0 and calls[-1][1] == "e2"
        feeds = await rss.list_feeds(repo)
        assert feeds[0]["unread"] == 3 and not rss.due(feeds[0])
        a1 = next(i for i in await rss.list_items(repo) if i["guid"] == "a1")
        await rss.mark(repo, [a1["id"]], read=True, starred=True)
        assert len(await rss.list_items(repo, unread_only=True)) == 2
        assert [i["guid"] for i in await rss.list_items(repo, starred=True)] == ["a1"]
        assert [i["guid"] for i in await rss.list_items(repo, query="FOIA")] == ["a2"]
        assert await rss.mark_all_read(repo, folder="UAP") == 2
        assert a1["image"] is None                                         # no picture in this feed
        pic = {**rss.parse_entries(__import__("feedparser").parse(IMAGE_FEED))[0], "guid": "pic"}
        [pid] = await rss._store(repo, f["id"], [pic])
        assert (await rss.get_item(repo, pid))["image"] == "https://img.test/thumb.jpg"

        saved = []

        async def fake_ingest(target, tags=None, created_by=None, collection_id=None):
            saved.append((target, tags, collection_id))
            return 77, 3, "AARO releases"
        monkeypatch.setattr(rag, "ingest_target", fake_ingest)
        assert await rss.save_item(repo, rag, a1["id"], "News clippings") == 77
        assert saved[0][0] == "https://ex.org/a1" and saved[0][1] == ["news", "uap"] and saved[0][2]
        assert await rss.save_item(repo, rag, a1["id"]) == 77 and len(saved) == 1   # saved once
        opml = await rss.export_opml(repo)
        assert rss.read_opml(opml) == [{"url": "https://ex.org/feed.xml", "title": "The Black Vault",
                                        "folder": "UAP"}]

        from dixie.tools import REGISTRY
        out = await REGISTRY["news_search"].handler(ctx, query="AARO")
        assert "AARO releases & new files" in out and "library doc 77" in out
        assert await rss.unsubscribe(repo, f["id"]) and await rss.list_items(repo) == []
    finally:
        await db.close()


async def test_news_tab(dsn, monkeypatch):
    from dixie import news_intel, rss
    monkeypatch.setattr(news_intel, "score_items", _no_score)
    from dixie.app import DixieApp
    from dixie.widgets.newspane import NewsPane

    async def fake_get(url, etag=None, modified=None):
        return _resp(url, RSS, headers={"etag": "e1"})
    monkeypatch.setattr(rss, "_get", fake_get)
    app = DixieApp(dsn=dsn)
    async with app.run_test(size=(160, 48)) as pilot:
        await pilot.pause()
        await rss.subscribe(app.repo, "https://ex.org/feed.xml", "UAP")
        app.action_show_tab("news")
        await pilot.pause(0.5)
        pane = app.query_one(NewsPane)
        await pane.reload()
        await pilot.pause()
        assert pane.view == ("relevant",) and len(pane.items) == 2      # unscored items stay visible
        pane.query_one("#news-items").focus()
        await pilot.press("enter")                     # open: marks read, shows the text
        await pilot.pause(0.3)
        assert pane.current and "First para." in rss.item_text(pane.current)
        assert pane.current["read"]
        await pilot.press("s")
        await pilot.pause(0.3)
        assert (await rss.list_items(app.repo, starred=True))
        await pilot.press("u")
        await pilot.pause(0.3)


IMAGE_FEED = b"""<?xml version="1.0"?><rss version="2.0" xmlns:media="http://search.yahoo.com/mrss/"
 xmlns:content="http://purl.org/rss/1.0/modules/content/"><channel><title>T</title>
<item><title>thumb</title><guid>t1</guid><media:thumbnail url="https://img.test/thumb.jpg" width="150"/>
<media:content url="https://img.test/big.jpg" medium="image"/><description>&lt;img src="https://img.test/inline.jpg"&gt;</description></item>
<item><title>content</title><guid>t2</guid><media:content url="https://vid.test/v.mp4" medium="video"/>
<media:content url="https://img.test/big2.jpg" type="image/jpeg"/></item>
<item><title>group</title><guid>t3</guid><media:group><media:thumbnail url="https://img.test/g.jpg"/></media:group></item>
<item><title>enclosure</title><guid>t4</guid><enclosure url="https://cdn.test/pod.mp3" type="audio/mpeg" length="1"/>
<enclosure url="https://cdn.test/e.png" type="image/png" length="1"/></item>
<item><title>inline</title><guid>t5</guid><description>&lt;p&gt;x&lt;/p&gt;</description>
<content:encoded><![CDATA[<p>hi <img class="a" src='//img.test/c.jpg?a=1&amp;b=2' alt=x></p>]]></content:encoded></item>
<item><title>relative only</title><guid>t6</guid><description>&lt;img src="/local.png"&gt;</description></item>
<item><title>none</title><guid>t7</guid><description>plain</description></item>
</channel></rss>"""


def test_item_images():
    """The same feed and expectations as TestParseImages in internal/news/news_test.go."""
    import feedparser

    from dixie import rss
    items = rss.parse_entries(feedparser.parse(IMAGE_FEED))
    assert [i["image"] for i in items] == [
        "https://img.test/thumb.jpg", "https://img.test/big2.jpg", "https://img.test/g.jpg", "https://cdn.test/e.png",
        "https://img.test/c.jpg?a=1&b=2", None, None]
    assert items[0]["summary"] == "" and items[4]["content"] == "hi"
    assert rss.parse_entries(feedparser.parse(RSS))[0]["image"] is None
