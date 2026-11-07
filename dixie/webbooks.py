"""Books published as HTML: an index page linking one page per chapter (sacred-texts.com, Gutenberg-style
mirrors, the Internet Sacred Text Archive offline edition, wget mirrors, saved browser copies).

book_from_index() reads an index page, follows its chapter links in order and returns one Source with a
page per chapter. Works on a local folder (index.htm + chapter files) or over HTTP. Over HTTP it obeys
robots.txt, waits between requests, caches pages on disk so a re-run fetches nothing twice, and stops
with a clear message when the site refuses (403/429). It does not try to get around a block.
"""
from __future__ import annotations

import asyncio
import hashlib
import re
from collections.abc import Awaitable, Callable
from pathlib import Path
from urllib.parse import unquote, urljoin, urlparse

from .sources import Page, Source, _html_to_text

UA = "Mozilla/5.0 (X11; Linux x86_64) dixie-flatline/0.1 (personal research)"
INDEX_NAMES = ("index.htm", "index.html", "index.shtml", "toc.htm", "toc.html", "contents.htm", "contents.html")
_HREF = re.compile(r"""<a\b[^>]*?href\s*=\s*["']([^"'#]+)(?:#[^"']*)?["'][^>]*>(.*?)</a>""", re.I | re.S)
NAV_WORDS = re.compile(r"^\s*(next|previous|prev|index|contents|home|back|up|top|start|search|buy|donate)\b", re.I)

Progress = Callable[[str], Awaitable[None]] | None


class Blocked(RuntimeError):
    """The site refused us (robots.txt, 403, 429). Not retried."""


def _is_page(url: str) -> bool:
    path = urlparse(url).path.lower()
    return path.endswith((".htm", ".html", ".shtml", ".xhtml")) or path.endswith("/") or "." not in path.rsplit("/", 1)[-1]


def chapter_links(html: str, base: str) -> list[str]:
    """Links from an index page to its chapters: same folder (or below), pages only, in order, no nav."""
    base_dir = base.rsplit("/", 1)[0] + "/"
    out = []
    for href, label in _HREF.findall(html):
        url = urljoin(base, href.strip())
        text = re.sub(r"<[^>]+>", "", label).strip()
        if url.split("#")[0] == base.split("#")[0] or not url.startswith(base_dir) or not _is_page(url):
            continue
        if NAV_WORDS.match(text) and len(text) < 20:
            continue
        if Path(urlparse(url).path).name.lower() in INDEX_NAMES and url.rsplit("/", 2)[-2] != base.rsplit("/", 2)[-2]:
            continue                                        # a sub-book's index, not a chapter
        if url not in out:
            out.append(url)
    return out


def book_links(html: str, base: str) -> list[str]:
    """Links from a section page to book index pages one folder down (e.g. /eso/kyb/index.htm)."""
    base_dir = base.rsplit("/", 1)[0] + "/"
    out = []
    for href, _ in _HREF.findall(html):
        url = urljoin(base, href.strip()).split("#")[0]
        rest = url[len(base_dir):] if url.startswith(base_dir) else ""
        parts = [p for p in rest.split("/") if p]
        if len(parts) == 2 and parts[1].lower() in INDEX_NAMES and url not in out:
            out.append(url)
        elif len(parts) == 1 and rest.endswith("/") and url not in out:
            out.append(url)
    return out


def _title(html: str) -> str | None:
    for rx in (r"<title[^>]*>(.*?)</title>", r"<h1[^>]*>(.*?)</h1>", r"<h2[^>]*>(.*?)</h2>"):
        m = re.search(rx, html, re.I | re.S)
        if m:
            t = " ".join(re.sub(r"<[^>]+>", " ", m.group(1)).split())
            t = re.sub(r"\s*(\||:|-)\s*(Index|Sacred Texts|Internet Sacred Text Archive)\b.*$", "", t, flags=re.I)
            t = re.sub(r"\s+(Index|Table of Contents|Contents)$", "", t, flags=re.I)
            if t:
                return t
    return None


def _author(html: str) -> str | None:
    text = " ".join(re.sub(r"<[^>]+>", " ", html[:20000]).split())
    m = re.search(r"\bby\s+([A-Z][\w.'-]+(?:\s+(?:[A-Z][\w.'-]+|de|van|von|of)){0,4})", text)
    return m.group(1).strip(" .,") if m else None


def _year(html: str) -> str | None:
    text = re.sub(r"<[^>]+>", " ", html[:20000])
    m = re.search(r"\[(1[5-9]\d\d|20\d\d)\]|\b(1[5-9]\d\d)\b", text)
    return (m.group(1) or m.group(2)) if m else None


class Fetcher:
    """Pages from a local folder (file paths or file:// URLs) or politely over HTTP with a disk cache."""

    def __init__(self, cache_dir: Path | None = None, delay: float = 1.5, max_pages: int = 2000) -> None:
        self.cache_dir = cache_dir
        self.delay = delay
        self.max_pages = max_pages
        self.fetched = 0
        self._client = None
        self._robots: dict[str, object] = {}

    async def __aenter__(self):
        return self

    async def __aexit__(self, *exc):
        if self._client:
            await self._client.aclose()

    async def _allowed(self, url: str) -> bool:
        from urllib.robotparser import RobotFileParser
        host = f"{urlparse(url).scheme}://{urlparse(url).netloc}"
        if host not in self._robots:
            rp = RobotFileParser()
            try:
                r = await self._client.get(host + "/robots.txt")
                rp.parse(r.text.splitlines() if r.status_code == 200 else [])
                if r.status_code in (401, 403):
                    raise Blocked(f"{host} refuses requests from this machine (HTTP {r.status_code} on robots.txt)")
            except Blocked:
                raise
            except Exception:
                rp.parse([])
            self._robots[host] = rp
            delay = rp.crawl_delay(UA) or rp.crawl_delay("*")
            if delay:
                self.delay = max(self.delay, float(delay))
        return self._robots[host].can_fetch(UA, url)     # type: ignore[union-attr]

    async def get(self, url: str) -> str:
        if url.startswith("file://") or not url.startswith(("http://", "https://")):
            path = Path(unquote(urlparse(url).path) if url.startswith("file://") else url)
            return path.read_bytes().decode("utf-8", errors="replace")
        cached = None
        if self.cache_dir:
            cached = self.cache_dir / (hashlib.sha1(url.encode()).hexdigest()[:20] + ".html")
            if cached.exists():
                return cached.read_text(errors="replace")
        import httpx
        if self._client is None:
            self._client = httpx.AsyncClient(timeout=40, follow_redirects=True, headers={"User-Agent": UA})
        if not await self._allowed(url):
            raise Blocked(f"robots.txt disallows {url}")
        if self.fetched >= self.max_pages:
            raise Blocked(f"page limit reached ({self.max_pages}); raise --max-pages to continue")
        if self.fetched:
            await asyncio.sleep(self.delay)
        r = await self._client.get(url)
        self.fetched += 1
        if r.status_code in (401, 403, 429) or "cf-mitigated" in r.headers or "Sorry, you have been blocked" in r.text[:4000]:
            raise Blocked(f"{urlparse(url).netloc} refused the request (HTTP {r.status_code}). The site is blocking "
                          "this machine; use a local copy (offline edition or pages saved from your browser).")
        r.raise_for_status()
        if cached:
            cached.parent.mkdir(parents=True, exist_ok=True)
            cached.write_text(r.text)
        return r.text


def as_url(target: str) -> str:
    """A local folder or file becomes a file:// URL of its index page."""
    if target.startswith(("http://", "https://", "file://")):
        return target
    p = Path(target).expanduser().resolve()
    if p.is_dir():
        idx = next((p / n for n in INDEX_NAMES if (p / n).exists()), None)
        if idx is None:
            raise FileNotFoundError(f"no index.htm(l) in {p}")
        p = idx
    return p.as_uri()


async def book_from_index(fetch: Fetcher, index_url: str, progress: Progress = None) -> Source:
    index = await fetch.get(index_url)
    links = chapter_links(index, index_url)
    title = _title(index) or Path(urlparse(index_url).path).parent.name
    pages: list[Page] = []
    _, intro = _html_to_text(index)
    if len(intro) > 400 and not links:
        pages.append(Page("index", intro))
    for i, url in enumerate(links, 1):
        try:
            html = await fetch.get(url)
        except Blocked:
            raise
        except Exception as exc:
            pages.append(Page(f"missing {i}", f"(could not read {url}: {type(exc).__name__})"))
            continue
        heading, text = _html_to_text(html)
        if len(text) < 30:
            continue
        label = (heading or _title(html) or f"ch. {i}")[:80]
        if any(p.label == label for p in pages):
            label = f"{label} ({i})"
        pages.append(Page(label, text))
        if progress and i % 10 == 0:
            await progress(f"{title}: {i}/{len(links)} chapters")
    if not pages:
        raise ValueError(f"no chapter text found under {index_url}")
    is_web = index_url.startswith("http")
    return Source(title=title, kind="book", pages=pages, author=_author(index), published=_year(index),
                  url=index_url if is_web else None, path=None if is_web else unquote(urlparse(index_url).path),
                  meta={"chapters": len(pages), "format": "html", "index": index_url, "site": urlparse(index_url).netloc})


async def section_books(fetch: Fetcher, section_url: str) -> list[str]:
    return book_links(await fetch.get(section_url), section_url)


async def import_html_books(repo, rag, workspace: Path, target: str, collection: str | None = None,
                            section: bool = False, max_books: int = 500, delay: float = 1.5, max_pages: int = 2000,
                            tags: list[str] | None = None, progress: Progress = None,
                            stop: Callable[[], bool] | None = None) -> dict:
    """Import one HTML book (index page or folder) or, with section=True, every book a section page links
    to. Books already imported from the same index are skipped. Returns counts and errors."""
    async def say(m: str) -> None:
        if progress:
            await progress(m)
    coll = await repo.ensure_collection(collection, "books", source_url=target if target.startswith("http") else None) \
        if collection else None
    url = as_url(target)
    cache = workspace / "collections" / (coll.slug if coll else "web-books") / ".html-cache"
    done, skipped, errors = [], [], []
    async with Fetcher(cache, delay, max_pages) as fetch:
        try:
            indexes = await section_books(fetch, url) if section else [url]
        except Blocked as exc:
            return {"imported": [], "skipped": [], "errors": [str(exc)], "blocked": True}
        indexes = indexes[:max_books]
        await say(f"{len(indexes)} book(s) to read")
        for n, idx in enumerate(indexes, 1):
            if stop and stop():
                break
            key = f"htmlbook:{idx}"
            if await repo.get_document_by_source(key):
                skipped.append(idx)
                continue
            try:
                src = await book_from_index(fetch, idx, progress)
            except Blocked as exc:
                errors.append(str(exc))
                await say(str(exc))
                return {"imported": done, "skipped": skipped, "errors": errors, "blocked": True}
            except Exception as exc:
                errors.append(f"{idx}: {type(exc).__name__}: {exc}")
                continue
            doc_id, chunks = await rag.ingest_source(src, key, tags or [], "import", coll.id if coll else None)
            done.append((doc_id, src.title, len(src.pages)))
            await say(f"[{n}/{len(indexes)}] {src.title}: {len(src.pages)} chapters as doc {doc_id}")
    return {"imported": done, "skipped": skipped, "errors": errors, "blocked": False}
