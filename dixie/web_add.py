"""Web page: add documents to the library from the browser (/add).

Files are sent one per request as the raw body (no multipart), so the server can refuse a file that is too big
before reading it, check what it really is from its first bytes, and stream it to disk while hashing it.
Content already in the library is reported as a duplicate straight away. New files go into a queue that the
web thread imports one at a time through the normal importer (OCR, vision, provenance, collection settings);
the page polls each file's status. "Process after import" then runs the same chain as `dixie process -c`.

Routes (all need the token; POSTs also this page's own origin):
  GET  /add                     the page
  POST /add/upload?name=&collection=&tags=&process=0|1   body: the file's bytes
  GET  /add/status              status of this session's recent files
"""
from __future__ import annotations

import asyncio
import hashlib
import json
import os
import time
from pathlib import Path

PAGE = ("add", "Add documents", "Upload PDFs, EPUBs, images and text into a collection; scans are OCR'd.")

MAX_MB = int(os.environ.get("DIXIE_WEB_UPLOAD_MB", "200"))
TEXT_TYPES = {".txt", ".md", ".csv", ".json", ".html", ".htm", ".xml"}
IMAGE_SIG = ((b"\x89PNG\r\n\x1a\n", ".png"), (b"\xff\xd8\xff", ".jpg"), (b"GIF87a", ".gif"), (b"GIF89a", ".gif"),
             (b"II*\x00", ".tif"), (b"MM\x00*", ".tif"))
OFFICE_ZIP = {".docx", ".xlsx", ".pptx"}
KEEP_JOBS = 300


def sniff(head: bytes, name: str) -> tuple[str | None, str]:
    """What the file really is, from its first bytes: (suffix to store it under, '') or (None, reason)."""
    suffix = Path(name).suffix.lower()
    if b"%PDF-" in head[:1024]:
        return ".pdf", ""
    if head.startswith(b"PK\x03\x04"):
        if b"mimetypeapplication/epub+zip" in head[:200]:
            return ".epub", ""
        if suffix in OFFICE_ZIP:
            return suffix, ""
        return None, "a zip archive (only EPUB and Word/Excel/PowerPoint files are taken here)"
    for sig, ext in IMAGE_SIG:
        if head.startswith(sig):
            return (suffix if suffix in (".jpg", ".jpeg") and ext == ".jpg" else
                    suffix if suffix in (".tif", ".tiff") and ext == ".tif" else ext), ""
    if head[:4] == b"RIFF" and head[8:12] == b"WEBP":
        return ".webp", ""
    if suffix in TEXT_TYPES:
        if b"\x00" in head:
            return None, f"says {suffix} but holds binary data"
        try:
            head[:-4].decode("utf-8")           # the cut may split a character at the very end
        except UnicodeDecodeError:
            try:
                head.decode("latin-1")
            except UnicodeDecodeError:
                return None, "not readable text"
        return suffix, ""
    if suffix == ".pdf":
        return None, "says .pdf but is not a PDF"
    return None, f"not a supported file ({suffix or 'no extension'}): PDF, EPUB, images, Word/Excel/PowerPoint, " \
                 f"text, Markdown, CSV, JSON, HTML"


def stored_name(name: str, suffix: str) -> str:
    from .upload import safe_name
    n = safe_name(name)
    return n if Path(n).suffix.lower() == suffix else f"{Path(n).stem or 'upload'}{suffix}"


def routes(env) -> list:
    from starlette.responses import HTMLResponse, JSONResponse
    from starlette.routing import Route

    from . import usage
    from .pageview import STYLE, _h
    from .profile import load_profile
    from .rag import RAG
    from .web_chat import same_origin

    state: dict = {"jobs": {}, "order": [], "queue": None, "worker": None, "pending": set()}

    def bad(msg: str, code: int = 400):
        return JSONResponse({"error": msg}, status_code=code, headers=env.headers)

    def workspace() -> Path:
        return (env.profile or load_profile(None)).workspace_path

    async def ctx():
        repo = await env.repo()
        if "rag" not in state:
            state["rag"] = RAG(repo, workspace())
        return repo, state["rag"]

    def job(**kw) -> dict:
        j = {"id": len(state["order"]) + 1, "at": time.time(), "status": "queued", "doc_id": None, "message": "", **kw}
        state["jobs"][j["id"]] = j
        state["order"].append(j["id"])
        for old in state["order"][:-KEEP_JOBS]:
            state["jobs"].pop(old, None)
        state["order"] = state["order"][-KEEP_JOBS:]
        return j

    async def worker():
        """Import queued files one at a time; then process the collections that asked for it."""
        from .feeds import run_chain
        from .importer import ImportOptions, import_drop
        from .media import MediaOptions
        repo, rag = await ctx()
        usage.SINK_CTX.set(repo.record_usage)          # model calls in these imports are recorded too
        q: asyncio.Queue = state["queue"]
        while True:
            j = await q.get()
            try:
                j["status"] = "importing"
                opts = ImportOptions(tags=j["tags"], collection=j["collection"], folder_tags=False,
                                     created_by="web upload", media=MediaOptions(repo=repo))
                res = (await import_drop(repo, rag, j["path"], workspace(), opts))[-1]
                j["doc_id"], j["message"] = res.doc_id, res.message
                j["status"] = {"imported": "done", "duplicate": "duplicate"}.get(res.status, "failed")
                if j["status"] == "done" and j["process"] and j["collection"]:
                    state["pending"].add(j["collection"])
                    j["status"], j["message"] = "waiting to process", (res.message + "; " if res.message else "") + \
                        "processing starts when the queue is empty"
            except Exception as exc:
                j["status"], j["message"] = "failed", f"{type(exc).__name__}: {exc}"[:300]
            finally:
                q.task_done()
            if q.empty() and state["pending"]:
                for coll in sorted(state["pending"]):
                    waiting = [x for x in state["jobs"].values() if x["collection"] == coll
                               and x["status"] == "waiting to process"]
                    for x in waiting:
                        x["status"] = "processing"
                    async def say(msg: str) -> None:
                        for x in waiting:
                            x["message"] = msg[:200]
                    try:
                        out = await run_chain(repo, rag, workspace(), coll, say)
                        note, status = "processed: " + "; ".join(out), "done"
                    except Exception as exc:
                        note, status = f"processing failed: {type(exc).__name__}: {exc}"[:300], "done"
                    for x in waiting:
                        x["status"], x["message"] = status, note
                state["pending"].clear()

    def ensure_worker():
        if state["queue"] is None:
            state["queue"] = asyncio.Queue()
        if state["worker"] is None or state["worker"].done():
            state["worker"] = asyncio.get_running_loop().create_task(worker())

    async def page(request):
        if not env.authorized(request):
            return env.denied()
        repo, _ = await ctx()
        colls = [c.name for c in await repo.list_collections()]
        t = request.query_params["t"]
        from .web_nav import TOPBAR_CSS, topbar
        html = (ADD.replace("__STYLE__", STYLE).replace("__TITLE__", _h(env.title)).replace("__T__", _h(t))
                .replace("__TOPBAR__", TOPBAR_CSS + topbar(t, "Add documents", active="add", site=env.title))
                .replace("__CHIPS__", "".join(f'<button type="button" class="pill cc">{_h(c)}</button>' for c in colls[:16]))
                .replace("__MAX__", str(MAX_MB))
                .replace("__COLLS__", "".join(f"<option>{_h(c)}</option>" for c in colls))
                .replace("__CFG__", json.dumps({"token": t, "max": MAX_MB * 1024 * 1024}).replace("<", "\\u003c")))
        return HTMLResponse(env.skeleton(html), headers=env.headers)

    async def upload(request):
        if not env.authorized(request) or not same_origin(request):
            return bad("needs the token and this page's origin", 403)
        ctype = request.headers.get("content-type", "").split(";")[0].strip()
        if ctype not in ("application/octet-stream", ""):
            return bad("send the file's bytes as application/octet-stream", 415)
        limit = MAX_MB * 1024 * 1024
        try:
            length = int(request.headers.get("content-length") or -1)
        except ValueError:
            length = -1
        if length < 0:
            return bad("the size must be given (Content-Length)", 411)
        if length > limit:
            return bad(f"too big: {length / 1048576:.0f} MB; the limit is {MAX_MB} MB per file", 413)
        if length == 0:
            return bad("empty file")
        qp = request.query_params
        name = qp.get("name", "upload")[:300]
        collection = " ".join(qp.get("collection", "").split())[:120] or None
        tags = [t.lstrip("#").lower() for t in qp.get("tags", "").replace(",", " ").split() if t.strip("#")][:20]
        process = qp.get("process") == "1"
        if process and not collection:
            return bad("processing after import needs a collection")
        repo, _ = await ctx()
        folder = workspace() / "uploads" / "web"
        folder.mkdir(parents=True, exist_ok=True)
        tmp = folder / f".part-{os.getpid()}-{time.monotonic_ns()}"
        sha, got, suffix = hashlib.sha256(), 0, None
        head = b""
        try:
            with open(tmp, "wb") as out:
                async for chunk in request.stream():
                    if not chunk:
                        continue
                    got += len(chunk)
                    if got > limit or got > length:
                        return bad(f"too big: more than {MAX_MB} MB" if got > limit else "more data than announced", 413)
                    if suffix is None:
                        head += chunk
                        if len(head) < 4096 and got < length:
                            continue                   # wait for enough bytes to tell what it is
                        suffix, why = sniff(head[:8192], name)
                        if suffix is None:
                            return bad(f"{name}: {why}", 415)
                        out.write(head)
                        sha.update(head)
                        head = b""
                        continue
                    out.write(chunk)
                    sha.update(chunk)
                if suffix is None and head:           # a file smaller than one read
                    suffix, why = sniff(head, name)
                    if suffix is None:
                        return bad(f"{name}: {why}", 415)
                    out.write(head)
                    sha.update(head)
            if got != length:
                return bad("the upload was cut short", 400)
            digest = sha.hexdigest()
            dup = await repo.find_document_by_hash(digest)
            if dup:
                msg = "already in the library"
                if collection and dup[2] is None:
                    coll = await repo.ensure_collection(collection)
                    await repo.set_document_collection([dup[0]], coll.id)
                    msg += f"; moved into {coll.name}"
                j = job(name=name, collection=collection, tags=tags, process=False, path=None)
                j.update(status="duplicate", doc_id=dup[0], message=msg, title=dup[1])
                return JSONResponse(j, headers=env.headers)
            from .upload import unique_path
            final = unique_path(folder, stored_name(name, suffix))
            os.replace(tmp, final)
            tmp = None
        finally:
            if tmp is not None and tmp.exists():
                tmp.unlink()
        j = job(name=name, collection=collection, tags=tags, process=process, path=str(final), size=got)
        ensure_worker()
        await state["queue"].put(j)
        return JSONResponse({k: v for k, v in j.items() if k != "path"}, headers=env.headers)

    async def status(request):
        if not env.authorized(request):
            return env.denied()
        want = {int(x) for x in request.query_params.get("ids", "").split(",") if x.strip().isdigit()}
        jobs = [{k: v for k, v in state["jobs"][i].items() if k != "path"}
                for i in state["order"] if i in state["jobs"] and (not want or i in want)]
        return JSONResponse({"jobs": jobs, "queued": state["queue"].qsize() if state["queue"] else 0},
                            headers=env.headers)

    return [Route("/add", page), Route("/add/upload", upload, methods=["POST"]), Route("/add/status", status)]


ADD = """<title>Add documents · __TITLE__</title>
<style>__STYLE__
main { max-width: 1240px; margin: 0 auto; padding: 22px 24px 60px; display: grid; gap: 16px }
.stat { align-content: start }
.k { font-size: 13px; color: var(--ink-2) }
.opts { display: grid; gap: 12px }
.opts h2, .listcard h2 { margin: 0; font-size: 15px }
#drop { border: 2px dashed color-mix(in srgb, var(--accent) 45%, var(--rule)); border-radius: 12px; padding: 40px 16px;
  text-align: center; background: var(--surface); cursor: pointer; display: grid;
  gap: 4px; justify-items: center; transition: background .12s, border-color .12s }
#drop .ico { font-size: 30px; line-height: 1; color: var(--accent) }
#drop b { font-size: 17px }
#drop:hover { border-color: var(--accent) }
#drop:focus-visible, #drop.over { border-color: var(--accent); border-style: solid; outline: none;
  background: var(--accent-soft); color: var(--accent) }
.filters label { display: grid; gap: 4px; font-size: 13px; color: var(--ink-2); flex: 1 1 240px; min-width: 0 }
.filters label input { height: 34px; padding: 0 10px; border-radius: 8px; width: 100% }
label.check { display: flex; gap: 8px; align-items: flex-start; font-size: 13px; color: var(--ink-2) }
label.check input { margin-top: 3px }
.ccs { display: flex; flex-wrap: wrap; gap: 6px } .ccs:empty { display: none }
.ccs .cc { cursor: pointer; color: var(--ink-2); background: var(--surface) }
.ccs .cc:hover, .ccs .cc.on { color: var(--accent); background: var(--accent-soft) }
.listcard { display: grid; gap: 10px }
.listcard:has(tbody:empty) { display: none }
.listhead { display: flex; justify-content: space-between; align-items: center; gap: 10px; flex-wrap: wrap }
progress { width: 120px; max-width: 100%; accent-color: var(--accent) }
td.name { overflow-wrap: anywhere; font-weight: 600 } td.det { color: var(--ink-2); font-size: 13px; overflow-wrap: anywhere }
#summary:empty { display: none }
@media (max-width: 900px) { main { padding: 16px 16px 40px } }
@media (max-width: 480px) { .statgrid { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px } .stat { padding: 10px 12px }
  .stat .sub { display: none } .stat .val { font-size: 19px }
  table.tbl { table-layout: fixed } table.tbl th, table.tbl td { padding: 8px } th.stc { width: 118px } }
</style>
__TOPBAR__
<main>
  <div class="phead"><div><h1>Add documents</h1><p>PDF (scans are OCR'd), EPUB, images, Word/Excel/PowerPoint, text, Markdown, CSV, JSON
    and HTML, up to __MAX__ MB each.</p></div>
    <a class="btn ghost" href="/library?t=__T__&amp;sort=added">Library, newest first</a></div>
  <div class="statgrid" aria-live="polite">
    <div class="stat g3"><span class="lab">In progress</span><span class="val" id="n-open">0</span><span class="sub">uploading, importing or processing</span></div>
    <div class="stat g2"><span class="lab">Imported</span><span class="val" id="n-done">0</span><span class="sub">in the library now</span></div>
    <div class="stat"><span class="lab">Already there</span><span class="val" id="n-dup">0</span><span class="sub">same content, not imported twice</span></div>
    <div class="stat g1"><span class="lab">Failed</span><span class="val" id="n-fail">0</span><span class="sub">see the reason in the list</span></div>
  </div>
  <div class="card opts">
    <div class="filters">
      <label>Collection (pick one or type a new name)
        <input id="coll" list="colls" placeholder="e.g. UAP books" autocomplete="off"><datalist id="colls">__COLLS__</datalist></label>
      <label>Tags (optional, separated by spaces)<input id="tags" placeholder="hearings 2023" autocomplete="off"></label>
    </div>
    <div class="ccs" aria-label="Existing collections">__CHIPS__</div>
    <label class="check"><input type="checkbox" id="proc"> <span>Process after import: graph, sightings, places, sky checks
      and incidents for the collection (the same as <code>process -c</code>). Uses the model and can take a long time;
      needs a collection.</span></label>
  </div>
  <div id="drop" role="button" tabindex="0" aria-describedby="drophelp">
    <span class="ico" aria-hidden="true">⇪</span>
    <b>Drop files here</b><span>or press Enter / click to choose</span><div id="drophelp" class="k">several files at once are fine.
    Files already in the library are recognised by their content and not imported twice. Imports run one at a time on the
    server; you can leave this page and they carry on.</div></div>
  <input id="pick" type="file" multiple hidden>
  <div class="listcard">
    <div class="listhead"><h2>Files</h2><div class="k" id="summary" aria-live="polite"></div></div>
    <div class="tblwrap"><table class="tbl"><thead><tr><th>File</th><th class="stc">Status</th><th>Details</th></tr></thead><tbody id="rows"></tbody></table></div>
  </div>
  <p class="k" style="margin:0">When they're in: <a href="/library?t=__T__&amp;sort=added">the library, newest first</a> ·
    <a href="/news?t=__T__">news feeds</a> bring in web articles on a schedule.</p>
</main>
<script>
(() => {
const CFG = __CFG__, T = CFG.token;
const $ = id => document.getElementById(id);
const esc = s => String(s ?? "").replace(/[&<>"]/g, c => ({"&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;"}[c]));
const rows = new Map();          // local key -> {tr, job}
let n = 0, polling = null;
const LABEL = {queued: "queued", importing: "importing…", "waiting to process": "imported, waiting to process",
               processing: "processing…", done: "done", duplicate: "already there", failed: "failed"};
const PILL = {done: "ok", duplicate: "muted", failed: "bad", queued: "info", uploading: "info"};
function draw(key, name, status, detail, pct) {
  let r = rows.get(key);
  if (!r) { const tr = document.createElement("tr"); $("rows").prepend(tr); r = {tr}; rows.set(key, r); }
  r.status = status;
  r.tr.innerHTML = `<td class="name">${esc(name)}</td><td class="st ${esc(status)}">` +
    (pct != null ? `<progress max="100" value="${pct}" aria-label="uploading ${esc(name)}">${pct}%</progress>`
                 : `<span class="pill dot ${PILL[status] || "warn"}">${esc(LABEL[status] || status)}</span>`) +
    `</td><td class="det">${detail || ""}</td>`;
  tally();
}
function tally() {
  const c = {open: 0, done: 0, duplicate: 0, failed: 0};
  for (const r of rows.values()) { if (r.status in c) c[r.status]++; else c.open++; }
  $("n-open").textContent = c.open; $("n-done").textContent = c.done; $("n-dup").textContent = c.duplicate; $("n-fail").textContent = c.failed;
}
function docLink(j) { return j.doc_id ? `<a href="/doc/${j.doc_id}?t=${encodeURIComponent(T)}">open document ${j.doc_id}</a>` : ""; }
function detail(j) { return [docLink(j), esc(j.message)].filter(Boolean).join(" · "); }
function send(file) {
  const key = "f" + (++n);
  if (file.size > CFG.max) { draw(key, file.name, "failed", `too big: the limit is ${Math.round(CFG.max / 1048576)} MB`); return; }
  draw(key, file.name, "uploading", "", 0);
  const qs = new URLSearchParams({t: T, name: file.name, collection: $("coll").value.trim(), tags: $("tags").value.trim(),
                                  process: $("proc").checked ? "1" : "0"});
  const x = new XMLHttpRequest();
  x.open("POST", "/add/upload?" + qs);
  x.setRequestHeader("Content-Type", "application/octet-stream");
  x.upload.onprogress = e => { if (e.lengthComputable) draw(key, file.name, "uploading", "", Math.round(100 * e.loaded / e.total)); };
  x.onload = () => {
    let j = {}; try { j = JSON.parse(x.responseText); } catch (e) {}
    if (x.status !== 200) { draw(key, file.name, "failed", esc(j.error || `HTTP ${x.status}`)); return; }
    rows.get(key).job = j.id; draw(key, file.name, j.status, detail(j)); poll();
  };
  x.onerror = () => draw(key, file.name, "failed", "the connection dropped");
  x.send(file);
}
function sendAll(files) {
  if ($("proc").checked && !$("coll").value.trim()) { $("summary").textContent = "Processing after import needs a collection: pick or type one first."; $("coll").focus(); return; }
  [...files].forEach(send);
}
async function poll() {
  if (polling) return;
  polling = setInterval(async () => {
    const ids = [...rows.values()].map(r => r.job).filter(Boolean);
    if (!ids.length) return;
    const r = await fetch(`/add/status?${new URLSearchParams({t: T, ids: ids.join(",")})}`);
    if (!r.ok) return;
    const d = await r.json();
    const by = new Map(d.jobs.map(j => [j.id, j]));
    let open = 0;
    for (const [key, row] of rows) {
      const j = by.get(row.job); if (!j) continue;
      draw(key, j.name, j.status, detail(j));
      if (!["done", "duplicate", "failed"].includes(j.status)) open++;
    }
    $("summary").textContent = open ? `${open} file(s) still in progress on the server` : "all finished";
    if (!open) { clearInterval(polling); polling = null; }
  }, 2000);
}
const drop = $("drop"), pick = $("pick");
drop.onclick = () => pick.click();
drop.onkeydown = e => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); pick.click(); } };
pick.onchange = () => { sendAll(pick.files); pick.value = ""; };
["dragenter", "dragover"].forEach(t => drop.addEventListener(t, e => { e.preventDefault(); drop.classList.add("over"); }));
["dragleave", "drop"].forEach(t => drop.addEventListener(t, e => { e.preventDefault(); drop.classList.remove("over"); }));
drop.addEventListener("drop", e => sendAll(e.dataTransfer.files));
document.querySelectorAll(".ccs .cc").forEach(b => b.onclick = () => { $("coll").value = b.textContent; syncChips(); });
function syncChips() { const v = $("coll").value.trim(); document.querySelectorAll(".ccs .cc").forEach(b => b.classList.toggle("on", b.textContent === v)); }
$("coll").addEventListener("input", syncChips);
// imports started earlier (this page reloaded, or left and come back): show them and keep following
fetch(`/add/status?${new URLSearchParams({t: T})}`).then(r => r.ok ? r.json() : {jobs: []}).then(d => {
  for (const j of d.jobs) { const key = "j" + j.id; draw(key, j.name, j.status, detail(j)); rows.get(key).job = j.id; }
  if (d.jobs.some(j => !["done", "duplicate", "failed"].includes(j.status))) poll();
}).catch(() => {});
})();
</script>"""
