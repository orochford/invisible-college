"""Usage tab: token, latency and cost metrics for every model call."""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import TYPE_CHECKING

from textual.app import ComposeResult
from textual.binding import Binding
from textual.containers import Horizontal, Vertical
from textual.widgets import DataTable, Static

if TYPE_CHECKING:
    from ..app import DixieApp

PERIODS = {"today": "today", "7d": "last 7 days", "30d": "last 30 days", "all": "all time"}
BARS = " ▏▎▍▌▋▊▉█"


def fmt_tok(n: int | float | None) -> str:
    n = int(n or 0)
    return f"{n / 1_000_000:.2f}M" if n >= 1_000_000 else f"{n / 1000:.1f}k" if n >= 1000 else str(n)


def fmt_cost(c: float | None) -> str:
    return "-" if c is None else f"${c:.4f}" if c < 1 else f"${c:.2f}"


def short_model(m: str) -> str:
    """huggingface/zai-org/GLM-5.3 -> GLM-5.3; openai/minicpm5-2b -> minicpm5-2b."""
    return m.rsplit("/", 1)[-1]


def bar(value: float, maximum: float, width: int = 30) -> str:
    if maximum <= 0 or value <= 0:
        return ""
    cells = value / maximum * width
    full = int(cells)
    return "█" * full + (BARS[int((cells - full) * 8)] if full < width else "")


class UsagePane(Vertical):
    BINDINGS = [
        Binding("1", "period('today')", "Today"),
        Binding("7", "period('7d')", "7 days"),
        Binding("3", "period('30d')", "30 days"),
        Binding("a", "period('all')", "All"),
        Binding("r", "refresh_usage", "Refresh"),
    ]

    def __init__(self) -> None:
        super().__init__()
        self.period = "today"

    @property
    def dixie(self) -> "DixieApp":
        return self.app  # type: ignore[return-value]

    def compose(self) -> ComposeResult:
        yield Static("", classes="pane-help", id="usage-help")
        yield Static("", id="usage-summary")
        yield Static("", id="usage-daily")
        with Horizontal(id="usage-split"):
            m = DataTable(id="usage-models", cursor_type="row", zebra_stripes=True)
            m.add_columns("model", "calls", "in", "out", "avg ms", "cost")
            yield m
            a = DataTable(id="usage-agents", cursor_type="row", zebra_stripes=True)
            a.add_columns("agent", "calls", "in", "out", "cost")
            yield a
        yield Static("", id="usage-kinds", classes="pane-help")
        r = DataTable(id="usage-recent", cursor_type="row", zebra_stripes=True)
        r.add_columns("time", "kind", "agent", "model", "in", "out", "ms", "ok")
        yield r

    def on_mount(self) -> None:
        self.set_interval(5, self._tick)
        self.run_worker(self.refresh_usage())

    async def _tick(self) -> None:
        if self.dixie.query_one("TabbedContent").active == "usage":
            await self.refresh_usage()

    def _since(self) -> datetime:
        now = datetime.now(timezone.utc)
        if self.period == "today":
            local_midnight = datetime.now().astimezone().replace(hour=0, minute=0, second=0, microsecond=0)
            return local_midnight.astimezone(timezone.utc)
        if self.period == "7d":
            return now - timedelta(days=7)
        if self.period == "30d":
            return now - timedelta(days=30)
        return datetime(1970, 1, 1, tzinfo=timezone.utc)

    async def action_period(self, period: str) -> None:
        self.period = period
        await self.refresh_usage()

    async def action_refresh_usage(self) -> None:
        await self.refresh_usage()

    async def refresh_usage(self) -> None:
        repo = self.dixie.repo
        since = self._since()
        self.query_one("#usage-help", Static).update(
            f"[b]{PERIODS[self.period]}[/b] · 1 today · 7 last 7 days · 3 last 30 days · a all time · r refresh · "
            "costs need /price <alias> <in> <out>")
        s = await repo.usage_summary(since)
        total = s["prompt"] + s["completion"]
        reasoning = f" (reasoning {fmt_tok(s['reasoning'])})" if s["reasoning"] else ""
        self.query_one("#usage-summary", Static).update(
            f"[b]{s['calls']}[/b] calls   [b]{fmt_tok(total)}[/b] tokens   "
            f"in [b]{fmt_tok(s['prompt'])}[/b]   out [b]{fmt_tok(s['completion'])}[/b]"
            f"{reasoning}   "
            f"avg [b]{s['latency']}[/b] ms   cost [b]{fmt_cost(s['cost'])}[/b]   "
            f"errors [b]{'[red]' + str(s['errors']) + '[/]' if s['errors'] else 0}[/b]"
            + ("   [dim](embedding tokens are estimates)[/]" if s["estimated"] else ""))

        days = await repo.usage_by_day(10)
        peak = max((d["prompt"] + d["completion"] for d in days), default=0)
        lines = ["[b]tokens per day[/b]"] + [
            f"{d['day']:%m-%d}  {bar(d['prompt'] + d['completion'], peak):<31} "
            f"{fmt_tok(d['prompt'] + d['completion']):>7}  {d['calls']:>4} calls" for d in days]
        self.query_one("#usage-daily", Static).update("\n".join(lines))

        mt = self.query_one("#usage-models", DataTable)
        mt.clear()
        for r in await repo.usage_by("model", since):
            mt.add_row(short_model(r["key"]), str(r["calls"]), fmt_tok(r["prompt"]), fmt_tok(r["completion"]), str(r["latency"]),
                       fmt_cost(r["cost"]))
        at = self.query_one("#usage-agents", DataTable)
        at.clear()
        for r in await repo.usage_by("agent", since):
            at.add_row(r["key"], str(r["calls"]), fmt_tok(r["prompt"]), fmt_tok(r["completion"]), fmt_cost(r["cost"]))
        kinds = await repo.usage_by("kind", since)
        self.query_one("#usage-kinds", Static).update(
            "by kind: " + "   ".join(f"[b]{k['key']}[/b] {fmt_tok(k['prompt'] + k['completion'])} ({k['calls']})"
                                    for k in kinds) if kinds else "by kind: -")

        rt = self.query_one("#usage-recent", DataTable)
        rt.clear()
        for r in await repo.recent_usage(40):
            rt.add_row(r["ts"].astimezone().strftime("%m-%d %H:%M:%S"), r["kind"], r["agent"] or "-", short_model(r["model"]),
                       fmt_tok(r["prompt_tokens"]) + ("~" if r["estimated"] else ""), fmt_tok(r["completion_tokens"]),
                       str(r["latency_ms"]), "✓" if r["ok"] else "[red]✗[/]")
