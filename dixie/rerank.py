"""Local cross-encoder reranking for retrieval (fastembed: ONNX on CPU, no PyTorch).

A cross-encoder reads the query and each candidate passage together, so it judges "does this passage answer
this question" far better than embedding distance does, at the cost of one model pass per passage. RAG.search
uses it on the ~20 fused embedding + keyword candidates. Models download once from Hugging Face into
~/.cache/dixie/fastembed and then run offline.
"""
from __future__ import annotations

import asyncio
import logging
import math
import os
import threading
from pathlib import Path

log = logging.getLogger(__name__)

CACHE = Path.home() / ".cache" / "dixie" / "fastembed"
MAX_CHARS = 1600            # ~400 tokens: the encoders read 512 at most anyway

_lock = threading.Lock()
_encoders: dict[str, object] = {}
last_error: str | None = None   # why the last rerank didn't run, for callers to report


def _encoder(model: str):
    with _lock:
        enc = _encoders.get(model)
        if enc is None:
            from fastembed.rerank.cross_encoder import TextCrossEncoder
            CACHE.mkdir(parents=True, exist_ok=True)
            threads = int(os.environ.get("DIXIE_RERANK_THREADS", "0")) or None
            enc = _encoders[model] = TextCrossEncoder(model, cache_dir=str(CACHE), threads=threads)
        return enc


def _clean(text: str) -> str:
    return " ".join(text.split())[:MAX_CHARS]     # OCR chunks often carry a newline per word


def _sigmoid(x: float) -> float:
    return 1 / (1 + math.exp(-max(-30.0, min(30.0, x))))


def score_sync(model: str, query: str, passages: list[str]) -> list[float]:
    enc = _encoder(model)
    return [_sigmoid(float(s)) for s in enc.rerank(query, [_clean(p) for p in passages], batch_size=8)]


async def score(model: str, query: str, passages: list[str]) -> list[float] | None:
    """0-1 relevance per passage, or None if the reranker can't run (reason in last_error, logged once)."""
    global last_error
    if not model or not passages:
        return None
    try:
        from .local_embed import worker_post, worker_url
        if worker_url():
            out = (await worker_post("/rerank", {"model": model, "query": query, "passages": passages},
                                     timeout=60.0))["scores"]
        else:
            out = await asyncio.to_thread(score_sync, model, query, passages)
        last_error = None
        return out
    except Exception as exc:  # missing package, failed download, bad model name
        msg = f"{type(exc).__name__}: {exc}"
        if msg != last_error:
            log.warning("reranker %s unavailable: %s", model, msg)
        last_error = msg
        return None
