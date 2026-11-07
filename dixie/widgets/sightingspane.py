"""Sightings tab: browse, filter and count the sightings table; enter opens the source page at the quote."""
from __future__ import annotations

import re
from datetime import datetime
from typing import TYPE_CHECKING

from textual import on, work
from textual.app import ComposeResult
from textual.binding import Binding
from textual.containers import Vertical, VerticalScroll
from textual.widgets import DataTable, Input, Static

from .. import sightings as sg

if TYPE_CHECKING:
    from ..app import DixieApp

KEYS = {"c": "collection", "collection": "collection", "country": "country", "region": "region",
        "place": "location", "location": "location", "shape": "shape", "color": "color", "colour": "color",
        "sensor": "sensor", "witness": "witness_kind", "witness_kind": "witness_kind", "outcome": "outcome",
        "explanation": "explanation", "why": "explanation", "doc": "document_id", "text": "text",
        "class": "source_class", "geipan": "source_class", "corroborated": "corroborated", "seen": "corroborated",
        "event": "event_id", "located": "located", "quote": "located"}
OUTCOME_WORDS = {"unresolved", "resolved", "hoax"}
ROW_LIMIT = 25000      # the whole table; filters narrow it
STATS_CYCLE = ("decade", "country", "sensor", "outcome", "explanation", "shape", "witness_kind", "collection",
               "light", "source_class")


def parse_filters(text: str) -> dict:
    """'country=syria sensor=radar 2020-2024 unresolved red light' -> filters. Bare years and ranges set the
    years, outcome words set the outcome, other bare words search the text."""
    import shlex
    try:
        words = shlex.split(text)
    except ValueError:
        words = text.split()
    f: dict = {}
    free: list[str] = []
    for w in words:
        k, sep, v = w.partition("=") if "=" in w else w.partition(":")
        if sep and k.lower() in KEYS and v:
            f[KEYS[k.lower()]] = v
        elif m := re.fullmatch(r"(1[6-9]\d\d|20\d\d)(?:-(1[6-9]\d\d|20\d\d))?", w):
            f["year_from"] = int(m.group(1))
            f["year_to"] = int(m.group(2) or m.group(1))
        elif m := re.fullmatch(r"(1[6-9]\d|20\d)0s", w):
            f["year_from"], f["year_to"] = int(m.group(1)) * 10, int(m.group(1)) * 10 + 9
        elif w.lower() in OUTCOME_WORDS:
            f["outcome"] = w.lower()
        else:
            free.append(w)
    if free:
        f["text"] = " ".join(free)
    return f


def _bar(n: int, top: int, width: int = 24) -> str:
    return "█" * max(1, round(n / top * width)) if top else ""


class SightingsPane(Vertical):
    BINDINGS = [
        Binding("slash", "focus_filter", "Filter /"),
        Binding("enter", "open_source", "Open source", show=False),
        Binding("o", "open_source", "Open source"),
        Binding("s", "stats", "Stats"),
        Binding("e", "export", "Export CSV"),
        Binding("r", "refresh_sightings", "Refresh"),
        Binding("R", "reprocess", "Reprocess"),
        Binding("w", "web_link", "Open in atlas"),
        Binding("W", "page_link", "Page image (web)"),
        Binding("d", "flip_order", "Newest/oldest first"),
    ]

    def __init__(self) -> None:
        super().__init__()
        self.rows: list[dict] = []
        self.filters: dict = {}
        self.stats_i = -1
        self.newest_first = True
        import asyncio
        self._refresh_lock = asyncio.Lock()

    @property
    def dixie(self) -> "DixieApp":
        return self.app  # type: ignore[return-value]

    def compose(self) -> ComposeResult:
        yield Static("Sightings · / filter (country=syria sensor=radar 2020-2024 unresolved c=PURSUE · words search "
                     "the text; seen=2 corroborated, class=D GEIPAN, event=N, located=no to review) · o/enter open the source page · s counts · "
                     "e export CSV · R reprocess a wrong row · w link to it in the web atlas", classes="pane-help")
        yield Input(placeholder="filter, e.g. country=iraq sensor=flir 2020-2024 unresolved", id="sightings-filter")
        yield Static("", id="sightings-summary")
        t = DataTable(id="sightings-table", cursor_type="row", zebra_stripes=True)
        t.add_columns("date", "place", "country", "shape", "sensors", "witnesses", "outcome", "source")
        yield t
        with VerticalScroll(id="sightings-detail-box"):
            yield Static("", id="sightings-detail")

    async def on_mount(self) -> None:
        await self.refresh_sightings()

    async def action_refresh_sightings(self) -> None:
        await self.refresh_sightings()

    async def refresh_sightings(self) -> None:
        async with self._refresh_lock:
            await self._refresh_sightings()

    async def _refresh_sightings(self) -> None:
        try:
            rows = await sg.query_sightings(self.dixie.repo.db, self.filters, limit=ROW_LIMIT,
                                            newest_first=self.newest_first)
        except Exception as exc:          # table missing on an old database, bad filter value
            self.query_one("#sightings-summary", Static).update(f"[red]{type(exc).__name__}: {exc}[/]")
            return
        self.rows = rows
        t = self.query_one("#sightings-table", DataTable)
        t.clear()
        batch = []
        for r in rows:
            out = (r.get("outcome") or "") + (f" ({r['explanation']})" if r.get("explanation") else "")
            batch.append(((r.get("date") or "")[:10], (r.get("location") or "")[:34], (r.get("country") or "")[:18],
                          (r.get("shape") or "")[:16], ", ".join(r.get("sensors") or [])[:22],
                          (r.get("witnesses") or "")[:26], out[:24], (r.get("document") or "")[:34]))
        for (r, cells) in zip(rows, batch):          # add_rows keys rows by position; keep sighting ids as keys
            t.add_row(*cells, key=str(r["id"]))
        total = rows[0]["_total"] if rows else 0
        shown = f" (showing {len(rows)})" if total > len(rows) else ""
        desc = (" · ".join(f"{k}={v}" for k, v in self.filters.items()) or "all collections") + \
            (" · newest first (d flips)" if self.newest_first else " · oldest first (d flips)")
        if not total and not self.filters:
            self.query_one("#sightings-summary", Static).update(
                "No sightings yet. Build the table with `dixie sightings -c \"<collection>\"` (or /sightings in chat).")
        else:
            self.query_one("#sightings-summary", Static).update(f"[b]{total}[/b] sighting(s){shown} · {desc}")
        self._show_detail(rows[0] if rows else None)

    def _show_detail(self, r: dict | None) -> None:
        box = self.query_one("#sightings-detail", Static)
        if not r:
            box.update("")
            return
        fields = [("date", r.get("date")), ("time", r.get("time_of_day")), ("place", r.get("location")),
                  ("region", r.get("region")), ("country", r.get("country")), ("duration", r.get("duration")),
                  ("objects", r.get("object_count")), ("shape", r.get("shape")), ("colour", r.get("color")),
                  ("witnesses", r.get("witnesses")), ("witness kind", r.get("witness_kind")),
                  ("sensors", ", ".join(r.get("sensors") or [])), ("behaviour", r.get("behavior")),
                  ("outcome", r.get("outcome")), ("explanation", r.get("explanation")), ("case", r.get("case_ref"))]
        if r.get("lat") is not None:
            fields.append(("coordinates", f"{r['lat']:.3f}, {r['lon']:.3f} ({r.get('geo_precision')}"
                                          f"{': ' + r['geo_label'][:70] if r.get('geo_label') else ''})"))
        elif r.get("geo_precision") == "none":
            fields.append(("coordinates", "not placed"))
        if r.get("source_class"):
            fields.append(("GEIPAN class", r["source_class"]))
        page = f", p.{r['page_idx'] + 1}" if r.get("page_idx") is not None else ""
        lines = [f"[b]{r.get('summary') or ''}[/b]", ""]
        lines += [f"[dim]{k:>12}[/] {v}" for k, v in fields if v]
        lines += ["", f"[dim]{'source':>12}[/] doc {r['document_id']} · {r.get('document') or ''}{page}"
                  f" · {r.get('collection') or ''}", f"[dim]{'sighting':>12}[/] {r['id']} · {r.get('model') or ''}"]
        if r.get("sky"):
            lines += ["", f"[dim]{'sky':>12}[/] {r['sky']}", f"[dim]{'':>12} time: {r.get('sky_basis') or ''}[/]"]
        if r.get("event_id") and (r.get("event_documents") or 0) > 1:
            lines += ["", f"[dim]{'event':>12}[/] [b]{r['event_reports']} reports in {r['event_documents']} documents"
                          f"[/b] ({r['event_collections']} collection(s)) · {r.get('event_basis') or ''} · "
                          f"[dim]filter event={r['event_id']} to list them[/]"]
        if r.get("quote"):
            mark = "" if r.get("quote_located") else " [dim](not found on the page)[/]"
            lines += ["", f"[i]“{r['quote'][:600]}”[/i]{mark}"]
        box.update("\n".join(lines))

    @on(DataTable.RowHighlighted, "#sightings-table")
    def _highlighted(self, event: DataTable.RowHighlighted) -> None:
        r = self._row(event.row_key.value if event.row_key else None)
        self.stats_i = -1
        self._show_detail(r)

    @on(DataTable.RowSelected, "#sightings-table")
    async def _selected(self, event: DataTable.RowSelected) -> None:
        await self.action_open_source()

    def _row(self, key: str | None) -> dict | None:
        return next((r for r in self.rows if str(r["id"]) == key), None) if key else None

    def _current(self) -> dict | None:
        t = self.query_one("#sightings-table", DataTable)
        if not t.row_count:
            return None
        return self._row(t.coordinate_to_cell_key(t.cursor_coordinate).row_key.value)

    @on(Input.Submitted, "#sightings-filter")
    async def _filter(self, event: Input.Submitted) -> None:
        self.filters = parse_filters(event.value)
        await self.refresh_sightings()
        self.query_one("#sightings-table", DataTable).focus()

    def action_focus_filter(self) -> None:
        self.query_one("#sightings-filter", Input).focus()

    async def action_open_source(self) -> None:
        r = self._current()
        if not r:
            return
        if r.get("quote"):
            from ..tools import locate_quote
            pages = await self.dixie.repo.get_pages(r["document_id"])
            loc = locate_quote(pages, r["quote"], r.get("page_idx"))
            if loc:
                self.dixie.open_reader(r["document_id"], loc[0], select_range=(loc[1], loc[2]))
                return
        self.dixie.open_reader(r["document_id"], r.get("page_idx"))

    async def action_stats(self) -> None:
        """Cycle the detail box through counts for the current filter: by decade, country, sensor, …"""
        self.stats_i = (self.stats_i + 1) % len(STATS_CYCLE)
        group = STATS_CYCLE[self.stats_i]
        total, groups = await sg.sighting_stats(self.dixie.repo.db, group, self.filters, 30)
        top = max((n for _, n in groups), default=0)
        width = max((len(str(k)[:28]) for k, _ in groups), default=4)
        lines = [f"[b]{total} sighting(s) by {group}[/b]  [dim](s: next grouping)[/]", ""]
        lines += [f"{str(k)[:28]:<{width}} {n:>5}  {_bar(n, top)}" for k, n in groups]
        self.query_one("#sightings-detail", Static).update("\n".join(lines))

    @work(exclusive=True, group="sightings-reprocess")
    async def action_reprocess(self) -> None:
        """Redo the highlighted sighting: extract its page (and the pages either side) again, optionally after
        re-reading the page from the source file."""
        from ..widgets.forms import ChoiceScreen
        r = self._current()
        if not r:
            return
        if r.get("page_idx") is None:
            self.notify("this sighting has no page recorded; redo its document with "
                        f"`/sightings --reprocess doc:{r['document_id']}`", severity="warning")
            return
        page = r["page_idx"] + 1
        choice = await self.dixie.push_screen_wait(ChoiceScreen(
            f"Reprocess sighting {r['id']} (doc {r['document_id']}, p.{page})?\n\n"
            f"Pages {max(1, page - 1)}–{page + 1} are read again by GLM and their sightings replaced. "
            "Re-reading first transcribes the page image again with the vision model, for garbled text; "
            "the old text is kept.",
            [("extract", "Re-extract", "primary"), ("reread", "Re-read page, then re-extract", "warning")]))
        if not choice:
            return
        from .. import sightings as sg
        self.query_one("#sightings-summary", Static).update(
            f"[yellow]reprocessing doc {r['document_id']} p.{page}"
            f"{' (re-reading the page)' if choice == 'reread' else ''}…[/]")
        try:
            res = await sg.reprocess_sighting(self.dixie.repo, r["id"], reread=choice == "reread")
        except Exception as exc:
            self.notify(f"reprocess failed: {type(exc).__name__}: {exc}", severity="error")
            await self.refresh_sightings()
            return
        rr = "".join(f"; p.{p} re-read ({x['old_chars']} → {x['new_chars']} chars)" if "old_chars" in x
                     else f"; p.{p} text layer kept" for p, x in res["reread"].items())
        self.notify(f"pages {res['pages'][0]}–{res['pages'][-1]}: {res['rows_before']} → {res['rows_after']} "
                    f"sighting(s){rr}" + (f"; {len(res['errors'])} error(s)" if res["errors"] else ""),
                    severity="warning" if res["errors"] else "information", timeout=8)
        await self.refresh_sightings()

    async def action_flip_order(self) -> None:
        self.newest_first = not self.newest_first
        await self.refresh_sightings()
        self.notify("newest first" if self.newest_first else "oldest first")

    def action_page_link(self) -> None:
        """A link to the sighting's source page in the web page view, with the quote highlighted."""
        r = self._current()
        web = getattr(self.dixie, "web", None)
        if not web:
            self.notify("the web UI is off: `/web` (or `/web lan`) in chat starts it", severity="warning")
            return
        if not r or not r.get("document_id"):
            return
        url = web.url(f"doc/{r['document_id']}", s=r["id"])
        self.query_one("#sightings-summary", Static).update(f"[b]page link:[/b] {url}")
        try:
            self.app.copy_to_clipboard(url)
            self.notify("page link copied (and shown above the table)")
        except Exception:
            self.notify("page link shown above the table")

    def action_web_link(self) -> None:
        """A link to the highlighted sighting in the web atlas (the terminal can't open your browser)."""
        r = self._current()
        web = getattr(self.dixie, "web", None)
        if not web:
            self.notify("the web UI is off: `/web` (or `/web lan`) in chat starts it", severity="warning")
            return
        url = web.url("atlas", **({"s": r["id"]} if r else {}))
        self.query_one("#sightings-summary", Static).update(f"[b]atlas link:[/b] {url}")
        try:
            self.app.copy_to_clipboard(url)
            self.notify("atlas link copied (and shown above the table)")
        except Exception:
            self.notify("atlas link shown above the table")

    async def action_export(self) -> None:
        path = self.dixie.workspace / "exports" / f"sightings-{datetime.now():%Y%m%d-%H%M%S}.csv"
        n = await sg.export_csv(self.dixie.repo.db, path, self.filters)
        self.notify(f"exported {n} sighting(s) to {path}")
