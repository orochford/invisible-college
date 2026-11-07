"""Browser upload page: drop files from your own computer into the library over the network.

Dixie usually runs on a server you reach over SSH, so its file picker only sees the server's disk.
`/upload` starts a small web page; open it on your laptop and drop files on it. They land in the
workspace inbox and are imported straight away (the app imports them; this page only receives).

Off by default. Binds 127.0.0.1 (reach it with `ssh -L 8765:localhost:8765`) unless started with
`lan`, which binds every interface. Either way each start makes a fresh random token that has to be
in the URL, and the page goes away when you stop it or quit Dixie. Plain HTTP: use `lan` only on a
network you trust.
"""
from __future__ import annotations

import asyncio
import hmac
import re
import secrets
import socket
import threading
from collections.abc import Callable
from pathlib import Path


MAX_MB = 4096      # video files from a release can be large

PAGE = """<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Dixie upload</title>
<style>
:root{--bg:#101418;--fg:#d8dee9;--muted:#8a94a3;--accent:#5fd7af;--line:#2b333d;--err:#ff6b6b}
@media (prefers-color-scheme: light){:root{--bg:#f7f7f5;--fg:#1d2329;--muted:#5d6670;--accent:#0b7a5a;--line:#d6d9dc;--err:#b3261e}}
*{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--fg);font:15px/1.5 ui-monospace,Menlo,Consolas,monospace}
main{max-width:640px;margin:0 auto;padding:32px 16px}h1{font-size:18px;margin:0 0 4px}p{color:var(--muted);margin:0 0 20px}
#drop{border:2px dashed var(--line);border-radius:10px;padding:48px 16px;text-align:center;cursor:pointer}
#drop.over{border-color:var(--accent);color:var(--accent)}
label{display:block;margin:20px 0 6px;color:var(--muted)}
input[type=text]{width:100%;padding:8px 10px;background:transparent;color:var(--fg);border:1px solid var(--line);border-radius:6px;font:inherit}
ul{list-style:none;padding:0;margin:20px 0 0}li{padding:6px 0;border-bottom:1px solid var(--line);display:flex;justify-content:space-between;gap:12px}
.ok{color:var(--accent)}.err{color:var(--err)}
</style></head><body><main>
<h1>Dixie: upload to the library</h1>
<p>PDF (scans are OCR'd), images, video, audio, Word, Excel, PowerPoint, EPUB, text, HTML, CSV, JSON. Up to __MAX__ MB per file. Files are imported as soon as they arrive; watch Dixie's Library tab.</p>
<div id="drop" tabindex="0">Drop files here, or click to choose</div>
<input id="pick" type="file" multiple hidden accept="__ACCEPT__">
<label for="collection">Collection (optional; a new name creates one)</label>
<input id="collection" type="text" list="collections" placeholder="UAP books">
<datalist id="collections">__COLLECTIONS__</datalist>
<label for="tags">Tags (optional, space separated)</label>
<input id="tags" type="text" placeholder="uap hearings">
<ul id="log"></ul>
</main><script>
const token = new URLSearchParams(location.search).get("t") || "";
const drop = document.getElementById("drop"), pick = document.getElementById("pick"), log = document.getElementById("log");
drop.onclick = () => pick.click();
drop.onkeydown = e => { if (e.key === "Enter" || e.key === " ") pick.click(); };
pick.onchange = () => send(pick.files);
["dragenter","dragover"].forEach(t => drop.addEventListener(t, e => { e.preventDefault(); drop.classList.add("over"); }));
["dragleave","drop"].forEach(t => drop.addEventListener(t, e => { e.preventDefault(); drop.classList.remove("over"); }));
drop.addEventListener("drop", e => send(e.dataTransfer.files));
function row(name, text, cls) {
  const li = document.createElement("li"), a = document.createElement("span"), b = document.createElement("span");
  a.textContent = name; b.textContent = text; b.className = cls; li.append(a, b); log.prepend(li); return b;
}
async function send(files) {
  for (const f of files) {
    const status = row(f.name, "uploading…", "");
    const body = new FormData(); body.append("file", f); body.append("tags", document.getElementById("tags").value);
    body.append("collection", document.getElementById("collection").value);
    try {
      const r = await fetch("upload?t=" + encodeURIComponent(token), { method: "POST", body });
      const j = await r.json().catch(() => ({ error: r.statusText }));
      if (r.ok) { status.textContent = "received, importing"; status.className = "ok"; }
      else { status.textContent = j.error || ("HTTP " + r.status); status.className = "err"; }
    } catch (err) { status.textContent = String(err); status.className = "err"; }
  }
  pick.value = "";
}
</script></body></html>"""


def safe_name(name: str) -> str:
    """Keep only the file name, without path parts or control characters."""
    name = Path(name.replace("\\", "/")).name
    name = re.sub(r"[\x00-\x1f/]", "", name).strip(" .")
    return name[:180] or "upload"


def unique_path(folder: Path, name: str) -> Path:
    target = folder / name
    stem, suffix, n = target.stem, target.suffix, 1
    while target.exists():
        target = folder / f"{stem} ({n}){suffix}"
        n += 1
    return target


def lan_address() -> str:
    """This machine's address on the local network, for the `lan` URL."""
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    try:
        s.connect(("192.0.2.1", 9))     # TEST-NET; nothing is sent, it only picks the outgoing interface
        return s.getsockname()[0]
    except OSError:
        return socket.gethostname()
    finally:
        s.close()


class UploadServer:
    """A token-protected upload page, served from a background thread.

    `on_upload(paths, tags)` is called in the server's thread for each file saved; the app passes a
    function that hands the import over to its own event loop.
    """

    def __init__(self, inbox: Path, on_upload: Callable[[list[Path], list[str], str | None], None],
                 host: str = "127.0.0.1", port: int = 8765, max_mb: int = MAX_MB,
                 collections: list[str] | None = None) -> None:
        self.inbox = inbox
        self.on_upload = on_upload
        self.collections = collections or []
        self.host = host
        self.port = port
        self.max_bytes = max_mb * 1024 * 1024
        self.token = secrets.token_urlsafe(18)
        self._server = None
        self._thread: threading.Thread | None = None
        self.error: str | None = None

    # ------------------------------------------------------------------ app
    def _authorized(self, request) -> bool:
        given = request.query_params.get("t", "")
        return hmac.compare_digest(given.encode(), self.token.encode())

    def build_app(self):
        from starlette.applications import Starlette
        from starlette.requests import Request
        from starlette.responses import HTMLResponse, JSONResponse, PlainTextResponse
        from starlette.routing import Route

        from .importer import SUPPORTED
        accept = ",".join(sorted(SUPPORTED))
        import html as _html
        options = "".join(f'<option value="{_html.escape(n)}">' for n in self.collections)
        page = (PAGE.replace("__MAX__", str(self.max_bytes // (1024 * 1024))).replace("__ACCEPT__", accept)
                .replace("__COLLECTIONS__", options))
        headers = {"Cache-Control": "no-store", "Referrer-Policy": "no-referrer", "X-Frame-Options": "DENY",
                   "Content-Security-Policy": "default-src 'none'; style-src 'unsafe-inline'; "
                                              "script-src 'unsafe-inline'; connect-src 'self'; form-action 'self'"}

        async def index(request: Request):
            if not self._authorized(request):
                return PlainTextResponse("missing or wrong token: use the full URL Dixie printed", 403)
            return HTMLResponse(page, headers=headers)

        async def upload(request: Request):
            if not self._authorized(request):
                return JSONResponse({"error": "wrong token"}, 403)
            length = int(request.headers.get("content-length") or 0)
            if length > self.max_bytes + 1024 * 1024:
                return JSONResponse({"error": f"too large (limit {self.max_bytes // (1024 * 1024)} MB)"}, 413)
            form = await request.form(max_files=1, max_fields=5)
            try:
                f = form.get("file")
                if f is None or not hasattr(f, "read"):
                    return JSONResponse({"error": "no file"}, 400)
                name = safe_name(f.filename or "upload")
                if Path(name).suffix.lower() not in SUPPORTED:
                    return JSONResponse({"error": f"{Path(name).suffix or 'no extension'}: not a type Dixie reads"},
                                        415)
                tags = [t.lstrip("#").lower() for t in str(form.get("tags") or "").replace(",", " ").split()
                        if t.lstrip("#")]
                self.inbox.mkdir(parents=True, exist_ok=True)
                target = unique_path(self.inbox, name)
                size = 0
                with open(target, "wb") as out:
                    while chunk := await f.read(1024 * 1024):
                        size += len(chunk)
                        if size > self.max_bytes:
                            out.close()
                            target.unlink(missing_ok=True)
                            return JSONResponse({"error": "too large"}, 413)
                        out.write(chunk)
            finally:
                await form.close()
            collection = str(form.get("collection") or "").strip()[:120] or None
            self.on_upload([target], tags, collection)
            return JSONResponse({"saved": target.name, "bytes": size, "tags": tags, "collection": collection})

        return Starlette(routes=[Route("/", index), Route("/upload", upload, methods=["POST"])])

    # ------------------------------------------------------------ lifecycle
    @property
    def running(self) -> bool:
        return bool(self._thread and self._thread.is_alive() and self._server and self._server.started)

    @property
    def url(self) -> str:
        host = lan_address() if self.host in ("0.0.0.0", "") else ("localhost" if self.host == "127.0.0.1" else self.host)
        return f"http://{host}:{self.port}/?t={self.token}"

    def start(self, wait: float = 5.0) -> None:
        """Start serving in a background thread; raises if the port cannot be bound."""
        import uvicorn
        config = uvicorn.Config(self.build_app(), host=self.host, port=self.port, log_level="error",
                                lifespan="off", access_log=False)
        self._server = uvicorn.Server(config)

        def run() -> None:
            try:
                asyncio.run(self._server.serve())
            except BaseException as exc:          # bind errors arrive as SystemExit from uvicorn
                self.error = f"{type(exc).__name__}: {exc}"

        self._thread = threading.Thread(target=run, name="dixie-upload", daemon=True)
        self._thread.start()
        deadline = threading.Event()
        for _ in range(int(wait * 20)):
            if self._server.started or not self._thread.is_alive():
                break
            deadline.wait(0.05)
        if not self._server.started:
            self.stop()
            raise OSError(self.error or f"could not listen on {self.host}:{self.port} (port in use?)")

    def stop(self) -> None:
        if self._server:
            self._server.should_exit = True
        if self._thread:
            self._thread.join(timeout=5)
        self._thread = None
