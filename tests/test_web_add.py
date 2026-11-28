"""Web pages for adding documents (/add) and managing news feeds (/news): token, origin, size and type checks,
de-duplication, the import queue, feed subscribe/edit/remove/refresh and OPML."""
import asyncio
import hashlib

import httpx

from tests.test_analysis import _setup
from tests.test_rss import PAGE as FEED_PAGE
from tests.test_rss import RSS, _resp

PORT = 8798
BASE = f"http://127.0.0.1:{PORT}"
ORIGIN = {"Origin": BASE}
PDF = b"%PDF-1.4\n1 0 obj << /Type /Catalog >> endobj\ntrailer << /Root 1 0 R >>\n%%EOF\n" + b"x" * 5000


def test_sniff_and_names():
    from dixie.web_add import sniff, stored_name
    assert sniff(PDF, "report.pdf") == (".pdf", "")
    assert sniff(PDF, "no-extension")[0] == ".pdf"
    assert sniff(b"PK\x03\x04" + b"\x00" * 26 + b"mimetypeapplication/epub+zip", "b.epub")[0] == ".epub"
    assert sniff(b"PK\x03\x04rest", "x.zip")[0] is None
    assert sniff(b"PK\x03\x04rest", "memo.docx")[0] == ".docx"
    assert sniff(b"\x89PNG\r\n\x1a\nxxxx", "pic")[0] == ".png"
    assert sniff(b"hello world", "notes.txt") == (".txt", "")
    assert sniff(b"MZ\x90\x00 an exe", "evil.pdf")[1] == "says .pdf but is not a PDF"
    assert sniff(b"bin\x00ary", "x.txt")[0] is None
    assert sniff(b"#!/bin/sh\nrm -rf /", "run.sh")[0] is None
    assert stored_name("../../etc/passwd", ".pdf") == "passwd.pdf"
    assert stored_name("C:\\Users\\me\\Report 1.PDF", ".pdf") == "Report 1.PDF"


def test_public_url():
    from dixie.web_news import public_url
    assert "only http" in public_url("ftp://example.org/feed")
    assert "only http" in public_url("javascript:alert(1)")
    assert "local address" in public_url("http://127.0.0.1:5433/")
    assert "local address" in public_url("http://169.254.169.254/latest/meta-data")


async def test_add_and_news_pages(dsn, monkeypatch, tmp_path):
    from dixie import importer, news_intel, rss
    from dixie import web_add as wa
    from dixie import web_news as wn
    from dixie.importer import FileResult
    from dixie.profile import Profile
    from dixie.webui import WebUI

    async def no_triage(repo, ids, score=True, progress=None):
        return {"scored": 0, "linked": 0, "hits": []}
    monkeypatch.setattr(news_intel, "process_items", no_triage)
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    imported = []

    async def fake_import(repo_, rag_, root, workspace, opts=None, progress=None, stop=None):
        """Stands in for OCR and embedding: records the call and makes a document row."""
        from pathlib import Path
        p = Path(root)
        imported.append((p.name, opts.collection, opts.tags, p.read_bytes()[:5]))
        coll = await repo_.ensure_collection(opts.collection) if opts.collection else None
        sha = hashlib.sha256(p.read_bytes()).hexdigest()
        doc = await repo_.create_document(p.name, f"file:{sha}", opts.tags, "web upload", kind="pdf",
                                          meta={"sha256": sha, "original_path": str(p)},
                                          collection_id=coll.id if coll else None)
        return [FileResult(str(p), "imported", doc_id=doc, title=p.name)]
    monkeypatch.setattr(importer, "import_drop", fake_import)
    monkeypatch.setattr(wa, "MAX_MB", 1)

    async def fake_get(url, etag=None, modified=None):
        return _resp(url, FEED_PAGE if url.endswith("/blog/") else RSS)
    monkeypatch.setattr(rss, "_get", fake_get)
    monkeypatch.setattr(wn, "public_url", lambda url: None if url.startswith("https://ex.org") else "refused")

    w = WebUI(dsn, "tok", port=PORT, profile=Profile(workspace=tmp_path))
    w.start()
    try:
        async with httpx.AsyncClient(base_url=BASE, timeout=30) as h:
            t = {"t": "tok"}
            up = lambda name, data, **kw: h.post("/add/upload", params={**t, "name": name, **kw}, content=data,
                                                 headers={**ORIGIN, "Content-Type": "application/octet-stream"})
            # pages: token, links
            assert (await h.get("/add")).status_code == 403 and (await h.get("/news")).status_code == 403
            page = await h.get("/add", params=t)
            assert page.status_code == 200 and "Drop files here" in page.text and "1 MB" in page.text
            assert "/add?t=tok" in (await h.get("/", params=t)).text and "/news?t=tok" in (await h.get("/", params=t)).text
            assert "/add?t=tok" in (await h.get("/library", params=t)).text
            # upload: token, origin, size, type
            assert (await h.post("/add/upload", params={"name": "a.pdf"}, content=PDF, headers=ORIGIN)).status_code == 403
            assert (await h.post("/add/upload", params={**t, "name": "a.pdf"}, content=PDF)).status_code == 403
            assert (await h.post("/add/upload", params={**t, "name": "a.pdf"}, content=PDF,
                                 headers={"Origin": "http://evil.example"})).status_code == 403
            big = await up("big.pdf", b"%PDF-" + b"0" * (1024 * 1024 + 10))
            assert big.status_code == 413 and "limit is 1 MB" in big.json()["error"]
            fake = await up("evil.pdf", b"MZ\x90\x00" + b"\x00" * 100)
            assert fake.status_code == 415 and "not a PDF" in fake.json()["error"]
            assert (await up("x.zip", b"PK\x03\x04" + b"\x00" * 100)).status_code == 415
            assert (await up("a.pdf", PDF, process="1")).status_code == 400     # processing needs a collection
            assert not list((tmp_path / "uploads" / "web").glob("*"))           # nothing left behind
            # a good file: queued, imported in the background, status shows the document
            r = await up("../../Report 1.pdf", PDF, collection="Web drops", tags="hearings #2023")
            assert r.status_code == 200, r.text
            j = r.json()
            assert j["status"] == "queued" and "path" not in j
            for _ in range(50):
                s = (await h.get("/add/status", params={**t, "ids": str(j["id"])})).json()["jobs"][0]
                if s["status"] in ("done", "failed"):
                    break
                await asyncio.sleep(0.1)
            assert s["status"] == "done" and s["doc_id"], s
            assert imported == [("Report 1.pdf", "Web drops", ["hearings", "2023"], b"%PDF-")]
            assert (tmp_path / "uploads" / "web" / "Report 1.pdf").exists()
            # the same bytes again: a duplicate at once, no second import
            again = (await up("copy.pdf", PDF)).json()
            assert again["status"] == "duplicate" and again["doc_id"] == s["doc_id"] and len(imported) == 1

            # feeds
            J = {**ORIGIN, "Content-Type": "application/json"}
            assert (await h.post("/news/add", params=t, json={"url": "https://ex.org/blog/"})).status_code == 403
            refused = await h.post("/news/add", params=t, json={"url": "http://127.0.0.1/feed"}, headers=J)
            assert refused.status_code == 400 and refused.json()["error"] == "refused"
            added = (await h.post("/news/add", params=t, headers=J,
                                  json={"url": "https://ex.org/blog/", "folder": "UAP", "every_minutes": 2})).json()
            assert added["found_at"] == "https://ex.org/feed.xml" and added["new"] == 2
            fid = added["feed"]["id"]
            assert added["feed"]["every_minutes"] == 5                          # the minimum
            feeds = (await h.get("/news/feeds", params=t)).json()
            assert [f["title"] for f in feeds] == ["The Black Vault"] and feeds[0]["items"] == 2
            items = (await h.get("/news/items", params={**t, "feed": fid})).json()
            assert {i["title"] for i in items["items"]} == {"AARO releases & new files", "FOIA update"}
            assert items["counts"] == {"sightings": 0, "relevant": 2, "all": 2, "starred": 0, "unread": 2} and not items["more"]
            page1 = (await h.get("/news/items", params={**t, "view": "relevant", "limit": 1})).json()
            page2 = (await h.get("/news/items", params={**t, "view": "relevant", "limit": 1, "offset": 1})).json()
            assert page1["more"] and not page2["more"] and page1["items"][0]["id"] != page2["items"][0]["id"]
            assert (await h.get("/news/items", params={**t, "view": "sightings"})).json()["items"] == []
            # the reader: search, star and read flags (POSTs need the origin), the full item, mark all read
            first = items["items"][0]
            assert "image" in first and "summary" in first and first["starred"] is False and first["read"] is False
            found = (await h.get("/news/items", params={**t, "view": "all", "q": "aaro files"})).json()
            assert [i["title"] for i in found["items"]] == ["AARO releases & new files"] and found["counts"]["all"] == 1
            assert (await h.get("/news/items", params={**t, "view": "all", "q": "100%_"})).json()["items"] == []
            aaro = found["items"][0]["id"]
            assert (await h.post(f"/news/item/{aaro}", params=t, json={"starred": True})).status_code == 403
            assert (await h.post(f"/news/item/{aaro}", params=t, headers=J, json={})).status_code == 400
            assert (await h.post("/news/item/999999", params=t, headers=J, json={"read": True})).status_code == 404
            st = (await h.post(f"/news/item/{aaro}", params=t, headers=J, json={"starred": True})).json()
            assert st == {"ok": True, "id": aaro, "read": False, "starred": True}
            starred = (await h.get("/news/items", params={**t, "view": "starred"})).json()
            assert [i["id"] for i in starred["items"]] == [aaro] and starred["counts"]["starred"] == 1
            rd = (await h.post(f"/news/item/{aaro}", params=t, headers=J, json={"read": True})).json()
            assert rd["read"] and rd["starred"]
            unread = (await h.get("/news/items", params={**t, "view": "unread"})).json()
            assert aaro not in [i["id"] for i in unread["items"]] and unread["counts"]["unread"] == 1
            full = (await h.get(f"/news/item/{aaro}", params=t)).json()
            assert full["summary"] == "First para.\nSecond bold." and "content" in full and full["feed_title"] == "The Black Vault"
            assert (await h.get("/news/item/999999", params=t)).status_code == 404
            assert (await h.get(f"/news/item/{aaro}")).status_code == 403
            assert (await h.post("/news/read-all", params=t, json={"view": "all"})).status_code == 403
            ra = (await h.post("/news/read-all", params=t, headers=J, json={"view": "all", "feed": fid, "q": "foia"})).json()
            assert ra == {"ok": True, "marked": 1}
            assert (await h.get("/news/items", params={**t, "view": "unread"})).json()["counts"]["unread"] == 0
            await h.post(f"/news/item/{aaro}", params=t, headers=J, json={"read": False, "starred": False})
            news = (await h.get("/news", params=t)).text
            assert 'data-tab="read"' in news and 'data-tab="feeds"' in news and "Reported sightings" in news
            assert 'data-layout="cards"' in news and 'data-view="starred"' in news and 'id="rd"' in news
            page = await h.get("/news", params=t)
            assert "img-src 'self' data: https:" in page.headers["content-security-policy"]   # publishers' pictures
            assert news.index('id="p-read"') < news.index('id="addf"')       # the news comes before feed management
            ed = await h.post(f"/news/feed/{fid}", params=t, headers=J, json={"folder": "Gov", "enabled": False})
            assert ed.status_code == 200 and ed.json()["feed"]["folder"] == "Gov" and not ed.json()["feed"]["enabled"]
            assert (await h.post("/news/feed/99999", params=t, headers=J, json={"folder": "x"})).status_code == 404
            ref = (await h.post("/news/refresh", params=t, headers=J, json={"ids": [fid]})).json()
            assert "new" in ref and ref["new"] == 0
            opml = await h.get("/news/opml", params=t)
            assert opml.status_code == 200 and "https://ex.org/feed.xml" in opml.text and "attachment" in opml.headers["content-disposition"]
            assert (await h.post(f"/news/feed/{fid}/remove", params=t, json={})).status_code == 403
            assert (await h.post(f"/news/feed/{fid}/remove", params=t, headers=J, json={})).json()["removed"]
            assert (await h.get("/news/feeds", params=t)).json() == []
            # OPML import brings it back; local addresses inside the file are refused
            body = opml.text.replace("</body>", '<outline type="rss" text="x" xmlUrl="http://127.0.0.1/x"/></body>')
            imp = (await h.post("/news/opml", params=t, content=body.encode(),
                                headers={**ORIGIN, "Content-Type": "application/octet-stream"})).json()
            assert imp["subscribed"] == 1 and imp["total"] == 2 and imp["failed"][0][1] == "refused"
            too_big = await h.post("/news/opml", params=t, content=b"x" * (2 * 1024 * 1024 + 1),
                                   headers={**ORIGIN, "Content-Type": "application/octet-stream"})
            assert too_big.status_code == 413
    finally:
        w.stop()
        await db.close()
