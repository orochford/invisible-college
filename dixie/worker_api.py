"""The Python worker's HTTP API: the Python-only work the server (today the Python app, later Go) asks for.

    python -m dixie.worker_api --host 127.0.0.1 --port 8770

Synchronous, low-latency calls only; long work (imports, OCR, transcription, families) goes through the jobs table.

  POST /embed   {"model": "fastembed/BAAI/bge-m3", "texts": [...]}       -> {"model", "dim", "vectors"}
  POST /rerank  {"model": "...", "query": "...", "passages": [...]}      -> {"model", "scores"}
  POST /warm    {"embed": "<model>"?, "rerank": "<model>"?}             -> loads in the background, returns at once
  GET  /health                                                          -> version, loaded models, idle seconds, RSS

Models load on first use and are unloaded after DIXIE_MODEL_IDLE seconds without use (default 600), then the
process hands the memory back to the OS (gc + malloc_trim), so the worker idles at a few hundred MB.
Requests carry X-Dixie-Worker-Token when DIXIE_WORKER_TOKEN is set (it binds 127.0.0.1 either way).
"""
from __future__ import annotations

import asyncio
import ctypes
import gc
import hmac
import logging
import os
import threading
import time

log = logging.getLogger("dixie.worker")
VERSION = 1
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
    from . import local_embed, rerank
    return [f"embed:{m}" for m in local_embed._models] + [f"rerank:{m}" for m in rerank._encoders]


def build_app(token: str | None = None):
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

    async def health(request):
        if not ok(request):
            return bad("forbidden", 403)
        now = time.monotonic()
        with _use_lock:
            idle = {k: round(now - t) for k, t in _last_used.items()}
        return JSONResponse({"version": VERSION, "loaded": loaded(), "idle_s": idle, "unload_after_s": IDLE,
                             "rss_mb": round(_rss_mb())})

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

    return Starlette(routes=[Route("/embed", embed, methods=["POST"]), Route("/rerank", do_rerank, methods=["POST"]),
                             Route("/warm", warm, methods=["POST"]), Route("/health", health)], lifespan=lifespan)


def main(argv: list[str] | None = None) -> None:
    import argparse

    import uvicorn
    p = argparse.ArgumentParser(prog="dixie-worker")
    p.add_argument("--host", default=os.environ.get("DIXIE_WORKER_HOST", "127.0.0.1"))
    p.add_argument("--port", type=int, default=int(os.environ.get("DIXIE_WORKER_PORT", "8770")))
    a = p.parse_args(argv)
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(name)s %(message)s")
    uvicorn.run(build_app(os.environ.get("DIXIE_WORKER_TOKEN") or None), host=a.host, port=a.port,
                workers=1, access_log=False, log_level="warning")


if __name__ == "__main__":
    main()
