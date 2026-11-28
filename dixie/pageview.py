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
def render_pdf_page(path: Path, idx: int, dpi: int = 144, key: str | None = None) -> bytes:
    """One PDF page as JPEG, cached by file hash (or path), page and resolution."""
    import pymupdf
    dpi = min(DPI, key=lambda d: abs(d - dpi))
    folder = CACHE / (key or re.sub(r"[^A-Za-z0-9]+", "_", str(path))[-80:])
    out = folder / f"{idx}-{dpi}.jpg"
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
STYLE = """
:root { --paper: #f5f2eb; --surface: #ffffff; --ink: #1b1d24; --ink-2: #4a4f5c; --ink-3: #737887; --rule: #e2ddd2;
  --accent: #2b59c3; --accent-soft: #e6ecfa; --accent-2: #c8761b; --mark: #ffe08a; --mark-2: #cfe0ff;
  --box: rgba(255, 196, 0, .38); --band: #1c2a3a; --band-ink: #f3efe6;
  --hue-1: #c8761b; --hue-2: #1f8a70; --hue-3: #2b59c3; --hue-4: #7a4cc2;
  --ok: #2e7d4f; --warn: #b7791f; --bad: #b03a2e }
@media (prefers-color-scheme: dark) { :root:not([data-theme="light"]) { --paper: #12151c; --surface: #1a1f29;
  --ink: #ebe7df; --ink-2: #b2b6c2; --ink-3: #8a8f9c; --rule: #2a303c; --accent: #7ea2ff; --accent-soft: #1f2a44;
  --accent-2: #f0a54a; --mark: #6b5310; --mark-2: #1d3a6b; --box: rgba(255, 196, 0, .32); --band: #0b0e14;
  --band-ink: #ebe7df; --hue-1: #f0a54a; --hue-2: #4fc3a1; --hue-3: #7ea2ff; --hue-4: #b493f0;
  --ok: #5cc28a; --warn: #e0b34f; --bad: #ef7a6c } }
:root[data-theme="dark"] { color-scheme: dark; --paper: #12151c; --surface: #1a1f29; --ink: #ebe7df; --ink-2: #b2b6c2;
  --ink-3: #8a8f9c; --rule: #2a303c; --accent: #7ea2ff; --accent-soft: #1f2a44; --accent-2: #f0a54a; --mark: #6b5310;
  --mark-2: #1d3a6b; --box: rgba(255, 196, 0, .32); --band: #0b0e14; --band-ink: #ebe7df; --hue-1: #f0a54a;
  --hue-2: #4fc3a1; --hue-3: #7ea2ff; --hue-4: #b493f0; --ok: #5cc28a; --warn: #e0b34f; --bad: #ef7a6c }
:root[data-theme="light"] { color-scheme: light }
* { box-sizing: border-box }
body { background: var(--paper); color: var(--ink); font: 15px/1.5 "Helvetica Neue", Arial, sans-serif; margin: 0 }
a { color: var(--accent) }
.mono { font: 12px/1.45 ui-monospace, Menlo, monospace }
button, input, select { font: inherit; color: var(--ink); background: var(--surface); border: 1px solid var(--rule);
  border-radius: 4px; padding: 4px 9px }
button { cursor: pointer } button:hover, button:focus-visible { border-color: var(--accent); outline: none }
button:disabled { opacity: .45; cursor: default }
"""

DOC = """<title>__DOCTITLE__ · __TITLE__</title>
<style>__STYLE__
body { height: 100vh; display: grid; grid-template-rows: auto auto 1fr; overflow: hidden }
.topbar { padding-block: 5px }
header.doc { display: flex; gap: 10px; align-items: center; flex-wrap: wrap; padding: 8px 14px; background: var(--surface);
  border-bottom: 1px solid var(--rule) }
header .t { flex: 1; min-width: 220px } header .t b { display: block; font-size: 15px; line-height: 1.25 }
header .t span { font-size: 12px; color: var(--ink-2) }
header .back { font-size: 13px; text-decoration: none; white-space: nowrap; padding: 4px 9px; border: 1px solid var(--rule);
  border-radius: 4px; color: var(--ink-2) } header .back:hover { border-color: var(--accent); color: var(--accent) }
#dcoll { display: inline-block; font-size: 11px; padding: 0 7px; border-radius: 9px; margin-right: 6px; color: var(--hue-3);
  background: color-mix(in srgb, var(--hue-3) 12%, var(--surface)); border: 1px solid color-mix(in srgb, var(--hue-3) 35%, transparent) }
#dcoll:empty { display: none }
#of { color: var(--ink-3) }
.nav { display: flex; gap: 6px; align-items: center } .nav input { width: 64px; text-align: center }
#split { --side: 360px; --textmin: 260px; display: grid; min-height: 0; min-width: 0;
  /* the page column gives way first, so the text keeps --textmin and the panel stays whole */
  grid-template-columns: minmax(0, min(var(--left, 58%), calc(100% - 6px - var(--textmin) - var(--side)))) 6px
    minmax(var(--textmin), 1fr) var(--side) }
body.noside #split { grid-template-columns: minmax(0, min(var(--left, 58%), calc(100% - 6px - var(--textmin)))) 6px
  minmax(var(--textmin), 1fr) } body.noside #side { display: none }
#right { min-width: 0 }
body.notext #split { grid-template-columns: minmax(0, 1fr) var(--side) } body.notext #drag, body.notext #right { display: none }
body.notext.noside #split { grid-template-columns: minmax(0, 1fr) }
#b-text.on { border-color: var(--accent); color: var(--accent) }
#xref .card { margin-bottom: 10px } #xref .card ul { padding-left: 16px }
.etype { font-size: 11px; text-transform: uppercase; letter-spacing: .05em; color: var(--ink-3); margin: 8px 0 3px }
.chips { display: flex; flex-wrap: wrap; gap: 5px }
.chips { --hc: var(--ink-3) }
.chip { font-size: 13px; padding: 1px 8px; border: 1px solid color-mix(in srgb, var(--hc) 40%, var(--rule));
  border-radius: 11px; background: color-mix(in srgb, var(--hc) 9%, var(--surface)); color: var(--ink); cursor: pointer;
  line-height: 1.6 } .chip:hover { border-color: var(--hc) }
.chip.sel { border-color: var(--hc); background: var(--mark-2); box-shadow: 0 0 0 1px var(--hc) }
.chip b { font-weight: 600; color: var(--hc); font-size: 11px }
.etype { display: flex; align-items: center; gap: 6px } .etype::before { content: ""; width: 8px; height: 8px; border-radius: 2px;
  background: var(--hc, var(--ink-3)) }
.t-People { --hc: var(--hue-1) } .t-Organisations { --hc: var(--hue-3) } .t-Places { --hc: var(--hue-2) }
.t-Events, .t-Programs { --hc: var(--ink-2) } .t-Objects { --hc: var(--hue-4) } .t-Claims { --hc: var(--bad) }
.claim { display: block; border-radius: 4px; margin: 4px 0; padding: 3px 8px; line-height: 1.4;
  border-left: 3px solid var(--hc) }
#entdetail { margin-top: 8px } #entdetail:empty { display: none }
@media (max-width: 1250px) { #split { --side: 300px; --textmin: 240px } }
#side { border-left: 1px solid var(--rule); background: var(--surface); display: grid; grid-template-rows: auto 1fr;
  min-height: 0; min-width: 0 }
#side .tabs { display: flex; border-bottom: 1px solid var(--rule) }
#side .tabs button { flex: 1; border: 0; border-bottom: 2px solid transparent; background: none; color: var(--ink-2);
  padding: 8px 6px; font: inherit; font-size: 13px; cursor: pointer }
#side .tabs button.on { color: var(--ink); border-bottom-color: var(--accent-2); font-weight: 600 }
.pane { overflow: auto; padding: 10px 12px; min-height: 0 } .pane[hidden] { display: none }
#xref h3 { margin: 14px 0 4px; font-size: 12px; text-transform: uppercase; letter-spacing: .05em; color: var(--ink-2);
  padding-top: 8px; border-top: 2px solid var(--rule) }
#xref h3:first-child { margin-top: 0; padding-top: 0; border-top: 0 }
#xref .it { padding: 6px 0; border-bottom: 1px solid var(--rule); font-size: 13px }
#xref .it:last-child { border-bottom: 0 } #xref .it a { text-decoration: none } #xref .it a:hover { text-decoration: underline }
#xref .qt { color: var(--ink-2); font: 13px/1.45 Georgia, "Times New Roman", serif; margin-top: 2px }
#xref .ent { margin: 6px 0 2px; font-weight: 600; font-size: 13px } #xref .ent .k { font-weight: 400 }
#xref .empty { color: var(--ink-3); font-size: 13px; margin: 4px 0 }
#ask:not([hidden]) { display: grid; grid-template-rows: 1fr auto auto; gap: 8px; padding-bottom: 10px }
#msgs { overflow: auto; display: grid; align-content: start; gap: 10px; min-height: 0 }
.msg { font-size: 14px; line-height: 1.5; overflow-wrap: anywhere } .msg p { margin: 0 0 8px } .msg ul { margin: 0 0 8px; padding-left: 18px }
.msg.user { background: var(--paper); border: 1px solid var(--rule); border-radius: 6px; padding: 6px 10px; justify-self: end; max-width: 92% }
.msg.tool, .msg.meta { font-size: 12px; color: var(--ink-3) } .msg.err { color: var(--bad); font-size: 13px }
.msg.user { border-left: 3px solid var(--accent-2) }
.msg a.cite { font-size: 12px; padding: 0 4px; border: 1px solid var(--rule); border-radius: 8px; text-decoration: none; white-space: nowrap }
.quick { display: flex; gap: 6px; flex-wrap: wrap } .quick button { font-size: 12px; padding: 2px 8px }
.quick select { font: inherit; font-size: 12px } .savenote { font-size: 11px; padding: 1px 7px; margin-top: 2px }
#askf { display: grid; grid-template-columns: 1fr auto; gap: 6px; align-items: end }
#askt { width: 100%; resize: vertical; min-height: 54px; font: inherit; font-size: 14px; padding: 6px 8px;
  border: 1px solid var(--rule); border-radius: 4px; background: var(--paper); color: var(--ink) }
#left { overflow: auto; background: color-mix(in srgb, var(--band) 88%, var(--paper)); position: relative; padding: 14px }
#drag { background: var(--rule); cursor: col-resize } #drag:hover { background: var(--accent) }
#right { overflow: auto; padding: 14px 18px; display: grid; align-content: start; gap: 12px }
.imgwrap { position: relative; margin: 0 auto; width: fit-content; box-shadow: 0 2px 14px rgba(0,0,0,.35) }
.imgwrap img { display: block; max-width: none; background: #fff }
.box { position: absolute; background: var(--box); mix-blend-mode: multiply; pointer-events: none; border-radius: 2px }
.none { color: var(--band-ink); padding: 30px; text-align: center } .none p { color: var(--band-ink); opacity: .8 }
video { display: block; max-width: 100%; margin: 0 auto; background: #000 }
.frames { display: grid; grid-template-columns: repeat(auto-fill, minmax(150px, 1fr)); gap: 8px; margin-top: 12px }
.frames img { width: 100%; display: block; cursor: zoom-in; border: 1px solid #0006 }
.src { font-size: 12px; color: var(--ink-2); display: flex; gap: 10px; flex-wrap: wrap; align-items: baseline }
.src b { color: var(--ink) }
#text { white-space: pre-wrap; font: 15px/1.6 Georgia, "Times New Roman", serif; background: var(--surface);
  border: 1px solid var(--rule); border-radius: 4px; padding: 14px 16px; margin: 0; overflow-wrap: anywhere }
mark { background: var(--mark); color: inherit; border-radius: 2px } mark.q { background: var(--mark-2) }
.card { background: var(--surface); border: 1px solid var(--rule); border-radius: 4px; padding: 10px 12px; font-size: 13px }
.rb { display: inline-block; font-size: 11px; padding: 0 6px; border-radius: 9px; border: 1px solid var(--rule); color: var(--ink-2) }
.rb.ok { border-color: var(--ok); color: var(--ok) } .rb.fixed { border-color: var(--accent); color: var(--accent) }
.rb.dropped { border-color: var(--bad); color: var(--bad) } .rb.open { border-color: var(--accent-2); color: var(--accent-2) } .sg-dropped { color: var(--ink-3); text-decoration: line-through }
.sg-dropped .rb, .sg-dropped a { text-decoration: none; display: inline-block }
.card h3 { margin: 0 0 6px; font-size: 12px; text-transform: uppercase; letter-spacing: .05em; color: var(--ink-2) }
#extra .card { border-left: 3px solid var(--hue-1) } #extra .card.marks { border-left-color: var(--hue-4) }
#extra .card.hits { border-left-color: var(--accent) }
.card ul { margin: 0; padding-left: 18px } .card li { margin: 3px 0 }
#hits { max-height: 220px; overflow: auto } #hits a { cursor: pointer }
#ents ul { max-height: 260px; overflow: auto; columns: 2 220px } #ents li { break-inside: avoid } .k { color: var(--ink-3); font-size: 12px }
.keys { font-size: 12px; color: var(--ink-3) }
.src .tools { margin-left: auto; display: flex; gap: 6px } .src .tools button { font-size: 12px; padding: 2px 8px }
#editmsg { font-size: 13px; color: var(--ink-2); min-height: 0 } #editmsg.err { color: var(--bad) }
#editor { display: grid; gap: 8px }
#edtext { width: 100%; min-height: 55vh; font: 15px/1.6 Georgia, "Times New Roman", serif; padding: 12px 14px;
  border: 1px solid var(--accent); border-radius: 4px; background: var(--surface); color: var(--ink); resize: vertical }
.edbar { display: flex; gap: 8px; align-items: center; flex-wrap: wrap } .edbar b { font: 11px ui-monospace, monospace; opacity: .6 }
#zoomimg { position: fixed; inset: 0; background: #000d; display: none; place-items: center; z-index: 9; cursor: zoom-out }
#zoomimg img { max-width: 96vw; max-height: 96vh }
@media (max-width: 800px) { body { height: auto; overflow: auto } #split, body.noside #split { grid-template-columns: 1fr }
  body.notext #split, body.notext.noside #split { grid-template-columns: 1fr }
  #drag { display: none } #left { max-height: 70vh } #side { border-left: 0; border-top: 1px solid var(--rule) }
  .pane { max-height: 80vh } header.doc { gap: 6px 8px } header .t span { display: -webkit-box; -webkit-line-clamp: 2;
  -webkit-box-orient: vertical; overflow: hidden } #find { width: 140px !important } }
</style>
__TOPBAR__
<header class="doc">
  <a class="back" href="/library?t=__T__" title="Back to the library">← Library</a>
  <div class="t"><b id="dtitle"></b><span id="dcoll"></span><span id="dmeta"></span></div>
  <div class="nav">
    <button id="prev" title="previous page (←)">←</button>
    <input id="goto" aria-label="page"><span id="of" class="mono"></span>
    <button id="next" title="next page (→)">→</button>
  </div>
  <div class="nav" id="zoombar">
    <button id="zout" title="smaller (-)">−</button><button id="fit" title="fit width (0)">fit</button>
    <button id="zin" title="larger (+)">+</button>
  </div>
  <form id="findf" class="nav"><input id="find" type="search" placeholder="find in document" style="width:180px">
  </form>
  <button id="b-text" title="show the stored text beside the page (t)">Text</button>
  <button id="b-side" title="this page's details, cross-references and Ask (x)">⇥ panel</button>
</header>
<div id="split">
  <div id="left"></div><div id="drag" title="drag to resize"></div>
  <div id="right">
    <div class="src" id="src"></div>
    <div id="editmsg" role="status"></div>
    <pre id="text"></pre>
    <div class="keys">← → pages · + − 0 zoom · / find · e edit the text · t text · x side panel · a ask · Esc leaves a field · drag the divider to resize</div>
  </div>
  <aside id="side">
    <div class="tabs" role="tablist"><button data-tab="xref" class="on">This page</button><button data-tab="ask">Ask</button></div>
    <div id="xref" class="pane"><div id="extra"></div><div id="xrefs"></div></div>
    <div id="ask" class="pane" hidden>
      <div id="msgs" aria-live="polite"></div>
      <div class="quick"><label class="k">Ask about <select id="askscope">
        <option value="doc">this document</option><option value="collection">its whole collection</option>
        <option value="library">the whole library</option></select></label></div>
      <div class="quick">
        <button data-q="Summarise this page.">Summarise this page</button>
        <button data-q="Who and what is mentioned on this page, and what does the rest of the document say about them?">Who is mentioned here</button>
        <button data-q="What else does the library say about what this page describes? Search the whole library.">Elsewhere in the library</button>
      </div>
      <form id="askf"><textarea id="askt" placeholder="Ask about this document… (Enter sends, Shift+Enter new line; /model to change the model)"></textarea><button id="askb">Ask</button></form>
    </div>
  </aside>
</div>
<div id="zoomimg"><img alt=""></div>
<script>
const T = __TOKEN__, DOC = __DOCJSON__, START = __START__, HL = __HL__;
const $ = s => document.querySelector(s);
const esc = s => String(s ?? "").replace(/[&<>"]/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;"}[c]));
const q = (p, extra = {}) => `${p}?${new URLSearchParams({t: T, ...extra})}`;
let pos = Math.max(0, DOC.pages.findIndex(p => p.idx === START));
let zoom = +(localStorage.getItem("pv-zoom") || 0);  // 0 = fit width
let find = HL.q || "", quote = HL.quote || "";
$("#dtitle").textContent = DOC.title;
$("#dcoll").textContent = DOC.collection || "";
$("#dmeta").textContent = [DOC.author, DOC.published, DOC.kind, DOC.file,
  `doc ${DOC.id}`].filter(Boolean).join(" · ");
$("#find").value = find;
if (DOC.view !== "pdf" && DOC.view !== "image") $("#zoombar").style.display = "none";
const lw = localStorage.getItem("pv-left"); if (lw) $("#split").style.setProperty("--left", lw);

function pattern(str) {
  const words = str.toLowerCase().match(/[\\p{L}\\p{N}]+/gu) || [];
  if (!words.length) return null;
  return words.slice(0, 40).map(w => w.replace(/[.*+?^${}()|[\\]\\\\]/g, "\\\\$&")).join("[^\\\\p{L}\\\\p{N}]+");
}
function highlight(text) {
  let html = esc(text);
  const marks = [];
  if (quote) {                                  // the sighting's quote: whole run, else its first words
    for (const part of [quote, quote.split(/\\s+/).slice(0, 8).join(" ")]) {
      const p = pattern(part); if (!p) continue;
      const m = new RegExp(p, "iu").exec(text);
      if (m) { marks.push([m.index, m.index + m[0].length, ""]); break; }
    }
  }
  if (find) for (const w of find.split(/\\s+/).filter(x => x.length > 1)) {
    const re = new RegExp(w.replace(/[.*+?^${}()|[\\]\\\\]/g, "\\\\$&"), "giu"); let m;
    while ((m = re.exec(text))) marks.push([m.index, m.index + m[0].length, "q"]);
  }
  if (!marks.length) return html;
  marks.sort((a, b) => a[0] - b[0]);
  let out = "", at = 0;
  for (const [s, e, cls] of marks) { if (s < at) continue;
    out += esc(text.slice(at, s)) + `<mark class="${cls}">` + esc(text.slice(s, e)) + "</mark>"; at = e; }
  return out + esc(text.slice(at));
}
function seconds(label) { const m = /^(\\d+):(\\d\\d):(\\d\\d)/.exec(label || ""); return m ? (+m[1]) * 3600 + (+m[2]) * 60 + (+m[3]) : null; }

async function left(page) {
  const L = $("#left");
  if (DOC.view === "pdf") {
    const dpi = zoom ? [96, 144, 200, 300][zoom - 1] : 144;
    L.innerHTML = `<div class="imgwrap"><img id="pimg" alt="page ${esc(page.label)}"></div>`;
    const img = $("#pimg");
    img.onload = () => { size(); boxes(page); };
    img.onerror = () => { L.innerHTML = `<div class="none"><b>The page could not be rendered.</b></div>`; };
    img.src = q(`/doc/${DOC.id}/page/${page.idx}.jpg`, {dpi});
  } else if (DOC.view === "image") {
    L.innerHTML = `<div class="imgwrap"><img id="pimg" alt="${esc(DOC.title)}"></div>`;
    $("#pimg").onload = size; $("#pimg").src = q(`/doc/${DOC.id}/file`);
  } else if (DOC.view === "video") {
    const t = seconds(page.label);
    let html = `<video id="vid" controls preload="metadata" src="${q(`/doc/${DOC.id}/file`)}${t != null ? "#t=" + t : ""}"></video>`;
    if (DOC.frames) html += `<div class="frames">` + Array.from({length: DOC.frames}, (_, k) =>
      `<img loading="lazy" src="${q(`/doc/${DOC.id}/frame/${k}`)}" alt="keyframe ${k + 1}">`).join("") + `</div>`;
    L.innerHTML = html;
    L.querySelectorAll(".frames img").forEach(im => im.onclick = () => { $("#zoomimg img").src = im.src; $("#zoomimg").style.display = "grid"; });
  } else {
    L.innerHTML = `<div class="none"><b>No page image for this document.</b><p>${
      DOC.missing_file ? "The source file is no longer at the path recorded when it was imported." :
      DOC.kind === "epub" ? "EPUB chapters are text; what is on the right is the chapter as stored." :
      DOC.url ? `It came from the web: <a style="color:#bfe0ff" href="${esc(DOC.url)}" rel="noreferrer" target="_blank">open the original page</a>.` :
      "It was stored as text."}</p></div>`;
  }
}
function size() {
  const img = $("#pimg"); if (!img) return;
  if (DOC.view === "pdf" && zoom) { img.style.width = ""; return; }
  if (DOC.view === "image" && zoom) { img.style.width = (img.naturalWidth * [0.5, 1, 1.5, 2][zoom - 1]) + "px"; return; }
  img.style.width = ($("#left").clientWidth - 28) + "px";
}
async function boxes(page) {
  const words = [quote, find].filter(Boolean).join(" ");
  if (!words || DOC.view !== "pdf") return;
  const r = await fetch(q(`/doc/${DOC.id}/boxes/${page.idx}`, {q: quote || find}));
  if (!r.ok) return;
  const wrap = $(".imgwrap"); if (!wrap) return;
  for (const [x0, y0, x1, y1] of await r.json()) {
    const b = document.createElement("div"); b.className = "box";
    Object.assign(b.style, {left: x0 * 100 + "%", top: y0 * 100 + "%", width: (x1 - x0) * 100 + "%", height: (y1 - y0) * 100 + "%"});
    wrap.appendChild(b);
  }
}
async function show(i, push = true) {
  pos = Math.max(0, Math.min(DOC.pages.length - 1, i));
  if ($("#editor")) { $("#editor").remove(); $("#text").style.display = ""; }
  if (push) status("");
  const page = DOC.pages[pos];
  if (!page) { $("#text").textContent = "This document has no pages."; return; }
  $("#goto").value = page.label; $("#of").textContent = `${pos + 1}/${DOC.pages.length}`;
  $("#prev").disabled = pos === 0; $("#next").disabled = pos === DOC.pages.length - 1;
  if (push) history.replaceState(null, "", q(`/doc/${DOC.id}`, {p: page.idx, ...(find ? {q: find} : {}), ...(HL.s ? {s: HL.s} : {})}));
  left(page);
  xref(page);
  const r = await fetch(q(`/doc/${DOC.id}/text/${page.idx}`));
  const d = await r.json();
  textAuto = !(DOC.view === "pdf" && d.source === "the PDF's own text layer");   // scans, OCR, images, video: show it
  applyText();
  $("#src").innerHTML = `<span>page <b>${esc(d.label)}</b></span><span>text from <b>${esc(d.source)}</b></span>` +
    (d.history ? `<span>${d.history} earlier version(s) kept</span>` : "") +
    `<span class="tools"><button id="b-edit" title="correct the stored text by hand (e)">Edit text</button>` +
    (DOC.view === "pdf" || DOC.view === "image" ? `<button id="b-reread" title="transcribe this page again from the image with the vision model">Re-read with vision</button>` : "") +
    (d.history ? `<button id="b-revert" title="put back the previous text">Revert</button>` : "") + `</span>`;
  current = d;
  $("#b-edit").onclick = editText;
  if ($("#b-reread")) $("#b-reread").onclick = rereadPage;
  if ($("#b-revert")) $("#b-revert").onclick = revertPage;
  $("#text").innerHTML = highlight(d.text || "(no text stored for this page)");
  const m = $("#text mark"); if (m) m.scrollIntoView({block: "center"}); else $("#right").scrollTop = 0;
  let extra = "";
  const badge = r => r === "ok" ? '<span class="rb ok" title="checked by hand and kept">reviewed</span>'
    : r === "fixed" ? '<span class="rb fixed" title="corrected by hand">fixed</span>'
    : r === "dropped" ? '<span class="rb dropped" title="dropped in review: left out of the atlas, stats and exports">dropped</span>'
    : '<span class="rb open" title="not checked by hand yet">not reviewed</span>';
  if (d.sightings.length) extra += `<div class="card"><h3>Sightings from this page</h3><ul>` + d.sightings.map(s =>
    `<li${s.review === "dropped" ? ' class="sg-dropped"' : ""}>${badge(s.review)} ` +
    (s.review === "dropped" ? `sighting ${s.id}` : `<a href="${q("/atlas", {s: s.id})}">sighting ${s.id}</a>`) +
    ` · ${esc(s.date || "undated")} · ${esc(s.place || "")}` +
    (s.quote ? ` · <a data-quote="${esc(s.quote)}" class="hlq" href="#">show quote</a>` : "") +
    ` · <a href="${q("/review", {s: s.id})}">${s.review ? "review again" : "review it"}</a></li>`).join("") + `</ul></div>`;
  if (d.notes.length) extra += `<div class="card marks"><h3>Marks</h3><ul>` + d.notes.map(n =>
    `<li><b>${esc(n.kind)}</b> “${esc(n.quote.slice(0, 160))}”${n.note ? " · " + esc(n.note) : ""}</li>`).join("") + `</ul></div>`;
  $("#extra").innerHTML = extra + ($("#extra").dataset.hits || "");
  document.querySelectorAll(".hlq").forEach(a => a.onclick = ev => { ev.preventDefault(); quote = a.dataset.quote; show(pos, false); });
  wireHits();
}
let current = null;
function status(text, err = false) { const el = $("#editmsg"); el.textContent = text; el.className = err ? "err" : ""; }
async function post(url, data = {}) {
  const r = await fetch(q(url), {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(data)});
  const j = await r.json().catch(() => ({error: `HTTP ${r.status}`}));
  if (!r.ok) throw new Error(j.error || `HTTP ${r.status}`);
  return j;
}
function anchors(res) {
  const bits = [];
  if (res.annotations_moved || res.annotations_unplaced) bits.push(`marks re-anchored ${res.annotations_moved}, not found ${res.annotations_unplaced}`);
  if (res.sighting_quotes_found || res.sighting_quotes_not_found) bits.push(`sighting quotes found ${res.sighting_quotes_found}, not found ${res.sighting_quotes_not_found}`);
  return bits.length ? " · " + bits.join(" · ") : "";
}
function editText() {
  const page = DOC.pages[pos]; if (!current || $("#editor")) return;
  if (document.body.classList.contains("notext")) { document.body.classList.remove("notext"); size(); }
  $("#text").style.display = "none";
  $("#text").insertAdjacentHTML("afterend", `<div id="editor"><textarea id="edtext" spellcheck="true"></textarea>
    <div class="edbar"><button id="ed-save">Save <b>ctrl+enter</b></button><button id="ed-cancel">Cancel <b>esc</b></button>
    <span class="mono">the old text is kept; Revert puts it back</span></div></div>`);
  const ta = $("#edtext"); ta.value = current.text || ""; ta.focus();
  const close = () => { $("#editor").remove(); $("#text").style.display = ""; };
  $("#ed-cancel").onclick = close;
  $("#ed-save").onclick = async () => {
    $("#ed-save").disabled = true; status("saving and rebuilding the search index for this page…");
    try { const res = await post(`/doc/${DOC.id}/edit/${page.idx}`, {text: ta.value});
      close(); status(res.changed ? `saved: ${res.old_chars} → ${res.new_chars} characters${anchors(res)}` : "no change"); show(pos, false);
    } catch (e) { $("#ed-save").disabled = false; status(e.message, true); }
  };
  ta.addEventListener("keydown", e => { if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) { e.preventDefault(); $("#ed-save").click(); }
    else if (e.key === "Escape") { e.preventDefault(); close(); } });
}
async function rereadPage() {
  const page = DOC.pages[pos], b = $("#b-reread"); b.disabled = true;
  const t0 = Date.now(); const tick = setInterval(() => status(`re-reading page ${page.label} with the vision model… ${Math.round((Date.now() - t0) / 1000)} s (usually 30–90 s)`), 1000);
  try { const res = await post(`/doc/${DOC.id}/reread/${page.idx}`);
    status(res.changed ? `re-read (${res.method}): ${res.old_chars} → ${res.new_chars} characters${anchors(res)}. Revert puts the old text back.` :
      `re-read (${res.method}): the text came out the same; nothing changed`); show(pos, false);
  } catch (e) { status(e.message, true); b.disabled = false; } finally { clearInterval(tick); }
}
async function revertPage() {
  const page = DOC.pages[pos];
  if (!confirm(`Put back the previous text of page ${page.label}?`)) return;
  try { const res = await post(`/doc/${DOC.id}/revert/${page.idx}`);
    status(`reverted (undid ${res.undid || "the last change"}): ${res.restored_chars} characters${anchors(res)}`); show(pos, false);
  } catch (e) { status(e.message, true); }
}
function wireHits() { document.querySelectorAll("#hits a").forEach(a => a.onclick = () => show(+a.dataset.pos)); }
async function search(text) {
  find = text.trim(); quote = find ? quote : quote;
  $("#extra").dataset.hits = "";
  if (find) {
    const r = await fetch(q(`/doc/${DOC.id}/find`, {q: find})); const hits = await r.json();
    const posOf = idx => DOC.pages.findIndex(p => p.idx === idx);
    $("#extra").dataset.hits = `<div class="card hits"><h3>${hits.length} page(s) with “${esc(find)}”</h3><div id="hits"><ul>` +
      hits.map(h => `<li><a data-pos="${posOf(h.idx)}">p. ${esc(h.label)}</a> <span class="mono">${esc(h.snippet)}</span></li>`).join("") + `</ul></div></div>`;
    if (hits.length && !hits.some(h => h.idx === DOC.pages[pos].idx)) return show(posOf(hits[0].idx));
  }
  show(pos);
}
$("#prev").onclick = () => show(pos - 1); $("#next").onclick = () => show(pos + 1);
$("#goto").onchange = e => { const v = e.target.value.trim(); let i = DOC.pages.findIndex(p => p.label === v);
  if (i < 0 && /^\\d+$/.test(v)) i = +v - 1; show(i); };
$("#findf").onsubmit = e => { e.preventDefault(); search($("#find").value); };
function setZoom(z) { zoom = Math.max(0, Math.min(4, z)); localStorage.setItem("pv-zoom", zoom); left(DOC.pages[pos]); }
$("#zin").onclick = () => setZoom(zoom ? zoom + 1 : 3); $("#zout").onclick = () => setZoom(zoom ? zoom - 1 : 1);
$("#fit").onclick = () => setZoom(0);
$("#zoomimg").onclick = () => $("#zoomimg").style.display = "none";
addEventListener("resize", size);
addEventListener("keydown", e => {
  if (e.target.matches("input, textarea, select")) { if (e.key === "Escape") e.target.blur(); return; }
  if (e.key === "ArrowRight" || e.key === "PageDown") show(pos + 1);
  else if (e.key === "ArrowLeft" || e.key === "PageUp") show(pos - 1);
  else if (e.key === "+" || e.key === "=") $("#zin").click(); else if (e.key === "-") $("#zout").click();
  else if (e.key === "0") setZoom(0); else if (e.key === "/") { e.preventDefault(); $("#find").focus(); }
  else if (e.key === "e") editText();
  else if (e.key === "t") toggleText();
  else if (e.key === "x") togglePanel();
  else if (e.key === "a") { if (document.body.classList.contains("noside")) togglePanel(); tab("ask"); }
  else return; e.preventDefault();
});
(() => { const d = $("#drag"), s = $("#split"); let on = false;
  d.onpointerdown = e => { on = true; d.setPointerCapture(e.pointerId); };
  d.onpointermove = e => { if (!on) return; const pct = Math.min(85, Math.max(20, e.clientX / innerWidth * 100));
    s.style.setProperty("--left", pct + "%"); size(); };
  d.onpointerup = () => { on = false; localStorage.setItem("pv-left", s.style.getPropertyValue("--left")); }; })();
// ---------------------------------------------------------------- side panel
const docLink = (doc, idx, hq) => q(`/doc/${doc}`, {p: idx, ...(hq ? {hq: hq.replace(/…$/, "").slice(0, 300)} : {})});
const pg = (label, idx) => `p. ${esc(label ?? (idx + 1))}`;
let textAuto = true, ents = [], selEnt = null;
const textMode = () => { try { return localStorage.getItem("pv-text"); } catch (e) { return null; } };
function applyText() {
  const m = textMode(), on = m === "on" || (m !== "off" && textAuto);
  const was = !document.body.classList.contains("notext");
  document.body.classList.toggle("notext", !on);
  $("#b-text").classList.toggle("on", on);
  $("#b-text").title = (on ? "hide" : "show") + " the stored text (t)" + (m ? " · your choice" : textAuto ? " · shown: this page's text came from OCR, vision or a transcript" : " · hidden: the page image has the same text");
  if (was !== on) size();
}
function toggleText() {
  const on = !document.body.classList.contains("notext"), want = !on;
  try { if (want === textAuto) localStorage.removeItem("pv-text"); else localStorage.setItem("pv-text", want ? "on" : "off"); } catch (e) {}
  applyText();
}
$("#b-text").onclick = toggleText;
const TYPES = [["person", "People"], ["org", "Organisations"], ["organization", "Organisations"],
  ["organisation", "Organisations"], ["place", "Places"], ["location", "Places"], ["event", "Events"], ["craft", "Objects"],
  ["object", "Objects"], ["artifact", "Objects"], ["uap", "Objects"], ["document", "Documents"], ["program", "Programs"],
  ["project", "Programs"], ["concept", "Concepts"], ["date", "Dates"], ["claim", "Claims"]];
function entDetail() {
  const e = ents.find(x => x.id === selEnt), D = $("#entdetail"); if (!D) return;
  document.querySelectorAll(".chip").forEach(c => c.classList.toggle("sel", +c.dataset.id === selEnt));
  if (!e) { D.innerHTML = ""; return; }
  D.innerHTML = `<div class="k"><a href="${q(`/graph/entity/${e.id}`)}">${esc(e.name)} in the graph ↗</a> · ${esc(e.type)} · ` +
    `${e.cites} cite${e.cites === 1 ? "" : "s"} on this page</div>` +
    (e.in.length ? e.in.map(r => `<div class="it"><a href="${docLink(r.doc, r.idx, r.quote)}">${esc(r.title)}</a>` +
      ` <span class="k">${pg(r.label, r.idx)} · ${r.cites} cite${r.cites === 1 ? "" : "s"}</span>` +
      (r.quote ? `<div class="qt">“${esc(r.quote)}”</div>` : "") + `</div>`).join("") +
      (e.documents > e.in.length ? `<div class="k">and ${e.documents - e.in.length} more document(s): see the graph page</div>` : "")
    : `<p class="empty">Not named in any other document.</p>`);
}
async function xref(page) {
  const shown = pos, X = $("#xrefs");
  X.innerHTML = `<p class="empty">Looking for cross-references…</p>`;
  let d; try { const r = await fetch(q(`/doc/${DOC.id}/xref/${page.idx}`)); d = await r.json(); } catch (e) { d = null; }
  if (shown !== pos) return;
  if (!d) { X.innerHTML = `<p class="empty">Cross-references could not be loaded.</p>`; return; }
  ents = d.entities; if (!ents.some(e => e.id === selEnt)) selEnt = null;
  let h = `<h3>Named on this page</h3>`;
  if (ents.length) {
    const groups = {};
    for (const e of ents) { const t = (TYPES.find(([k]) => k === (e.type || "").toLowerCase()) || [0, "Other"])[1]; (groups[t] = groups[t] || []).push(e); }
    const order = ["People", "Organisations", "Places", "Dates", "Events", "Objects", "Programs", "Concepts", "Documents", "Other"];
    const claims = groups.Claims || [];
    h += order.filter(t => groups[t]).map(t => `<div class="etype t-${t}">${t}</div><div class="chips t-${t}">` + groups[t].map(e =>
      `<span class="chip" data-id="${e.id}" title="${esc(e.quote || e.name)}">${esc(e.name)}` +
      (e.documents ? ` <b>+${e.documents}</b>` : "") + `</span>`).join("") + `</div>`).join("") +
      (claims.length ? `<div class="etype t-Claims">Claims</div><div class="t-Claims">` + claims.map(e => `<span class="chip claim" data-id="${e.id}">` +
        `${esc(e.name)}${e.documents ? ` <b>+${e.documents}</b>` : ""}</span>`).join("") + `</div>` : "") +
      `<div class="k" style="margin-top:4px">+N: other documents naming it. Click a name to mark it on the page.</div><div id="entdetail"></div>`;
  } else h += `<p class="empty">No graph entities cited on this page${DOC.kind === "book" ? " (books are graphed from your highlights and notes)" : ""}.</p>`;
  if (d.families && d.families.length) {
    h += `<h3>Report family</h3>` + d.families.map(f => `<div class="k">sighting ${f.sighting}: ` +
      `<a href="${q(`/families/${f.family_id}`)}">${esc(f.family)}</a>${f.kind ? ` · ${esc(f.kind)}` : ""}</div>` +
      f.similar.map(r => `<div class="it"><a href="${q(`/doc/${r.doc}`, {p: r.idx, s: r.sighting})}">${esc(r.date || "undated")} · ${esc(r.place || r.title)}</a>` +
        ` <span class="k">${esc(r.title)}</span><div class="qt">${esc(r.quote)}</div></div>`).join("")).join("");
  }
  h += `<h3>Same incident elsewhere</h3>`;
  h += d.incidents.length ? d.incidents.map(ev => `<div class="k">${esc(ev.date || "undated")} · ${esc(ev.place || "")} · ` +
      `${ev.documents} document(s) · <a href="${q("/atlas", {s: ev.reports[0].sighting})}">atlas</a></div>` +
      ev.reports.map(r => `<div class="it"><a href="${q(`/doc/${r.doc}`, {p: r.idx, s: r.sighting})}">${esc(r.title)}</a>` +
        ` <span class="k">${pg(r.label, r.idx)}${r.date ? " · " + esc(r.date) : ""}</span>` +
        (r.quote ? `<div class="qt">“${esc(r.quote)}”</div>` : "") + `</div>`).join("")).join("")
    : `<p class="empty">${current && current.sightings && current.sightings.length ? "The sightings on this page aren't joined to reports in other documents." : "No sightings on this page."}</p>`;
  h += `<h3>Similar passages</h3>`;
  h += d.similar.length ? d.similar.map(r => `<div class="it"><a href="${docLink(r.doc, r.idx, r.quote)}">${esc(r.title)}</a>` +
      ` <span class="k">${pg(r.label, r.idx)} · ${Math.round(r.score * 100)}%</span><div class="qt">${esc(r.quote)}</div></div>`).join("")
    : `<p class="empty">No indexed text on this page to compare.</p>`;
  X.innerHTML = h;
  X.querySelectorAll(".chip").forEach(c => c.onclick = () => {
    const e = ents.find(x => x.id === +c.dataset.id);
    selEnt = selEnt === e.id ? null : e.id;
    if (selEnt && e.quote) { quote = e.quote; markPage(); }
    entDetail();
  });
  entDetail();
}
function markPage() {          // re-mark the current page (text and image boxes) without reloading the panel
  if (current) { $("#text").innerHTML = highlight(current.text || ""); const m = $("#text mark"); if (m) m.scrollIntoView({block: "center"}); }
  document.querySelectorAll(".imgwrap .box").forEach(b => b.remove());
  boxes(DOC.pages[pos]);
}
function tab(name) {
  document.querySelectorAll("#side .tabs button").forEach(b => b.classList.toggle("on", b.dataset.tab === name));
  $("#xref").hidden = name !== "xref"; $("#ask").hidden = name !== "ask";
  try { localStorage.setItem("pv-tab", name); } catch (e) {}
  if (name === "ask") { loadChat(); $("#askt").focus(); }
}
document.querySelectorAll("#side .tabs button").forEach(b => b.onclick = () => tab(b.dataset.tab));
function togglePanel() {
  document.body.classList.toggle("noside");
  try { localStorage.setItem("pv-side", document.body.classList.contains("noside") ? "off" : "on"); } catch (e) {}
  size();
}
$("#b-side").onclick = togglePanel;
try { if (localStorage.getItem("pv-side") === "off") document.body.classList.add("noside"); } catch (e) {}

// Ask: a conversation per document, through the web chat's routes
let conv = null, chatLoaded = false, busy = false;
function md(text) {        // a little markdown: paragraphs, bullets, **bold**, *italic*, page citations
  const blocks = esc(text).split(/\\n{2,}/);
  return blocks.map(b => {
    const lines = b.split("\\n");
    if (lines.every(l => /^\\s*[-*] /.test(l))) return "<ul>" + lines.map(l => "<li>" + l.replace(/^\\s*[-*] /, "") + "</li>").join("") + "</ul>";
    return "<p>" + lines.join("<br>") + "</p>";
  }).join("").replace(/\\*\\*([^*]+)\\*\\*/g, "<b>$1</b>").replace(/(^|[^*])\\*([^*\\n]+)\\*/g, "$1<i>$2</i>")
    .replace(/\\[doc (\\d+),? p\\. ?([^\\]]+)\\]/g, (m, d, l) => `<a class="cite" href="${q(`/doc/${d}`, {label: l.trim()})}" title="document ${d}">doc ${d} p. ${l}</a>`)
    .replace(/\\[pp?\\. ?([^\\]]+)\\]/g, (m, l) => l.split(/[,;] ?/).map(x => { const lab = x.trim().split(/[–-]/)[0].trim();
      const i = DOC.pages.findIndex(p => p.label === lab);
      return i < 0 ? `[p. ${x}]` : `<a class="cite" href="#" data-pos="${i}">p. ${x}</a>`; }).join(" "));
}
function wireCites(el) { el.querySelectorAll("a.cite[data-pos]").forEach(a => a.onclick = e => { e.preventDefault(); show(+a.dataset.pos); }); }
function addMsg(role, html) {
  const el = document.createElement("div"); el.className = "msg " + role; el.innerHTML = html;
  $("#msgs").appendChild(el); $("#msgs").scrollTop = $("#msgs").scrollHeight; wireCites(el); return el;
}
function saveButton(el, question, answer, pageIdx, model) {
  if (!el || !answer.trim()) return;
  const b = document.createElement("button"); b.className = "savenote"; b.textContent = "Save to page notes";
  b.title = "keep this answer as a note on the page it was asked from (tag: ask)";
  b.onclick = async () => { b.disabled = true;
    try { await post(`/doc/${DOC.id}/note`, {page: pageIdx, question, answer, model}); b.textContent = "Saved as a note ✓"; }
    catch (e) { b.disabled = false; b.textContent = "Couldn't save: " + e.message; } };
  el.appendChild(b);
}
async function loadChat() {
  if (chatLoaded) return; chatLoaded = true;
  try {
    const d = await (await fetch(q(`/doc/${DOC.id}/chat`))).json();
    conv = d.id;
    if (!d.messages.length) addMsg("meta", `Ask anything about <b>${esc(DOC.title)}</b>. Answers come from this document first, with page links; ask for the wider library when you want it. The page you're on is sent with each question.`);
    let lastQ = "";
    for (const m of d.messages) {
      if (m.role === "user") { lastQ = m.content; addMsg("user", esc(m.content)); }
      else if (m.role === "assistant") saveButton(addMsg("assistant", md(m.content)), lastQ, m.content, DOC.pages[pos] ? DOC.pages[pos].idx : 0, m.model || "");
      else if (m.role === "tool") addMsg("tool", "⚙ " + esc((m.content.split("\\n")[0] || "").replace(/\\*\\*/g, "")));
      else if (m.role === "system") addMsg("err", esc(m.content.replace(/\\*\\*|`/g, "")));
    }
    if (d.running) { addMsg("meta", "A reply is still being written…"); follow(fetch(q(`/chat/c/${conv}/live`, {from: 0}))); }
  } catch (e) { addMsg("err", "Couldn't load the conversation: " + esc(e.message)); }
}
async function follow(respPromise, question = "", pageIdx = null) {
  busy = true; $("#askb").disabled = true;
  let cur = null, text = "", model = "", whole = "", lastEl = null;
  try {
    const resp = await respPromise;
    if (!resp.ok) { const j = await resp.json().catch(() => ({})); throw new Error(j.error || `HTTP ${resp.status}`); }
    const rd = resp.body.getReader(), dec = new TextDecoder(); let buf = "";
    for (;;) {
      const {value, done} = await rd.read(); if (done) break;
      buf += dec.decode(value, {stream: true}); let nl;
      while ((nl = buf.indexOf("\\n")) >= 0) {
        const line = buf.slice(0, nl); buf = buf.slice(nl + 1); if (!line.trim()) continue;
        const ev = JSON.parse(line);
        if (ev.t === "meta") { model = ev.model || ""; addMsg("meta", `${esc(ev.model)}${ev.note ? " · " + esc(ev.note) : ""}`); }
        else if (ev.t === "text") { if (!cur) { cur = addMsg("assistant", ""); lastEl = cur; text = ""; } text += ev.v; whole += ev.v; cur.innerHTML = md(text); wireCites(cur);
          $("#msgs").scrollTop = $("#msgs").scrollHeight; }
        else if (ev.t === "call") { cur = null; addMsg("tool", "⚙ " + esc(ev.label)); }
        else if (ev.t === "result" && !ev.ok) addMsg("tool", "✗ " + esc((ev.v || "").split("\\n")[0]));
        else if (ev.t === "error") addMsg("err", esc(ev.v));
        else if (ev.t === "final") { if (ev.budget_hit) addMsg("meta", `Stopped after ${ev.steps} tool steps.`);
          if (question && pageIdx !== null) saveButton(lastEl, question, whole, pageIdx, model); }
      }
    }
  } catch (e) { addMsg("err", esc(e.message)); }
  finally { busy = false; $("#askb").disabled = false; }
}
async function ask(text) {
  text = text.trim(); if (!text || busy) return;
  tab("ask");
  if (!conv) { try { conv = (await post("/chat/new", {doc_id: DOC.id})).id; } catch (e) { addMsg("err", esc(e.message)); return; } }
  addMsg("user", esc(text) + ` <span class="k">· on p. ${esc(DOC.pages[pos] ? DOC.pages[pos].label : "")}</span>`);
  $("#askt").value = "";
  const pageIdx = DOC.pages[pos] ? DOC.pages[pos].idx : null, scope = $("#askscope").value;
  if (scope !== "doc") $("#msgs").lastElementChild.insertAdjacentHTML("beforeend", ` <span class="k">· asking ${scope === "collection" ? "the whole collection" : "the whole library"}</span>`);
  await follow(fetch(q("/chat/send"), {method: "POST", headers: {"Content-Type": "application/json"},
    body: JSON.stringify({conversation_id: conv, text, doc: {id: DOC.id, page: pageIdx, scope}})}), text, pageIdx);
}
$("#askf").onsubmit = e => { e.preventDefault(); ask($("#askt").value); };
$("#askt").addEventListener("keydown", e => { if (e.key === "Enter" && !e.shiftKey) { e.preventDefault(); ask($("#askt").value); } });
document.querySelectorAll(".quick button").forEach(b => b.onclick = () => ask(b.dataset.q));
(() => { const o = $("#askscope option[value=collection]");
  if (DOC.collection) o.textContent = `the whole collection (${DOC.collection})`; else o.disabled = true; })();
try { if (localStorage.getItem("pv-tab") === "ask") tab("ask"); } catch (e) {}
find ? search(find) : show(pos);
</script>"""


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
