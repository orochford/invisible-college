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


async def embed(model: str, texts: list[str]) -> list[list[float]]:
    return await asyncio.to_thread(embed_sync, model[len(PREFIX):], texts)
