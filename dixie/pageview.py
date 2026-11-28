"""Page view for the web UI: a library page's image (the scan, photo or video) beside the text stored for it.

The text is what search, the graph and the sightings table were built from, so this is where OCR mistakes,
vision descriptions and re-reads can be checked against the source. PDFs are rendered page by page (cached
under ~/.cache/dixie/pages); images are served as they are; videos play from the section's start time with
their keyframes below. EPUB chapters, web articles and notes have no page image and show their text alone.
Only files recorded in a document's metadata are ever served.

A page's text can be corrected there: Edit text (by hand), Re-read with vision (PDF and image pages) and Revert;
the POST endpoints are in web_review.py and the page writes in pagefix.py (old text kept in page_history).
"""
from __future__ import annotations

from .assets import asset

import asyncio
import json
import re
from pathlib import Path

CACHE = Path.home() / ".cache" / "dixie" / "pages"
DPI = (96, 144, 200, 300)
IMAGE_TYPES = {".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
               ".webp": "image/webp", ".bmp": "image/bmp", ".tif": "image/tiff", ".tiff": "image/tiff"}
VIDEO_TYPES = {".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/quicktime", ".webm": "video/webm",
               ".mkv": "video/x-matroska"}


def _meta(raw) -> dict:
    return json.loads(raw) if isinstance(raw, str) else (raw or {})


def source_file(meta: dict) -> Path | None:
    p = meta.get("original_path")
    if p and Path(p).is_file():
        return Path(p)
    return None


def view_kind(kind: str, path: Path | None) -> str:
    """pdf | image | video | text: what the left side of the page view shows."""
    if path is None:
        return "text"
    s = path.suffix.lower()
    if s == ".pdf":
        return "pdf"
    if s in IMAGE_TYPES:
        return "image"
    if s in VIDEO_TYPES:
        return "video"
    return "text"


# ------------------------------------------------------------------ PDF
def page_cache_path(path: Path, idx: int, dpi: int = 144, key: str | None = None) -> Path:
    """Where a rendered PDF page is cached: <CACHE>/<file hash, or the path made safe>/<idx>-<dpi>.jpg, with dpi
    snapped to the nearest of DPI. The Go server computes the same path to serve a cached page itself."""
    dpi = min(DPI, key=lambda d: abs(d - dpi))
    return CACHE / (key or re.sub(r"[^A-Za-z0-9]+", "_", str(path))[-80:]) / f"{idx}-{dpi}.jpg"


def render_pdf_page(path: Path, idx: int, dpi: int = 144, key: str | None = None) -> bytes:
    """One PDF page as JPEG, cached by file hash (or path), page and resolution."""
    import pymupdf
    dpi = min(DPI, key=lambda d: abs(d - dpi))
    out = page_cache_path(path, idx, dpi, key)
    folder = out.parent
    if out.is_file():
        return out.read_bytes()
    with pymupdf.open(path) as doc:
        if not 0 <= idx < doc.page_count:
            raise IndexError(f"page {idx + 1} of {doc.page_count}")
        png = doc[idx].get_pixmap(dpi=dpi).tobytes("jpg", jpg_quality=82)
    folder.mkdir(parents=True, exist_ok=True)
    out.write_bytes(png)
    return png


def _norm(s: str) -> str:
    return " ".join(re.sub(r"[^\w]+", " ", s.lower()).split())


def pdf_boxes(path: Path, idx: int, quote: str, limit: int = 60) -> list[list[float]]:
    """Where a quote (or search words) sits on a PDF page with a text layer, as [x0, y0, x1, y1] fractions of
    the page. Scanned pages without a text layer give nothing (their text came from OCR)."""
    import pymupdf
    quote = " ".join(quote.split())
    if not quote:
        return []
    with pymupdf.open(path) as doc:
        if not 0 <= idx < doc.page_count:
            return []
        page = doc[idx]
        w, h = page.rect.width, page.rect.height
        words = page.get_text("words")          # (x0, y0, x1, y1, word, block, line, n)
        if not words:
            return []
        toks = [_norm(wd[4]) for wd in words]
        want = _norm(quote).split()
        boxes: list = []
        if len(want) >= 3:
            # the quote as a run of words: match runs of 3+ consecutive quote words in page order
            pos = {}
            for i, t in enumerate(toks):
                pos.setdefault(t, []).append(i)
            hit = [False] * len(words)
            for start in range(len(want) - 2):
                tri = want[start:start + 3]
                for i in pos.get(tri[0], []):
                    if toks[i + 1:i + 3] == tri[1:]:
                        for j in range(i, i + 3):
                            hit[j] = True
            boxes = [words[i][:4] for i, on in enumerate(hit) if on]
        else:
            ws = set(want)
            boxes = [wd[:4] for wd, t in zip(words, toks) if t in ws]
    return [[round(x0 / w, 4), round(y0 / h, 4), round(x1 / w, 4), round(y1 / h, 4)]
            for x0, y0, x1, y1 in boxes[:limit * 20]]


# ------------------------------------------------------------- database
def text_source(kind: str, meta: dict, idx: int) -> str:
    """Where a page's stored text came from."""
    hist = (meta.get("page_history") or {}).get(str(idx))
    if hist:
        return f"re-read ({hist[-1].get('replaced_by', 'vision')}, {hist[-1].get('at', '')[:10]})"
    if idx in (meta.get("described_pages") or []):
        return "vision description of the page image"
    if idx in (meta.get("ocr_pages") or []):
        return f"OCR ({meta.get('ocr') or 'local'})"
    return {"pdf": "the PDF's own text layer", "image": "vision description", "video": "speech transcript and "
            "keyframe descriptions", "epub": "the EPUB chapter text", "web": "the article text"}.get(kind, "stored text")


async def doc_info(repo, doc_id: int) -> dict | None:
    async with repo.db.acquire() as c:
        d = await c.fetchrow("SELECT d.id, d.title, d.kind, d.author, d.published, d.url, d.meta, d.tags, "
                             "c.name AS collection FROM documents d LEFT JOIN collections c ON c.id=d.collection_id "
                             "WHERE d.id=$1", doc_id)
        if d is None:
            return None
        pages = await c.fetch("SELECT idx, label FROM doc_pages WHERE document_id=$1 ORDER BY idx", doc_id)
    meta = _meta(d["meta"])
    path = source_file(meta)
    vk = view_kind(d["kind"], path)
    return {"id": d["id"], "title": d["title"], "kind": d["kind"], "author": d["author"],
            "published": d["published"], "url": d["url"], "collection": d["collection"], "tags": list(d["tags"]),
            "view": vk, "file": path.name if path else meta.get("file_name"),
            "missing_file": bool(meta.get("original_path")) and path is None,
            "frames": len([f for f in meta.get("frames") or [] if Path(f).is_file()]),
            "pages": [{"idx": p["idx"], "label": p["label"]} for p in pages]}


async def page_payload(repo, doc_id: int, idx: int) -> dict | None:
    async with repo.db.acquire() as c:
        d = await c.fetchrow("SELECT kind, meta FROM documents WHERE id=$1", doc_id)
        p = await c.fetchrow("SELECT idx, label, text FROM doc_pages WHERE document_id=$1 AND idx=$2", doc_id, idx)
        if d is None or p is None:
            return None
        sights = await c.fetch("SELECT id, date, location, quote, review FROM sightings WHERE document_id=$1 AND page_idx=$2 "
                               "ORDER BY id", doc_id, idx)
        notes = await c.fetch("SELECT kind, quote, note FROM annotations WHERE document_id=$1 AND page_idx=$2 "
                              "ORDER BY start_offset NULLS LAST", doc_id, idx)
    meta = _meta(d["meta"])
    return {"idx": p["idx"], "label": p["label"], "text": p["text"], "source": text_source(d["kind"], meta, idx),
            "history": len((meta.get("page_history") or {}).get(str(idx)) or []),
            "sightings": [{"id": s["id"], "date": s["date"], "place": s["location"], "quote": s["quote"],
                           "review": s["review"]} for s in sights],
            "notes": [{"kind": n["kind"], "quote": n["quote"], "note": n["note"]} for n in notes]}


async def find_pages(repo, doc_id: int, q: str, limit: int = 100) -> list[dict]:
    words = q.split()[:8]
    if not words:
        return []
    cond = " AND ".join(f"text ILIKE ${i + 2}" for i in range(len(words)))
    async with repo.db.acquire() as c:
        rows = await c.fetch(f"SELECT idx, label, text FROM doc_pages WHERE document_id=$1 AND {cond} "
                             f"ORDER BY idx LIMIT {int(limit)}", doc_id, *[f"%{w}%" for w in words])
    out = []
    for r in rows:
        t = " ".join(r["text"].split())
        i = t.lower().find(words[0].lower())
        out.append({"idx": r["idx"], "label": r["label"], "snippet": t[max(0, i - 60):i + 120]})
    return out


async def doc_file_for(repo, doc_id: int) -> tuple[Path | None, dict]:
    async with repo.db.acquire() as c:
        raw = await c.fetchval("SELECT meta FROM documents WHERE id=$1", doc_id)
    meta = _meta(raw)
    return source_file(meta), meta


async def png_for(repo, doc_id: int, idx: int, dpi: int) -> bytes:
    path, meta = await doc_file_for(repo, doc_id)
    if path is None or path.suffix.lower() != ".pdf":
        raise FileNotFoundError("no PDF on disk for this document")
    return await asyncio.to_thread(render_pdf_page, path, idx, dpi, meta.get("sha256"))


# ------------------------------------------------------------------ HTML
STYLE = asset("style.css")

DOC = asset("reader.html")     # the reader page: style, layout and script (shared with the Go server)


def _h(s) -> str:
    import html
    return html.escape(str(s or ""), quote=True)


def doc_html(info: dict, start: int, highlight: dict, token: str, title: str) -> str:
    js = lambda v: json.dumps(v, ensure_ascii=False).replace("</", "<\\/")
    from .web_nav import TOPBAR_CSS, topbar
    return (DOC.replace("__STYLE__", STYLE).replace("__TITLE__", _h(title)).replace("__DOCTITLE__", _h(info["title"]))
            .replace("__TOPBAR__", TOPBAR_CSS + topbar(token, "Reader", active="library", site=title))
            .replace("__T__", _h(token)).replace("__TOKEN__", js(token)).replace("__DOCJSON__", js(info))
            .replace("__START__", str(int(start))).replace("__HL__", js(highlight)))
