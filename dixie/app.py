"""The Dixie Flatline: Textual application shell."""
from __future__ import annotations

from textual.app import App, ComposeResult
from textual.binding import Binding
from textual.containers import Horizontal
from textual.widgets import Footer, Header, TabbedContent, TabPane

from .config import settings
from .db import Database
from .models import Agent, Conversation
from .profile import Profile, ensure_database, load_plugins
from .widgets.forms import ApproveScreen
from .rag import RAG
from .repo import Repo
from .widgets.agents import AgentsPane
from .widgets.chat import ChatPane
from .widgets.kanban import KanbanBoard
from .widgets.knowledge import KnowledgePane
from .widgets.modelpicker import ModelsPane
from .widgets.toolspane import ToolsPane
from .widgets.usagepane import UsagePane
from .widgets.graphpane import GraphPane
from .widgets.sightingspane import SightingsPane
from .widgets.newspane import NewsPane
from . import tools as toolkit
from . import usage


TAB_LABELS = {"models": "Models", "knowledge": "Library", "tools": "Tools", "graph": "Graph",
              "sightings": "Sightings", "usage": "Usage", "board": "Board", "agents": "Agents", "news": "News"}
STOCK_TABS = ("models", "knowledge", "tools", "graph", "sightings", "usage", "board", "agents", "news")


def tab_order(profile: Profile) -> list[str]:
    """The profile's tabs first, in its order, then the rest in stock order."""
    first = [t for t in profile.tabs if t in TAB_LABELS]
    return first + [t for t in STOCK_TABS if t not in first]


class DixieApp(App):
    TITLE = "DIXIE FLATLINE"
    SUB_TITLE = "ROM construct · booting"
    CSS_PATH = "dixie.tcss"
    BINDINGS = [
        Binding("f1", "focus_chat", "Chat"),
        Binding("f4", "show_tab('models')", "Models"),
        Binding("f5", "show_tab('knowledge')", "Library"),
        Binding("f6", "show_tab('tools')", "Tools"),
        Binding("f8", "show_tab('graph')", "Graph"),
        Binding("f9", "show_tab('sightings')", "Sightings"),
        Binding("f7", "show_tab('usage')", "Usage"),
        Binding("f2", "show_tab('board')", "Board"),
        Binding("f3", "show_tab('agents')", "Agents"),
        Binding("f10", "show_tab('news')", "News"),
        Binding("ctrl+b", "toggle_split", "Split view"),
        Binding("ctrl+q", "quit", "Quit", priority=True),
    ]

    @classmethod
    def for_profile(cls, profile: Profile, **kw) -> "DixieApp":
        """An app whose F2–F9 keys follow the profile's tab order (stock keys when the profile sets none)."""
        if not profile.tabs:
            return cls(profile=profile, **kw)
        hidden = set(profile.hidden_tabs)
        order = [t for t in tab_order(profile) if t not in hidden] + [t for t in tab_order(profile) if t in hidden]
        binds = [Binding(f"f{i}", f"show_tab('{t}')", TAB_LABELS[t], show=t not in hidden)
                 for i, t in zip(range(2, 13), order)]
        sub = type(cls.__name__, (cls,), {"BINDINGS": binds, "__module__": cls.__module__})
        # Keep the footer in key order: the replaced F-keys would otherwise keep their stock positions.
        from textual.binding import BindingsMap
        keys = sub._merged_bindings.key_to_bindings
        fkeys = [f"f{i}" for i in range(1, 13) if f"f{i}" in keys]
        ordered: dict = {}
        for k, v in keys.items():
            if k == "f1":
                ordered.update((f, keys[f]) for f in fkeys)
            elif k not in fkeys:
                ordered[k] = v
        sub._merged_bindings = BindingsMap.from_keys(ordered)
        return sub(profile=profile, **kw)

    def __init__(self, dsn: str | None = None, profile: Profile | None = None) -> None:
        self.profile = profile or Profile()
        if self.profile.css:
            self.CSS_PATH = [type(self).CSS_PATH, str(self.profile.css)]
        super().__init__()
        self.TITLE = self.profile.title
        self.loaded_plugins = load_plugins(self.profile.plugin_dirs)
        self.settings = settings
        self.db = Database(dsn or (self.profile.dsn if self.profile.database else None))
        self.repo = Repo(self.db)
        self.default_model: str = settings.dixie_default_model
        self.current_agent: Agent | None = None
        self.rag_enabled: bool = True
        self.conversation: Conversation = Conversation(id=0, title="console")
        self.workspace = self.profile.workspace_path if self.profile.workspace else settings.workspace_path
        self.rag = RAG(self.repo, self.workspace)
        self.import_stop = False      # set by /import stop
        self.approval_mode: str = settings.dixie_tool_approval
        self.scope: str | None = None
        self.session_tokens = 0
        self.session_cost = 0.0
        self.autocheck = True
        self.uploads = None          # UploadServer while /upload is on
        self.web = None              # WebUI while /web is on

    # ------------------------------------------------------------ lifecycle
    async def on_load(self) -> None:
        """Connect to Postgres before the UI composes so panes can read state in on_mount."""
        if self.profile.database and self.db.dsn == self.profile.dsn:
            await ensure_database(self.profile)
        await self.db.connect()
        await self.repo.seed_defaults(self.profile.agents or None, self.profile.aliases or None,
                                      self.profile.name, self.profile.default_agent)
        base_model = self.profile.default_model or settings.dixie_default_model
        self.default_model = await self.repo.get_setting("default_model", base_model) or base_model
        agent_name = await self.repo.get_setting(self.profile.setting_key("current_agent"),
                                                 self.profile.default_agent)
        agents = await self.repo.list_agents()
        self.current_agent = next((a for a in agents if a.name == agent_name), agents[0] if agents else None)
        self.conversation = await self.repo.get_or_create_conversation(self.profile.conversation)
        self.approval_mode = await self.repo.get_setting("approval_mode", self.approval_mode) or "ask"
        self.scope = await self.repo.get_setting("scope") or None
        self.autocheck = (await self.repo.get_setting("autocheck", "on")) != "off"
        self.split = (await self.repo.get_setting("layout", "single")) == "split"
        try:
            import json as _json
            saved = _json.loads(await self.repo.get_setting("library_scope", "[]") or "[]")
            known = {c.id: c.name for c in await self.repo.list_collections()}
            self.rag.scope = [i for i in saved if i in known]
            self.scope_names = [known[i] for i in self.rag.scope]
        except (ValueError, TypeError):
            self.rag.scope, self.scope_names = [], []
        toolkit.OVERRIDES.clear()
        toolkit.OVERRIDES.update(await self.repo.get_tool_settings())
        await self.reload_prices()
        usage.SINK = self._record_usage
        from .mcp_client import MCPManager
        self.mcp = MCPManager(on_change=self._mcp_changed, on_oauth=self._mcp_oauth)

    def compose(self) -> ComposeResult:
        yield Header(show_clock=True)
        with Horizontal(id="main"):
            yield ChatPane(id="chat")
            panes = {"models": ModelsPane, "knowledge": KnowledgePane, "tools": ToolsPane, "graph": GraphPane,
                     "sightings": SightingsPane, "usage": UsagePane, "board": KanbanBoard, "agents": AgentsPane,
                     "news": NewsPane}
            with TabbedContent(id="side", initial=tab_order(self.profile)[0]):
                for tab in tab_order(self.profile):
                    with TabPane(TAB_LABELS[tab], id=tab):
                        yield panes[tab]()
        yield Footer()

    async def _mcp_changed(self) -> None:
        if self.query(ToolsPane):
            pane = self.query_one(ToolsPane)
            await pane.refresh_mcp()
            await pane.refresh_tools()

    async def _mcp_oauth(self, state) -> None:
        from .widgets.forms import OAuthScreen
        self.notify(f"MCP {state.name} needs a login", severity="warning")
        self.push_screen(OAuthScreen(self.mcp, state))

    def on_mount(self) -> None:
        self.run_worker(self.mcp.start_all(), exit_on_error=False)
        self.set_interval(600, self._feeds_due)              # scheduled feed checks while the app runs
        self.set_timer(90, self._feeds_due)
        self.set_interval(300, self._news_tick)               # news feeds: each has its own interval
        self.set_timer(20, self._news_tick)
        self.set_interval(3600, self._backup_tick)            # a graph backup once a day while the app runs
        self.set_timer(120, self._backup_tick)
        self.title = self.profile.title
        if self.profile.theme:
            self.theme = self.profile.theme
        tabs = self.query_one(TabbedContent)
        for t in self.profile.hidden_tabs:
            if t in TAB_LABELS:
                tabs.hide_tab(t)
        self.apply_layout("split" if getattr(self, "split", False) else "chat")
        self._update_subtitle()

    def _feeds_due(self) -> None:
        self.run_worker(self._check_feeds_due(), group="feeds", exclusive=True, exit_on_error=False)

    async def _check_feeds_due(self) -> None:
        """Check feeds that are due; say something in the chat only when files arrived or a check failed."""
        from . import feeds
        if (await self.repo.get_setting("feeds_schedule", "on")) == "off":
            return
        lines: list[str] = []

        async def keep(msg: str) -> None:
            lines.append(msg)
        try:
            res = await feeds.check(self.repo, self.rag, self.workspace, only_due=True, progress=keep)
        except Exception as exc:
            res, lines = [], [f"feed check failed: {type(exc).__name__}: {exc}"]
        news = [r for r in res if r.get("new") or r.get("error")]
        if news or (lines and not res and "failed" in " ".join(lines)):
            text = "\n".join(f"- **{r['feed']}**: {r.get('report') or r.get('error')}" for r in news) or lines[-1]
            chat = self.query_one(ChatPane)
            await chat.system(f"**Scheduled feed check**\n\n{text}")
            self.post_message(ChatPane.StateChanged("documents"))

    def _news_tick(self) -> None:
        self.run_worker(self._news_due(), group="news-due", exclusive=True, exit_on_error=False)

    async def _news_due(self) -> None:
        """Refresh news feeds that are due; quiet unless items were saved or feeds failed."""
        from . import rss
        if (await self.repo.get_setting("news_schedule", "on")) == "off":
            return
        try:
            res = await rss.refresh(self.repo, self.rag, only_due=True)
        except Exception as exc:
            self.notify(f"news refresh failed: {type(exc).__name__}: {exc}", severity="warning")
            return
        if res.get("new"):
            if self.query(NewsPane):
                await self.query_one(NewsPane).reload()
            self.notify(rss.describe_refresh(res), timeout=6)
        sg = res.get("sightings") or {}
        if sg.get("rows"):
            from .news_sightings import describe as describe_sightings
            await self.query_one(ChatPane).system(
                f"**{sg['rows']} new sighting(s) from the news**\n\n{describe_sightings(sg)}\n\n"
                f"They're in the \"News reports\" collection (Sightings tab, atlas, Trends).")
        if res.get("hits"):
            from .news_intel import describe_hits
            await self.query_one(ChatPane).system(
                f"**Watchlist: {len(res['hits'])} new news match(es)**\n\n{describe_hits(res['hits'])}\n\n"
                f"Read them under Watchlist in the News tab, or ask about an item by its number.")

    def _backup_tick(self) -> None:
        self.run_worker(self._backup_due(), group="backup-due", exclusive=True, exit_on_error=False)

    async def _backup_due(self) -> None:
        """Take a graph backup if the newest scheduled one is over a day old (cron may also take them)."""
        import time
        from . import backup
        if (await self.repo.get_setting("backup_schedule", "on")) == "off":
            return
        files = backup.list_backups(self.workspace)
        if files and time.time() - max(f.stat().st_mtime for f in files) < 86400:
            return
        try:
            r = await backup.scheduled_backup(self.repo, self.workspace)
        except Exception as exc:
            self.notify(f"graph backup failed: {type(exc).__name__}: {exc}", severity="warning")
            return
        self.notify(f"graph backed up ({r['rows']} rows)", timeout=4)

    async def on_unmount(self) -> None:
        usage.SINK = None
        self.stop_upload()
        self.stop_web()
        if getattr(self, "mcp", None):
            await self.mcp.stop_all()
        await self.db.close()

    def _update_subtitle(self) -> None:
        agent = self.current_agent.name if self.current_agent else "-"
        prefix = f"{self.profile.subtitle} · " if self.profile.subtitle else ""
        self.sub_title = f"{prefix}agent {agent} · {self.default_model}"

    async def set_library_scope(self, collection_ids: list[int]) -> None:
        """Limit searches (chat retrieval, agents' search_knowledge, research) to these collections; [] = all."""
        import json as _json
        self.rag.scope = list(dict.fromkeys(collection_ids))
        await self.repo.set_setting("library_scope", _json.dumps(self.rag.scope))
        self.scope_names = [c.name for c in await self.repo.list_collections() if c.id in self.rag.scope]
        self.query_one(ChatPane).refresh_status()

    # --------------------------------------------------------- shared state
    async def set_default_model(self, model: str) -> None:
        self.default_model = model
        await self.repo.set_setting("default_model", model)
        self._update_subtitle()
        self.query_one(ChatPane).refresh_status()
        self.query_one(ModelsPane).refresh_model()
        await self.query_one(AgentsPane).refresh_agents()

    async def set_current_agent(self, agent: Agent | None) -> None:
        self.current_agent = agent
        if agent:
            await self.repo.set_setting(self.profile.setting_key("current_agent"), agent.name)
        self._update_subtitle()
        self.query_one(ChatPane).refresh_status()
        if self.query(ToolsPane):
            await self.query_one(ToolsPane).refresh_tools()

    async def _record_usage(self, rec) -> None:
        await self.repo.record_usage(rec)
        self.session_tokens += rec.prompt_tokens + rec.completion_tokens
        if rec.cost_usd:
            self.session_cost += rec.cost_usd
        try:
            self.query_one(ChatPane).refresh_status()
        except Exception:
            pass

    async def reload_prices(self) -> None:
        usage.PRICES.clear()
        for a in await self.repo.list_aliases():
            if a.price_in is not None or a.price_out is not None:
                usage.PRICES[a.model] = (a.price_in or 0.0, a.price_out or 0.0)

    async def reload_tool_settings(self) -> None:
        toolkit.OVERRIDES.clear()
        toolkit.OVERRIDES.update(await self.repo.get_tool_settings())

    # ------------------------------------------------------------ uploads
    def start_upload(self, lan: bool = False, port: int | None = None) -> str:
        """Start the browser upload page; returns its URL (with token). Restarts if already running."""
        import asyncio
        import os
        from .upload import UploadServer
        self.stop_upload()
        loop = asyncio.get_running_loop()
        pane = self.query_one(KnowledgePane)

        def received(paths, tags, collection=None) -> None:      # called in the server thread
            asyncio.run_coroutine_threadsafe(pane.import_files([(p, tags, collection) for p in paths]), loop)
        server = UploadServer(pane.inbox, received, host="0.0.0.0" if lan else "127.0.0.1",
                              port=port or int(os.environ.get("DIXIE_UPLOAD_PORT", "8765")),
                              collections=[c.name for c in pane.collections])
        server.start()
        self.uploads = server
        return server.url

    async def start_web(self, lan: bool = False, port: int | None = None, renew: bool = False) -> str:
        """Start the analysis web UI; returns its index URL (with token). Restarts if already running."""
        import os
        from .webui import DEFAULT_PORT, WebUI, web_token
        self.stop_web()
        token = await web_token(self.repo, renew)
        server = WebUI(self.db.dsn, token, host="0.0.0.0" if lan else "127.0.0.1",
                       port=port or int(os.environ.get("DIXIE_WEB_PORT", DEFAULT_PORT)),
                       title=self.profile.title.title(), profile=self.profile)
        if not renew and server.port_in_use() and server.is_ours_running():
            # already served by `invisible-college web` in another terminal: use that one
            if server.lan_reachable():
                server.host = "0.0.0.0"
            server.external = True
            self.web = server
            return server.url()
        server.start()
        self.web = server
        return server.url()

    def stop_web(self) -> bool:
        if self.web and getattr(self.web, "external", False):
            self.web = None          # served by another process: just forget it
            return True
        if self.web:
            self.web.stop()
            self.web = None
            return True
        return False

    def stop_upload(self) -> bool:
        if self.uploads:
            self.uploads.stop()
            self.uploads = None
            return True
        return False

    async def refresh_knowledge(self) -> None:
        await self.query_one(KnowledgePane).refresh_docs()

    async def set_approval_mode(self, mode: str) -> None:
        self.approval_mode = mode
        await self.repo.set_setting("approval_mode", mode)
        self.query_one(ChatPane).refresh_status()

    async def set_scope(self, scope: str | None) -> None:
        self.scope = scope
        await self.repo.set_setting("scope", scope or "")
        self.query_one(ChatPane).refresh_status()

    async def approve(self, agent: Agent, tool_name: str, args: dict) -> bool:
        """Approval gate for risky tools. Must be called from a worker (push_screen_wait)."""
        if self.approval_mode == "auto":
            return True
        answer = await self.push_screen_wait(ApproveScreen(agent, tool_name, args))
        if answer == "always":
            await self.set_approval_mode("auto")
            self.notify("approvals set to auto for this and future sessions; /approve ask to undo",
                        severity="warning")
        return answer in {"allow", "always"}

    # ------------------------------------------------------------- actions
    # Layout: one pane at a time by default (chat for an investigation, a tab at full width when exploring);
    # ctrl+b shows both side by side and is remembered.
    def apply_layout(self, mode: str) -> None:
        if not self.screen.query("#main"):
            return
        main = self.query_one("#main")
        main.set_class(mode == "chat", "-chat-only")
        main.set_class(mode == "side", "-side-only")
        self.layout_mode = mode

    def action_toggle_split(self) -> None:
        self.split = not getattr(self, "split", False)
        self.run_worker(self.repo.set_setting("layout", "split" if self.split else "single"))
        if self.split:
            self.apply_layout("split")
        else:
            side_focused = self.focused is not None and any(a.id == "side" for a in self.focused.ancestors)
            self.apply_layout("side" if side_focused else "chat")
        self.notify("split view: chat and tabs side by side" if self.split else
                    "single view: F1 chat, F2–F9 a tab at full width (ctrl+b for both)")

    def action_focus_chat(self) -> None:
        if not getattr(self, "split", False):
            self.apply_layout("chat")
        if self.screen.query("#chat-input"):
            self.query_one("#chat-input").focus()

    def open_reader(self, document_id: int, page: int | None = None, annotation_id: int | None = None,
                    select_range: tuple[int, int] | None = None) -> None:
        from .widgets.reader import ReaderScreen

        def done(result: dict | None) -> None:
            self.run_worker(self._after_reader(result))

        self.push_screen(ReaderScreen(document_id, page, annotation_id, select_range), done)

    async def _after_reader(self, result: dict | None) -> None:
        await self.query_one(KnowledgePane).refresh_docs()
        if not result:
            return
        chat = self.query_one(ChatPane)
        if not getattr(self, "split", False):
            self.apply_layout("chat")      # a passage sent to chat: show the chat
        chat.attach_passage(result)
        if result.get("action") == "explain":
            chat.send("Explain this passage: what it claims, the context it sits in, and how it connects to what "
                      "else we have in the library. Cite page numbers.")
        else:
            self.query_one("#chat-input").focus()

    def action_show_tab(self, tab: str) -> None:
        if not self.screen.query(TabbedContent):
            return   # a full-screen view (the reader) is open
        if not getattr(self, "split", False):
            self.apply_layout("side")
        tabs = self.query_one(TabbedContent)
        if tab in self.profile.hidden_tabs:
            tabs.show_tab(tab)          # a hidden tab asked for by key: show it from now on
        tabs.active = tab
        if tab == "usage":
            self.run_worker(self.query_one(UsagePane).refresh_usage())
        elif tab == "graph":
            self.run_worker(self.query_one(GraphPane).refresh_graph())
        elif tab == "sightings":
            self.run_worker(self.query_one(SightingsPane).refresh_sightings())
        elif tab == "news":
            self.query_one(NewsPane).refresh_news_list()
        pane = tabs.get_pane(tab)
        focusable = pane.query("ListView, DataTable, Input")
        if focusable:
            focusable.first().focus()

    # ------------------------------------------------- cross-pane messages
    async def on_chat_pane_state_changed(self, event: ChatPane.StateChanged) -> None:
        if event.what == "tasks":
            await self.query_one(KanbanBoard).refresh_board()
        elif event.what == "documents":
            await self.query_one(KnowledgePane).refresh_docs()
        elif event.what == "aliases":
            await self.query_one(ModelsPane).refresh_aliases()
        elif event.what == "integrations":
            await self.query_one(ToolsPane).refresh_integrations()

    async def on_kanban_board_tasks_changed(self, event: KanbanBoard.TasksChanged) -> None:
        await self.query_one(AgentsPane).refresh_agents()

    async def on_kanban_board_task_event(self, event: KanbanBoard.TaskEvent) -> None:
        await self.query_one(ChatPane).system(event.text, error=event.error)

    async def on_agents_pane_agents_changed(self, event: AgentsPane.AgentsChanged) -> None:
        await self.query_one(KanbanBoard).refresh_board()
        await self.query_one(ToolsPane).refresh_tools()
        self.query_one(ChatPane).refresh_status()
