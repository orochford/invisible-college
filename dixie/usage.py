"""Token and latency accounting for every model call.

Calls report through `record()`. The app, the CLI and job scripts call `attach(repo)`, which installs a sink
that writes to Postgres and loads the model prices from the aliases. With no sink (tests) records are dropped,
with a one-time warning so a script that forgot `attach` is noticed. Recording never raises into the caller.
"""
from __future__ import annotations

import time
from collections.abc import Awaitable, Callable
from dataclasses import dataclass

SINK: Callable[["UsageRecord"], Awaitable[None]] | None = None
# A sink for the current task only, e.g. the web UI's thread, whose event loop can't use the app's database pool.
import contextvars as _cv
SINK_CTX: "_cv.ContextVar[Callable[[UsageRecord], Awaitable[None]] | None]" = _cv.ContextVar("usage_sink", default=None)
PRICES: dict[str, tuple[float, float]] = {}   # model string -> (USD per 1M input, USD per 1M output)


@dataclass
class UsageRecord:
    model: str
    kind: str                    # chat | task | delegate | ask_model | decide | embed | ask
    agent: str | None = None
    task_id: int | None = None
    prompt_tokens: int = 0
    completion_tokens: int = 0
    reasoning_tokens: int = 0
    latency_ms: int = 0
    ok: bool = True
    estimated: bool = False      # token counts approximated (no usage returned)
    cost_usd: float | None = None


def _get(obj, name, default=0):
    if obj is None:
        return default
    if isinstance(obj, dict):
        return obj.get(name, default) or default
    return getattr(obj, name, default) or default


def from_usage(usage, model: str, kind: str, agent: str | None, task_id: int | None, started: float,
               ok: bool = True) -> UsageRecord:
    details = _get(usage, "completion_tokens_details", None)
    rec = UsageRecord(model=model, kind=kind, agent=agent, task_id=task_id,
                      prompt_tokens=int(_get(usage, "prompt_tokens")),
                      completion_tokens=int(_get(usage, "completion_tokens")),
                      reasoning_tokens=int(_get(details, "reasoning_tokens")),
                      latency_ms=int((time.monotonic() - started) * 1000), ok=ok, estimated=usage is None)
    price = PRICES.get(model)
    if price:
        rec.cost_usd = (rec.prompt_tokens * price[0] + rec.completion_tokens * price[1]) / 1_000_000
    return rec


_warned = False


async def load_prices(repo) -> None:
    """USD per 1M tokens for each model that has prices on its alias (cost_usd on every record)."""
    PRICES.clear()
    for a in await repo.list_aliases():
        if a.price_in is not None or a.price_out is not None:
            PRICES[a.model] = (a.price_in or 0.0, a.price_out or 0.0)


async def attach(repo) -> None:
    """Record every model call in this process to repo's database, with costs. Call once after connecting."""
    global SINK
    SINK = repo.record_usage
    await load_prices(repo)


async def record(rec: UsageRecord) -> None:
    global _warned
    sink = SINK_CTX.get() or SINK
    if sink is None:
        if not _warned:
            _warned = True
            import logging
            logging.getLogger("dixie.usage").warning(
                "model calls are not being recorded (no usage sink): call usage.attach(repo) after connecting")
        return
    try:
        await sink(rec)
    except Exception:
        pass


def estimate_tokens(text: str) -> int:
    return max(1, len(text) // 4)
