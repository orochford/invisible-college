"""The web UI: analysis pages served from the app (or headless with `dixie web`), for the browser.

Pages are built from the live database on each visit, so they are always current:
  /          index of analysis pages
  /atlas     sightings on a world map with a year timeline (?s=<sighting id> opens that case)
  /library   the documents, searchable; each opens in the page view
  /doc/N     page view: the page image (scan, photo, video) beside its stored text (?p=<page idx>&q=<words>
             &s=<sighting id> highlights that sighting's quote)

Access works like the upload page: it binds 127.0.0.1 (reach it with `ssh -L 8766:localhost:8766`) unless
started with `lan`, and every page needs the token in the URL. Unlike the upload page the token is kept in
the database's settings, so bookmarks survive restarts; `/web newtoken` replaces it. Plain HTTP: use `lan`
only on a network you trust.
"""
from __future__ import annotations

import asyncio
import hmac
import secrets
import threading
import time
from pathlib import Path

from .upload import lan_address

DEFAULT_PORT = 8766

SKELETON = """<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover">
<style>:root{color-scheme:light dark}body{margin:0}</style>
</head><body>
__PAGE__
</body></html>"""

INDEX = """<title>__TITLE__</title>
<style>
:root { --paper: #eef1f2; --surface: #fbfcfc; --ink: #14202a; --ink-2: #4b5965; --rule: #d5dcdf; --accent: #1f5f8f }
@media (prefers-color-scheme: dark) { :root { --paper: #10171d; --surface: #151e25; --ink: #e6ecef; --ink-2: #a9b6bf;
  --rule: #26323b; --accent: #6fb0e3 } }
body { background: var(--paper); color: var(--ink); font: 15px/1.5 "Helvetica Neue", Arial, sans-serif;
  padding: 32px max(16px, env(safe-area-inset-left, 0px)) }
main { max-width: 760px; margin: 0 auto; display: grid; gap: 18px }
h1 { margin: 0; font-size: 24px; letter-spacing: .02em; text-transform: uppercase }
p { margin: 0; color: var(--ink-2) }
a.page { display: grid; gap: 4px; padding: 16px 18px; background: var(--surface); border: 1px solid var(--rule);
  border-radius: 6px; color: var(--ink); text-decoration: none }
a.page:hover, a.page:focus-visible { border-color: var(--accent); outline: none }
a.page b { font-size: 17px } a.page span { color: var(--ink-2); font-size: 14px }
.meta { font: 12px ui-monospace, Menlo, monospace; color: var(--ink-2) }
</style>
<main>
  <h1>__TITLE__</h1>
  <p>Analysis pages built from the library as it is now. Each opens fresh from the database.</p>
  __LINKS__
  <div class="meta">__COUNTS__</div>
</main>"""

# Extra page modules: each defines PAGE = (slug, name, blurb) or None, and routes(env) -> list[Route], where env
# is a WebEnv (repo(), authorized(request), denied(), headers, title, skeleton(page_html)). Missing modules are skipped.
EXTRA_MODULES = ("web_trends", "web_graph", "web_review", "web_pagelinks", "web_crossref", "web_chat", "web_add", "web_news", "web_dossier", "web_claims", "web_families", "web_timelines", "web_disputes", "web_retelling", "web_flaps", "web_resemblance", "web_whatsnew")

PAGES = [("atlas", "Atlas", "Sightings on a world map with a year timeline: outcome, corroboration, the sky at the "
                             "time, and case cards linked to their source pages."),
         ("library", "Library", "Every document, searchable. Each opens in the page view: the scan, photo or video "
                                "beside the text stored for it, to check OCR and descriptions against the source.")]


from dataclasses import dataclass
from typing import Any, Callable


@dataclass
class WebEnv:
    """What a page module gets: the database, the token check and the shared response headers."""
    repo: Callable            # async () -> Repo
    authorized: Callable      # (request) -> bool
    denied: Callable          # () -> 403 response
    headers: dict
    title: str
    skeleton: Callable        # (page html) -> full document
    profile: Any = None       # the app's Profile (agents, workspace, settings keys); None = the default profile


def extra_pages() -> list[tuple[str, str, str]]:
    import importlib
    out = []
    for name in EXTRA_MODULES:
        try:
            page = getattr(importlib.import_module(f".{name}", __package__), "PAGE", None)
        except ModuleNotFoundError:
            continue
        if page:
            out.append(page)
    return out


class WebUI:
    """Serves the analysis pages from a background thread with its own event loop and database pool."""

    def __init__(self, dsn: str, token: str, host: str = "127.0.0.1", port: int = DEFAULT_PORT,
                 title: str = "Invisible College", profile=None) -> None:
        self.dsn, self.token, self.host, self.port, self.title = dsn, token, host, port, title
        self.profile = profile
        self._server = None
        self._thread: threading.Thread | None = None
        self.error: str | None = None
        self._cache: dict[str, tuple[float, str]] = {}

    def _authorized(self, request) -> bool:
        return hmac.compare_digest(request.query_params.get("t", "").encode(), self.token.encode())

    def build_app(self):
        from starlette.applications import Starlette
        from starlette.responses import FileResponse, HTMLResponse, JSONResponse, PlainTextResponse, Response
        from starlette.routing import Route

        from .db import Database
        from .repo import Repo
        state: dict = {}

        async def repo() -> Repo:
            from . import usage
            if "repo" not in state:
                db = Database(self.dsn)
                await db.connect()
                state["db"], state["repo"] = db, Repo(db)
            # model calls made while serving this request (page re-read, split suggestions, chat) are recorded
            # through this thread's pool; the app's sink belongs to another event loop
            usage.SINK_CTX.set(state["repo"].record_usage)
            return state["repo"]

        headers = {"Cache-Control": "no-store", "Referrer-Policy": "no-referrer", "X-Frame-Options": "DENY",
                   "Content-Security-Policy": "default-src 'none'; script-src 'unsafe-inline' https://cdnjs.cloudflare.com; "
                                              "style-src 'unsafe-inline' https://fonts.googleapis.com; "
                                              "font-src https://fonts.gstatic.com; img-src 'self' data:; media-src 'self'; "
                                              "connect-src 'self'"}

        def denied():
            return PlainTextResponse("missing or wrong token: use the full URL Invisible College printed", 403)

        async def index(request):
            if not self._authorized(request):
                return denied()
            r = await repo()
            async with r.db.acquire() as c:
                n = await c.fetchval("SELECT count(*) FROM sightings")
                ev = await c.fetchval("SELECT count(*) FROM events WHERE n_documents >= 2")
                docs = await c.fetchval("SELECT count(*) FROM documents")
            t = request.query_params["t"]
            links = "".join(f'<a class="page" href="/{slug}?t={t}"><b>{name}</b><span>{blurb}</span></a>'
                            for slug, name, blurb in PAGES + extra_pages())
            page = (INDEX.replace("__TITLE__", self.title).replace("__LINKS__", links)
                    .replace("__COUNTS__", f"{docs:,} documents · {n:,} sightings · {ev:,} incidents in 2+ documents"))
            return HTMLResponse(SKELETON.replace("__PAGE__", page), headers=headers)

        async def atlas(request):
            if not self._authorized(request):
                return denied()
            from .atlas import atlas_html
            hit = self._cache.get("atlas")
            if not hit or time.monotonic() - hit[0] > 60:          # rebuild at most once a minute
                page, _ = await atlas_html(await repo(), f"{self.title} Atlas")
                hit = (time.monotonic(), SKELETON.replace("__PAGE__", page))
                self._cache["atlas"] = hit
            from .web_trends import atlas_filter               # a Trends bar's sightings (?d=, ?k=&v=, ?c=, ?from=)
            only = await atlas_filter(await repo(), request.query_params)
            if only is None:
                return HTMLResponse(hit[1], headers=headers)
            import json as _json
            slot = '<script id="atlas-only" type="application/json">null</script>'
            data = _json.dumps(only, ensure_ascii=False, separators=(",", ":")).replace("</", "<\\/")
            return HTMLResponse(hit[1].replace(slot, slot.replace(">null<", f">{data}<"), 1), headers=headers)

        from . import pageview as pv

        def not_found(what: str = "not found"):
            return PlainTextResponse(what, 404)

        def _int(v, default: int = 0) -> int:
            try:
                return int(v)
            except (TypeError, ValueError):
                return default

        async def library(request):
            if not self._authorized(request):
                return denied()
            from . import web_library as wl
            f = wl.parse(request.query_params)
            page = wl.render(f, await wl.query(await repo(), f), request.query_params["t"], self.title)
            return HTMLResponse(SKELETON.replace("__PAGE__", page), headers=headers)

        async def doc(request):
            if not self._authorized(request):
                return denied()
            r = await repo()
            doc_id = _int(request.path_params["doc_id"])
            info = await pv.doc_info(r, doc_id)
            if info is None:
                return not_found(f"no document {doc_id}")
            qp = request.query_params
            hl: dict = {"q": qp.get("q", "")}
            if qp.get("hq"):                      # a passage to highlight (the reader's cross-reference links)
                hl["quote"] = qp["hq"][:400]
            start = _int(qp.get("p"), info["pages"][0]["idx"] if info["pages"] else 0)
            if qp.get("p") is None and qp.get("label"):      # [doc N p. LABEL] citations from the Ask panel
                start = next((p["idx"] for p in info["pages"] if p["label"] == qp["label"]), start)
            if sid := _int(qp.get("s"), 0):
                async with r.db.acquire() as c:
                    srow = await c.fetchrow("SELECT quote, page_idx FROM sightings WHERE id=$1 AND document_id=$2",
                                            sid, doc_id)
                if srow:
                    hl.update(s=sid, quote=srow["quote"] or "")
                    if qp.get("p") is None and srow["page_idx"] is not None:
                        start = srow["page_idx"]
            page = pv.doc_html(info, start, hl, qp["t"], self.title)
            return HTMLResponse(SKELETON.replace("__PAGE__", page), headers=headers)

        async def page_png(request):
            if not self._authorized(request):
                return denied()
            try:
                png = await pv.png_for(await repo(), _int(request.path_params["doc_id"]),
                                       _int(request.path_params["idx"]), _int(request.query_params.get("dpi"), 144))
            except (FileNotFoundError, IndexError) as exc:
                return not_found(str(exc))
            return Response(png, media_type="image/jpeg",
                            headers={**headers, "Cache-Control": "private, max-age=86400"})

        async def page_text(request):
            if not self._authorized(request):
                return denied()
            d = await pv.page_payload(await repo(), _int(request.path_params["doc_id"]),
                                      _int(request.path_params["idx"]))
            return JSONResponse(d, headers=headers) if d else not_found()

        async def page_boxes(request):
            if not self._authorized(request):
                return denied()
            path, _ = await pv.doc_file_for(await repo(), _int(request.path_params["doc_id"]))
            if path is None or path.suffix.lower() != ".pdf":
                return JSONResponse([], headers=headers)
            boxes = await asyncio.to_thread(pv.pdf_boxes, path, _int(request.path_params["idx"]),
                                            request.query_params.get("q", "")[:4000])
            return JSONResponse(boxes, headers=headers)

        async def doc_find(request):
            if not self._authorized(request):
                return denied()
            hits = await pv.find_pages(await repo(), _int(request.path_params["doc_id"]),
                                       request.query_params.get("q", "")[:200])
            return JSONResponse(hits, headers=headers)

        async def doc_file(request):
            """The document's own image or video file (Range requests work, so videos seek)."""
            if not self._authorized(request):
                return denied()
            path, _ = await pv.doc_file_for(await repo(), _int(request.path_params["doc_id"]))
            if path is None:
                return not_found("the source file is not on disk")
            suffix = path.suffix.lower()
            media = pv.IMAGE_TYPES.get(suffix) or pv.VIDEO_TYPES.get(suffix)
            if not media:
                return not_found("only images and videos are served whole")
            return FileResponse(path, media_type=media, headers={"Cache-Control": "private, max-age=86400",
                                                                 "Referrer-Policy": "no-referrer"})

        async def doc_frame(request):
            if not self._authorized(request):
                return denied()
            _, meta = await pv.doc_file_for(await repo(), _int(request.path_params["doc_id"]))
            frames = [f for f in meta.get("frames") or [] if Path(f).is_file()]
            k = _int(request.path_params["k"], -1)
            if not 0 <= k < len(frames):
                return not_found("no such keyframe")
            return FileResponse(frames[k], media_type="image/jpeg",
                                headers={"Cache-Control": "private, max-age=86400"})

        env = WebEnv(repo=repo, authorized=self._authorized, denied=denied, headers=headers, title=self.title,
                     skeleton=lambda page: SKELETON.replace("__PAGE__", page), profile=self.profile)
        extra_routes: list = []
        import importlib
        for name in EXTRA_MODULES:
            try:
                mod = importlib.import_module(f".{name}", __package__)
            except ModuleNotFoundError as exc:
                if exc.name and exc.name.endswith(name):
                    continue
                raise
            extra_routes += mod.routes(env)

        from contextlib import asynccontextmanager

        @asynccontextmanager
        async def lifespan(app):
            yield
            if "db" in state:
                await state["db"].close()

        return Starlette(routes=[
            Route("/", index), Route("/atlas", atlas), Route("/library", library),
            Route("/doc/{doc_id:int}", doc), Route("/doc/{doc_id:int}/page/{idx:int}.jpg", page_png),
            Route("/doc/{doc_id:int}/text/{idx:int}", page_text), Route("/doc/{doc_id:int}/boxes/{idx:int}", page_boxes),
            Route("/doc/{doc_id:int}/find", doc_find), Route("/doc/{doc_id:int}/file", doc_file),
            Route("/doc/{doc_id:int}/frame/{k:int}", doc_frame), *extra_routes], lifespan=lifespan)

    # ------------------------------------------------------------ lifecycle
    @property
    def running(self) -> bool:
        return bool(self._thread and self._thread.is_alive() and self._server and self._server.started)

    def url(self, page: str = "", **params) -> str:
        host = lan_address() if self.host in ("0.0.0.0", "") else ("localhost" if self.host == "127.0.0.1" else self.host)
        extra = "".join(f"&{k}={v}" for k, v in params.items())
        return f"http://{host}:{self.port}/{page}?t={self.token}{extra}"

    def port_in_use(self) -> bool:
        import socket
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
            sock.settimeout(0.5)
            return sock.connect_ex(("127.0.0.1", self.port)) == 0

    def is_ours_running(self) -> bool:
        """Another process (e.g. `invisible-college web` in a terminal) already serves this web UI with our token."""
        import httpx
        try:
            r = httpx.get(f"http://127.0.0.1:{self.port}/", params={"t": self.token}, timeout=2)
            return r.status_code == 200 and self.title.upper() in r.text.upper()
        except Exception:
            return False

    def lan_reachable(self) -> bool:
        import socket
        try:
            with socket.create_connection((lan_address(), self.port), timeout=0.5):
                return True
        except OSError:
            return False

    def start(self, wait: float = 5.0) -> None:
        import uvicorn
        if self.port_in_use():
            raise OSError(f"port {self.port} is already in use by another program; stop it, or pick another port "
                          f"with DIXIE_WEB_PORT")
        config = uvicorn.Config(self.build_app(), host=self.host, port=self.port, log_level="error",
                                lifespan="on", access_log=False)
        self._server = uvicorn.Server(config)

        def run() -> None:
            try:
                asyncio.run(self._server.serve())
            except BaseException as exc:          # bind errors arrive as SystemExit from uvicorn
                self.error = (f"could not listen on {self.host}:{self.port} (port in use?)"
                              if isinstance(exc, SystemExit) else f"{type(exc).__name__}: {exc}")

        self._thread = threading.Thread(target=run, name="dixie-web", daemon=True)
        self._thread.start()
        ev = threading.Event()
        for _ in range(int(wait * 20)):
            if self._server.started or not self._thread.is_alive():
                break
            ev.wait(0.05)
        if not self._server.started:
            self.stop()
            raise OSError(self.error or f"could not listen on {self.host}:{self.port} (port in use?)")

    def stop(self) -> None:
        if self._server:
            self._server.should_exit = True
        if self._thread:
            self._thread.join(timeout=5)
        self._thread = None


async def web_token(repo, renew: bool = False) -> str:
    """The web UI's token, kept in settings so links keep working across restarts."""
    tok = None if renew else await repo.get_setting("web_token")
    if not tok:
        tok = secrets.token_urlsafe(18)
        await repo.set_setting("web_token", tok)
    return tok
