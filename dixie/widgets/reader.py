"""Reader: read a library document page by page, highlight and annotate passages, send them to chat."""
from __future__ import annotations

from typing import TYPE_CHECKING

from rich.style import Style
from textual import work
from textual.app import ComposeResult
from textual.binding import Binding
from textual.containers import Horizontal, Vertical
from textual.screen import Screen
from textual.widgets import Footer, ListItem, ListView, Static, TextArea
from textual.widgets.text_area import Selection

from ..models import Annotation, Document
from .forms import ConfirmScreen, TextPrompt

if TYPE_CHECKING:
    from ..app import DixieApp

KIND_STYLE = {
    "highlight": Style(bgcolor="#5c4a12"),
    "note": Style(bgcolor="#1f4b5c", underline=True),
    "question": Style(bgcolor="#5c1f3d", italic=True),
}
KIND_MARK = {"highlight": "▌", "note": "✎", "question": "?"}


def page_name(label: str) -> str:
    return f"p. {label}" if label.isdigit() else label


def split_note(value: str) -> tuple[str, list[str]]:
    """'interesting claim #grusch #testimony' -> ('interesting claim', ['grusch', 'testimony'])."""
    words = value.split()
    tags = [w[1:] for w in words if w.startswith("#") and len(w) > 1]
    return " ".join(w for w in words if not (w.startswith("#") and len(w) > 1)), tags


class AnnotatedTextArea(TextArea):
    """A read-only TextArea that paints annotation ranges (character offsets into the page text)."""

    def __init__(self, **kwargs) -> None:
        super().__init__(read_only=True, soft_wrap=True, show_line_numbers=False, **kwargs)
        self.ranges: list[tuple[int, int, str]] = []

    def set_ranges(self, ranges: list[tuple[int, int, str]]) -> None:
        self.ranges = ranges
        self._build_highlight_map()
        self.refresh()

    def _build_highlight_map(self) -> None:
        super()._build_highlight_map()
        ranges = getattr(self, "ranges", None)
        if not ranges:
            return
        theme = getattr(self, "_theme", None)
        if theme is not None:
            for kind, style in KIND_STYLE.items():
                theme.syntax_styles[f"ann.{kind}"] = style
        doc = self.document
        total = len(self.text)
        for start, end, kind in ranges:
            if start is None or end is None or not (0 <= start < end <= total):
                continue
            r1, c1 = doc.get_location_from_index(start)
            r2, c2 = doc.get_location_from_index(end)
            for row in range(r1, r2 + 1):
                line = doc.get_line(row)
                s = c1 if row == r1 else 0
                e = c2 if row == r2 else len(line)
                if e > s:
                    self._highlights[row].append((len(line[:s].encode()), len(line[:e].encode()), f"ann.{kind}"))


class AnnotationItem(ListItem):
    def __init__(self, ann: Annotation, label: str) -> None:
        super().__init__()
        self.ann = ann
        self.label_text = label

    def compose(self) -> ComposeResult:
        a = self.ann
        quote = " ".join(a.quote.split())
        quote = quote[:90] + "…" if len(quote) > 90 else quote
        tags = " ".join(f"#{t}" for t in a.tags)
        note = f"\n  [i]{a.note[:120]}[/i]" if a.note else ""
        by = "" if a.created_by == "you" else f" [dim]by {a.created_by}[/]"
        yield Static(f"{KIND_MARK.get(a.kind, '•')} [b]{self.label_text}[/b] {quote}{note}"
                     f"{chr(10) + '  [cyan]' + tags + '[/]' if tags else ''}{by}", markup=True)


class ReaderScreen(Screen[dict | None]):
    """Returns None, or {"action": "ask"|"explain", ...} for the chat pane to act on."""

    BINDINGS = [
        Binding("escape", "close", "Close"),
        Binding("right_square_bracket", "page(1)", "Next ]"),
        Binding("left_square_bracket", "page(-1)", "Prev ["),
        Binding("g", "goto", "Go to"),
        Binding("slash", "find", "Find /"),
        Binding("h", "annotate('highlight')", "Highlight"),
        Binding("n", "annotate('note')", "Note"),
        Binding("q", "annotate('question')", "Question"),
        Binding("c", "ask", "Ask in chat"),
        Binding("x", "explain", "Explain"),
        Binding("w", "web_page", "Page image (web)"),
        Binding("e", "edit_annotation", "Edit note", show=False),
        Binding("d", "delete_annotation", "Delete mark", show=False),
        Binding("tab", "focus_next", "Text/marks", show=False),
    ]

    DEFAULT_CSS = """
    ReaderScreen { layout: vertical; }
    #reader-title { height: auto; padding: 0 1; background: $panel; text-style: bold; }
    #reader-body { height: 1fr; }
    #reader-page { width: 1fr; border: round $primary 50%; }
    #reader-page:focus { border: round $primary; }
    #reader-side { width: 46; border: round $secondary 50%; }
    #reader-side:focus-within { border: round $secondary; }
    #ann-list { height: 1fr; background: transparent; }
    #ann-list > ListItem { padding: 0 1; margin: 0 0 1 0; }
    .side-help { height: auto; color: $text-muted; padding: 0 1; }
    """

    def __init__(self, document_id: int, page: int | None = None, annotation_id: int | None = None,
                 select_range: tuple[int, int] | None = None) -> None:
        super().__init__()
        self.document_id = document_id
        self.page_idx = page or 0
        self.focus_annotation = annotation_id
        self.select_range = select_range
        self.doc: Document | None = None
        self.pages: list[tuple[int, str, str]] = []
        self.annotations: list[Annotation] = []

    @property
    def dixie(self) -> "DixieApp":
        return self.app  # type: ignore[return-value]

    def compose(self) -> ComposeResult:
        yield Static("loading…", id="reader-title")
        with Horizontal(id="reader-body"):
            yield AnnotatedTextArea(id="reader-page")
            with Vertical(id="reader-side"):
                yield Static("[b]Marks[/b] · enter jump · e edit · d delete", classes="side-help", markup=True)
                yield ListView(id="ann-list")
                yield Static("Select with shift+arrows or the mouse, then h highlight · n note · q question · "
                             "c ask in chat · x explain. Add #tags in notes.", classes="side-help")
        yield Footer()

    async def on_mount(self) -> None:
        found = await self.dixie.repo.get_document(self.document_id)
        if not found:
            self.notify(f"no document {self.document_id}", severity="error")
            self.dismiss(None)
            return
        self.doc = found[0]
        self.pages = await self.dixie.repo.get_pages(self.document_id)
        if not self.pages:
            self.notify("this document has no text", severity="warning")
            self.dismiss(None)
            return
        await self.reload_annotations()
        target = next((a for a in self.annotations if a.id == self.focus_annotation), None)
        if target is None and self.select_range:
            target = Annotation(id=0, document_id=self.document_id, page_idx=self.page_idx,
                                start_offset=self.select_range[0], end_offset=self.select_range[1])
        await self.show_page(target.page_idx if target else min(self.page_idx, len(self.pages) - 1), select=target)
        self.query_one("#reader-page").focus()

    # ------------------------------------------------------------- render
    async def reload_annotations(self) -> None:
        self.annotations = await self.dixie.repo.list_annotations(self.document_id)
        lv = self.query_one("#ann-list", ListView)
        await lv.clear()
        await lv.extend([AnnotationItem(a, page_name(self.pages[a.page_idx][1]) if a.page_idx < len(self.pages)
                                        else f"page {a.page_idx + 1}") for a in self.annotations])

    async def show_page(self, idx: int, select: Annotation | None = None) -> None:
        self.page_idx = max(0, min(idx, len(self.pages) - 1))
        _, label, text = self.pages[self.page_idx]
        ta = self.query_one("#reader-page", AnnotatedTextArea)
        ta.load_text(text)
        on_page = [a for a in self.annotations if a.page_idx == self.page_idx]
        ta.set_ranges([(a.start_offset, a.end_offset, a.kind) for a in on_page])
        d = self.doc
        meta = " · ".join(x for x in (d.author, str(d.published)[:10] if d.published else None, d.kind) if x)
        self.query_one("#reader-title", Static).update(
            f"{d.title}  [dim]{meta}[/]   {page_name(label)}  ({self.page_idx + 1}/{len(self.pages)})   "
            f"{len(on_page)} marks here, {len(self.annotations)} in total")
        if select is not None and select.start_offset is not None and select.end_offset is not None:
            doc = ta.document
            ta.selection = Selection(doc.get_location_from_index(select.start_offset),
                                     doc.get_location_from_index(select.end_offset))
            ta.scroll_cursor_visible(center=True)
        else:
            ta.move_cursor((0, 0))

    def _selection(self) -> tuple[int, int, str] | None:
        ta = self.query_one("#reader-page", AnnotatedTextArea)
        sel = ta.selection
        if sel.start == sel.end:
            return None
        doc = ta.document
        a, b = sorted((doc.get_index_from_location(sel.start), doc.get_index_from_location(sel.end)))
        quote = ta.text[a:b]
        if not quote.strip():
            return None
        # trim surrounding whitespace but keep offsets exact
        lead = len(quote) - len(quote.lstrip())
        trail = len(quote) - len(quote.rstrip())
        return a + lead, b - trail, quote.strip()

    def _where(self) -> str:
        return page_name(self.pages[self.page_idx][1])

    # ------------------------------------------------------------ actions
    def action_close(self) -> None:
        self.dismiss(None)

    async def action_page(self, delta: int) -> None:
        await self.show_page(self.page_idx + delta)

    def action_goto(self) -> None:
        self.goto()

    @work
    async def goto(self) -> None:
        value = await self.app.push_screen_wait(TextPrompt(f"Go to page (1-{len(self.pages)}) or a label", ""))
        if not value:
            return
        value = value.strip()
        idx = next((i for i, label, _ in self.pages if label == value), None)
        if idx is None and value.isdigit():
            idx = int(value) - 1
        if idx is None:
            self.notify(f"no page '{value}'", severity="warning")
            return
        await self.show_page(idx)

    def action_find(self) -> None:
        self.find()

    @work
    async def find(self) -> None:
        value = await self.app.push_screen_wait(TextPrompt("Find in document", ""))
        if not value:
            return
        needle = value.lower()
        order = list(range(self.page_idx, len(self.pages))) + list(range(0, self.page_idx))
        ta = self.query_one("#reader-page", AnnotatedTextArea)
        start_after = ta.document.get_index_from_location(ta.selection.end)
        for n, i in enumerate(order):
            text = self.pages[i][2].lower()
            pos = text.find(needle, start_after if n == 0 else 0)
            if pos >= 0:
                fake = Annotation(id=0, document_id=self.document_id, page_idx=i, start_offset=pos,
                                  end_offset=pos + len(needle))
                await self.show_page(i, select=fake)
                return
        self.notify(f"'{value}' not found", severity="warning")

    def action_annotate(self, kind: str) -> None:
        sel = self._selection()
        if not sel:
            self.notify("select a passage first (shift+arrows or drag with the mouse)", severity="warning")
            return
        self.annotate(kind, sel)

    @work
    async def annotate(self, kind: str, sel: tuple[int, int, str]) -> None:
        start, end, quote = sel
        note, tags = "", []
        if kind != "highlight":
            value = await self.app.push_screen_wait(TextPrompt(
                f"{'Note' if kind == 'note' else 'Question'} on “{quote[:60]}…” (add #tags)", ""))
            if value is None:
                return
            note, tags = split_note(value)
        app = self.dixie
        try:
            vec = await app.rag.embed_one(f"{quote}\n{note}")
        except Exception:
            vec = None   # embedding provider down: keep the mark, it is just not semantically searchable
        new_id = await app.repo.add_annotation(self.document_id, self.page_idx, quote, note, kind, tags, "you",
                                               start, end, vec)
        await self.reload_annotations()
        # keep the passage selected so it can be sent to chat (c) or explained (x) right away
        await self.show_page(self.page_idx, select=next((a for a in self.annotations if a.id == new_id), None))
        self.notify(f"{kind} saved")

    def _passage(self) -> dict | None:
        sel = self._selection()
        if not sel:
            item = self.query_one("#ann-list", ListView).highlighted_child
            if self.query_one("#ann-list", ListView).has_focus and isinstance(item, AnnotationItem):
                a = item.ann
                label = self.pages[a.page_idx][1] if a.page_idx < len(self.pages) else str(a.page_idx + 1)
                return {"document_id": self.document_id, "title": self.doc.title, "citation": self.doc.citation,
                        "where": page_name(label), "page": a.page_idx + 1, "quote": a.quote, "note": a.note,
                        "url": self.doc.url}
            self.notify("select a passage, or pick a mark in the list", severity="warning")
            return None
        return {"document_id": self.document_id, "title": self.doc.title, "citation": self.doc.citation,
                "where": self._where(), "page": self.page_idx + 1, "quote": sel[2], "note": "", "url": self.doc.url}

    def action_web_page(self) -> None:
        """Link to this page in the web page view: the scan, photo or video beside this text."""
        web = getattr(self.app, "web", None)
        if not web:
            self.notify("the web UI is off: `/web` (or `/web lan`) in chat starts it", severity="warning")
            return
        url = web.url(f"doc/{self.document_id}", p=self.page_idx)
        try:
            self.app.copy_to_clipboard(url)
        except Exception:
            pass
        self.notify(f"page image link copied: {url}", timeout=12)

    def action_ask(self) -> None:
        if p := self._passage():
            self.dismiss({"action": "ask", **p})

    def action_explain(self) -> None:
        if p := self._passage():
            self.dismiss({"action": "explain", **p})

    async def on_list_view_selected(self, event: ListView.Selected) -> None:
        if isinstance(event.item, AnnotationItem):
            await self.show_page(event.item.ann.page_idx, select=event.item.ann)
            self.query_one("#reader-page").focus()

    def _selected_annotation(self) -> Annotation | None:
        lv = self.query_one("#ann-list", ListView)
        item = lv.highlighted_child
        return item.ann if isinstance(item, AnnotationItem) else None

    def action_edit_annotation(self) -> None:
        if a := self._selected_annotation():
            self.edit_annotation(a)

    @work
    async def edit_annotation(self, a: Annotation) -> None:
        current = (a.note + " " + " ".join(f"#{t}" for t in a.tags)).strip()
        value = await self.app.push_screen_wait(TextPrompt("Note and #tags", current))
        if value is None:
            return
        note, tags = split_note(value)
        app = self.dixie
        await app.repo.update_annotation(a.id, note=note, remove_tags=a.tags, add_tags=tags,
                                         embedding=await app.rag.embed_one(f"{a.quote}\n{note}"))
        await self.reload_annotations()
        await self.show_page(self.page_idx)

    def action_delete_annotation(self) -> None:
        if a := self._selected_annotation():
            self.delete_annotation(a)

    @work
    async def delete_annotation(self, a: Annotation) -> None:
        if await self.app.push_screen_wait(ConfirmScreen(f"Delete this {a.kind}?")):
            await self.dixie.repo.delete_annotation(a.id)
            await self.reload_annotations()
            await self.show_page(self.page_idx)
