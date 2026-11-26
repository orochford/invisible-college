"""LiteLLM wrapper: streaming chat, embeddings, and provider discovery."""
from __future__ import annotations

import os
from collections.abc import AsyncIterator
from dataclasses import dataclass

import time

import litellm

from . import usage

litellm.suppress_debug_info = True
litellm.drop_params = True  # silently drop params a provider does not support

HF_PREFIX = "huggingface/"

# (env var, LiteLLM prefix, label, example model strings)
PROVIDERS: list[tuple[str | None, str, str, list[str]]] = [
    ("HF_TOKEN", "huggingface/", "HuggingFace Inference", ["huggingface/zai-org/GLM-5.3", "huggingface/zai-org/GLM-5.3-Flash", "huggingface/zai-org/GLM-4.7"]),
    ("ANTHROPIC_API_KEY", "", "Anthropic", ["anthropic/claude-fable-5-2", "anthropic/claude-opus-5-5", "anthropic/claude-sonnet-5-5", "anthropic/claude-haiku-5-5"]),
    ("OPENAI_API_KEY", "", "OpenAI", ["gpt-4o", "gpt-4o-mini", "o3-mini"]),
    ("GEMINI_API_KEY", "gemini/", "Google Gemini", ["gemini/gemini-2.5-pro", "gemini/gemini-2.5-flash"]),
    ("GROQ_API_KEY", "groq/", "Groq", ["groq/llama-3.3-70b-versatile"]),
    ("MISTRAL_API_KEY", "mistral/", "Mistral", ["mistral/mistral-large-latest"]),
    ("OLLAMA_API_BASE", "ollama/", "Ollama (local)", ["ollama/llama3.1", "ollama/qwen2.5-coder"]),
]


def configured_providers() -> list[tuple[str, bool, list[str]]]:
    """Return (label, is_configured, example_models) for each known provider."""
    out = []
    for env, _prefix, label, examples in PROVIDERS:
        ok = bool(env and os.environ.get(env))
        out.append((label, ok, examples))
    return out


@dataclass
class ModelRef:
    """A concrete model to call: LiteLLM model string plus optional endpoint override."""
    model: str
    api_base: str | None = None
    alias: str | None = None
    tool_mode: str = "native"

    @property
    def label(self) -> str:
        return f"{self.alias}→{self.model}" if self.alias else self.model

    def kwargs(self) -> dict:
        kw: dict = {"model": self.model}
        if self.api_base:
            kw["api_base"] = self.api_base
            if self.model.startswith(("hosted_vllm/", "openai/")):
                kw["api_key"] = os.environ.get("JEV_API_KEY") or os.environ.get("OPENAI_API_KEY") or "none"
        return kw


def expand_api_base(value: str | None) -> str | None:
    """'env:VAR' -> os.environ['VAR'] (or None if unset); literal URLs pass through."""
    if not value:
        return None
    if value.startswith("env:"):
        return os.environ.get(value[4:]) or None
    return value


class ModelUnavailable(Exception):
    pass


async def resolve(repo, name: str) -> ModelRef:
    """Resolve an alias (e.g. 'small', 'jev') or pass a raw LiteLLM model string through."""
    alias = await repo.get_alias(name) if repo is not None and "/" not in name else None
    if alias is None:
        return ModelRef(model=name)
    base = expand_api_base(alias.api_base)
    if alias.api_base and not base:
        raise ModelUnavailable(
            f"model alias '{alias.alias}' needs {alias.api_base[4:]} to be set (endpoint for {alias.model})")
    return ModelRef(model=alias.model, api_base=base, alias=alias.alias, tool_mode=alias.tool_mode)


async def stream_chat(model: "str | ModelRef", messages: list[dict], temperature: float = 0.7,
                      usage_meta: tuple = ("ask", None, None)) -> AsyncIterator[str]:
    """Yield text deltas from a streaming chat completion."""
    ref = model if isinstance(model, ModelRef) else ModelRef(model)
    started = time.monotonic()
    final_usage = None
    try:
        response = await litellm.acompletion(**ref.kwargs(), messages=messages, temperature=temperature, stream=True,
                                             stream_options={"include_usage": True})
        async for chunk in response:
            if getattr(chunk, "usage", None):
                final_usage = chunk.usage
            if not chunk.choices:
                continue
            text = getattr(chunk.choices[0].delta, "content", None)
            if text:
                yield text
    except Exception:
        await usage.record(usage.from_usage(None, ref.model, *usage_meta, started, ok=False))
        raise
    await usage.record(usage.from_usage(final_usage, ref.model, *usage_meta, started))


async def complete(model: "str | ModelRef", messages: list[dict], temperature: float = 0.7,
                   usage_meta: tuple = ("ask_model", None, None), **extra) -> str:
    ref = model if isinstance(model, ModelRef) else ModelRef(model)
    started = time.monotonic()
    try:
        response = await litellm.acompletion(**ref.kwargs(), messages=messages, temperature=temperature, **extra)
    except Exception:
        await usage.record(usage.from_usage(None, ref.model, *usage_meta, started, ok=False))
        raise
    await usage.record(usage.from_usage(response.usage, ref.model, *usage_meta, started))
    return response.choices[0].message.content or ""


def openai_compatible_endpoint(ref: ModelRef) -> tuple[str, str, str] | None:
    """Map a ModelRef to (base_url, model_id, api_key) for raw OpenAI-style calls that need logprobs.

    LiteLLM drops logprobs on the HuggingFace route, so `decide` talks to the endpoint directly.
    """
    if ref.api_base and ref.model.startswith(("hosted_vllm/", "openai/")):
        key = os.environ.get("JEV_API_KEY") or os.environ.get("OPENAI_API_KEY") or "none"
        return ref.api_base.rstrip("/"), ref.model.split("/", 1)[1], key
    if ref.model.startswith(HF_PREFIX):
        parts = ref.model[len(HF_PREFIX):].split("/")
        model_id = f"{parts[1]}/{parts[2]}:{parts[0]}" if len(parts) == 3 else "/".join(parts)
        return "https://router.huggingface.co/v1", model_id, os.environ.get("HF_TOKEN", "")
    return None


async def _embed_hf(repo: str, texts: list[str]) -> list[list[float]]:
    """LiteLLM's HuggingFace embedding route targets a retired endpoint, so use the official client."""
    from huggingface_hub import AsyncInferenceClient

    client = AsyncInferenceClient(token=os.environ.get("HF_TOKEN"))
    out: list[list[float]] = []
    for i in range(0, len(texts), 32):
        arr = await _retry(lambda: client.feature_extraction(texts[i:i + 32], model=repo))
        out.extend(arr.tolist())
    return out


def _transient(exc: Exception) -> bool:
    """Server errors, rate limits and timeouts: worth retrying. Bad requests and auth errors are not."""
    status = getattr(getattr(exc, "response", None), "status_code", None) or getattr(exc, "status_code", None)
    if isinstance(status, int):
        return status >= 500 or status == 429
    name = type(exc).__name__.lower()
    return any(w in name for w in ("timeout", "connect", "serviceunavailable", "ratelimit", "internalserver"))


async def _retry(call, attempts: int = 6, base: float = 5.0):
    """Retry one embedding batch with backoff (5, 10, 20, 40, 80 s), so one gateway timeout can't fail a
    whole import after its pages were read."""
    import asyncio
    for n in range(attempts):
        try:
            return await call()
        except Exception as exc:
            if n == attempts - 1 or not _transient(exc):
                raise
            await asyncio.sleep(base * 2 ** n)


async def embed(model: str, texts: list[str]) -> list[list[float]]:
    if not texts:
        return []
    started = time.monotonic()
    vectors = await _embed(model, texts)
    rec = usage.UsageRecord(model=model, kind="embed", estimated=True,
                            prompt_tokens=sum(usage.estimate_tokens(t) for t in texts),
                            latency_ms=int((time.monotonic() - started) * 1000))
    price = usage.PRICES.get(model)
    if price:
        rec.cost_usd = rec.prompt_tokens * price[0] / 1_000_000
    await usage.record(rec)
    return vectors


async def _embed(model: str, texts: list[str]) -> list[list[float]]:
    from . import local_embed
    if model.startswith(local_embed.PREFIX):
        return await local_embed.embed(model, texts)
    if model.startswith(HF_PREFIX):
        return await _embed_hf(model[len(HF_PREFIX):], texts)
    out: list[list[float]] = []
    # Batch to stay under provider request limits.
    for i in range(0, len(texts), 64):
        resp = await _retry(lambda: litellm.aembedding(model=model, input=texts[i:i + 64]))
        data = sorted(resp.data, key=lambda d: d["index"])
        out.extend([d["embedding"] for d in data])
    return out
