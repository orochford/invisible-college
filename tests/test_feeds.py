"""Feeds: baseline, new links only, remembered links, the due schedule and the single-checker lock."""
from datetime import datetime, timedelta, timezone

from tests.test_analysis import _setup


async def test_feed_check_cycle(dsn, monkeypatch, tmp_path):
    import dixie.fetcher as fetcher
    from dixie import feeds
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        page = ["https://ex.gov/ufo/release_1.zip", "https://ex.gov/ufo/release_2.zip"]
        downloads = []

        async def fake_listing(url, into, types=None, max_mb=2048, follow=None, max_pages=20, progress=None,
                               dry_run=False, match=None, keep_zips=False):
            import re
            links = [u for u in page if not match or re.search(match, u)]
            if dry_run:
                return {"links": links, "pages": [url], "downloaded": [], "skipped": [], "failed": []}
            downloads.extend(links)
            return {"links": links, "pages": [url], "downloaded": links, "skipped": [], "failed": []}

        processed = []

        async def fake_process(repo_, rag_, ws, collection, folder, say):
            processed.append(collection)
            return 1, ["1 sighting(s)"]

        monkeypatch.setattr(fetcher, "fetch_listing", fake_listing)
        monkeypatch.setattr(feeds, "process_collection", fake_process)
        await feeds.add_feed(repo, "pursue", "https://ex.gov/ufo/", "PURSUE releases", r"\.zip$", None, 24)
        res = await feeds.check(repo, rag, tmp_path, ["pursue"], baseline=True)
        assert res[0]["baseline"] == 2 and downloads == []                 # baseline downloads nothing
        page.append("https://ex.gov/ufo/release_3.zip")
        res = await feeds.check(repo, rag, tmp_path, ["pursue"])
        assert res[0]["new"] == 1 and downloads == ["https://ex.gov/ufo/release_3.zip"]   # only the new link
        assert processed == ["PURSUE releases"] and "1 document(s) imported" in res[0]["report"]
        res = await feeds.check(repo, rag, tmp_path, ["pursue"])
        assert res[0]["new"] == 0 and "nothing new" in res[0]["report"]
        f = (await feeds.list_feeds(repo))[0]
        assert f["seen"] == 3 and not feeds.due(f)
        assert feeds.due(f, datetime.now(timezone.utc) + timedelta(hours=25))
        assert await feeds.check(repo, rag, tmp_path, only_due=True) == []    # not due yet: nothing checked
        async with db.acquire() as c:                                          # another checker holds the lock
            await c.execute("SELECT pg_advisory_lock($1)", feeds.LOCK_KEY)
            said = []

            async def keep(m):
                said.append(m)
            assert await feeds.check(repo, rag, tmp_path, ["pursue"], progress=keep) == []
            assert "another feed check is running" in said[0]
            await c.execute("SELECT pg_advisory_unlock($1)", feeds.LOCK_KEY)
        assert "pursue" in feeds.describe(await feeds.list_feeds(repo))
    finally:
        await db.close()


async def test_direct_file_url_is_saved(tmp_path):
    """A URL that is a file (Gutenberg's .txt.utf-8) is downloaded as one file with an importable name."""
    from types import SimpleNamespace
    from dixie.fetcher import _direct_file
    r = SimpleNamespace(url="https://www.gutenberg.org/cache/epub/17346/pg17346.txt.utf-8",
                        content=b"The Report on Unidentified Flying Objects")
    said = []

    async def say(m):
        said.append(m)
    res = await _direct_file(r, "https://www.gutenberg.org/ebooks/17346.txt.utf-8", tmp_path, "text/plain", 100,
                             False, say)
    assert res["downloaded"] == [str(tmp_path / "pg17346.txt")] and "a file, not a page" in said[0]
    again = await _direct_file(r, "u", tmp_path, "text/plain", 100, False, say)
    assert again["skipped"][0][1] == "already downloaded"


async def test_export(dsn, monkeypatch, tmp_path):
    import gzip
    import json
    import sqlite3
    from dixie.export import export_all
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        doc, _ = await rag.ingest_text_id("memo", "memo://x", "A light over Lyon.")
        async with db.acquire() as c:
            await c.execute("INSERT INTO sightings(document_id,page_idx,date,year,location,country,sensors,summary,"
                            "quote,quote_located,model) VALUES($1,0,'1979-03-12',1979,'Lyon','France',"
                            "ARRAY['visual','radar'],'light','',true,'t')", doc)
        res = await export_all(repo, dsn, tmp_path, tmp_path / "out", dump=False)
        out = tmp_path / "out"
        assert res["tables"]["sightings"] == 1 and (out / "README.md").exists()
        assert "Lyon" in gzip.open(out / "csv" / "sightings.csv.gz", "rt").read()
        assert "embedding" not in json.loads((out / "schema.json").read_text()).get("chunks", {}).get("columns", {})
        lite = sqlite3.connect(out / "library.sqlite")
        assert lite.execute("SELECT location, sensors, quote_located FROM sightings").fetchone() == \
            ("Lyon", "{visual,radar}", 1)
        assert lite.execute("SELECT count(*) FROM doc_pages").fetchone()[0] >= 1
        assert "messages" not in res["tables"]                     # chat only with chat=True
    finally:
        await db.close()
