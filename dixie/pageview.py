"""PDF pages for the reader (the Go server's /doc/<id>): render a page into the JPEG page cache and find where a
quote sits on a page's text layer. The worker serves both (worker_api.py /render and /boxes); the Go server
serves cached pages itself, from the same paths (page_cache_path).
"""
from __future__ import annotations

import re
from pathlib import Path

CACHE = Path.home() / ".cache" / "dixie" / "pages"
DPI = (96, 144, 200, 300)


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
