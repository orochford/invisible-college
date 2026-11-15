"""Library pane: collections (datasets) on the left, their documents on the right.

Import PDFs, scans, EPUBs, images, video, audio, Office files and web pages into the selected
collection; browse, catalogue, tag, move and read documents; manage collections (use for search,
retry failed files, rebuild the graph, export, delete); test retrieval.
"""
from __future__ import annotations

from typing import TYPE_CHECKING

from textual import work
from textual.app import ComposeResult
from textual.binding import Binding
from textual.containers import Horizontal, Vertical
from textual.widgets import Button, DataTable, Input, Markdown, Static

from .forms import (BookForm, ChoiceScreen, CollectionForm, ConfirmScreen, FilePicker, PickCollection, TextPrompt)

if TYPE_CHECKING:
    from ..app import DixieApp

ALL, NONE = "all", "none"
SORTS = ("recent", "author", "year", "title")


class KnowledgePane(Vertical):
    BINDINGS = [Binding("o", "open_document", "Open/read"), Binding("i", "import_file", "Import…"),
                Binding("u", "import_inbox", "Inbox"), Binding("U", "toggle_upload", "Upload page"),
                Binding("n", "new_collection", "New coll."), Binding("e", "edit", "Edit"),
                Binding("m", "move", "Move"), Binding("space", "toggle_use", "Use", show=False),
                Binding("d", "delete", "Delete"), Binding("t", "tag_document", "Tags", show=False),
                Binding("r", "rename_document", "Rename", show=False), Binding("a", "all_marks", "Marks", show=False),
                Binding("s", "sort", "Sort", show=False), Binding("b", "book_lookup", "Look up", show=False),
                Binding("g", "graph", "Graph", show=False), Binding("x", "export", "Export", show=False),
                Binding("R", "retry", "Retry", show=False)]
    DEFAULT_CSS = """
    KnowledgePane #lib-split { height: 1fr; }
    KnowledgePane #lib-left { width: 38; min-width: 30; }
    KnowledgePane #coll-table { height: 1fr; }
    KnowledgePane #coll-card { height: auto; max-height: 12; padding: 0 1; color: $text-muted; }
    KnowledgePane #lib-right { width: 1fr; padding: 0 0 0 1; }
    KnowledgePane #docs-table { height: 1fr; }
    KnowledgePane #kb-results { height: auto; max-height: 14; }
    """

    def __init__(self) -> None:
        super().__init__()
        self.selected: str | int = ALL
        self.sort = "recent"
        self.collections = []
        self.docs = []
        import asyncio
        self._refresh_lock = asyncio.Lock()

    @property
    def dixie(self) -> "DixieApp":
        return self.app  # type: ignore[return-value]

    def compose(self) -> ComposeResult:
        yield Static("", classes="pane-help", id="library-help")
        with Horizontal(id="lib-split"):
            with Vertical(id="lib-left"):
                t = DataTable(id="coll-table", cursor_type="row", zebra_stripes=True)
                t.add_columns("collection", "kind", "docs", "")
                yield t
                yield Static("", id="coll-card", markup=True)
            with Vertical(id="lib-right"):
                with Horizontal(classes="row"):
                    yield Input(placeholder="Path, folder or URL to import into the selected collection, #tags",
                                id="ingest-path")
                    yield Button("Import", variant="primary", id="ingest")
                    yield Button("Browse…", id="browse")
                yield DataTable(id="docs-table", cursor_type="row", zebra_stripes=True)
                with Horizontal(classes="row"):
                    yield Input(placeholder="Test a retrieval query in the selected collection… (#tag to filter)",
                                id="kb-query")
                    yield Button("Search", id="kb-search")
                yield Markdown("", id="kb-results")

    async def on_mount(self) -> None:
        await self.refresh_docs()

    # ------------------------------------------------------------- state
    @property
    def inbox(self):
        p = self.dixie.workspace / "inbox"
        p.mkdir(parents=True, exist_ok=True)
        return p

    def inbox_files(self) -> list:
        from ..importer import SUPPORTED
        return sorted(f for f in self.inbox.rglob("*") if f.is_file() and f.suffix.lower() in SUPPORTED
                      and not f.name.startswith("."))

    @property
    def collection(self):
        """The selected collection, or None for All / No collection."""
        return next((c for c in self.collections if c.id == self.selected), None)

    def _focus(self) -> str | None:
        for tid in ("coll-table", "docs-table"):
            if self.query_one(f"#{tid}", DataTable).has_focus:
                return tid
        return None

    def update_help(self) -> None:
        waiting = len(self.inbox_files())
        up = self.dixie.uploads
        upload = f" · [green]upload page:[/] {up.url}" if up else ""
        inbox = (f"[yellow]inbox: {waiting} file(s) waiting, u to import[/]" if waiting
                 else f"[dim]inbox: {self.inbox}[/]")
        if self._focus() == "coll-table":
            keys = ("collections: n new · e edit · space use for search · d delete · R retry failed · g graph · "
                    "x export · b look up books · enter show documents")
        else:
            keys = ("o read · i import · u inbox · U upload page · e catalogue · b look up book · m move · t tags · "
                    f"r rename · d delete · s sort ({self.sort}) · a marks · n new collection")
        self.query_one("#library-help", Static).update(keys + "\n" + inbox + upload)

    async def refresh_docs(self) -> None:
        await self.refresh_collections()
        await self.refresh_documents()

    async def refresh_collections(self) -> None:
        async with self._refresh_lock:
            await self._refresh_collections()

    async def _refresh_collections(self) -> None:
        from ..datasets import fmt_bytes
        app = self.dixie
        self.collections = await app.repo.list_collections()
        if isinstance(self.selected, int) and not self.collection:
            self.selected = ALL
        total = sum(c.documents for c in self.collections)
        loose = len(await app.repo.list_documents(no_collection=True, limit=100000))
        t = self.query_one("#coll-table", DataTable)      # no awaits between clear and the rows below
        t.clear()
        t.add_row("[b]All documents[/b]", "", str(total + loose), "", key=ALL)
        scope = set(app.rag.scope)
        for c in self.collections:
            t.add_row(c.name[:22], c.kind, str(c.documents), "[green]●[/]" if c.id in scope else "", key=str(c.id))
        if loose:
            t.add_row("[dim]No collection[/]", "", str(loose), "", key=NONE)
        keys = [ALL] + [str(c.id) for c in self.collections] + ([NONE] if loose else [])
        sel = str(self.selected)
        if sel in keys:
            t.move_cursor(row=keys.index(sel))
        c = self.collection
        if c:
            bits = [f"[b]{c.name}[/b] · {c.kind}" + (" · [green]in use[/]" if c.id in scope else ""),
                    c.description,
                    f"{c.pages} pages · {fmt_bytes(c.bytes)} · {c.annotations} marks · {c.entities} entities",
                    ", ".join(f"{n} {k}" for k, n in sorted(c.kinds.items(), key=lambda kv: -kv[1]))]
            if c.source_url:
                bits.append(f"[dim]{c.source_url}[/]")
            self.query_one("#coll-card", Static).update("\n".join(b for b in bits if b))
        else:
            self.query_one("#coll-card", Static).update(
                "[dim]searching: " + (", ".join(getattr(app, "scope_names", [])) or "the whole library") + "[/]")
        self.update_help()

    async def refresh_documents(self) -> None:
        async with self._refresh_lock:
            await self._refresh_documents()

    async def _refresh_documents(self) -> None:
        app = self.dixie
        c = self.collection
        books = c is not None and c.kind == "books"
        if c:
            self.docs = await app.repo.list_documents(collection_id=c.id, order=self.sort, limit=5000)
        elif self.selected == NONE:
            self.docs = await app.repo.list_documents(no_collection=True, order=self.sort, limit=5000)
        else:
            self.docs = await app.repo.list_documents(order=self.sort, limit=5000)
        table = self.query_one("#docs-table", DataTable)
        table.clear(columns=True)
        if books:
            table.add_columns("id", "author", "title", "year", "publisher", "pages", "marks", "tags")
            for d in self.docs:
                book = d.meta.get("book") or {}
                table.add_row(str(d.id), (d.author or "")[:24], d.title[:50], d.year or "", (book.get("publisher") or "")[:18],
                              str(d.page_count or "-"), str(d.annotation_count or ""),
                              " ".join(f"#{t}" for t in d.tags)[:30], key=str(d.id))
        else:
            cols = ["id", "kind", "title", "author", "date", "pages", "marks", "tags"]
            if self.selected == ALL:
                cols.insert(3, "collection")
            table.add_columns(*cols)
            for d in self.docs:
                row = [str(d.id), d.kind, d.title[:56], (d.author or "")[:20], str(d.published or "")[:10],
                       str(d.page_count or "-"), str(d.annotation_count or ""), " ".join(f"#{t}" for t in d.tags)[:30]]
                if self.selected == ALL:
                    row.insert(3, (d.collection_name or "")[:16])
                table.add_row(*row, key=str(d.id))

    # ------------------------------------------------------------ events
    async def on_data_table_row_highlighted(self, event: DataTable.RowHighlighted) -> None:
        if event.data_table.id == "coll-table" and event.row_key is not None:
            if event.cursor_row != event.data_table.cursor_row:
                return              # stale: the table was rebuilt and its cursor moved on since
            key = event.row_key.value
            new = int(key) if key not in (ALL, NONE) else key
            if new != self.selected:
                self.selected = new
                await self.refresh_collections()
                await self.refresh_documents()

    def on_data_table_row_selected(self, event: DataTable.RowSelected) -> None:
        if event.data_table.id == "docs-table" and event.row_key is not None:
            self.dixie.open_reader(int(event.row_key.value))
        elif event.data_table.id == "coll-table":
            self.query_one("#docs-table", DataTable).focus()

    def on_descendant_focus(self, _event) -> None:
        self.update_help()

    async def on_input_submitted(self, event: Input.Submitted) -> None:
        if event.input.id == "ingest-path":
            self.ingest(event.value)
        elif event.input.id == "kb-query":
            self.search(event.value)

    async def on_button_pressed(self, event: Button.Pressed) -> None:
        if event.button.id == "ingest":
            self.ingest(self.query_one("#ingest-path", Input).value)
        elif event.button.id == "browse":
            self.action_import_file()
        elif event.button.id == "kb-search":
            self.search(self.query_one("#kb-query", Input).value)

    # ----------------------------------------------------------- imports
    @work(group="kb-ingest")
    async def ingest(self, raw: str) -> None:
        if not raw.strip():
            return
        app = self.dixie
        c = self.collection
        table = self.query_one("#docs-table", DataTable)
        table.loading = True
        try:
            if c:
                ok, errors = await self._import_into(raw, c)
            else:
                ok, errors = await app.rag.import_text(raw, "you", progress=self._progress)
        finally:
            table.loading = False
        for e in errors:
            self.notify(e, severity="error", timeout=15)
        if ok:
            self.notify(f"imported {ok} document(s)" + (f" into {c.name}" if c else ""))
            self.query_one("#ingest-path", Input).value = ""
        await self.refresh_docs()

    async def _import_into(self, raw: str, c) -> tuple[int, list[str]]:
        """Paths, folders and URLs into collection c, with its import defaults."""
        from pathlib import Path

        from ..importer import ImportOptions, import_drop
        from ..media import MediaOptions
        from ..sources import missing_hint, parse_targets
        app = self.dixie
        targets, tags = parse_targets(raw)
        ok, errors = 0, []
        for t in targets:
            try:
                if t.startswith(("http://", "https://")):
                    doc_id, _, _ = await app.rag.ingest_target(t, tags, "you", c.id)
                    ok += bool(doc_id)
                elif Path(t).exists():
                    res = await import_drop(app.repo, app.rag, t, app.workspace,
                                            ImportOptions(tags=tags, collection=c.name, created_by="you",
                                                          media=MediaOptions(repo=app.repo)), progress=self._progress)
                    ok += sum(r.status == "imported" for r in res)
                    errors += [f"{Path(r.path).name}: {r.message}" for r in res if r.status == "failed"]
                else:
                    errors.append(missing_hint(t))
            except Exception as exc:
                errors.append(f"{t}: {type(exc).__name__}: {exc}")
        return ok, errors

    async def _progress(self, msg: str) -> None:
        self.notify(msg, timeout=2)

    def action_import_file(self) -> None:
        self.pick_and_import()

    @work
    async def pick_and_import(self) -> None:
        picked = await self.dixie.push_screen_wait(FilePicker(str(self.dixie.workspace)))
        if picked:
            target, tags = picked
            self.ingest(target + "".join(f" #{t}" for t in tags))

    # ---------------------------------------------------------- searching
    @work(exclusive=True, group="kb-search")
    async def search(self, query: str) -> None:
        query = query.strip()
        if not query:
            return
        out = self.query_one("#kb-results", Markdown)
        query, tags = self.dixie.rag.split_tag_query(query)
        c = self.collection
        try:
            chunks = await self.dixie.rag.search(query or " ".join(tags), tags=tags or None,
                                                 collections=[c.id] if c else None)
        except Exception as exc:
            await out.update(f"**search failed:** `{type(exc).__name__}: {exc}`")
            return
        if not chunks:
            await out.update("_no matches_")
            return
        await out.update("\n\n".join(
            f"**[{i + 1}] doc {ch.document_id} {ch.document_title}, {ch.where}** · score {ch.score:.2f}"
            f"{f' · relevance {ch.relevance:.2f}' if ch.relevance is not None else ''}"
            f"{' · ' + ' '.join('#' + t for t in ch.tags) if ch.tags else ''}\n\n{ch.content[:500]}"
            for i, ch in enumerate(chunks)))

    def action_all_marks(self) -> None:
        self.show_marks()

    @work
    async def show_marks(self) -> None:
        from ..tools import format_annotation
        ids = {d.id for d in self.docs} if self.collection else None
        rows = await self.dixie.repo.list_annotations(limit=500)
        rows = [a for a in rows if ids is None or a.document_id in ids][:200]
        out = self.query_one("#kb-results", Markdown)
        await out.update("\n".join(f"- {format_annotation(a)}" for a in rows) or "_no highlights or notes yet_")

    # -------------------------------------------------------- documents
    def _selected_doc(self):
        table = self.query_one("#docs-table", DataTable)
        if table.row_count == 0:
            return None
        key = table.coordinate_to_cell_key(table.cursor_coordinate).row_key.value
        return next((d for d in self.docs if str(d.id) == key), None)

    def action_open_document(self) -> None:
        if doc := self._selected_doc():
            self.dixie.open_reader(doc.id)

    def action_tag_document(self) -> None:
        if doc := self._selected_doc():
            self.edit_tags(doc)

    def action_rename_document(self) -> None:
        if doc := self._selected_doc():
            self.rename_doc(doc)

    async def action_sort(self) -> None:
        self.sort = SORTS[(SORTS.index(self.sort) + 1) % len(SORTS)]
        self.notify(f"sorted by {self.sort}")
        await self.refresh_documents()
        self.update_help()

    @work
    async def edit_tags(self, doc) -> None:
        value = await self.dixie.push_screen_wait(TextPrompt(
            f"Tags for '{doc.title}' (space or comma separated)", " ".join(doc.tags)))
        if value is None:
            return
        tags = [t for t in value.replace(",", " ").split() if t]
        await self.dixie.repo.update_document(doc.id, set_tags=tags)
        await self.refresh_documents()

    @work
    async def rename_doc(self, doc) -> None:
        value = await self.dixie.push_screen_wait(TextPrompt(f"New title for doc {doc.id}", doc.title))
        if value and value.strip():
            await self.dixie.repo.update_document(doc.id, title=value.strip())
            await self.refresh_documents()

    @work
    async def delete_doc(self, doc) -> None:
        if await self.dixie.push_screen_wait(ConfirmScreen(f"Delete document '{doc.title}' with its pages, marks and "
                                                           "graph evidence?")):
            await self.dixie.repo.delete_document(doc.id)
            await self.refresh_docs()

    @work
    async def edit_document(self, doc) -> None:
        from ..books import enrich_document
        v = await self.dixie.push_screen_wait(BookForm(doc))
        if v is None:
            return
        if v.pop("lookup"):
            self.notify("looking up in Open Library…")
            try:
                self.notify((await enrich_document(self.dixie.repo, doc))[:300], timeout=12)
            except Exception as exc:
                self.notify(f"lookup failed: {type(exc).__name__}", severity="error")
            await self.refresh_documents()
            return
        book = dict(doc.meta.get("book") or {})
        for k in ("publisher", "isbn", "series", "edition", "language"):
            if v[k]:
                book[k] = v[k]
            else:
                book.pop(k, None)
        book["subjects"] = [s.strip() for s in v["subjects"].split(",") if s.strip()]
        await self.dixie.repo.update_document_fields(doc.id, title=v["title"] or None, author=v["author"] or None,
                                                     published=v["published"] or None, meta_book=book)
        await self.refresh_documents()

    @work
    async def move_doc(self, doc) -> None:
        names = [c.name for c in self.collections]
        target = await self.dixie.push_screen_wait(PickCollection(f"Move '{doc.title[:50]}' to…", names))
        if target is None:
            return
        repo = self.dixie.repo
        if target == "":
            await repo.set_document_collection([doc.id], None)
            self.notify("removed from its collection")
        else:
            c = await repo.ensure_collection(target)
            await repo.set_document_collection([doc.id], c.id)
            self.notify(f"moved to {c.name}")
        await self.refresh_docs()

    # ------------------------------------------------------ collections
    def action_new_collection(self) -> None:
        self.edit_collection(None)

    def action_edit(self) -> None:
        if self._focus() == "coll-table":
            if self.collection:
                self.edit_collection(self.collection)
        elif doc := self._selected_doc():
            self.edit_document(doc)

    def action_move(self) -> None:
        if doc := self._selected_doc():
            self.move_doc(doc)

    def action_delete(self) -> None:
        if self._focus() == "coll-table":
            if self.collection:
                self.delete_collection(self.collection)
        elif doc := self._selected_doc():
            self.delete_doc(doc)

    async def action_toggle_use(self) -> None:
        if self._focus() != "coll-table":
            return
        app = self.dixie
        c = self.collection
        if c is None:
            await app.set_library_scope([])
            self.notify("searching the whole library")
        elif c.id in app.rag.scope:
            await app.set_library_scope([i for i in app.rag.scope if i != c.id])
            self.notify(f"{c.name} no longer limits searches")
        else:
            await app.set_library_scope(app.rag.scope + [c.id])
            self.notify("searches now use: " + ", ".join(app.scope_names))
        await self.refresh_collections()

    def action_book_lookup(self) -> None:
        if self._focus() == "coll-table":
            if self.collection:
                self.enrich_collection(self.collection)
        elif doc := self._selected_doc():
            self.lookup_doc(doc)

    @work(group="lib-jobs")
    async def lookup_doc(self, doc) -> None:
        from ..books import enrich_document
        try:
            self.notify((await enrich_document(self.dixie.repo, doc))[:300], timeout=12)
        except Exception as exc:
            self.notify(f"lookup failed: {type(exc).__name__}", severity="error")
        await self.refresh_documents()

    @work(group="lib-jobs")
    async def enrich_collection(self, c) -> None:
        from ..books import enrich_document
        docs = [d for d in await self.dixie.repo.list_documents(collection_id=c.id, limit=5000)
                if d.kind in ("pdf", "epub")]
        lines = []
        for i, d in enumerate(docs, 1):
            try:
                lines.append(await enrich_document(self.dixie.repo, d))
            except Exception as exc:
                lines.append(f"doc {d.id}: {type(exc).__name__}")
            self.notify(f"[{i}/{len(docs)}] {lines[-1][:120]}", timeout=3)
        await self.query_one("#kb-results", Markdown).update("\n".join(f"- {ln}" for ln in lines) or "_no books_")
        await self.refresh_documents()

    @work
    async def edit_collection(self, c) -> None:
        app = self.dixie
        v = await app.push_screen_wait(CollectionForm(c))
        if v is None:
            return
        try:
            if c is None:
                if await app.repo.get_collection(v["name"]):
                    self.notify(f"{v['name']} already exists", severity="warning")
                    return
                c = await app.repo.ensure_collection(v["name"], v["kind"], v["description"], v["source_url"],
                                                     v["settings"])
                self.selected = c.id
            else:
                await app.repo.update_collection(c.id, **v)
        except ValueError as exc:
            self.notify(str(exc), severity="error")
            return
        await self.refresh_docs()

    @work
    async def delete_collection(self, c) -> None:
        from .. import datasets as ds
        app = self.dixie
        choice = await app.push_screen_wait(ChoiceScreen(
            f"Delete collection '{c.name}' ({c.documents} documents)?",
            [("keep", "Keep documents", "primary"), ("all", "Delete documents too", "error")]))
        if choice is None:
            return
        if choice == "all" and not await app.push_screen_wait(ConfirmScreen(
                f"Really delete {c.documents} documents with their pages, highlights and graph evidence?")):
            return
        self.notify(await ds.delete(app.repo, app.workspace, c, choice == "all", remove_files=False))
        if c.id in app.rag.scope:
            await app.set_library_scope([i for i in app.rag.scope if i != c.id])
        self.selected = ALL
        await self.refresh_docs()

    def action_graph(self) -> None:
        if self._focus() == "coll-table" and self.collection:
            self.graph_collection(self.collection)

    @work(group="lib-jobs")
    async def graph_collection(self, c) -> None:
        from .. import datasets as ds
        app = self.dixie
        what = "highlights and notes" if c.kind == "books" else "pages (up to 40 per document)"
        if not await app.push_screen_wait(ConfirmScreen(f"Extract the graph from the {what} of {c.documents} documents "
                                                        f"in {c.name}? This uses the small model for each.")):
            return
        out = await ds.rebuild_graph(app.repo, app.rag, app.workspace, c,
                                     progress=lambda m: self._progress(m))
        self.notify(out, timeout=10)
        await self.refresh_collections()

    def action_export(self) -> None:
        if self._focus() == "coll-table" and self.collection:
            self.export_collection(self.collection)

    @work(group="lib-jobs")
    async def export_collection(self, c) -> None:
        from .. import datasets as ds
        path = await ds.export_collection(self.dixie.repo, self.dixie.workspace, c)
        self.notify(f"exported {c.name} to {path}", timeout=12)

    def action_retry(self) -> None:
        if self._focus() == "coll-table" and self.collection:
            self.retry_collection(self.collection)

    @work(group="lib-jobs")
    async def retry_collection(self, c) -> None:
        from .. import datasets as ds
        res = await ds.retry_failed(self.dixie.repo, self.dixie.rag, self.dixie.workspace, c, self._progress)
        self.notify(f"retried: {sum(r.status == 'imported' for r in res)} imported", timeout=8)
        await self.refresh_docs()

    # ------------------------------------------------------ upload, inbox
    def action_toggle_upload(self) -> None:
        app = self.dixie
        if app.stop_upload():
            self.notify("upload page stopped")
        else:
            try:
                url = app.start_upload()
            except OSError as exc:
                self.notify(f"upload page: {exc}", severity="error")
                return
            self.notify(f"upload page on {url}  (over SSH: ssh -L 8765:localhost:8765, or /upload lan)", timeout=20)
        self.update_help()

    def action_import_inbox(self) -> None:
        self.import_inbox()

    @work(group="kb-ingest")
    async def import_inbox(self) -> None:
        """Import the inbox. inbox/<collection>/… files go into that collection when it exists; other
        subfolder names become tags (inbox/uap/hearings/x.pdf -> #uap #hearings)."""
        files = self.inbox_files()
        if not files:
            self.notify(f"inbox is empty: copy files into {self.inbox}, or /upload to use a browser")
            return
        by_slug = {c.slug: c.name for c in self.collections}
        items = []
        for f in files:
            parts = [p.lower() for p in f.relative_to(self.inbox).parts[:-1]]
            from ..research import slugify
            coll = by_slug.get(slugify(parts[0], 60)) if parts else None
            items.append((f, parts[1:] if coll else parts, coll))
        await self.import_files(items)

    async def import_files(self, items: list) -> None:
        """Import (path, tags[, collection name]) from the inbox or upload page and move each file to
        <workspace>/collections/<slug>/ (in a collection) or <workspace>/library/."""
        from ..upload import unique_path
        app = self.dixie
        ok = failed = 0
        for item in items:
            f, tags = item[0], item[1]
            coll_name = item[2] if len(item) > 2 else None
            coll = await app.repo.ensure_collection(coll_name) if coll_name else None
            try:
                doc_id, _, title = await app.rag.ingest_target(str(f), tags, "you", coll.id if coll else None)
            except Exception as exc:
                failed += 1
                self.notify(f"{f.name}: {type(exc).__name__}: {exc}", severity="error", timeout=10)
                continue
            base = (app.workspace / "collections" / coll.slug) if coll else (app.workspace / "library")
            try:
                rel = f.relative_to(self.inbox)
                if coll and rel.parts and rel.parts[0].lower() in (coll.slug, coll.name.lower()):
                    rel = rel.relative_to(rel.parts[0])
            except ValueError:
                rel = f.name
            target = base / rel
            target.parent.mkdir(parents=True, exist_ok=True)
            if target.exists():
                target = unique_path(target.parent, target.name)
            f.replace(target)
            if doc_id:
                await app.repo.update_document_fields(doc_id, meta_merge={"original_path": str(target)})
            ok += 1
            self.notify(f"imported {title}" + (f" into {coll.name}" if coll else "")
                        + (f" #{' #'.join(tags)}" if tags else ""), timeout=4)
        await self.refresh_docs()
        if len(items) > 1 or failed:
            self.notify(f"{ok} imported" + (f", {failed} failed" if failed else ""))
