"""Graph tab: a neighbourhood explorer for the research graph (console view; a drawn graph belongs on the web)."""
from __future__ import annotations

from typing import TYPE_CHECKING

from textual import work
from textual.app import ComposeResult
from textual.binding import Binding
from textual.containers import Horizontal, Vertical, VerticalScroll
from textual.widgets import DataTable, Input, ListItem, ListView, Static

from ..graph import Edge, Entity, GraphStore, format_entity_card
from .forms import ConfirmScreen, TextPrompt

if TYPE_CHECKING:
    from ..app import DixieApp

TYPE_COLOR = {"person": "cyan", "org": "magenta", "place": "green", "event": "yellow", "program": "blue",
              "claim": "red", "concept": "white", "artifact": "bright_cyan", "document": "bright_black",
              "date": "bright_black"}


class LinkItem(ListItem):
    def __init__(self, edge: Edge) -> None:
        super().__init__()
        self.edge = edge

    def compose(self) -> ComposeResult:
        e = self.edge
        arrow = f"—{e.rel}→" if e.direction == "out" else f"←{e.rel}—"
        color = TYPE_COLOR.get(e.other_type, "white")
        dates = f" [dim][{e.date_from or ''}{'–' + e.date_to if e.date_to else ''}][/]" if e.date_from or e.date_to else ""
        src = f" [dim]{e.sources} src[/]" if e.sources else " [dim red]no source[/]"
        yield Static(f"{arrow} [{color}]{e.other_name}[/] [dim]({e.other_type})[/]{dates}{src}", markup=True)


class GraphPane(Vertical):
    BINDINGS = [
        Binding("slash", "search", "Search /"),
        Binding("backspace", "back", "Back", show=False),
        Binding("o", "open_source", "Open source"),
        Binding("x", "extract", "Extract…"),
        Binding("w", "enrich", "Wikidata"),
        Binding("c", "crossref", "Cross-ref"),
        Binding("t", "timeline", "Timeline"),
        Binding("p", "path", "Path…"),
        Binding("W", "web_link", "Web page"),
        Binding("m", "merge", "Merge…", show=False),
        Binding("e", "describe", "Describe", show=False),
        Binding("d", "delete", "Delete", show=False),
    ]
    DEFAULT_CSS = """
    GraphPane #graph-split { height: 1fr; }
    GraphPane #graph-left { width: 42%; }
    GraphPane #graph-entities { height: 1fr; }
    GraphPane #graph-right { width: 1fr; border-left: vkey $panel-lighten-2; padding: 0 0 0 1; }
    GraphPane #graph-crumbs { height: auto; color: $text-muted; }
    GraphPane #graph-card-scroll { height: 45%; border: round $panel-lighten-2; }
    GraphPane #graph-card { padding: 0 1; }
    GraphPane #graph-links { height: 1fr; background: transparent; }
    """

    def __init__(self) -> None:
        super().__init__()
        self.current: Entity | None = None
        self.history: list[int] = []
        import asyncio
        self._refresh_lock = asyncio.Lock()

    @property
    def dixie(self) -> "DixieApp":
        return self.app  # type: ignore[return-value]

    @property
    def g(self) -> GraphStore:
        return GraphStore(self.dixie.db)

    def compose(self) -> ComposeResult:
        yield Static("", classes="pane-help", id="graph-help")
        with Horizontal(id="graph-split"):
            with Vertical(id="graph-left"):
                yield Input(placeholder="Search entities (name, alias, description)…", id="graph-q")
                t = DataTable(id="graph-entities", cursor_type="row", zebra_stripes=True)
                t.add_columns("links", "src", "type", "entity")
                yield t
            with Vertical(id="graph-right"):
                yield Static("", id="graph-crumbs", markup=True)
                with VerticalScroll(id="graph-card-scroll"):
                    yield Static("Pick an entity. Agents build the graph with graph_extract, graph_link and "
                                 "enrich_entity; x here extracts from a document's marks.", id="graph-card")
                yield ListView(id="graph-links")

    async def on_mount(self) -> None:
        await self.refresh_graph()

    def _ctx(self):
        from ..models import Agent
        from ..tools import GRAPH, GRAPH_ADMIN, ToolContext
        app = self.dixie
        operator = Agent(id=0, name="you", model=None, system_prompt="", tools=GRAPH + GRAPH_ADMIN)
        return ToolContext(repo=app.repo, rag=app.rag, workspace=app.workspace, agent=operator,
                           default_model=app.default_model, approve=app.approve)

    async def refresh_graph(self, query: str | None = None) -> None:
        async with self._refresh_lock:          # mount and tab switch both refresh; never interleave the rows
            await self._refresh_graph(query)

    async def _refresh_graph(self, query: str | None = None) -> None:
        stats = await self.g.stats()
        types = " ".join(f"{t}:{n}" for t, n in stats["types"].items())
        self.query_one("#graph-help", Static).update(
            f"[b]{stats['entities']}[/b] entities · [b]{stats['relations']}[/b] links · {stats['evidence']} evidence "
            f"[dim]{types}[/]\n/ search · enter focus or follow · backspace back · o open source · x extract · "
            "w wikidata · c cross-ref · t timeline · p path · e describe · m merge · d delete")
        q = self.query_one("#graph-q", Input).value if query is None else query
        table = self.query_one("#graph-entities", DataTable)
        rows = await self.g.search(q, None, 300)
        self.rows = list({e.id: e for e in rows}.values())
        table.clear()
        for e in self.rows:
            name = e.name if len(e.name) <= 70 else e.name[:69] + "…"
            table.add_row(str(e.degree), str(e.sources), e.type, f"[{TYPE_COLOR.get(e.type, 'white')}]{name}[/]",
                          key=str(e.id))
        if self.current:
            await self.focus_entity(self.current.id, push=False)

    async def focus_entity(self, entity_id: int, push: bool = True) -> None:
        e = await self.g.get(entity_id)
        if not e:
            return
        if push and self.current and self.current.id != e.id:
            self.history.append(self.current.id)
            self.history = self.history[-30:]
        self.current = e
        edges = await self.g.edges(e.id)
        evidence = await self.g.evidence_around(e.id)
        self.query_one("#graph-card", Static).update(format_entity_card(e, [], evidence))
        crumbs = []
        for hid in self.history[-4:]:
            h = await self.g.get(hid)
            if h:
                crumbs.append(h.name)
        self.query_one("#graph-crumbs", Static).update(
            (" › ".join(crumbs) + " › " if crumbs else "") + f"[b]{e.name}[/b]  ·  {len(edges)} links")
        lv = self.query_one("#graph-links", ListView)
        await lv.clear()
        await lv.extend([LinkItem(ed) for ed in edges])
        if edges:
            lv.index = 0

    # ── events ──
    async def on_input_submitted(self, event: Input.Submitted) -> None:
        if event.input.id == "graph-q":
            await self.refresh_graph(event.value)
            self.query_one("#graph-entities", DataTable).focus()

    async def on_data_table_row_selected(self, event: DataTable.RowSelected) -> None:
        if event.data_table.id == "graph-entities" and event.row_key is not None:
            self.history.clear()
            await self.focus_entity(int(event.row_key.value), push=False)
            self.query_one("#graph-links", ListView).focus()

    async def on_list_view_selected(self, event: ListView.Selected) -> None:
        if isinstance(event.item, LinkItem):
            await self.focus_entity(event.item.edge.other_id)

    # ── actions ──
    def action_web_link(self) -> None:
        """Link to the entity's page in the web UI graph explorer (relations, quotes, neighbourhood map)."""
        web = getattr(self.app, "web", None)
        if not web:
            self.notify("the web UI is off: `/web` (or `/web lan`) in chat starts it", severity="warning")
            return
        if not self.current:
            return
        url = web.url(f"graph/entity/{self.current.id}")
        try:
            self.app.copy_to_clipboard(url)
        except Exception:
            pass
        self.notify(f"entity link copied: {url}", timeout=12)

    def action_search(self) -> None:
        self.query_one("#graph-q", Input).focus()

    async def action_back(self) -> None:
        if self.history:
            await self.focus_entity(self.history.pop(), push=False)

    def _selected_edge(self) -> Edge | None:
        item = self.query_one("#graph-links", ListView).highlighted_child
        return item.edge if isinstance(item, LinkItem) else None

    async def action_open_source(self) -> None:
        """Open the reader at the passage behind the selected link (or the entity's first sourced mention)."""
        edge = self._selected_edge()
        rows = (await self.g.evidence_for(relation_id=edge.id)) if edge else []
        if not rows and self.current:
            rows = await self.g.evidence_around(self.current.id)
        ev = next((r for r in rows if r.get("document_id") and r.get("quote")), None) or \
            next((r for r in rows if r.get("document_id")), None)
        if not ev:
            url = next((r.get("url") for r in rows if r.get("url")), None)
            self.notify(f"no library source for this; external: {url}" if url else "no source recorded",
                        severity="warning")
            return
        ann_id = None
        if ev.get("quote"):
            from ..tools import locate_quote
            pages = await self.dixie.repo.get_pages(ev["document_id"])
            loc = locate_quote(pages, ev["quote"], ev.get("page_idx"))
            if loc:   # show the quote selected, without saving a mark
                self.dixie.open_reader(ev["document_id"], loc[0], select_range=(loc[1], loc[2]))
                return
        self.dixie.open_reader(ev["document_id"], ev.get("page_idx"), ann_id)

    def action_extract(self) -> None:
        self.extract()

    @work(group="graph")
    async def extract(self) -> None:
        value = await self.dixie.push_screen_wait(TextPrompt(
            "Extract from document: id [marks|pages] [start] [count]   e.g. '3' or '3 pages 1 10'", ""))
        if not value:
            return
        parts = value.split()
        if not parts[0].isdigit():
            self.notify("start with a document id (see the Library tab)", severity="warning")
            return
        args = {"document_id": int(parts[0]), "scope": parts[1] if len(parts) > 1 else "marks"}
        if len(parts) > 2:
            args["start"] = int(parts[2])
        if len(parts) > 3:
            args["count"] = int(parts[3])
        from ..tools import execute
        self.notify("extracting… (cheap model, a few seconds per page)")
        ok, out, _ = await execute(self._ctx(), "graph_extract", args)
        self.notify(out[:300], severity="information" if ok else "error", timeout=10)
        await self.refresh_graph()

    def action_enrich(self) -> None:
        if self.current:
            self.enrich(self.current)

    @work(group="graph")
    async def enrich(self, e: Entity) -> None:
        from ..tools import execute
        ok, out, _ = await execute(self._ctx(), "enrich_entity", {"entity": str(e.id)})
        self.notify(out[:300], severity="information" if ok else "error", timeout=10)
        await self.refresh_graph()

    def action_crossref(self) -> None:
        if self.current:
            self.crossref(self.current)

    @work(group="graph")
    async def crossref(self, e: Entity) -> None:
        from ..tools import execute
        ok, out, _ = await execute(self._ctx(), "graph_crossref", {"entity": str(e.id)})
        self.query_one("#graph-card", Static).update(out)

    def action_timeline(self) -> None:
        self.timeline()

    @work(group="graph")
    async def timeline(self) -> None:
        from ..tools import execute
        args = {"entity": str(self.current.id)} if self.current else {}
        ok, out, _ = await execute(self._ctx(), "graph_timeline", args)
        self.query_one("#graph-card", Static).update(out)

    def action_path(self) -> None:
        if self.current:
            self.path(self.current)

    @work(group="graph")
    async def path(self, e: Entity) -> None:
        value = await self.dixie.push_screen_wait(TextPrompt(f"Path from {e.name} to…", ""))
        if not value:
            return
        from ..tools import execute
        ok, out, _ = await execute(self._ctx(), "graph_path", {"a": str(e.id), "b": value})
        self.query_one("#graph-card", Static).update(out)

    def action_describe(self) -> None:
        if self.current:
            self.describe(self.current)

    @work(group="graph")
    async def describe(self, e: Entity) -> None:
        value = await self.dixie.push_screen_wait(TextPrompt(f"Description of {e.name}", e.description))
        if value is not None:
            await self.g.update(e.id, description=value)
            await self.focus_entity(e.id, push=False)

    def action_merge(self) -> None:
        if self.current:
            self.merge(self.current)

    @work(group="graph")
    async def merge(self, e: Entity) -> None:
        value = await self.dixie.push_screen_wait(TextPrompt(f"Merge which duplicate into {e.name}? (name or id)", ""))
        if not value:
            return
        other = await self.g.resolve(value)
        if not other:
            self.notify(f"no entity '{value}'", severity="warning")
            return
        if await self.dixie.push_screen_wait(ConfirmScreen(f"Merge {other.label} into {e.label}?")):
            await self.g.merge(e.id, other.id)
            await self.refresh_graph()

    def action_delete(self) -> None:
        if self.current:
            self.delete(self.current)

    @work(group="graph")
    async def delete(self, e: Entity) -> None:
        if await self.dixie.push_screen_wait(ConfirmScreen(f"Delete {e.label} and its links?")):
            await self.g.delete(e.id)
            self.current = None
            self.history.clear()
            await self.query_one("#graph-links", ListView).clear()
            self.query_one("#graph-card", Static).update("deleted")
            await self.refresh_graph()
