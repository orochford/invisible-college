"""The Python worker's HTTP API: the Python-only work the server (today the Python app, later Go) asks for.

    python -m dixie.worker_api --host 127.0.0.1 --port 8770

Synchronous, low-latency calls only; long work (imports, OCR, transcription, families) goes through the jobs table.

  POST /embed   {"model": "fastembed/BAAI/bge-m3", "texts": [...]}       -> {"model", "dim", "vectors"}
  POST /rerank  {"model": "...", "query": "...", "passages": [...]}      -> {"model", "scores"}
  POST /warm    {"embed": "<model>"?, "rerank": "<model>"?}             -> loads in the background, returns at once
  POST /render  {"path", "page", "dpi"?, "key"?, "inline"?}             -> {"path", "dpi"}: a PDF page rendered to
                the JPEG cache (pageview.render_pdf_page; ~/.cache/dixie/pages); "inline": true returns the JPEG
                itself. 404 {"error"} for a missing file or a page out of range.
  POST /boxes   {"path", "page", "q"}                                   -> [[x0, y0, x1, y1], ...]: where a quote sits
                on a PDF page's text layer (pageview.pdf_boxes)
  POST /family-neighbours {"db", "run", "rows": [sighting rows], "families": {"<sid>": family idx}, "n"?}
                -> {"similar": {"<sid>": [sighting ids]}}: the n reports in the same family most like each row,
                with the saved family model of that run (families.model_path; the reader's "Report family")
  GET  /health                                                          -> version, loaded models, idle seconds, RSS

The Python tools, for the Go agent loop and System pages (dixie/tool_bridge.py). The Go server serves every
research area (profile) of the install and names one: `profile` in the body of /tools/call, ?profile= on the
GET routes; without it, the worker's own profile (DIXIE_PROFILE or --profile). Each area's database is opened
on first use, and the catalog lists only the tools of that area's feature modules and its own plugins:
  GET  /tools                                                           -> {"tools": [...], "presets": {...}}: the
                catalog with the database's enabled/approval overrides
  POST /tools/call {agent_id, name, args, approved, tools?, library_scope?, library_documents?, scope?, task_id?,
                default_model?, max_steps?, depth?, kind?, profile?}      -> {"ok", "output", "args"}: run one tool
  GET  /agent-defaults                                                  -> {"agents": [...]}: the profile's and
                the stock built-in agents
  GET  /mcp-servers                                                     -> {"servers": [...]}: mcp.json without
                urls, headers, env or tokens

Models load on first use and are unloaded after DIXIE_MODEL_IDLE seconds without use (default 600), then the
process hands the memory back to the OS (gc + malloc_trim), so the worker idles at a few hundred MB.
Requests carry X-Dixie-Worker-Token when DIXIE_WORKER_TOKEN is set (it binds 127.0.0.1 either way); without a
worker token, /tools and /tools/call want the web token (settings.web_token) as X-Dixie-Web-Token instead.
"""
from __future__ import annotations

import asyncio
import ctypes
import gc
import hmac
import logging
import os
import re
import threading
import time

log = logging.getLogger("dixie.worker")
VERSION = 5          # 5: POST /ocr (RapidOCR) for the Go importer
IDLE = float(os.environ.get("DIXIE_MODEL_IDLE", "600"))

_last_used: dict[str, float] = {}      # "embed:<model>" / "rerank:<model>" -> monotonic time of last use
_use_lock = threading.Lock()


def _touch(key: str) -> None:
    with _use_lock:
        _last_used[key] = time.monotonic()


def _rss_mb() -> float:
    try:
        with open("/proc/self/statm") as f:
            return int(f.read().split()[1]) * os.sysconf("SC_PAGE_SIZE") / 2**20
    except OSError:
        return 0.0


def _trim() -> None:
    gc.collect()
    try:
        ctypes.CDLL("libc.so.6").malloc_trim(0)
    except OSError:
        pass


def unload_idle(now: float | None = None, idle: float = IDLE) -> list[str]:
    """Drop models unused for `idle` seconds; returns the keys unloaded."""
    from . import local_embed, rerank
    now = time.monotonic() if now is None else now
    gone = []
    with _use_lock:
        stale = [k for k, t in _last_used.items() if now - t >= idle]
        for k in stale:
            kind, name = k.split(":", 1)
            if kind == "embed":
                with local_embed._lock:
                    local_embed._models.pop(name, None)
            elif kind == "ocr":
                from . import media
                with _ocr_lock:
                    media._ocr_engine = None
            else:
                with rerank._lock:
                    rerank._encoders.pop(name, None)
            del _last_used[k]
            gone.append(k)
    if gone:
        _trim()
        log.info("unloaded %s; rss %.0f MB", ", ".join(gone), _rss_mb())
    return gone


def loaded() -> list[str]:
    from . import local_embed, media, rerank
    return ([f"embed:{m}" for m in local_embed._models] + [f"rerank:{m}" for m in rerank._encoders]
            + (["ocr:rapidocr"] if media._ocr_engine is not None and "ocr:rapidocr" in _last_used else []))


_ocr_lock = threading.Lock()      # RapidOCR's engine is not safe to call from two threads at once


def ocr_sync(data: bytes) -> str:
    """media.ocr_image_bytes (RapidOCR on the CPU) for the Go importer's --ocr local."""
    from . import media
    with _ocr_lock:
        return media.ocr_image_bytes(data)


def neighbours(db: str, run: int, rows: list[dict], fam_idx: dict[int, int], n: int = 3) -> dict[int, list[int]]:
    """families.similar_reports without the database: for each describable row whose family index is given, the
    n most similar other reports of that family in the run's saved model (ids, best first)."""
    import joblib
    import numpy as np

    from . import families as fm
    key = (db, run)
    if key not in fm._models:
        path = fm.model_path(db, run)
        if not path.exists():
            raise FileNotFoundError(f"no family model for {db} run {run}")
        fm._models.clear()
        fm._models[key] = joblib.load(path)
    m = fm._models[key]
    keep, Z = fm.vectorise(m, rows)
    mlabs, ids = np.array(m["labels"]), np.array(m["ids"])
    out: dict[int, list[int]] = {}
    for r, z in zip(keep, Z):
        f = fam_idx.get(r["id"])
        if f is None:
            continue
        pool = np.where((mlabs == f) & (ids != r["id"]))[0]
        s_ = m["Z"][pool] @ z
        out[r["id"]] = [int(ids[pool[b]]) for b in np.argsort(-s_)[:n]]
    return out


class ToolEnv:
    """The profile's database, repo and workspace for running tools, opened on first use (in the server's loop)."""

    def __init__(self, profile_name: str | None = None, dsn: str | None = None, workspace=None) -> None:
        self.profile_name = profile_name
        self.profile = None
        self.dsn, self.workspace = dsn, workspace        # dsn/workspace: override the profile's (tests)
        self.db = self.repo = None
        self._lock: asyncio.Lock | None = None

    def load_profile(self):
        if self.profile is None:
            from .profile import load_plugins, load_profile
            self.profile = load_profile(self.profile_name)
            try:
                load_plugins(self.profile.plugin_dirs)       # the profile's extra @tool modules
            except Exception:
                log.exception("loading the profile's plugins failed")
        return self.profile

    async def open(self):
        if self._lock is None:
            self._lock = asyncio.Lock()
        async with self._lock:
            if self.repo is None:
                from . import usage
                from .config import settings
                from .db import Database
                from .repo import Repo
                prof = self.load_profile()
                db = Database(self.dsn or (prof.dsn if prof.database else None))
                await db.connect()
                repo = Repo(db)
                await usage.attach(repo)         # tools that call models record their usage
                if self.workspace is None:
                    self.workspace = prof.workspace_path if prof.workspace else settings.workspace_path
                self.db, self.repo = db, repo
        return self.repo

    def rag(self):
        from .rag import RAG
        return RAG(self.repo, self.workspace)    # a fresh one per call: calls set their own scope

    async def close(self) -> None:
        if self.db is not None:
            await self.db.close()
            self.db = self.repo = None


class ToolEnvs:
    """A ToolEnv per research area: the Go server serves every profile of the install and names the one a tool
    request is for (`profile` in /tools/call, ?profile= on the GET routes). Each opens its database on first use;
    no name means the worker's own profile (DIXIE_PROFILE or --profile), which also holds the web token."""

    NAME = re.compile(r"[A-Za-z0-9_.-]{1,64}")

    def __init__(self, default: ToolEnv, others: dict[str, ToolEnv] | None = None) -> None:
        self.default = default
        self.envs: dict[str, ToolEnv] = {self.key(default.profile_name): default, **(others or {})}

    @staticmethod
    def key(name: str | None) -> str:
        return name or "flatline"

    def get(self, name: str | None) -> ToolEnv:
        """The research area's env (no name: the worker's own); KeyError for a name that isn't a profile here."""
        if not name:
            return self.default
        k = self.key(name)
        if k in self.envs:
            return self.envs[k]
        from .profile import find_profile_dir
        found = find_profile_dir(k) if self.NAME.fullmatch(k) else None
        if found is None and k != "flatline":          # flatline without a folder is the stock profile
            raise KeyError(k)
        self.envs[k] = ToolEnv(k if found else None)
        return self.envs[k]

    async def close(self) -> None:
        for e in self.envs.values():
            await e.close()


def build_app(token: str | None = None, tool_env: ToolEnv | ToolEnvs | None = None):
    from starlette.applications import Starlette
    from starlette.responses import JSONResponse
    from starlette.routing import Route

    from . import local_embed, rerank

    def ok(request) -> bool:
        return not token or hmac.compare_digest(request.headers.get("x-dixie-worker-token", ""), token)

    def bad(msg: str, code: int = 400):
        return JSONResponse({"error": msg}, status_code=code)

    async def body(request) -> dict | None:
        try:
            d = await request.json()
            return d if isinstance(d, dict) else None
        except ValueError:
            return None

    async def embed(request):
        if not ok(request):
            return bad("forbidden", 403)
        d = await body(request)
        if not d or not isinstance(d.get("texts"), list) or not all(isinstance(t, str) for t in d["texts"]):
            return bad("want {model, texts: [str]}")
        model = d.get("model") or ""
        if not model.startswith(local_embed.PREFIX):
            return bad(f"the worker only runs local models ({local_embed.PREFIX}...), not {model!r}")
        name = model[len(local_embed.PREFIX):]
        _touch(f"embed:{name}")
        vectors = await asyncio.to_thread(local_embed.embed_sync, name, d["texts"])
        _touch(f"embed:{name}")
        return JSONResponse({"model": model, "dim": len(vectors[0]) if vectors else 0, "vectors": vectors})

    async def ocr(request):
        """POST /ocr {"image": base64 PNG/JPEG} -> {"text": the lines in reading order} (RapidOCR)."""
        if not ok(request):
            return bad("forbidden", 403)
        import base64
        import binascii
        d = await body(request)
        if not d or not isinstance(d.get("image"), str):
            return bad("want {image: base64}")
        try:
            data = base64.b64decode(d["image"], validate=True)
        except (binascii.Error, ValueError):
            return bad("image is not base64")
        _touch("ocr:rapidocr")
        text = await asyncio.to_thread(ocr_sync, data)
        _touch("ocr:rapidocr")
        return JSONResponse({"text": text})

    async def do_rerank(request):
        if not ok(request):
            return bad("forbidden", 403)
        d = await body(request)
        if not d or not isinstance(d.get("passages"), list) or not isinstance(d.get("query"), str):
            return bad("want {model, query, passages: [str]}")
        model = d.get("model") or ""
        if not model:
            return bad("no model")
        _touch(f"rerank:{model}")
        scores = await asyncio.to_thread(rerank.score_sync, model, d["query"], [str(p) for p in d["passages"]])
        _touch(f"rerank:{model}")
        return JSONResponse({"model": model, "scores": scores})

    async def warm(request):
        if not ok(request):
            return bad("forbidden", 403)
        d = await body(request) or {}

        def load():
            try:
                if (m := d.get("embed")) and m.startswith(local_embed.PREFIX):
                    _touch(f"embed:{m[len(local_embed.PREFIX):]}")
                    local_embed._model(m[len(local_embed.PREFIX):])
                if m := d.get("rerank"):
                    _touch(f"rerank:{m}")
                    rerank._encoder(m)
            except Exception:                      # a failed warm-up shows up on the real call
                log.exception("warm-up failed")
        threading.Thread(target=load, daemon=True).start()
        return JSONResponse({"warming": True})

    def pdf_arg(d: dict):
        """The PDF a render/boxes call names, and its page: (Path, idx) or an error response."""
        from pathlib import Path
        p, idx = d.get("path"), d.get("page")
        if not isinstance(p, str) or not p or not isinstance(idx, int) or isinstance(idx, bool):
            return bad("want {path, page}")
        path = Path(p)
        if path.suffix.lower() != ".pdf" or not path.is_absolute():
            return bad("only absolute paths to PDF files")
        if not path.is_file():
            return bad(f"no such file: {p}", 404)
        return path, idx

    async def render(request):
        if not ok(request):
            return bad("forbidden", 403)
        from starlette.responses import Response
        from . import pageview
        d = await body(request)
        if d is None:
            return bad("want {path, page, dpi?, key?}")
        got = pdf_arg(d)
        if not isinstance(got, tuple):
            return got
        path, idx = got
        dpi = d.get("dpi") if isinstance(d.get("dpi"), int) else 144
        key = d.get("key") if isinstance(d.get("key"), str) and d.get("key") else None
        if key and not all(ch.isalnum() or ch in "-_" for ch in key):
            return bad("bad cache key")
        try:
            jpg = await asyncio.to_thread(pageview.render_pdf_page, path, idx, dpi, key)
        except IndexError as exc:
            return bad(str(exc), 404)
        if d.get("inline"):
            return Response(jpg, media_type="image/jpeg")
        out = pageview.page_cache_path(path, idx, dpi, key)
        return JSONResponse({"path": str(out), "dpi": int(out.stem.rsplit("-", 1)[1]), "bytes": len(jpg)})

    async def boxes(request):
        if not ok(request):
            return bad("forbidden", 403)
        from . import pageview
        d = await body(request)
        if d is None or not isinstance(d.get("q", ""), str):
            return bad("want {path, page, q}")
        got = pdf_arg(d)
        if not isinstance(got, tuple):
            return got
        path, idx = got
        return JSONResponse(await asyncio.to_thread(pageview.pdf_boxes, path, idx, d.get("q", "")[:4000]))

    async def family_neighbours(request):
        if not ok(request):
            return bad("forbidden", 403)
        import re
        d = await body(request)
        if (not d or not isinstance(d.get("db"), str) or not re.fullmatch(r"[\w-]+", d["db"])
                or not isinstance(d.get("run"), int) or not isinstance(d.get("rows"), list)
                or not isinstance(d.get("families"), dict)):
            return bad("want {db, run, rows, families}")
        n = d.get("n") if isinstance(d.get("n"), int) else 3
        try:
            similar = await asyncio.to_thread(neighbours, d["db"], d["run"], d["rows"],
                                              {int(k): int(v) for k, v in d["families"].items()}, n)
        except FileNotFoundError as exc:
            return bad(str(exc), 404)
        return JSONResponse({"similar": {str(k): v for k, v in similar.items()}})

    async def health(request):
        if not ok(request):
            return bad("forbidden", 403)
        now = time.monotonic()
        with _use_lock:
            idle = {k: round(now - t) for k, t in _last_used.items()}
        return JSONResponse({"version": VERSION, "loaded": loaded(), "idle_s": idle, "unload_after_s": IDLE,
                             "rss_mb": round(_rss_mb())})

    if isinstance(tool_env, ToolEnvs):
        envs = tool_env
    else:
        envs = ToolEnvs(tool_env if tool_env is not None else ToolEnv(os.environ.get("DIXIE_PROFILE") or None))
    tenv = envs.default

    async def tool_ok(request) -> bool:
        """The tool routes run tools (run_shell among them): with no worker token configured they still need
        the web token (settings.web_token, as X-Dixie-Web-Token), as the bridge in the Python web UI did. One
        token serves the install: the default profile's, whichever research area the request is for."""
        if token:
            return ok(request)
        repo = await tenv.open()
        want = await repo.get_setting("web_token", "") or ""
        return bool(want) and hmac.compare_digest(request.headers.get("x-dixie-web-token", ""), want)

    def area(name):
        """(the research area's ToolEnv, None) or (None, a 404 response)."""
        try:
            return envs.get(name if isinstance(name, str) and name else None), None
        except KeyError:
            return None, bad(f"no research area (profile) {name!r}", 404)

    async def tools(request):
        if not await tool_ok(request):
            return bad("forbidden", 403)
        from . import tool_bridge
        env, err = area(request.query_params.get("profile"))
        if err:
            return err
        repo = await env.open()
        return JSONResponse(tool_bridge.tool_catalog(await repo.get_tool_settings(), env.load_profile()))

    async def tool_call(request):
        if not await tool_ok(request):
            return bad("forbidden", 403)
        host = request.client.host if request.client else ""
        if host not in ("127.0.0.1", "::1", "localhost", "testclient"):
            return bad("the tool bridge only answers on this machine", 403)
        d = await body(request)
        if not d or not d.get("name"):
            return bad("want {agent_id, name, args}")
        from . import tool_bridge
        env, err = area(d.get("profile"))
        if err:
            return err
        repo = await env.open()
        return JSONResponse(await tool_bridge.call_tool(repo, env.rag(), env.workspace, d, env.load_profile()))

    async def agent_defaults(request):
        if not ok(request):
            return bad("forbidden", 403)
        from . import tool_bridge
        env, err = area(request.query_params.get("profile"))
        if err:
            return err
        return JSONResponse({"agents": tool_bridge.agent_defaults(env.load_profile())})

    async def mcp_servers(request):
        if not ok(request):
            return bad("forbidden", 403)
        from . import tool_bridge
        return JSONResponse({"servers": tool_bridge.mcp_servers()})

    async def reaper():
        while True:
            await asyncio.sleep(min(60.0, max(5.0, IDLE / 4)))
            try:
                await asyncio.to_thread(unload_idle)
            except Exception:
                log.exception("unload failed")

    from contextlib import asynccontextmanager

    @asynccontextmanager
    async def lifespan(app):
        task = asyncio.create_task(reaper())
        yield
        task.cancel()
        await envs.close()

    return Starlette(routes=[Route("/embed", embed, methods=["POST"]), Route("/rerank", do_rerank, methods=["POST"]),
                             Route("/warm", warm, methods=["POST"]), Route("/render", render, methods=["POST"]),
                             Route("/boxes", boxes, methods=["POST"]), Route("/ocr", ocr, methods=["POST"]),
                             Route("/family-neighbours", family_neighbours, methods=["POST"]),
                             Route("/health", health), Route("/tools", tools),
                             Route("/tools/call", tool_call, methods=["POST"]),
                             Route("/agent-defaults", agent_defaults), Route("/mcp-servers", mcp_servers)],
                     lifespan=lifespan)


def main(argv: list[str] | None = None) -> None:
    import argparse

    import uvicorn
    p = argparse.ArgumentParser(prog="dixie-worker")
    p.add_argument("--host", default=os.environ.get("DIXIE_WORKER_HOST", "127.0.0.1"))
    p.add_argument("--port", type=int, default=int(os.environ.get("DIXIE_WORKER_PORT", "8770")))
    p.add_argument("--profile", "-p", default=os.environ.get("DIXIE_PROFILE"),
                   help="profile whose database the tools use (default $DIXIE_PROFILE)")
    a = p.parse_args(argv)
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(name)s %(message)s")
    uvicorn.run(build_app(os.environ.get("DIXIE_WORKER_TOKEN") or None, ToolEnv(a.profile or None)),
                host=a.host, port=a.port,
                workers=1, access_log=False, log_level="warning")


if __name__ == "__main__":
    main()
