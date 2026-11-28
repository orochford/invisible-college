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

from .assets import asset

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


ADD = asset("add.html")   # the page template (shared with the Go server)
