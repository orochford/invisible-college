"""News tab: an RSS/Atom reader. Feeds on the left, items in the middle, the item's text below.

Saving an item fetches the full article into the library (tag `news`), where the reader, search, graph and
annotations all work on it; `c` saves it and attaches it to your next chat message.
"""
from __future__ import annotations

import webbrowser
from typing import TYPE_CHECKING

from rich.text import Text
from textual import on, work
from textual.app import ComposeResult
from textual.binding import Binding
from textual.containers import Horizontal, Vertical, VerticalScroll
from textual.widgets import DataTable, Input, ListItem, ListView, Static

from .. import news_intel, rss
from .forms import ConfirmScreen, TextPrompt

if TYPE_CHECKING:
    from ..app import DixieApp


class FeedItem(ListItem):
    def __init__(self, key: tuple, label: str, unread: int, error: bool = False) -> None:
        super().__init__()
        self.key = key            # ("all",) ("unread",) ("starred",) ("folder", name) ("feed", id)
        self.label_text = label
        self.unread = unread
        self.error = error

    def compose(self) -> ComposeResult:
        t = Text(self.label_text, style="bold" if self.unread else "")
        if self.unread:
            t.append(f"  {self.unread}", style="cyan")
        if self.error:
            t.append("  !", style="red")
        yield Static(t)


class NewsPane(Vertical):
    BINDINGS = [
        Binding("r", "refresh_news", "Refresh"),
        Binding("a", "add_feed", "Add feed"),
        Binding("slash", "focus_filter", "Search /"),
        Binding("u", "toggle_unread", "Unread only"),
        Binding("h", "toggle_relevant", "Hide off-topic"),
        Binding("w", "watch", "Watch a term"),
        Binding("m", "toggle_read", "Read/unread"),
        Binding("s", "star", "Star"),
        Binding("i", "save", "Save to library"),
        Binding("c", "ask", "Ask in chat"),
        Binding("v", "read", "Open in reader"),
        Binding("o", "browser", "Browser"),
        Binding("y", "copy_link", "Copy link", show=False),
        Binding("A", "all_read", "All read", show=False),
        Binding("e", "edit_feed", "Edit feed", show=False),
        Binding("x", "remove_feed", "Unsubscribe", show=False),
    ]

    def __init__(self) -> None:
        super().__init__()
        self.feeds: list[dict] = []
        self.items: list[dict] = []
        self.view: tuple = ("relevant",)
        self.unread_only = False
        self.relevant_only = False
        self.query_text = ""
        self.current: dict | None = None

    @property
    def dixie(self) -> "DixieApp":
        return self.app  # type: ignore[return-value]

    def compose(self) -> ComposeResult:
        yield Static("r refresh · a add feed (or site URL) · / search · enter read · m read/unread · s star · "
                     "h hide off-topic · w watch a term · i save to library · c ask in chat · v reader · o browser · "
                     "A all read · e edit · x unsubscribe", classes="pane-help")
        with Horizontal(id="news-body"):
            yield ListView(id="news-feeds")
            with Vertical(id="news-main"):
                yield Input(placeholder="search titles and text", id="news-filter")
                yield Static("", id="news-summary")
                t = DataTable(id="news-items", cursor_type="row", zebra_stripes=True)
                yield t
                with VerticalScroll(id="news-preview-box"):
                    yield Static("", id="news-preview")

    async def on_mount(self) -> None:
        t = self.query_one("#news-items", DataTable)
        t.add_column(" ", key="flag", width=2)
        t.add_column("rel", key="rel", width=3)
        t.add_column("when", key="when", width=11)
        t.add_column("feed", key="feed", width=18)
        t.add_column("title", key="title")
        self.refresh_news_list()

    # ------------------------------------------------------------ loading
    @work(exclusive=True, group="news-load")
    async def refresh_news_list(self) -> None:
        await self.reload()

    async def reload(self, keep_feeds: bool = False) -> None:
        repo = self.dixie.repo
        self.feeds = await rss.list_feeds(repo)
        if not keep_feeds:
            await self._fill_feeds()
        await self._fill_items()

    async def _fill_feeds(self) -> None:
        lv = self.query_one("#news-feeds", ListView)
        idx = lv.index
        await lv.clear()
        total = sum(f["unread"] for f in self.feeds)
        starred = 0
        async with self.dixie.repo.db.acquire() as c:
            starred = await c.fetchval("SELECT count(*) FROM rss_items WHERE starred")
        async with self.dixie.repo.db.acquire() as c:
            relevant = await c.fetchval("SELECT count(*) FROM rss_items WHERE NOT read AND relevance >= 2")
            watched = await c.fetchval("SELECT count(DISTINCT h.item_id) FROM news_watch_hits h "
                                       "JOIN rss_items i ON i.id=h.item_id WHERE NOT i.read")
        entries = [FeedItem(("relevant",), "Relevant", relevant), FeedItem(("watch",), "Watchlist", watched),
                   FeedItem(("unread",), "Unread", total), FeedItem(("all",), "All items", 0),
                   FeedItem(("starred",), f"Starred ({starred})", 0)]
        folder = None
        for f in self.feeds:
            if f["folder"] and f["folder"] != folder:
                folder = f["folder"]
                entries.append(FeedItem(("folder", folder), f"▸ {folder}",
                                        sum(x["unread"] for x in self.feeds if x["folder"] == folder)))
            entries.append(FeedItem(("feed", f["id"]), ("  " if f["folder"] else "") + f["title"][:40],
                                    f["unread"], bool(f.get("last_error"))))
        await lv.extend(entries)
        keys = [e.key for e in entries]
        lv.index = keys.index(self.view) if self.view in keys else (idx if idx is not None and idx < len(keys) else 0)

    async def _fill_items(self) -> None:
        repo = self.dixie.repo
        kw: dict = {"query": self.query_text or None, "unread_only": self.unread_only,
                    "min_relevance": 1 if self.relevant_only else None}
        kind = self.view[0]
        if kind == "relevant":
            kw["min_relevance"] = 2
        elif kind == "watch":
            kw["watched"] = True
        elif kind == "unread":
            kw["unread_only"] = True
        elif kind == "starred":
            kw["starred"] = True
        elif kind == "folder":
            kw["folder"] = self.view[1]
        elif kind == "feed":
            kw["feed_id"] = self.view[1]
        self.items = await rss.list_items(repo, limit=500, **kw)
        t = self.query_one("#news-items", DataTable)
        cur = t.cursor_row
        t.clear()
        for it in self.items:
            t.add_row(*self._cells(it), key=str(it["id"]))
        if self.items:
            t.move_cursor(row=min(cur or 0, len(self.items) - 1))
        name = {"unread": "unread", "all": "all items", "starred": "starred", "relevant": "relevant (2–3 of 3)",
                "watch": "watchlist matches"}.get(kind) or (
            self.view[1] if kind == "folder" else next((f["title"] for f in self.feeds if f["id"] == self.view[1]),
                                                       "?"))
        self.query_one("#news-summary", Static).update(
            f"{len(self.items)} item(s) · {name}" + (" · unread only" if self.unread_only and kind != "unread" else "")
            + (f" · matching '{self.query_text}'" if self.query_text else "")
            + (" · off-topic hidden" if self.relevant_only and kind != "relevant" else "")
            + ("" if self.feeds else " · no feeds yet: press a to add one"))

    @staticmethod
    def _cells(it: dict) -> tuple:
        flag = ("★" if it["starred"] else "") + ("▪" if it["document_id"] else "" if it["read"] else "•")
        when = (it["published"] or it["created_at"]).strftime("%m-%d %H:%M")
        style = "" if it["read"] else "bold"
        rel = it.get("relevance")
        relt = Text("·" if rel is None else "▮" * rel if rel else "-",
                    style={3: "green", 2: "cyan", 1: "dim"}.get(rel, "dim"))
        return (Text(flag[:2], style="yellow"), relt, Text(when, style="dim"), Text(it["feed_title"][:18], style="dim"),
                Text(it["title"], style=style if rel != 0 else "dim"))

    def _update_row(self, it: dict) -> None:
        t = self.query_one("#news-items", DataTable)
        try:
            for col, val in zip(("flag", "rel", "when", "feed", "title"), self._cells(it)):
                t.update_cell(str(it["id"]), col, val)
        except Exception:
            pass

    # ------------------------------------------------------------ events
    @on(ListView.Highlighted, "#news-feeds")
    async def _feed_picked(self, event: ListView.Highlighted) -> None:
        if isinstance(event.item, FeedItem) and event.item.key != self.view:
            self.view = event.item.key
            await self._fill_items()

    @on(Input.Submitted, "#news-filter")
    async def _search(self, event: Input.Submitted) -> None:
        self.query_text = event.value.strip()
        await self._fill_items()
        self.query_one("#news-items").focus()

    def _selected(self) -> dict | None:
        t = self.query_one("#news-items", DataTable)
        if not self.items or t.cursor_row is None or t.cursor_row >= len(self.items):
            return None
        return self.items[t.cursor_row]

    @on(DataTable.RowHighlighted, "#news-items")
    def _row(self, event: DataTable.RowHighlighted) -> None:
        it = self._selected()
        if it:
            self._show(it)

    @on(DataTable.RowSelected, "#news-items")
    async def _open(self, event: DataTable.RowSelected) -> None:
        it = self._selected()
        if it:
            self._show(it)
            await self._set_read(it, True)
            self.query_one("#news-preview-box").focus()

    def _show(self, it: dict) -> None:
        self.current = it
        self.query_one("#news-preview", Static).update(Text(rss.item_text(it)))
        self.query_one("#news-preview-box", VerticalScroll).scroll_home(animate=False)
        self._show_links(it)

    @work(exclusive=True, group="news-links")
    async def _show_links(self, it: dict) -> None:
        from .. import news_sightings
        ents = await news_intel.entities_for(self.dixie.repo, it["id"])
        terms = await news_intel.watch_for(self.dixie.repo, it["id"])
        found = await news_sightings.for_item(self.dixie.repo, it["id"])
        if self.current is not it or not (ents or terms or found):
            return
        text = rss.item_text(it)
        head, _, body = text.partition("\n\n")
        extra = []
        if found:
            extra.append(f"→ {len(found)} sighting(s) extracted: " + "; ".join(
                f"#{f['id']} {f['date'] or 'undated'} {f['location'] or ''}".strip() for f in found[:6])
                + (" …" if len(found) > 6 else "") + " (Sightings tab, atlas)")
        if terms:
            extra.append("watchlist: " + ", ".join(terms))
        if ents:
            extra.append("in the graph: " + "; ".join(f"{e['name']} ({e['type']})" for e in ents[:25])
                         + (f" … +{len(ents) - 25}" if len(ents) > 25 else ""))
        self.query_one("#news-preview", Static).update(Text(head + "\n" + "\n".join(extra) + "\n\n" + body))

    async def _set_read(self, it: dict, read: bool) -> None:
        if it["read"] == read:
            return
        await rss.mark(self.dixie.repo, [it["id"]], read=read)
        it["read"] = read
        self._update_row(it)
        f = next((f for f in self.feeds if f["id"] == it["feed_id"]), None)
        if f:
            f["unread"] += -1 if read else 1
        await self._fill_feeds()

    # ------------------------------------------------------------ actions
    def action_focus_filter(self) -> None:
        self.query_one("#news-filter").focus()

    @work(exclusive=True, group="news-refresh")
    async def action_refresh_news(self) -> None:
        if not self.feeds:
            self.notify("no feeds yet: press a to add one", severity="warning")
            return
        self.notify(f"checking {len(self.feeds)} feed(s)…")
        res = await rss.refresh(self.dixie.repo, self.dixie.rag)
        self.notify(rss.describe_refresh(res), severity="warning" if res["errors"] else "information", timeout=8)
        await self.reload()

    def action_add_feed(self) -> None:
        def done(value: str | None) -> None:
            if value and value.strip():
                self._subscribe(value.strip())
        self.app.push_screen(TextPrompt("Feed URL, or a site that has one (add a folder after a space: "
                                        "'https://… osint')"), done)

    @work(group="news-add")
    async def _subscribe(self, value: str) -> None:
        url, _, folder = value.partition(" ")
        if not url.startswith(("http://", "https://")):
            url = "https://" + url
        self.notify(f"looking for a feed at {url}…")
        try:
            f = await rss.subscribe(self.dixie.repo, url, folder.strip())
        except Exception as exc:
            self.notify(f"{type(exc).__name__}: {exc}", severity="error", timeout=8)
            return
        self.notify(f"subscribed to {f['title']}: {f['new']} item(s)")
        self.view = ("feed", f["id"])
        await self.reload()

    async def action_toggle_unread(self) -> None:
        self.unread_only = not self.unread_only
        await self._fill_items()

    async def action_toggle_relevant(self) -> None:
        self.relevant_only = not self.relevant_only
        await self._fill_items()

    def action_watch(self) -> None:
        def done(value: str | None) -> None:
            if value and value.strip():
                self._add_watch(value.strip())
        self.app.push_screen(TextPrompt("Watch a word, phrase or name (e.g. Grusch, AARO, UAP Disclosure Act). "
                                        "Matching items appear under Watchlist; new ones are announced in chat."), done)

    @work(group="news-add")
    async def _add_watch(self, term: str) -> None:
        w = await news_intel.add_watch(self.dixie.repo, term)
        ws = {x["id"]: x for x in await news_intel.list_watch(self.dixie.repo)}
        hits = ws.get(w["id"], {}).get("hits", 0)
        self.notify(f"watching '{term}'" + (f" (graph entity {w['entity_id']})" if w.get("entity_id") else "")
                    + f": {hits} item(s) already match")
        self.view = ("watch",)
        await self.reload()

    async def action_toggle_read(self) -> None:
        if it := self._selected():
            await self._set_read(it, not it["read"])

    async def action_star(self) -> None:
        if it := self._selected():
            it["starred"] = not it["starred"]
            await rss.mark(self.dixie.repo, [it["id"]], starred=it["starred"])
            self._update_row(it)

    async def action_all_read(self) -> None:
        kind = self.view[0]
        n = await rss.mark_all_read(self.dixie.repo, feed_id=self.view[1] if kind == "feed" else None,
                                    folder=self.view[1] if kind == "folder" else None)
        self.notify(f"{n} item(s) marked read")
        await self.reload()

    async def _save(self, it: dict) -> int | None:
        if it["document_id"]:
            return it["document_id"]
        self.notify(f"fetching {it['link'] or 'the article'}…")
        try:
            doc_id = await rss.save_item(self.dixie.repo, self.dixie.rag, it["id"])
        except Exception as exc:
            self.notify(f"could not save: {type(exc).__name__}: {exc}", severity="error", timeout=8)
            return None
        it["document_id"], it["read"] = doc_id, True
        self._update_row(it)
        if self.current is it:
            self._show(it)
        return doc_id

    @work(group="news-save")
    async def action_save(self) -> None:
        if (it := self._selected()) and (doc_id := await self._save(it)):
            self.notify(f"saved as library doc {doc_id}")

    @work(group="news-save")
    async def action_ask(self) -> None:
        it = self._selected()
        if not it or not (doc_id := await self._save(it)):
            return
        got = await self.dixie.repo.get_document(doc_id)
        doc = got[0] if got else None
        quote = (it.get("summary") or it.get("content") or it["title"])[:1500]
        await self.dixie._after_reader({"action": "ask", "document_id": doc_id, "title": it["title"],
                                        "citation": doc.citation if doc else it["title"], "where": "article",
                                        "page": 1, "quote": quote, "note": "", "url": it.get("link")})

    @work(group="news-save")
    async def action_read(self) -> None:
        if (it := self._selected()) and (doc_id := await self._save(it)):
            self.dixie.open_reader(doc_id)

    def action_browser(self) -> None:
        it = self._selected()
        if it and it.get("link"):
            try:
                webbrowser.open(it["link"])
            except Exception:
                pass
            self.app.copy_to_clipboard(it["link"])
            self.notify("opened in the browser (link copied too)")

    def action_copy_link(self) -> None:
        it = self._selected()
        if it and it.get("link"):
            self.app.copy_to_clipboard(it["link"])
            self.notify("link copied")

    def _view_feed(self) -> dict | None:
        if self.view[0] == "feed":
            return next((f for f in self.feeds if f["id"] == self.view[1]), None)
        it = self._selected()
        return next((f for f in self.feeds if it and f["id"] == it["feed_id"]), None)

    def action_edit_feed(self) -> None:
        f = self._view_feed()
        if not f:
            return

        def done(value: str | None) -> None:
            if value is not None:
                self._edit(f, value)
        self.app.push_screen(TextPrompt(
            f"{f['title']}: title | folder | minutes between checks | collection to auto-save into (blank: none)",
            f"{f['title']} | {f['folder']} | {f['every_minutes']} | {f.get('auto_collection') or ''}"), done)

    @work(group="news-add")
    async def _edit(self, f: dict, value: str) -> None:
        parts = [p.strip() for p in value.split("|")] + ["", "", "", ""]
        try:
            minutes = int(parts[2]) if parts[2] else f["every_minutes"]
        except ValueError:
            self.notify("minutes must be a number", severity="error")
            return
        await rss.update_feed(self.dixie.repo, f["id"], title=parts[0] or f["title"], folder=parts[1],
                              every_minutes=max(5, minutes), auto_collection=parts[3] or None)
        await self.reload()

    def action_remove_feed(self) -> None:
        f = self._view_feed()
        if not f:
            return

        def done(ok: bool | None) -> None:
            if ok:
                self._remove(f)
        self.app.push_screen(ConfirmScreen(f"Unsubscribe from {f['title']}? Its {f['items']} item(s) go too; "
                                           "articles saved to the library stay."), done)

    @work(group="news-add")
    async def _remove(self, f: dict) -> None:
        await rss.unsubscribe(self.dixie.repo, f["id"])
        self.view = ("unread",)
        self.notify(f"unsubscribed from {f['title']}")
        await self.reload()
