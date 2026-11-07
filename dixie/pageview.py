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


async def library_rows(repo, q: str = "", collection: str = "", limit: int = 300) -> tuple[list[dict], list[str]]:
    where, args = [], []
    for w in q.split()[:8]:
        args.append(f"%{w}%")
        where.append(f"(d.title ILIKE ${len(args)} OR coalesce(d.author,'') ILIKE ${len(args)})")
    if collection:
        args.append(collection)
        where.append(f"c.name=${len(args)}")
    async with repo.db.acquire() as c:
        rows = await c.fetch(
            "SELECT d.id, d.title, d.kind, d.author, d.published, c.name AS collection, "
            "(SELECT count(*) FROM doc_pages p WHERE p.document_id=d.id) AS pages, d.meta->>'original_path' AS path "
            "FROM documents d LEFT JOIN collections c ON c.id=d.collection_id"
            + (" WHERE " + " AND ".join(where) if where else "")
            + f" ORDER BY c.name NULLS LAST, d.title LIMIT {int(limit)}", *args)
        colls = [r["name"] for r in await c.fetch("SELECT name FROM collections ORDER BY name")]
    return [dict(r) for r in rows], colls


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
:root { --paper: #eef1f2; --surface: #fbfcfc; --ink: #14202a; --ink-2: #4b5965; --ink-3: #6f7c86; --rule: #d5dcdf;
  --accent: #1f5f8f; --mark: #ffe08a; --mark-2: #b8e0ff; --box: rgba(255, 196, 0, .38) }
@media (prefers-color-scheme: dark) { :root { --paper: #10171d; --surface: #151e25; --ink: #e6ecef; --ink-2: #a9b6bf;
  --ink-3: #82909a; --rule: #26323b; --accent: #6fb0e3; --mark: #6b5310; --mark-2: #1d4a6b; --box: rgba(255, 196, 0, .32) } }
* { box-sizing: border-box }
body { background: var(--paper); color: var(--ink); font: 15px/1.5 "Helvetica Neue", Arial, sans-serif; margin: 0 }
a { color: var(--accent) }
.mono { font: 12px/1.45 ui-monospace, Menlo, monospace }
button, input, select { font: inherit; color: var(--ink); background: var(--surface); border: 1px solid var(--rule);
  border-radius: 4px; padding: 4px 9px }
button { cursor: pointer } button:hover, button:focus-visible { border-color: var(--accent); outline: none }
button:disabled { opacity: .45; cursor: default }
"""

LIBRARY = """<title>Library · __TITLE__</title>
<style>__STYLE__
main { max-width: 1100px; margin: 0 auto; padding: 24px 16px; display: grid; gap: 14px }
h1 { margin: 0; font-size: 22px; text-transform: uppercase; letter-spacing: .02em }
form { display: flex; gap: 8px; flex-wrap: wrap } form input[type=search] { flex: 1; min-width: 220px }
table { border-collapse: collapse; width: 100%; background: var(--surface); border: 1px solid var(--rule) }
th, td { text-align: left; padding: 6px 10px; border-bottom: 1px solid var(--rule); vertical-align: top }
th { font-size: 12px; text-transform: uppercase; letter-spacing: .04em; color: var(--ink-2) }
td.n { text-align: right; font-variant-numeric: tabular-nums; color: var(--ink-2) }
.k { font-size: 12px; color: var(--ink-3) }
</style>
<main>
  <div><a href="/?t=__T__">← __TITLE__</a> · <a href="/add?t=__T__">Add documents</a> · <a href="/news?t=__T__">News feeds</a></div>
  <h1>Library</h1>
  <form method="get" action="/library"><input type="hidden" name="t" value="__T__">
    <input type="search" name="q" value="__Q__" placeholder="title or author words" autofocus>
    <select name="c"><option value="">all collections</option>__COLLS__</select><button>Search</button></form>
  <div class="k">__COUNT__</div>
  <table><thead><tr><th>document</th><th>collection</th><th>kind</th><th>pages</th></tr></thead>
  <tbody>__ROWS__</tbody></table>
</main>"""

DOC = """<title>__DOCTITLE__ · __TITLE__</title>
<style>__STYLE__
body { height: 100vh; display: grid; grid-template-rows: auto 1fr; overflow: hidden }
header { display: flex; gap: 10px; align-items: center; flex-wrap: wrap; padding: 8px 14px; background: var(--surface);
  border-bottom: 1px solid var(--rule) }
header .t { flex: 1; min-width: 220px } header .t b { display: block; font-size: 15px; line-height: 1.25 }
header .t span { font-size: 12px; color: var(--ink-2) }
.nav { display: flex; gap: 6px; align-items: center } .nav input { width: 64px; text-align: center }
#split { display: grid; grid-template-columns: var(--left, 58%) 6px 1fr; min-height: 0 }
#left { overflow: auto; background: #6b7378; position: relative; padding: 14px }
@media (prefers-color-scheme: dark) { #left { background: #0a0f13 } }
#drag { background: var(--rule); cursor: col-resize } #drag:hover { background: var(--accent) }
#right { overflow: auto; padding: 14px 18px; display: grid; align-content: start; gap: 12px }
.imgwrap { position: relative; margin: 0 auto; width: fit-content; box-shadow: 0 2px 14px rgba(0,0,0,.35) }
.imgwrap img { display: block; max-width: none; background: #fff }
.box { position: absolute; background: var(--box); mix-blend-mode: multiply; pointer-events: none; border-radius: 2px }
.none { color: #e7ecef; padding: 30px; text-align: center } .none p { color: #c8d0d5 }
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
.rb.ok { border-color: #2e8b57; color: #2e8b57 } .rb.fixed { border-color: #1f5f8f; color: var(--accent) }
.rb.dropped { border-color: #b03a2e; color: #b03a2e } .sg-dropped { color: var(--ink-3); text-decoration: line-through }
.sg-dropped .rb, .sg-dropped a { text-decoration: none; display: inline-block }
.card h3 { margin: 0 0 6px; font-size: 12px; text-transform: uppercase; letter-spacing: .05em; color: var(--ink-2) }
.card ul { margin: 0; padding-left: 18px } .card li { margin: 3px 0 }
#hits { max-height: 220px; overflow: auto } #hits a { cursor: pointer }
#ents ul { max-height: 260px; overflow: auto; columns: 2 220px } #ents li { break-inside: avoid } .k { color: var(--ink-3); font-size: 12px }
.keys { font-size: 12px; color: var(--ink-3) }
.src .tools { margin-left: auto; display: flex; gap: 6px } .src .tools button { font-size: 12px; padding: 2px 8px }
#editmsg { font-size: 13px; color: var(--ink-2); min-height: 0 } #editmsg.err { color: #b03a2e }
#editor { display: grid; gap: 8px }
#edtext { width: 100%; min-height: 55vh; font: 15px/1.6 Georgia, "Times New Roman", serif; padding: 12px 14px;
  border: 1px solid var(--accent); border-radius: 4px; background: var(--surface); color: var(--ink); resize: vertical }
.edbar { display: flex; gap: 8px; align-items: center; flex-wrap: wrap } .edbar b { font: 11px ui-monospace, monospace; opacity: .6 }
#zoomimg { position: fixed; inset: 0; background: #000d; display: none; place-items: center; z-index: 9; cursor: zoom-out }
#zoomimg img { max-width: 96vw; max-height: 96vh }
@media (max-width: 800px) { body { height: auto; overflow: auto } #split { grid-template-columns: 1fr }
  #drag { display: none } #left { max-height: 70vh } }
</style>
<header>
  <a href="/library?t=__T__" title="Library">☰</a>
  <div class="t"><b id="dtitle"></b><span id="dmeta"></span></div>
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
</header>
<div id="split">
  <div id="left"></div><div id="drag" title="drag to resize"></div>
  <div id="right">
    <div class="src" id="src"></div>
    <div id="editmsg" role="status"></div>
    <pre id="text"></pre>
    <div id="extra"></div>
    <div class="keys">← → pages · + − 0 zoom · / find · e edit the text · drag the divider to resize</div>
  </div>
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
$("#dmeta").textContent = [DOC.author, DOC.published, DOC.collection, DOC.kind, DOC.file,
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
  const ents = fetch(q(`/doc/${DOC.id}/entities/${page.idx}`)).then(r => r.ok ? r.json() : null).catch(() => null);
  const r = await fetch(q(`/doc/${DOC.id}/text/${page.idx}`));
  const d = await r.json();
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
    : '<span class="rb" title="not checked by hand yet">not reviewed</span>';
  if (d.sightings.length) extra += `<div class="card"><h3>Sightings from this page</h3><ul>` + d.sightings.map(s =>
    `<li${s.review === "dropped" ? ' class="sg-dropped"' : ""}>${badge(s.review)} ` +
    (s.review === "dropped" ? `sighting ${s.id}` : `<a href="${q("/atlas", {s: s.id})}">sighting ${s.id}</a>`) +
    ` · ${esc(s.date || "undated")} · ${esc(s.place || "")}` +
    (s.quote ? ` · <a data-quote="${esc(s.quote)}" class="hlq" href="#">show quote</a>` : "") +
    ` · <a href="${q("/review", {s: s.id})}">${s.review ? "review again" : "review it"}</a></li>`).join("") + `</ul></div>`;
  if (d.notes.length) extra += `<div class="card"><h3>Marks</h3><ul>` + d.notes.map(n =>
    `<li><b>${esc(n.kind)}</b> “${esc(n.quote.slice(0, 160))}”${n.note ? " · " + esc(n.note) : ""}</li>`).join("") + `</ul></div>`;
  $("#extra").innerHTML = extra + ($("#extra").dataset.hits || "");
  const shown = pos, e = await ents;
  if (shown === pos && e && e.entities.length)
    $("#extra").insertAdjacentHTML("afterbegin", `<div class="card" id="ents"><h3>On this page · ${e.total} in the graph</h3><ul>` +
      e.entities.map(x => `<li><a href="${q(`/graph/entity/${x.id}`)}" title="${esc(x.quote)}">${esc(x.name)}</a>` +
        ` <span class="k">${esc(x.type)} · ${x.cites} cite${x.cites === 1 ? "" : "s"}</span>` +
        (x.quote ? ` · <a data-quote="${esc(x.quote)}" class="hlq" href="#">show</a>` : "") + `</li>`).join("") +
      (e.total > e.entities.length ? `<li class="k">and ${e.total - e.entities.length} more</li>` : "") + `</ul></div>`);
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
    $("#extra").dataset.hits = `<div class="card"><h3>${hits.length} page(s) with “${esc(find)}”</h3><div id="hits"><ul>` +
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
  if (e.target.matches("input, textarea")) { if (e.key === "Escape" && e.target.matches("input")) e.target.blur(); return; }
  if (e.key === "ArrowRight" || e.key === "PageDown") show(pos + 1);
  else if (e.key === "ArrowLeft" || e.key === "PageUp") show(pos - 1);
  else if (e.key === "+" || e.key === "=") $("#zin").click(); else if (e.key === "-") $("#zout").click();
  else if (e.key === "0") setZoom(0); else if (e.key === "/") { e.preventDefault(); $("#find").focus(); }
  else if (e.key === "e") editText();
  else return; e.preventDefault();
});
(() => { const d = $("#drag"), s = $("#split"); let on = false;
  d.onpointerdown = e => { on = true; d.setPointerCapture(e.pointerId); };
  d.onpointermove = e => { if (!on) return; const pct = Math.min(85, Math.max(20, e.clientX / innerWidth * 100));
    s.style.setProperty("--left", pct + "%"); size(); };
  d.onpointerup = () => { on = false; localStorage.setItem("pv-left", s.style.getPropertyValue("--left")); }; })();
find ? search(find) : show(pos);
</script>"""


def _h(s) -> str:
    import html
    return html.escape(str(s or ""), quote=True)


def library_html(rows: list[dict], colls: list[str], q: str, coll: str, token: str, title: str) -> str:
    body = []
    for r in rows:
        suffix = Path(r["path"]).suffix.lower() if r.get("path") else ""
        has = "page images" if suffix == ".pdf" else "image" if suffix in IMAGE_TYPES else \
            "video" if suffix in VIDEO_TYPES else "text only"
        meta = " · ".join(x for x in (r.get("author"), r.get("published")) if x)
        body.append(f'<tr><td><a href="/doc/{r["id"]}?t={_h(token)}">{_h(r["title"])}</a>'
                    f'{"<div class=k>" + _h(meta) + "</div>" if meta else ""}</td><td>{_h(r["collection"] or "—")}</td>'
                    f'<td>{_h(r["kind"])} <span class="k">{has}</span></td><td class="n">{r["pages"]}</td></tr>')
    opts = "".join(f'<option{" selected" if c == coll else ""}>{_h(c)}</option>' for c in colls)
    return (LIBRARY.replace("__STYLE__", STYLE).replace("__TITLE__", _h(title)).replace("__T__", _h(token))
            .replace("__Q__", _h(q)).replace("__COLLS__", opts)
            .replace("__COUNT__", f"{len(rows)} document(s)" + (" (first 300; narrow the search)" if len(rows) >= 300 else ""))
            .replace("__ROWS__", "".join(body) or '<tr><td colspan="4">nothing matches</td></tr>'))


def doc_html(info: dict, start: int, highlight: dict, token: str, title: str) -> str:
    js = lambda v: json.dumps(v, ensure_ascii=False).replace("</", "<\\/")
    return (DOC.replace("__STYLE__", STYLE).replace("__TITLE__", _h(title)).replace("__DOCTITLE__", _h(info["title"]))
            .replace("__T__", _h(token)).replace("__TOKEN__", js(token)).replace("__DOCJSON__", js(info))
            .replace("__START__", str(int(start))).replace("__HL__", js(highlight)))
