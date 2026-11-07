"""HTML books: index page + chapter pages, from a folder (offline archive layout) or politely over HTTP."""
from pathlib import Path

import httpx
import pytest

from dixie import webbooks as wb

NAV = '<a href="../index.htm">Index</a> <a href="kyb02.htm">Next</a>'


def make_site(root: Path) -> Path:
    eso = root / "eso"
    for slug, title, author, chapters in (
            ("kyb", "The Kybalion", "Three Initiates", ["The Hermetic Philosophy", "The Seven Principles"]),
            ("tarot", "The Pictorial Key to the Tarot", "A. E. Waite", ["The Veil and its Symbols"])):
        d = eso / slug
        d.mkdir(parents=True)
        links = "".join(f'<li><a href="{slug}{i:02d}.htm">{t}</a></li>' for i, t in enumerate(chapters, 1))
        (d / "index.htm").write_text(f"<html><head><title>{title} Index</title></head><body><h1>{title}</h1>"
                                     f"<h3>by {author}</h3><p>[1908]</p>{NAV}<ul>{links}</ul>"
                                     '<a href="https://example.com/buy">Buy this book</a></body></html>')
        for i, t in enumerate(chapters, 1):
            (d / f"{slug}{i:02d}.htm").write_text(
                f"<html><body>{NAV}<h2>{t}</h2><p>{t} is explained at length in this chapter, which has "
                f"plenty of words to count as text.</p><p>Second paragraph of {t}.</p></body></html>")
    (eso / "index.htm").write_text('<html><body><h1>Esoteric</h1><a href="kyb/index.htm">The Kybalion</a>'
                                   '<a href="tarot/index.htm">Tarot</a><a href="../index.htm">Home</a></body></html>')
    return eso


def test_link_discovery(tmp_path):
    eso = make_site(tmp_path)
    idx = (eso / "kyb" / "index.htm").as_uri()
    links = wb.chapter_links((eso / "kyb" / "index.htm").read_text(), idx)
    assert [Path(u).name for u in links] == ["kyb01.htm", "kyb02.htm"]      # nav and offsite links dropped
    books = wb.book_links((eso / "index.htm").read_text(), (eso / "index.htm").as_uri())
    assert [u.split("/eso/")[1] for u in books] == ["kyb/index.htm", "tarot/index.htm"]


async def test_book_from_folder(tmp_path):
    eso = make_site(tmp_path)
    async with wb.Fetcher() as f:
        src = await wb.book_from_index(f, wb.as_url(str(eso / "kyb")))
    assert src.title == "The Kybalion" and src.author == "Three Initiates" and src.published == "1908"
    assert [p.label for p in src.pages] == ["The Hermetic Philosophy", "The Seven Principles"]
    assert src.kind == "book" and "Second paragraph" in src.pages[1].text


async def test_import_section_into_collection(dsn, monkeypatch, tmp_path):
    from dixie.db import Database
    from dixie.rag import RAG
    from dixie.repo import Repo
    from tests.test_collections import fake_embedder
    fake_embedder(monkeypatch)
    eso = make_site(tmp_path)
    db = Database(dsn)
    await db.connect()
    try:
        repo = Repo(db)
        await repo.seed_defaults()
        rag = RAG(repo, tmp_path / "ws")
        res = await wb.import_html_books(repo, rag, tmp_path / "ws", str(eso / "index.htm"), "Sacred Texts",
                                         section=True)
        assert [t for _, t, _ in res["imported"]] == ["The Kybalion", "The Pictorial Key to the Tarot"]
        c = await repo.get_collection("Sacred Texts")
        assert c.kind == "books" and c.documents == 2 and c.pages == 3
        doc = next(d for d in await repo.list_documents(collection_id=c.id) if d.title == "The Kybalion")
        assert doc.citation == "Three Initiates, The Kybalion (1908)"
        again = await wb.import_html_books(repo, rag, tmp_path / "ws", str(eso / "index.htm"), "Sacred Texts",
                                           section=True)
        assert len(again["skipped"]) == 2 and not again["imported"]
    finally:
        await db.close()


async def test_http_obeys_robots_caches_and_stops_when_blocked(monkeypatch, tmp_path):
    pages = {"/robots.txt": "User-agent: *\nDisallow: /secret/\nCrawl-delay: 0",
             "/b/index.htm": '<title>Book</title><a href="c1.htm">One</a><a href="c2.htm">Two</a>',
             "/b/c1.htm": "<h2>One</h2><p>" + "words " * 20 + "</p>",
             "/b/c2.htm": "<h2>Two</h2><p>" + "words " * 20 + "</p>"}
    hits = []

    def handler(req: httpx.Request):
        hits.append(req.url.path)
        if req.url.host == "blocked.test":
            return httpx.Response(403, text="Sorry, you have been blocked")
        return httpx.Response(200, text=pages.get(req.url.path, "<p>nope</p>"))
    real = httpx.AsyncClient
    monkeypatch.setattr(httpx, "AsyncClient", lambda **kw: real(transport=httpx.MockTransport(handler), **kw))
    async with wb.Fetcher(tmp_path / "cache", delay=0) as f:
        src = await wb.book_from_index(f, "https://ok.test/b/index.htm")
        assert [p.label for p in src.pages] == ["One", "Two"]
        with pytest.raises(wb.Blocked, match="robots.txt disallows"):
            await f.get("https://ok.test/secret/x.htm")
    n = len(hits)
    async with wb.Fetcher(tmp_path / "cache", delay=0) as f:
        await wb.book_from_index(f, "https://ok.test/b/index.htm")
    assert len(hits) == n                                    # second run served from the cache
    async with wb.Fetcher(tmp_path / "cache2", delay=0) as f:
        with pytest.raises(wb.Blocked, match="refuse"):
            await f.get("https://blocked.test/b/index.htm")
