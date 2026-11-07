"""Turn PDFs, EPUBs, web pages and text files into titled pages with metadata.

Every source becomes a list of pages (PDF pages, EPUB chapters, or a single page for articles and
text files) so passages, highlights and citations can say where they came from: "p. 12", "ch. 3".
"""
from __future__ import annotations

import asyncio
import re
from dataclasses import dataclass, field
from pathlib import Path

READABLE = {".pdf", ".epub", ".md", ".markdown", ".txt", ".rst", ".html", ".htm"}
UPLOADABLE = READABLE | {".csv", ".json", ".xml", ".log"}   # also imported, as plain text

_FOREIGN = re.compile(r"^(?:[A-Za-z]:[\\/]|\\\\|/Users/|/Volumes/)")


def _clean_target(word: str) -> str:
    """One pasted path: file:// URL, ~, surrounding quotes."""
    from urllib.parse import unquote, urlparse
    word = word.strip().strip("'\"")
    if word.startswith("file://"):
        word = unquote(urlparse(word).path)
    return word if word.startswith(("http://", "https://")) else str(Path(word).expanduser())


def parse_targets(raw: str) -> tuple[list[str], list[str]]:
    """Paths/URLs and #tags from text typed, pasted or dragged into the terminal.

    Handles 'quoted paths', back\\ slash\\ escapes, file:// URLs, unquoted paths with spaces and
    several dropped files at once. Returns (targets, tags).
    """
    import shlex
    raw = raw.strip()
    try:
        words = shlex.split(raw)
    except ValueError:              # unbalanced quote
        words = raw.split()
    tags = [w[1:] for w in words if w.startswith("#") and len(w) > 1]
    rest = [w for w in words if not (w.startswith("#") and len(w) > 1)]
    if not rest:
        return [], tags
    parts = [_clean_target(w) for w in rest]
    if all(t.startswith(("http://", "https://")) or Path(t).exists() for t in parts):
        return parts, tags
    joined = _clean_target(" ".join(rest))       # an unquoted path containing spaces
    if Path(joined).exists():
        return [joined], tags
    return parts, tags


def missing_hint(target: str) -> str:
    """Why a pasted path is not here, in words."""
    if _FOREIGN.match(target) or (target.startswith("/home/") and not target.startswith(str(Path.home()))):
        return (f"{target} is not on this machine. A path dragged into an SSH terminal points at your own "
                "computer; upload it with /upload (browser), or scp it into the inbox and press u.")
    return f"no such file or folder: {target}"


@dataclass
class Page:
    label: str          # "12" for PDF page 12, a chapter title for EPUB, "1" for articles
    text: str


@dataclass
class Source:
    title: str
    kind: str                       # pdf | epub | web | text
    pages: list[Page]
    author: str | None = None
    published: str | None = None    # free-form date or year as found
    url: str | None = None
    path: str | None = None
    meta: dict = field(default_factory=dict)

    @property
    def text(self) -> str:
        return "\n\n".join(p.text for p in self.pages)


def _clean(text: str) -> str:
    text = text.replace("\r", "")
    text = re.sub(r"-\n(?=[a-z])", "", text)          # re-join words hyphenated across lines
    text = re.sub(r"[ \t]+\n", "\n", text)
    text = re.sub(r"\n{3,}", "\n\n", text)
    return text.strip()


def _year(value: str | None) -> str | None:
    if not value:
        return None
    m = re.search(r"(1[5-9]\d\d|20\d\d)", value)
    return m.group(1) if m else value


# ---------------------------------------------------------------------- PDF
def read_pdf(path: Path) -> Source:
    import pymupdf

    from .books import hints_from_pages

    with pymupdf.open(path) as doc:
        meta = doc.metadata or {}
        labels = []
        for i, p in enumerate(doc):
            try:
                lab = (p.get_label() or "").strip()
            except Exception:      # malformed /PageLabels tree
                lab = ""
            labels.append(lab or str(i + 1))
        if len(set(labels)) < len(labels):      # duplicate printed labels: fall back to positions
            labels = [str(i + 1) for i in range(len(labels))]
        pages = [Page(labels[i], _clean(p.get_text("text"))) for i, p in enumerate(doc)]
        toc = doc.get_toc(simple=True)
    title = (meta.get("title") or "").strip() or path.stem.replace("_", " ")
    extra = {"page_count": len(pages), "toc": toc[:200], "producer": meta.get("producer")}
    if any(lab != str(i + 1) for i, lab in enumerate(labels)):
        extra["printed_page_numbers"] = True        # page labels are the book's own (xii, 45), not positions
    book = hints_from_pages([pg.text for pg in pages])
    if book:
        extra["book"] = book
    return Source(title=title, kind="pdf", pages=pages, author=(meta.get("author") or "").strip() or None,
                  published=_year(meta.get("creationDate")), path=str(path), meta=extra)


# --------------------------------------------------------------------- EPUB
def _html_to_text(html: bytes | str) -> tuple[str | None, str]:
    import lxml.html

    tree = lxml.html.fromstring(html)
    for bad in tree.xpath("//script|//style|//nav"):
        bad.drop_tree()
    heading = tree.xpath("string((//h1|//h2|//h3)[1])").strip() or None
    blocks = []
    for el in tree.iter("p", "h1", "h2", "h3", "h4", "li", "blockquote", "pre"):
        t = " ".join(el.text_content().split())
        if t:
            blocks.append(t)
    return heading, _clean("\n\n".join(blocks) if blocks else tree.text_content())


def read_epub(path: Path) -> Source:
    import warnings

    import ebooklib
    from ebooklib import epub

    with warnings.catch_warnings():
        warnings.simplefilter("ignore")
        book = epub.read_epub(str(path), {"ignore_ncx": True})

    def dc(name: str) -> str | None:
        v = book.get_metadata("DC", name)
        return v[0][0] if v else None

    pages: list[Page] = []
    for idref, _ in book.spine:
        item = book.get_item_with_id(idref)
        if item is None or item.get_type() != ebooklib.ITEM_DOCUMENT:
            continue
        heading, text = _html_to_text(item.get_content())
        if len(text) < 40:          # skip covers, blank separators
            continue
        pages.append(Page(heading or f"ch. {len(pages) + 1}", text))
    from .books import epub_metadata, hints_from_pages
    details = {**hints_from_pages([p.text for p in pages]), **epub_metadata(book)}
    return Source(title=dc("title") or path.stem, kind="epub", pages=pages, author=dc("creator"),
                  published=_year(dc("date")) or details.get("copyright_year"), path=str(path),
                  meta={"chapters": len(pages), "publisher": dc("publisher"), "language": dc("language"),
                        **({"book": details} if details else {})})


# ---------------------------------------------------------------------- web
def read_web(url: str, html: str | None = None) -> Source:
    import trafilatura

    downloaded = html if html is not None else trafilatura.fetch_url(url)
    if not downloaded:
        raise ValueError(f"could not download {url}")
    doc = trafilatura.bare_extraction(downloaded, url=url, with_metadata=True, include_comments=False,
                                      include_tables=True, favor_precision=True)
    if doc is None:
        raise ValueError(f"no readable article text at {url}")
    d = doc if isinstance(doc, dict) else doc.as_dict()
    text = _clean(d.get("text") or "")
    if not text:
        raise ValueError(f"no readable article text at {url}")
    return Source(title=d.get("title") or url, kind="web", pages=[Page("1", text)], author=d.get("author"),
                  published=d.get("date"), url=url,
                  meta={"site": d.get("sitename"), "description": d.get("description")})


# --------------------------------------------------------------------- text
def read_text(path: Path) -> Source:
    raw = path.read_text(encoding="utf-8", errors="replace")
    if path.suffix.lower() in {".html", ".htm"}:
        heading, text = _html_to_text(raw)
        return Source(title=heading or path.stem, kind="text", pages=[Page("1", text)], path=str(path))
    m = re.match(r"\s*#\s+(.+)", raw)
    return Source(title=m.group(1).strip() if m else path.name, kind="text", pages=[Page("1", _clean(raw))],
                  path=str(path))


def read_path(path: str | Path) -> Source:
    p = Path(path).expanduser().resolve()
    suffix = p.suffix.lower()
    if suffix == ".pdf":
        return read_pdf(p)
    if suffix == ".epub":
        return read_epub(p)
    return read_text(p)


async def load(target: str) -> Source:
    """Read a file path or an http(s) URL without blocking the event loop."""
    if target.startswith(("http://", "https://")):
        return await asyncio.to_thread(read_web, target)
    return await asyncio.to_thread(read_path, target)
