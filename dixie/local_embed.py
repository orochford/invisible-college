"""Local embeddings on CPU (fastembed/ONNX), selected with DIXIE_EMBEDDING_MODEL=fastembed/<hf repo>.

fastembed/BAAI/bge-m3 runs the ONNX export from BAAI's own repository with bge-m3's dense settings (CLS pooling,
normalised). Its vectors match the Hugging Face API's (cosine 1.0000 on stored chunks), so a library embedded
through Hugging Face keeps working offline without re-embedding. About 2.3 GB download, 1.8 GB RAM.
"""
from __future__ import annotations

import asyncio
import os
import threading
from pathlib import Path

PREFIX = "fastembed/"
CACHE = Path.home() / ".cache" / "dixie" / "fastembed"

_lock = threading.Lock()
_models: dict[str, object] = {}
_registered = False


def _register() -> None:
    """Models fastembed doesn't list itself."""
    global _registered
    if _registered:
        return
    from fastembed import TextEmbedding
    from fastembed.common.model_description import ModelSource, PoolingType
    if not any(m["model"] == "BAAI/bge-m3" for m in TextEmbedding.list_supported_models()):
        TextEmbedding.add_custom_model(
            model="BAAI/bge-m3", pooling=PoolingType.CLS, normalization=True,
            sources=ModelSource(hf="BAAI/bge-m3"), dim=1024, model_file="onnx/model.onnx",
            additional_files=["onnx/model.onnx_data"], description="bge-m3 dense, BAAI's ONNX export")
    _registered = True


def _model(name: str):
    with _lock:
        m = _models.get(name)
        if m is None:
            from fastembed import TextEmbedding
            _register()
            CACHE.mkdir(parents=True, exist_ok=True)
            threads = int(os.environ.get("DIXIE_EMBED_THREADS", "0")) or None
            m = _models[name] = TextEmbedding(name, cache_dir=str(CACHE), threads=threads)
        return m


def embed_sync(name: str, texts: list[str]) -> list[list[float]]:
    return [v.tolist() for v in _model(name).embed(texts, batch_size=8)]


def worker_url() -> str:
    """Set DIXIE_WORKER_URL (e.g. http://127.0.0.1:8770) to run local models in the worker, not this process."""
    return os.environ.get("DIXIE_WORKER_URL", "").rstrip("/")


async def worker_post(path: str, payload: dict, timeout: float = 120.0) -> dict:
    import httpx
    headers = {"x-dixie-worker-token": t} if (t := os.environ.get("DIXIE_WORKER_TOKEN")) else {}
    async with httpx.AsyncClient(timeout=timeout) as client:
        r = await client.post(worker_url() + path, json=payload, headers=headers)
    if r.status_code != 200:
        raise RuntimeError(f"worker {path} failed ({r.status_code}): {r.text[:300]}")
    return r.json()


async def embed(model: str, texts: list[str]) -> list[list[float]]:
    if worker_url():
        out = []
        for i in range(0, len(texts), 64):          # bounded request size; the worker batches by 8 itself
            out.extend((await worker_post("/embed", {"model": model, "texts": texts[i:i + 64]}))["vectors"])
        return out
    return await asyncio.to_thread(embed_sync, model[len(PREFIX):], texts)
