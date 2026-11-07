"""HuggingFace Hub model discovery."""
from __future__ import annotations

import asyncio
from dataclasses import dataclass

from huggingface_hub import HfApi

from .config import settings


@dataclass
class HFModel:
    repo_id: str
    downloads: int
    likes: int
    pipeline_tag: str | None
    inference_ready: bool

    @property
    def litellm_name(self) -> str:
        return f"huggingface/{self.repo_id}"


def _search_sync(query: str, task: str | None, limit: int) -> list[HFModel]:
    api = HfApi(token=settings.hf_token)
    kwargs: dict = {"search": query or None, "sort": "downloads", "direction": -1, "limit": limit}
    if task:
        kwargs["pipeline_tag"] = task
    models = api.list_models(**kwargs)
    out: list[HFModel] = []
    for m in models:
        inference = getattr(m, "inference", None)
        out.append(HFModel(
            repo_id=m.id,
            downloads=getattr(m, "downloads", 0) or 0,
            likes=getattr(m, "likes", 0) or 0,
            pipeline_tag=getattr(m, "pipeline_tag", None),
            inference_ready=str(inference).lower() in {"warm", "cold", "true"},
        ))
    return out


async def search_models(query: str, task: str | None = "text-generation", limit: int = 25) -> list[HFModel]:
    return await asyncio.to_thread(_search_sync, query, task, limit)
