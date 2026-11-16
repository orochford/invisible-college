"""Chat pane: conversation log, input, slash commands, streaming replies."""
from __future__ import annotations

import shlex
from typing import TYPE_CHECKING

from textual import work
from textual.actions import SkipAction
from textual.app import ComposeResult
from textual.binding import Binding
from textual.containers import Horizontal, Vertical, VerticalScroll
from textual.message import Message as TMessage
from textual.widgets import Input, Markdown, Static

from ..models import TaskStatus
from .. import llm
from ..agent_loop import Final, ReasoningDelta, TextDelta, ToolCall, ToolResult, run_agent
from ..runner import build_messages, model_name, resolve_model
from ..tools import REGISTRY, ToolContext

if TYPE_CHECKING:
    from ..app import DixieApp

HELP = r"""
**Slash commands**

| command | effect |
|---|---|
| `/agent <name>` | talk to a different agent (`/agents` lists them) |
| `/model <alias-or-litellm-string>` | set and save the default model (`/model offline` = local Qwen3.5-4B, `/model big` = hosted GLM) |
| `/aliases` | list model aliases (small, big, decider, jev, …) |
| `/alias <name> <model> [api_base\|env:VAR] [--json] [:: description]` | add or change an alias (`--json` = constrained-JSON tools for small local models) |
| `/ask <alias> <prompt>` | one-shot prompt to another model, no tools |
| `/price <alias> <in> <out>` | USD per 1M tokens for an alias, for cost estimates in the Usage tab |
| `/tools` | tools the current agent can use, workspace and approval mode (manage them in the Tools tab, F6) |
| `/mcp` · `/mcp add <name> <url\|command> [--oauth]` | MCP servers: list, add (remote or local) |
| `/mcp connect\|login\|logout\|remove\|tools <name>` · `/mcp grant <name> [agent]` | manage a server, give an agent its tools |
| `/keys` | API key names in the secrets file (values masked) |
| `/key NAME` · `/key NAME delete` | set an API key through a masked prompt, or remove it |
| `/integrations` | registered external APIs |
| `/integrate <template>` | install an API from a template, e.g. `/integrate brightdata` |
| `/approve ask\|auto` | ask before shell/python/write tools, or run them without asking |
| `/scope <targets…>` | set the authorised engagement scope (`/scope clear` to remove) |
| `/rag on\\|off` | toggle knowledge-base retrieval for chat |
| `/task <title> [:: description]` | drop a task on the board, assigned to the current agent |
| `/ingest <path or URL …> [#tag …]` | import files, folders or URLs (quoted or dragged-in paths work) |
| `/upload` · `/upload lan` · `/upload stop` | browser page to drop files from your own computer (over SSH) |
| `/collections` · `/collection <name> [info]` | datasets: list them, or one in detail |
| `/collection new <name> [--kind books] [--description …] [--source URL]` | create a collection |
| `/collection <name> rename\|kind\|describe\|source\|set k=v…\|use\|retry\|graph\|enrich\|export\|delete` | manage one (`delete --with-docs` also deletes its documents) |
| `/use <collection …>` · `/use all` | limit chat retrieval, agents and research to these collections |
| `/import <folder> [--collection NAME] [--graph] [#tag]` | bulk import a drop: PDFs (OCR for scans), images, video, audio, Office; `/import stop` |
| `/fetch <release page URL> [--collection NAME] [--import] [--graph]` | download the files a page links to (then import them) |
| `/books <index URL or folder> [--section] [--collection NAME]` | HTML books (index + chapter pages) as one document each |
| `/research <topic> [--depth quick\|standard\|deep] [--library-only] [#tag]` | cited research report, saved to the library and reports/ |
| `/sightings` · `/sightings -c <collection>` · `/sightings --stats decade\|country\|sensor\|outcome… [-c …]` · `/sightings --export FILE.csv` | the sightings table: extract it, count it, export it |
| `/sightings --reprocess 12,40\|unlocated\|doc:N [--reread]` | redo wrong sightings: their page and the pages either side are extracted again (`--reread` first re-reads the page image with the vision model). `R` in the Sightings tab does one |
| `/graph-clean` · `/graph-clean --apply` | delete junk graph entities and merge duplicates (dry run first; backup on apply) |
| `/search <query> [#tag …]` | show the top chunks the retriever would use, optionally tag-filtered |
| `/inbox` · `/inbox import` | files waiting in the workspace inbox · import them (subfolders become tags) |
| `/read <doc id or title> [page]` | open a document in the reader (or enter on it in the Library tab) |
| `/docs [#tag]` | list knowledge-base documents |
| `/check` · `/check <url>` | verify the last reply's cited links against their pages · check one page |
| `/autocheck on\|off` | check every reply that cites links, automatically (no model calls) |
| `/steps <n>` | how many tool steps an answer may take (default 30); when an answer runs out, send 1 to continue |
| `/suggest on\|off` · `/suggest model <alias>` | ranked reply suggestions under the input: `alt+1`–`alt+3` send one, `tab` puts one in the input to edit |
| `/web` · `/web lan` · `/web stop` · `/web newtoken` | the analysis web UI (the atlas: sightings on a map and timeline) in your browser |
| `/watch` · `/watch check [name]` · `/watch add <name> <page URL> -c <collection> [--every 24] [--baseline]` · `/watch enable\|disable\|remove <name>` | feeds: source pages checked for new files, now or on a schedule; new files are imported and processed |
| `/news` · `/news add <feed or site URL> [--folder F] [--every MIN] [--auto <collection>]` · `/news refresh` · `/news items [--unread] [--search words]` · `/news save <item> [-c <collection>]` · `/news import-opml <file>` | RSS/Atom reader; read items in the News tab |
| `/process -c <collection>` | graph, sightings, places, sky checks and events for its documents that haven't had them (after an import or upload) |
| `/export` · `/export --chat` | export the library: a full dump, one CSV per table and one SQLite file, in the workspace's exports folder |
| `/tags` | list tags with document counts |
| `/clear` | wipe this conversation |
| `/help` | this |

**Keys:** `F1` chat · `F2`–`F9` tabs (see the footer) · `ctrl+b` split view · `alt+1`–`alt+3` send a suggested reply · `tab` edit one · `ctrl+q` quit
"""


def app_profile_welcome(pane) -> str:
    p = pane.app.profile
    plugins = getattr(pane.app, "loaded_plugins", [])
    return p.welcome + (f"\n\n_plugins: {', '.join(plugins)}_" if plugins else "")


def short_model(model: str | None) -> str:
    """'huggingface/zai-org/GLM-5.3' -> 'GLM-5.3'."""
    return (model or "").rstrip("/").rsplit("/", 1)[-1]


def header(role: str, who: str = "", model: str = "", when=None, extra: str = "") -> str:
    """The line above a message: who wrote it, with which model, when."""
    from datetime import datetime
    t = when.astimezone().strftime("%H:%M") if isinstance(when, datetime) else (when or "")
    if role == "user":
        parts = ["[b]You[/b]"]
    else:
        parts = [f"[b]{_esc(who or 'Assistant')}[/b]"] + ([_esc(short_model(model))] if model else [])
    parts += [_esc(x) for x in (extra, t) if x]
    return " · ".join(parts)


class ChatBubble(Vertical):
    def __init__(self, role: str, text: str, meta: str = "") -> None:
        super().__init__(classes=f"msg msg-{role}")
        self._text = text
        self._meta = meta

    def compose(self) -> ComposeResult:
        meta = Static(self._meta, classes="msg-meta")
        meta.display = bool(self._meta)
        yield meta
        yield Markdown(self._text, id="body")

    async def set_text(self, text: str) -> None:
        self._text = text
        await self.query_one("#body", Markdown).update(text)

    def set_meta(self, meta: str) -> None:
        """Give a bubble its header (agent and model) after the fact: the turn's last text is its answer."""
        self._meta = meta
        if self.is_mounted:
            m = self.query_one(".msg-meta", Static)
            m.update(meta)
            m.display = bool(meta)

    def mark_step(self, step: bool = True) -> None:
        """A remark between tool steps: compact, no header."""
        self.set_class(step, "msg-step")
        if step:
            self.set_meta("")


class ActivityBlock(Vertical, can_focus=True):
    """One run of model work between two pieces of chat text: its reasoning and its tool steps.

    Live while the model works (a header with elapsed time and the current step, the reasoning streaming in,
    one line per tool call); folded to a one-line summary when the next text arrives. Click or enter
    toggles the full view: all reasoning and each step with the start of its result.
    """
    BINDINGS = [Binding("enter", "toggle", "Show steps", show=False), Binding("space", "toggle", show=False)]

    def __init__(self, live: bool = True, sticky: bool = False) -> None:
        super().__init__(classes="activity" + (" sticky" if sticky else ""))
        self.sticky = sticky           # in the side panel: always shown in full, never folded
        import time
        self.started = time.monotonic()
        self.ended: float | None = None if live else self.started
        self.reasoning: list[str] = []
        self.steps: list[dict] = []          # {label, ok, first, preview}
        self.expanded = live or sticky
        self.think_open = False        # in the side panel: reasoning folded to its last lines until opened
        self._dirty = False

    def compose(self) -> ComposeResult:
        yield Static("", classes="act-head")
        yield Static("", classes="act-think")
        yield Static("", classes="act-steps")

    def on_mount(self) -> None:
        self._timer = self.set_interval(0.5, self._tick)
        self.render_all()

    def on_resize(self) -> None:
        if self.sticky:
            self.render_all()

    @property
    def live(self) -> bool:
        return self.ended is None

    @property
    def empty(self) -> bool:
        return not self.reasoning and not self.steps

    def _tick(self) -> None:
        if self.live or self._dirty:
            self._dirty = False
            self.render_all()
        if not self.live:
            self._timer.stop()

    def add_reasoning(self, text: str) -> None:
        self.reasoning.append(text)
        self._dirty = True

    def add_call(self, label: str) -> None:
        self.steps.append({"label": label, "ok": None, "first": "", "preview": ""})
        self.render_all()

    def add_result(self, ok: bool, output: str) -> None:
        out = output.strip()
        step = next((s for s in reversed(self.steps) if s["ok"] is None), None)
        if step is None:
            step = {"label": "tool", "ok": None}
            self.steps.append(step)
        step.update(ok=ok, first=(out.splitlines()[0][:140] if out else ""), preview=out[:600])
        self.render_all()

    def finish(self) -> None:
        import time
        if self.live:
            self.ended = time.monotonic()
            self.expanded = self.sticky
            self.render_all()

    def action_toggle(self) -> None:
        if self.sticky:
            self.think_open = not self.think_open
        else:
            self.expanded = not self.expanded
        self.render_all()

    def on_click(self) -> None:
        self.action_toggle()

    def _summary(self) -> str:
        secs = int((self.ended or __import__("time").monotonic()) - self.started)
        took = f"{secs // 60}m{secs % 60:02d}s" if secs >= 60 else f"{secs}s"
        bad = sum(1 for s in self.steps if s["ok"] is False)
        parts = []
        if self.steps:
            parts.append(f"{len(self.steps)} step{'s' if len(self.steps) != 1 else ''}"
                         + (f" ([red]{bad} failed[/])" if bad else ""))
        if self.reasoning:
            parts.append(f"reasoning {sum(len(r) for r in self.reasoning):,} chars")
        if self.live:
            cur = self.steps[-1] if self.steps and self.steps[-1]["ok"] is None else None
            doing = f"running [b]{_esc(cur['label'][:70])}[/b]" if cur else ("thinking" if self.reasoning or not self.steps
                                                                      else "reading results")
            return f"[b]⠿ working[/b] · {took} · " + " · ".join(parts + [doing])
        arrow = "▾" if self.expanded else "▸"
        worked = f"worked {took}" if self.ended != self.started else "worked"     # reloaded: no timing kept
        hint = ("" if not self.sticky or not (self.reasoning or self.steps) else
                "  [dim](click to fold)[/]" if self.think_open else "  [dim](click for reasoning and results)[/]")
        return f"{arrow} [b]{worked}[/b] · " + (" · ".join(parts) or "no steps") + \
            ("" if self.expanded or self.sticky else "  [dim](enter or click to show)[/]") + hint

    def render_all(self) -> None:
        """Header from markup we write; reasoning and tool output as plain styled text, never parsed as markup
        (it holds brackets, backslashes and anything else a page or a model can produce)."""
        if not self.is_mounted:
            return
        from rich.text import Text
        self.query_one(".act-head", Static).update(self._summary())
        think = "".join(self.reasoning).strip()
        show_think = bool(self.expanded and think)
        if self.sticky and not self.think_open:
            # folded: only while the model works, and only the latest few lines of it
            show_think = bool(think and self.live)
            think = ("…" + think[-320:]) if len(think) > 320 else think
        elif show_think and self.live and not self.sticky:
            think = ("…" + think[-900:]) if len(think) > 900 else think     # inline and live: the latest part
        tw = self.query_one(".act-think", Static)
        tw.update(Text(think, style="italic") if show_think else "")
        tw.display = show_think
        out = Text()
        if self.expanded:
            for s in self.steps:
                if out:
                    out.append("\n")
                if s["ok"] is None:
                    out.append("… ", style="yellow")
                else:
                    out.append("✓ " if s["ok"] else "✗ ", style="green" if s["ok"] else "red")
                folded = self.sticky and not self.think_open
                width = max(24, (self.size.width or 48) - 6)
                out.append(_fit(s["label"], width - 2) if folded else s["label"][:110])
                if folded:                                   # the first line of the result only, one line
                    body = _fit(s.get("first") or "", width - 2)
                else:
                    body = (s.get("preview") or s.get("first") or "").replace("\n", " ").strip()
                    body = body[:(400 if self.sticky else 240)]
                if body:
                    out.append("\n  " + body, style="dim")
        sw = self.query_one(".act-steps", Static)
        sw.update(out)
        sw.display = bool(out)
        if self.sticky and self.live:
            panel = self.parent
            if isinstance(panel, ActivityPanel):
                panel.follow()


class ActivityPanel(VerticalScroll):
    """The chat's right-hand panel: a running log of the model's work. Each question gets a header, and under it
    every piece of reasoning and every tool step of that turn, in order and in full. Nothing is folded or
    replaced, so earlier reasoning stays readable while the next step runs; scroll up for earlier turns."""

    INTRO = ("[b]Activity[/b]\n[dim]Tool steps for each question as they happen. The model's reasoning is folded: "
             "click a block to read it. ctrl+t hides this panel.[/]")

    def __init__(self) -> None:
        super().__init__(id="chat-activity")

    def compose(self) -> ComposeResult:
        yield Static(self.INTRO, classes="ap-intro")

    async def clear(self) -> None:
        for child in list(self.children)[1:]:
            await child.remove()

    async def add_turn(self, question: str, when: str = "") -> None:
        from rich.text import Text
        head = Text("— ", style="bold")
        head.append(question.strip().splitlines()[0][:90] if question.strip() else "(question)", style="bold")
        if when:
            head.append(f" · {when}", style="dim")
        await self.mount(Static(head, classes="ap-turn"))
        self.follow(force=True)

    def follow(self, force: bool = False) -> None:
        """Keep the newest work in view, unless the reader has scrolled up to read something earlier."""
        if force or self.max_scroll_y - self.scroll_y <= 3:
            self.scroll_end(animate=False)


def _fit(text: str, width: int) -> str:
    """One short line: URLs without their scheme, cut with an ellipsis."""
    import re
    t = re.sub(r"https?://(www\.)?", "", " ".join(text.split()))
    return t if len(t) <= width else t[:width - 1] + "…"


def _esc(text: str) -> str:
    """Escape text for Textual markup, including a trailing backslash that would escape the next tag."""
    from textual.markup import escape
    return escape(text).rstrip("\\")


def _parse_tool_note(note: str) -> tuple[str, bool, str, str]:
    """A saved tool message ('⚙ **label** — first line\n\n```\npreview\n```') back into its parts."""
    import re
    m = re.match(r"([⚙✗])\s+\*\*(.+?)\*\*\s+—\s*(.*?)(?:\n|$)", note)
    pre = re.search(r"```\n?(.*?)\n?```", note, re.S)
    if not m:
        return note[:100], True, "", ""
    return m.group(2), m.group(1) == "⚙", m.group(3), (pre.group(1) if pre else "")


SUGGEST_MODEL = "huggingface/baseten/zai-org/GLM-5.3-Flash"   # same GLM as `small`, on the fast provider


class ChatPane(Vertical):
    BINDINGS = [
        Binding("alt+1", "send_suggestion(0)", "Send suggestion 1", show=False),
        Binding("alt+2", "send_suggestion(1)", "Send suggestion 2", show=False),
        Binding("alt+3", "send_suggestion(2)", "Send suggestion 3", show=False),
        Binding("tab", "insert_suggestion", "Edit a suggestion", show=False),
        Binding("ctrl+t", "toggle_activity", "Activity panel"),
    ]
    suggestions: list[str] = []
    _suggest_i = -1

    class StateChanged(TMessage):
        """Posted when the chat changed something other panes care about (tasks, docs, model)."""

        def __init__(self, what: str) -> None:
            super().__init__()
            self.what = what

    def compose(self) -> ComposeResult:
        profile = self.app.profile  # type: ignore[attr-defined]
        self.border_title = profile.console_title
        with Horizontal(id="chat-body"):
            with Vertical(id="chat-main"):
                yield VerticalScroll(id="chat-log")
                yield Static("", id="chat-status")
                yield Static("", id="chat-suggest")
                yield Input(placeholder=profile.placeholder, id="chat-input")
            yield ActivityPanel()

    @property
    def dixie(self) -> "DixieApp":
        return self.app  # type: ignore[return-value]

    async def action_toggle_activity(self) -> None:
        side = self.query_one(ActivityPanel)
        side.display = not side.display
        await self.dixie.repo.set_setting("activity_panel", "on" if side.display else "off")
        await self.rebuild_log()

    def side_open(self) -> bool:
        return self.query_one(ActivityPanel).display

    async def on_mount(self) -> None:
        self.query_one(ActivityPanel).display = (await self.dixie.repo.get_setting("activity_panel", "on")) != "off"
        self.refresh_status()
        await self.rebuild_log()
        if not self.dixie.conversation.messages:
            await self.add_bubble("assistant", app_profile_welcome(self), self.dixie.profile.console_title)
        self.query_one("#chat-input", Input).focus()

    async def rebuild_log(self) -> None:
        """Lay out the conversation: chat text in the log; reasoning and tool steps in the side panel when it is
        open (one section per question), or as folded lines in the chat when it is closed."""
        conv = self.dixie.conversation
        log = self.query_one("#chat-log", VerticalScroll)
        side = self.query_one(ActivityPanel)
        await log.remove_children()
        await side.clear()
        open_ = side.display
        target = side if open_ else log
        block: ActivityBlock | None = None
        last_assistant: tuple[ChatBubble, str] | None = None
        names = {a.id: a.name for a in await self.dixie.repo.list_agents()}
        for m in conv.messages[-120:]:
            if m.role in ("tool", "reasoning"):
                if block is None:
                    block = ActivityBlock(live=False, sticky=open_)
                    await target.mount(block)
                if m.role == "reasoning":
                    block.add_reasoning(m.content)
                else:
                    label, ok, first, preview = _parse_tool_note(m.content)
                    block.steps.append({"label": label, "ok": ok, "first": first, "preview": preview})
                block.render_all()
                continue
            block = None
            if m.role == "user" and open_:
                when = m.created_at.strftime("%d %b %H:%M") if getattr(m, "created_at", None) else ""
                await side.add_turn(m.content, when)
            role = m.role if m.role in {"user", "assistant", "system"} else "system"
            bubble = ChatBubble(role, m.content, header("user", when=m.created_at) if role == "user" else "")
            await log.mount(bubble)
            if role == "assistant":
                if last_assistant is not None:
                    last_assistant[0].mark_step()             # an earlier remark in the same turn
                last_assistant = (bubble, header("assistant", names.get(m.agent_id, ""), m.model or "",
                                                 m.created_at))
            elif role == "user":
                if last_assistant is not None:
                    last_assistant[0].set_meta(last_assistant[1])
                last_assistant = None
        if last_assistant is not None:
            last_assistant[0].set_meta(last_assistant[1])
        log.scroll_end(animate=False)
        side.follow(force=True)

    def refresh_status(self) -> None:
        app = self.dixie
        agent = app.current_agent
        model = model_name(agent, app.default_model) if agent else app.default_model
        rag = "rag:on" if (app.rag_enabled and (agent is None or agent.use_rag)) else "rag:off"
        tools = f"tools:{len(agent.tools)}" if agent else "tools:0"
        approve = "[yellow]approve:auto[/]" if app.approval_mode == "auto" else "approve:ask"
        scope = "[green]scope:set[/]" if app.scope else "[dim]scope:none[/]"
        if getattr(app.rag, "scope", None):
            names = getattr(app, "scope_names", None) or [str(i) for i in app.rag.scope]
            scope += f"   [cyan]using: {', '.join(names)[:40]}[/]"
        tok = getattr(app, "session_tokens", 0)
        cost = getattr(app, "session_cost", 0.0)
        session = f"session:{tok / 1000:.1f}k tok" + (f" ${cost:.3f}" if cost else "")
        if getattr(self, "attachment", None):
            session += f"   [yellow]📎 {self.attachment['where']}[/] (esc in input to drop)"
        self.query_one("#chat-status", Static).update(
            f"agent: [b]{agent.name if agent else '-'}[/b]   model: [b]{short_model(model)}[/b]   {rag}   {tools}   "
            f"{approve}   "
            f"{scope}   {session}"
        )

    async def add_bubble(self, role: str, text: str, meta: str = "") -> ChatBubble:
        log = self.query_one("#chat-log", VerticalScroll)
        bubble = ChatBubble(role, text, meta)
        await log.mount(bubble)
        log.scroll_end(animate=False)
        return bubble

    async def system(self, text: str, error: bool = False) -> None:
        await self.add_bubble("error" if error else "system", text)

    def key_escape(self) -> None:
        if self.attachment:
            self.attachment = None
            self.refresh_status()
            self.notify("passage dropped")

    async def on_input_submitted(self, event: Input.Submitted) -> None:
        text = event.value.strip()
        event.input.value = ""
        if not text:
            return
        if text in ("1", "2", "3") and len(self.suggestions) >= int(text):
            text = self.suggestions[int(text) - 1]       # "2" + enter sends suggestion 2 (alt keys need a meta key)
        if text.startswith("/"):
            await self.handle_command(text)
        else:
            self.send(text)

    # ------------------------------------------------------------------ chat
    def _history(self) -> list[dict]:
        """User/assistant history for the model, merging consecutive assistant segments."""
        out: list[dict] = []
        for m in self.dixie.conversation.messages[-30:]:
            if m.role not in {"user", "assistant"}:
                continue
            if out and out[-1]["role"] == m.role == "assistant":
                out[-1]["content"] += "\n\n" + m.content
            else:
                out.append({"role": m.role, "content": m.content})
        return out

    attachment: dict | None = None

    def attach_passage(self, passage: dict) -> None:
        """Attach a passage from the reader to the next message."""
        self.attachment = passage
        self.refresh_status()
        self.notify(f"passage from {passage['title'][:40]}, {passage['where']} attached to your next message")

    @staticmethod
    def passage_block(p: dict) -> str:
        quote = "\n".join("> " + line for line in p["quote"].splitlines())
        note = f"\nMy note: {p['note']}" if p.get("note") else ""
        url = f" ({p['url']})" if p.get("url") else ""
        return (f"\n\n[Passage from doc {p['document_id']}: {p['citation']}, {p['where']}{url}. "
                f"read_pages(document_id={p['document_id']}, start={p['page']}) gives the surrounding text.]\n"
                f"{quote}{note}")

    @work(exclusive=True, group="chat")
    async def send(self, text: str) -> None:
        app = self.dixie
        agent = app.current_agent
        if agent is None:
            await self.system("No agent selected. Create one in the Agents tab or `/agent dixie`.", error=True)
            return
        conv = app.conversation
        if self.attachment:
            text = text + self.passage_block(self.attachment)
            self.attachment = None
            self.refresh_status()
        self.show_suggestions([])
        from datetime import datetime
        await self.add_bubble("user", text, header("user", when=datetime.now()))
        history = self._history()
        conv.messages.append(await app.repo.add_message(conv.id, "user", text))
        try:
            ref = await resolve_model(app.repo, agent, app.default_model)
        except llm.ModelUnavailable as exc:
            await self.system(str(exc), error=True)
            return
        messages, n_ctx = await build_messages(agent, text, history, app.rag, app.rag_enabled,
                                               workspace=app.workspace, scope=app.scope)
        ctx = ToolContext(repo=app.repo, rag=app.rag, workspace=app.workspace, agent=agent,
                          default_model=app.default_model, approve=app.approve,
                          max_steps=int(await app.repo.get_setting("max_tool_steps",
                                                                   str(app.settings.dixie_max_tool_steps))
                                        or app.settings.dixie_max_tool_steps), scope=app.scope)
        budget_hit = False
        meta = header("assistant", agent.name, ref.label, datetime.now(),
                      f"{n_ctx} library passages" if n_ctx else "")
        log = self.query_one("#chat-log", VerticalScroll)
        bubble: ChatBubble | None = None
        buf: list[str] = []
        pending = 0
        labels: dict[str, str] = {}

        turn_segments: list[str] = []

        turn_bubbles: list[ChatBubble] = []

        async def flush_segment() -> None:
            nonlocal bubble, buf
            if bubble is not None and buf:
                seg = "".join(buf)
                turn_segments.append(seg)
                await bubble.set_text(seg)
                conv.messages.append(await app.repo.add_message(conv.id, "assistant", seg, agent.id, ref.label))
            bubble, buf = None, []

        def settle_headers() -> None:
            """Every text of the turn but the last is a remark between steps; the last one is the answer."""
            for b in turn_bubbles[:-1]:
                b.mark_step()
            if turn_bubbles:
                turn_bubbles[-1].mark_step(False)
                turn_bubbles[-1].set_meta(meta)

        side = self.query_one(ActivityPanel)

        def target():
            return side if side.display else log

        if side.display:
            from datetime import datetime as _dt
            await side.add_turn(text, _dt.now().strftime("%d %b %H:%M"))
        block: ActivityBlock | None = ActivityBlock(sticky=side.display)
        await target().mount(block)
        log.scroll_end(animate=False)

        async def close_block() -> None:
            """Fold the current activity block (or drop it if nothing happened) and save its reasoning."""
            nonlocal block
            if block is None:
                return
            if block.empty:
                await block.remove()
            else:
                block.finish()
                think = "".join(block.reasoning).strip()
                if think:
                    conv.messages.append(await app.repo.add_message(conv.id, "reasoning", think, agent.id,
                                                                    ref.label))
            block = None

        async def open_block() -> ActivityBlock:
            nonlocal block
            if block is None:
                block = ActivityBlock(sticky=side.display)
                await target().mount(block)
                if block.sticky:
                    side.follow()
            return block

        try:
            async for ev in run_agent(ref, messages, ctx, agent.temperature):
                if isinstance(ev, ReasoningDelta):
                    (await open_block()).add_reasoning(ev.text)
                    log.scroll_end(animate=False)
                elif isinstance(ev, TextDelta):
                    if block is not None:
                        await close_block()
                    if bubble is None:
                        bubble = await self.add_bubble("assistant", "…", "")
                        if turn_bubbles:
                            turn_bubbles[-1].mark_step()      # the previous text was a remark, not the answer
                        turn_bubbles.append(bubble)
                    buf.append(ev.text)
                    pending += len(ev.text)
                    if pending > 40:
                        await bubble.set_text("".join(buf))
                        log.scroll_end(animate=False)
                        pending = 0
                elif isinstance(ev, ToolCall):
                    await flush_segment()
                    labels[ev.id] = ev.label
                    (await open_block()).add_call(ev.label)
                    log.scroll_end(animate=False)
                elif isinstance(ev, ToolResult):
                    first = ev.output.strip().splitlines()[0][:160] if ev.output.strip() else ""
                    preview = ev.output.strip()[:700]
                    note = (f"{'⚙' if ev.ok else '✗'} **{labels.get(ev.id, ev.name)}** — {first}\n\n"
                            f"```\n{preview}\n```")
                    (await open_block()).add_result(ev.ok, ev.output)
                    conv.messages.append(await app.repo.add_message(conv.id, "tool", note, agent.id, ref.label))
                elif isinstance(ev, Final):
                    budget_hit = ev.budget_hit
                    await close_block()
                    if bubble is None and not ev.text:
                        bubble = await self.add_bubble("assistant", "_(no text)_", meta)
            await close_block()
            await flush_segment()
            settle_headers()
            turn_text = "\n\n".join(turn_segments)
            if app.autocheck and "](http" in turn_text:
                self.source_check(turn_text, auto=True)
            if budget_hit:
                await self.system(f"_This turn used all {ctx.max_steps} tool steps. Send **1** to continue where "
                                  "it stopped (`/steps <n>` changes the allowance)._")
                self.show_suggestions(["Continue where you left off: finish the open items."])
            elif turn_text.strip() and await self.suggestions_on():
                self.make_suggestions(text, turn_text)
        except Exception as exc:
            await close_block()
            partial = "".join(buf)
            err = (partial + "\n\n" if partial else "") + f"**Error:** `{type(exc).__name__}: {exc}`"
            if bubble is None:
                bubble = await self.add_bubble("assistant", err, meta)
            else:
                await bubble.set_text(err)
            bubble.add_class("msg-error")
        finally:
            log.scroll_end(animate=False)

    def _key_for(self, tab: str) -> str:
        """The F-key that opens a tab in this profile (profiles can reorder them)."""
        for key, binds in type(self.app)._merged_bindings.key_to_bindings.items():
            if any(b.action == f"show_tab('{tab}')" for b in binds):
                return key.upper()
        return tab

    # ----------------------------------------------------------- suggestions
    async def suggestions_on(self) -> bool:
        app = self.dixie
        return app.profile.suggestions and (await app.repo.get_setting("suggestions", "on")) != "off"

    @work(exclusive=True, group="suggest", exit_on_error=False)
    async def make_suggestions(self, question: str, answer: str) -> None:
        """Offers in the answer plus generated follow-ups, ranked by jev; runs after the answer is shown."""
        from .. import suggest
        app = self.dixie
        self.query_one("#chat-suggest", Static).update("[dim]suggesting replies…[/]")
        self.query_one("#chat-suggest", Static).display = True
        generator = await app.repo.get_setting("suggest_model", SUGGEST_MODEL) or SUGGEST_MODEL
        try:
            ranked = await suggest.suggest(app.repo, question, answer, generator=generator)
        except Exception:
            ranked = []
        self.show_suggestions([s for s, _ in ranked])

    def show_suggestions(self, items: list[str]) -> None:
        self.suggestions, self._suggest_i = list(items), -1
        box = self.query_one("#chat-suggest", Static)
        if not items:
            box.update("")
            box.display = False
            return
        lines = [f"[b]{i + 1}[/b] {_esc(s if len(s) <= 150 else s[:147] + '…')}" for i, s in enumerate(items)]
        box.update("\n".join(lines) + "   [dim]type 1–3 + enter, click, or alt+1–3 to send · tab to edit[/]")
        box.display = True

    def on_click(self, event) -> None:
        """Click a suggestion line to send it."""
        box = self.query_one("#chat-suggest", Static)
        if not self.suggestions or event.widget is not box:
            return
        row = event.get_content_offset(box)
        if row is not None and 0 <= row.y < len(self.suggestions):
            self.action_send_suggestion(row.y)

    def action_send_suggestion(self, i: int) -> None:
        if i >= len(self.suggestions):
            return
        text = self.suggestions[i]
        self.query_one("#chat-input", Input).value = ""
        self.send(text)

    def action_insert_suggestion(self) -> None:
        """tab in an empty input (or one holding a suggestion) puts the next suggestion there to edit."""
        inp = self.query_one("#chat-input", Input)
        if not self.suggestions or not inp.has_focus or (inp.value and inp.value not in self.suggestions):
            raise SkipAction()
        self._suggest_i = (self._suggest_i + 1) % len(self.suggestions)
        inp.value = self.suggestions[self._suggest_i]
        inp.cursor_position = len(inp.value)

    # -------------------------------------------------------------- commands
    async def handle_command(self, text: str) -> None:
        app = self.dixie
        try:
            parts = shlex.split(text)
        except ValueError:
            parts = text.split()
        cmd, args = parts[0].lower(), parts[1:]
        rest = text[len(parts[0]):].strip()

        if cmd == "/help":
            await self.add_bubble("system", HELP)
        elif cmd == "/agents":
            agents = await app.repo.list_agents()
            lines = [f"- **{a.name}** · {a.model or '(default)'} · rag={'on' if a.use_rag else 'off'} · {a.state}"
                     for a in agents]
            await self.add_bubble("system", "\n".join(lines) or "_no agents_")
        elif cmd == "/agent":
            if not args:
                await self.system("usage: /agent <name>", error=True)
                return
            agent = await app.repo.get_agent_by_name(args[0])
            if not agent:
                await self.system(f"no agent named '{args[0]}'", error=True)
                return
            await app.set_current_agent(agent)
            await self.system(f"now talking to **{agent.name}**")
        elif cmd == "/model":
            if not args:
                await self.system(f"default model: `{app.default_model}`")
                return
            await app.set_default_model(args[0])
            await self.system(f"default model set to `{args[0]}`")
        elif cmd == "/aliases":
            rows = await app.repo.list_aliases()
            lines = []
            for a in rows:
                ok = not a.api_base or bool(llm.expand_api_base(a.api_base))
                where = f" @ `{a.api_base}`" if a.api_base else ""
                lines.append(f"- **{a.alias}** → `{a.model}`{where} {'' if ok else '**(unavailable)**'} — {a.description}")
            await self.add_bubble("system", "\n".join(lines) or "_no aliases_")
        elif cmd == "/alias":
            head, _, desc = rest.partition("::")
            hp = head.split()
            mode = "json" if "--json" in hp else "native" if "--native" in hp else None
            hp = [x for x in hp if x not in {"--json", "--native"}]
            if len(hp) < 2:
                await self.system("usage: /alias <name> <model> [api_base|env:VAR] [:: description]", error=True)
                return
            await app.repo.set_alias(hp[0], hp[1], hp[2] if len(hp) > 2 else None, desc.strip(), mode)
            await self.system(f"alias **{hp[0]}** → `{hp[1]}`")
            self.post_message(self.StateChanged("aliases"))
        elif cmd == "/price":
            if len(args) != 3:
                await self.system("usage: /price <alias> <USD per 1M input> <USD per 1M output>  (e.g. /price big 0.6 2.2)",
                                  error=True)
                return
            try:
                pin, pout = float(args[1]), float(args[2])
            except ValueError:
                await self.system("prices must be numbers", error=True)
                return
            if not await app.repo.set_alias_price(args[0], pin, pout):
                await self.system(f"no alias `{args[0]}`", error=True)
                return
            await app.reload_prices()
            await self.system(f"`{args[0]}` priced at ${pin}/1M in, ${pout}/1M out; new calls get cost estimates")
        elif cmd == "/ask":
            if len(args) < 2:
                await self.system("usage: /ask <alias-or-model> <prompt>", error=True)
                return
            self.ask(args[0], rest[len(args[0]):].strip())
        elif cmd == "/tools":
            agent = app.current_agent
            if not agent:
                await self.system("no agent selected", error=True)
                return
            lines = [f"- `{n}`{' ⚠ approval' if REGISTRY[n].approval else ''}: {REGISTRY[n].description[:90]}"
                     for n in agent.tools if n in REGISTRY]
            await self.add_bubble("system", f"**{agent.name}** tools · workspace `{app.workspace}` · "
                                  f"approvals **{app.approval_mode}**\n\n" + ("\n".join(lines) or "_none_"))
        elif cmd == "/approve":
            if not args or args[0] not in {"ask", "auto"}:
                await self.system(f"approvals are **{app.approval_mode}** · usage: /approve ask|auto")
                return
            await app.set_approval_mode(args[0])
            await self.system(f"approvals: **{args[0]}**" + (
                " — shell, python and file writes now run without asking" if args[0] == "auto" else ""))
        elif cmd == "/scope":
            if not rest:
                await self.add_bubble("system", f"**Engagement scope**\n\n{app.scope or '_none set_'}")
                return
            await app.set_scope(None if rest.lower() == "clear" else rest)
            await self.system("scope cleared" if rest.lower() == "clear" else f"scope set:\n\n{rest}")
        elif cmd == "/rag":
            if args and args[0].lower() in {"on", "off"}:
                app.rag_enabled = args[0].lower() == "on"
            else:
                app.rag_enabled = not app.rag_enabled
            self.refresh_status()
            await self.system(f"retrieval {'on' if app.rag_enabled else 'off'}")
        elif cmd == "/task":
            if not rest:
                await self.system("usage: /task <title> [:: description]", error=True)
                return
            title, _, desc = rest.partition("::")
            agent_id = app.current_agent.id if app.current_agent else None
            task = await app.repo.create_task(title.strip(), desc.strip(), agent_id, TaskStatus.BACKLOG)
            await self.system(f"task #{task.id} **{task.title}** added to Backlog"
                              + (f" for {task.agent_name}" if task.agent_name else ""))
            self.post_message(self.StateChanged("tasks"))
        elif cmd == "/ingest":
            if not rest:
                await self.system("usage: /ingest <path, folder or URL …> [#tag …]", error=True)
                return
            self.ingest(rest)
        elif cmd == "/upload":
            sub = args[0].lower() if args else ""
            if sub == "stop":
                await self.system("upload page stopped" if app.stop_upload() else "upload page is not running")
                return
            if sub not in ("", "lan"):
                await self.system("usage: /upload · /upload lan · /upload stop", error=True)
                return
            try:
                url = app.start_upload(lan=sub == "lan")
            except OSError as exc:
                await self.system(f"upload page failed: `{exc}`", error=True)
                return
            port = app.uploads.port
            how = ("Open it from any machine on your network. Plain HTTP with a one-off token: "
                   "use it on a network you trust." if sub == "lan" else
                   f"On the server itself, open it directly. Over SSH, first run on your computer: "
                   f"`ssh -L {port}:localhost:{port} <this server>`, then open the URL there. "
                   "Or `/upload lan` to serve it on your home network.")
            await self.system(f"**upload page on:** {url}\n\n{how} Dropped files are imported straight away. "
                              "`/upload stop` turns it off.")
            if app.query("KnowledgePane"):
                app.query_one("KnowledgePane").update_help()
        elif cmd == "/web":
            sub = args[0].lower() if args else ""
            if sub == "stop":
                await self.system("web UI stopped" if app.stop_web() else "the web UI is not running")
                return
            if sub not in ("", "lan", "newtoken"):
                await self.system("usage: /web · /web lan · /web stop · /web newtoken", error=True)
                return
            lan = sub == "lan" or (sub == "newtoken" and app.web is not None and app.web.host == "0.0.0.0")
            try:
                url = await app.start_web(lan=lan, renew=sub == "newtoken")
            except OSError as exc:
                await self.system(f"web UI failed: `{exc}`", error=True)
                return
            port = app.web.port
            if getattr(app.web, "external", False):
                await self.system(f"**web UI already running** (started outside the app, e.g. `invisible-college "
                                  f"web --lan`): {url}\n\nThe `w` and `W` links use it. To serve it from the app "
                                  "instead, stop that process first.")
                return
            how = ("Open it from any machine on your network. Plain HTTP with a token in the link: use it on a "
                   "network you trust." if lan else
                   f"On this machine, open it directly. Over SSH, run on your computer: "
                   f"`ssh -L {port}:localhost:{port} <this server>`, then open the link there. "
                   "Or `/web lan` to serve it on your home network.")
            await self.system(f"**web UI on:** {url}\n\n{how} The link keeps working across restarts (bookmark "
                              "it); `/web newtoken` replaces it. In the Sightings tab, `w` gives a link to the "
                              "highlighted sighting in the atlas. `/web stop` turns it off.")
        elif cmd == "/mcp":
            from .. import mcp_client as mc
            sub = args[0].lower() if args else "list"
            if sub == "list":
                rows = []
                for name, cfg in mc.load_config().items():
                    st = app.mcp.servers.get(name)
                    rows.append(f"- **{name}** {st.status if st else 'disconnected'}"
                                f"{' · ' + str(len(st.tools)) + ' tools' if st and st.tools else ''}"
                                f"{' · ' + st.error[:120] if st and st.error else ''} · `{mc.describe_config(cfg)}`")
                await self.add_bubble("system", ("\n".join(rows) or f"_no MCP servers; config is {mc.CONFIG_FILE}_")
                                      + "\n\n`/mcp add <name> <url or command> [--oauth]` · `/mcp connect|login|logout|"
                                        "remove <name>` · `/mcp grant <name> [agent]` · `/mcp tools <name>`")
            elif sub == "add" and len(args) >= 3:
                oauth = "--oauth" in args
                spec = " ".join(a for a in args[2:] if a != "--oauth")
                try:
                    mc.add_server(args[1], spec, oauth=oauth)
                except ValueError as exc:
                    await self.system(str(exc), error=True)
                    return
                await app.mcp.reconnect(args[1])
                await self.system(f"MCP **{args[1]}** added, connecting… then `/mcp grant {args[1]}` to give the "
                                  "current agent its tools")
            elif sub in ("connect", "login", "logout", "remove") and len(args) >= 2:
                name = args[1]
                if sub == "logout":
                    app.mcp.logout(name)
                    await app.mcp.disconnect(name)
                elif sub == "login":
                    app.mcp.logout(name)
                    await app.mcp.reconnect(name)
                elif sub == "remove":
                    await app.mcp.disconnect(name)
                    app.mcp.servers.pop(name, None)
                    mc.remove_server(name)
                else:
                    try:
                        await app.mcp.reconnect(name)
                    except KeyError as exc:
                        await self.system(str(exc), error=True)
                        return
                await self.system(f"MCP {name}: {sub}")
            elif sub == "grant" and len(args) >= 2:
                agent = await app.repo.get_agent_by_name(args[2]) if len(args) > 2 else app.current_agent
                if not agent:
                    await self.system("no such agent", error=True)
                    return
                await app.repo.set_agent_tool(agent.id, f"mcp:{args[1]}", True)
                if app.current_agent and agent.id == app.current_agent.id:
                    await app.set_current_agent(await app.repo.get_agent(agent.id))
                await self.system(f"**{agent.name}** can now use every `{args[1]}` tool")
            elif sub == "tools" and len(args) >= 2:
                st = app.mcp.servers.get(args[1])
                if not st or not st.tools:
                    await self.system(f"{args[1]} has no tools (status {st.status if st else 'unknown'})")
                    return
                await self.add_bubble("system", "\n".join(
                    f"- `{mc.tool_name(args[1], t.name)}` {(t.description or '')[:120]}" for t in st.tools))
            else:
                await self.system("usage: /mcp [list] · /mcp add <name> <url|command> [--oauth] · "
                                  "/mcp connect|login|logout|remove|tools <name> · /mcp grant <name> [agent]", error=True)
        elif cmd in ("/collections", "/collection", "/use"):
            self.run_collection(cmd, rest)
        elif cmd == "/sightings" and not args:
            # Bare /sightings: show the table and a summary rather than starting an extraction.
            from .. import sightings as sg
            try:
                total, by_coll = await sg.sighting_stats(app.repo.db, "collection", {}, 20)
                _, by_decade = await sg.sighting_stats(app.repo.db, "decade", {}, 30)
                _, by_outcome = await sg.sighting_stats(app.repo.db, "outcome", {}, 10)
            except Exception as exc:
                await self.system(f"sightings: `{type(exc).__name__}: {exc}`", error=True)
                return
            if not total:
                await self.system("No sightings yet. Build the table with `/sightings -c \"<collection>\"`.")
                return
            fmt = lambda groups: " · ".join(f"{k} {n}" for k, n in groups)
            await self.add_bubble("system", f"**{total} sightings** in the table.\n\n"
                                  f"- by collection: {fmt(by_coll)}\n- by decade: {fmt(by_decade)}\n"
                                  f"- by outcome: {fmt(by_outcome)}\n\n"
                                  f"Browse and filter them in the Sightings tab (`{self._key_for('sightings')}`). "
                                  "Other forms: `/sightings --stats country|sensor|shape…`, `/sightings -c "
                                  "<collection>` to extract, `/sightings --export FILE.csv`.")
        elif cmd in ("/import", "/fetch", "/research", "/books", "/sightings", "/graph-clean", "/geocode", "/skycheck",
                     "/events", "/geipan", "/watch", "/export", "/process", "/news"):
            if cmd in ("/import", "/books") and args[:1] == ["stop"]:
                app.import_stop = True
                await self.system("stopping the import after the current file")
                return
            from ..cli import ArgError, parse_chat
            try:
                a = parse_chat(cmd[1:], rest)
            except (ArgError, ValueError) as exc:
                await self.system(f"```\n{exc}\n```", error=True)
                return
            self.run_job(a)
        elif cmd == "/inbox":
            from .knowledge import KnowledgePane
            pane = app.query_one(KnowledgePane)
            files = pane.inbox_files()
            if args and args[0] == "import":
                pane.import_inbox()
                return
            await self.add_bubble("system", f"**Inbox** `{pane.inbox}`: {len(files)} file(s) waiting"
                                  + ("".join(f"\n- {f.relative_to(pane.inbox)}" for f in files[:30]))
                                  + ("\n\n`/inbox import` (or `u` in the Library tab) imports them. Subfolders "
                                     "become tags." if files else "\n\nCopy files there, e.g. with scp or rsync."))
        elif cmd == "/read":
            if not args:
                await self.system("usage: /read <doc id or title words> [page]", error=True)
                return
            page = int(args[-1]) - 1 if len(args) > 1 and args[-1].isdigit() else None
            key = " ".join(args[:-1] if page is not None else args)
            if key.isdigit():
                app.open_reader(int(key), page)
                return
            docs = await app.repo.list_documents(title_contains=key, limit=5)
            if not docs:
                await self.system(f"no document matching '{key}'", error=True)
                return
            app.open_reader(docs[0].id, page)
        elif cmd == "/check":
            if args and args[0].startswith(("http://", "https://")):
                self.page_check(args[0])
                return
            last = self._last_reply()
            if not last:
                await self.system("no assistant reply to check yet", error=True)
                return
            self.source_check(last, auto=False)
        elif cmd == "/autocheck":
            if not args or args[0].lower() not in {"on", "off"}:
                await self.system(f"autocheck is **{'on' if app.autocheck else 'off'}** · usage: /autocheck on|off")
                return
            app.autocheck = args[0].lower() == "on"
            await app.repo.set_setting("autocheck", "on" if app.autocheck else "off")
            await self.system(f"autocheck {args[0].lower()}: replies that cite links are "
                              f"{'checked automatically' if app.autocheck else 'not checked'}")
        elif cmd == "/steps":
            cur = await app.repo.get_setting("max_tool_steps", str(app.settings.dixie_max_tool_steps))
            if not args or not args[0].isdigit() or not 1 <= int(args[0]) <= 200:
                await self.system(f"tool steps per answer: **{cur}** · usage: /steps <1–200>")
                return
            await app.repo.set_setting("max_tool_steps", args[0])
            await self.system(f"tool steps per answer: **{args[0]}** (each step is one model call)")
        elif cmd == "/suggest":
            if args[:1] == ["model"] and len(args) > 1:
                await app.repo.set_setting("suggest_model", args[1])
                await self.system(f"reply suggestions are written by `{args[1]}` and ranked by `jev`")
                return
            if not args or args[0].lower() not in {"on", "off"}:
                state = "on" if await self.suggestions_on() else "off"
                model = await app.repo.get_setting("suggest_model", SUGGEST_MODEL)
                await self.system(f"reply suggestions are **{state}** (written by `{model}`, ranked by `jev`) · "
                                  "usage: /suggest on|off · /suggest model <alias or model>")
                return
            await app.repo.set_setting("suggestions", args[0].lower())
            if args[0].lower() == "off":
                self.show_suggestions([])
            await self.system(f"reply suggestions {args[0].lower()}")
        elif cmd == "/keys":
            from .. import secrets
            rows = secrets.list_secrets()
            await self.add_bubble("system", "\n".join(f"- `{k}` {v}" for k, v in rows)
                                  or "_no keys yet; `/key NAME` adds one_")
        elif cmd == "/key":
            from .. import secrets
            if not args:
                await self.system("usage: /key NAME  ·  /key NAME delete", error=True)
                return
            name = args[0].upper()
            if len(args) > 1 and args[1].lower() == "delete":
                secrets.delete_secret(name)
                await self.system(f"deleted `{name}`")
                return
            if len(args) > 1:
                await self.system("Don't paste keys into chat. Run `/key NAME` and use the masked prompt.",
                                  error=True)
                return
            self.prompt_key(name)
        elif cmd == "/integrations":
            from .. import secrets
            from ..integrations import list_templates
            rows = await app.repo.list_integrations()
            lines = [f"- **{i.name}** `{i.base_url}` · key "
                     f"{'set' if not i.secret_name or secrets.get(i.secret_name) else '**missing** ' + i.secret_name}"
                     f" · approval {i.approval}" for i in rows]
            avail = ", ".join(f"`{n}`" for n in list_templates())
            await self.add_bubble("system", ("\n".join(lines) or "_none registered_")
                                  + (f"\n\nTemplates: {avail} (`/integrate <name>`)" if avail else ""))
        elif cmd == "/integrate":
            if not args:
                await self.system("usage: /integrate <template>  (see /integrations)", error=True)
                return
            self.integrate(args[0])
        elif cmd == "/tags":
            tags = await app.repo.list_tags()
            await self.add_bubble("system", " ".join(f"`#{t}` ({n})" for t, n in tags) or "_no tags yet_")
        elif cmd == "/docs":
            tag = args[0].lstrip("#") if args else None
            docs = await app.repo.list_documents(tag=tag, limit=40)
            await self.add_bubble("system", "\n".join(
                f"- **{d.id}** {d.title} {' '.join('`#' + t + '`' for t in d.tags)} · {d.chunk_count} chunks"
                for d in docs) or "_no documents_")
        elif cmd == "/search":
            if not rest:
                await self.system("usage: /search <query>", error=True)
                return
            self.search(rest)
        elif cmd == "/clear":
            await app.repo.clear_conversation(app.conversation.id)
            app.conversation.messages.clear()
            await self.query_one("#chat-log", VerticalScroll).remove_children()
            await self.system("conversation cleared")
        else:
            await self.system(f"unknown command `{cmd}` (try /help)", error=True)

    def _last_reply(self) -> str | None:
        """All assistant segments of the most recent turn."""
        segs: list[str] = []
        for m in reversed(self.dixie.conversation.messages):
            if m.role == "user":
                if segs:
                    break
                continue
            if m.role == "assistant":
                segs.append(m.content)
        return "\n\n".join(reversed(segs)) or None

    @work(group="sourcecheck")
    async def source_check(self, text: str, auto: bool = False) -> None:
        from .. import sourcecheck_host as sch
        app = self.dixie
        cits = sch.citations_from_text(text)
        if not cits:
            if not auto:
                await self.system("no citations: the reply has no sentence with a markdown link [title](url)")
            return
        note = await self.add_bubble("system", f"_checking {len(cits)} citation(s) against their pages…_")
        dsn = app.db.dsn
        try:
            res = await sch.check_citations(dsn, dsn.rsplit("/", 1)[-1], cits, document_ref="chat",
                                            trigger="autocheck" if auto else "cli", triggered_by="operator")
        except Exception as exc:
            await note.set_text(f"source check failed: `{type(exc).__name__}: {exc}`")
            note.add_class("msg-error")
            return
        await note.set_text(sch.render_markdown(res))

    @work(group="sourcecheck")
    async def page_check(self, url: str) -> None:
        from .. import sourcecheck_host as sch
        dsn = self.dixie.db.dsn
        note = await self.add_bubble("system", f"_checking {url}…_")
        try:
            rec = await sch.check_page_url(dsn, dsn.rsplit("/", 1)[-1], url, fresh=True)
        except Exception as exc:
            await note.set_text(f"page check failed: `{type(exc).__name__}: {exc}`")
            return
        cap = rec.get("capture") or {}
        lines = [f"**{rec.get('page_title') or url}**", "",
                 f"liveness **{rec['liveness']}** · quality **{rec['quality']}** · identity **{rec['identity']}** · "
                 f"via {cap.get('method') or '-'} · {cap.get('chars') or 0} chars", ""]
        lines += [f"- `{f['check']}` {f['outcome']}: {f['why']}" for f in rec.get("findings", [])]
        await note.set_text("\n".join(lines))

    @work
    async def prompt_key(self, name: str) -> None:
        from .. import secrets
        from .forms import SecretPrompt
        value = await self.dixie.push_screen_wait(SecretPrompt(name))
        if not value:
            return
        try:
            secrets.set_secret(name, value)
        except ValueError as exc:
            await self.system(str(exc), error=True)
            return
        await self.system(f"saved `{name}` {secrets.mask(value)}")
        self.post_message(self.StateChanged("integrations"))

    @work
    async def integrate(self, template: str) -> None:
        from .. import secrets
        from ..integrations import install, load_template
        app = self.dixie
        try:
            integ, docs = load_template(template)
            await install(app.repo, app.rag, integ, docs)
        except Exception as exc:
            await self.system(f"integrate failed: `{type(exc).__name__}: {exc}`", error=True)
            return
        await self.system(f"installed **{integ.name}** (`{integ.base_url}`), docs filed as doc {integ.docs_document_id}"
                          f" tagged `#integration`. Agents with `call_api` can use it.")
        self.post_message(self.StateChanged("integrations"))
        self.post_message(self.StateChanged("documents"))
        if integ.secret_name and not secrets.get(integ.secret_name):
            self.prompt_key(integ.secret_name)

    @work(group="ask")
    async def ask(self, model: str, prompt: str) -> None:
        app = self.dixie
        try:
            ref = await llm.resolve(app.repo, model)
            bubble = await self.add_bubble("assistant", "…", f"/ask · {ref.label}")
            buf: list[str] = []
            async for d in llm.stream_chat(ref, [{"role": "user", "content": prompt}], 0.3):
                buf.append(d)
                if len(buf) % 8 == 0:
                    await bubble.set_text("".join(buf))
            await bubble.set_text("".join(buf) or "_(empty)_")
        except Exception as exc:
            await self.system(f"ask failed: `{type(exc).__name__}: {exc}`", error=True)

    @work(group="collections")
    async def run_collection(self, cmd: str, rest: str) -> None:
        import shlex

        from .. import datasets as ds
        from ..models import COLLECTION_KINDS
        from .forms import ConfirmScreen
        app = self.dixie
        try:
            words = shlex.split(rest)
        except ValueError as exc:
            await self.system(f"{exc}", error=True)
            return
        if cmd == "/collections" or (cmd == "/collection" and not words):
            cols = await app.repo.list_collections()
            if not cols:
                await self.system("No collections yet. `/collection new <name> --kind books` or import with "
                                  "`--collection <name>`.")
                return
            rows = ["| collection | kind | docs | pages | size | marks | entities | |", "|---|---|---|---|---|---|---|---|"]
            for c in cols:
                rows.append(f"| {c.name} | {c.kind} | {c.documents} | {c.pages} | {ds.fmt_bytes(c.bytes)} | "
                            f"{c.annotations} | {c.entities} | {'in use' if c.id in app.rag.scope else ''} |")
            await self.add_bubble("system", "\n".join(rows) + "\n\n`/collection <name>` for details · "
                                  "`/use <name …>` to search only those", "/collections")
            return
        if cmd == "/use":
            if not words or words == ["all"]:
                await app.set_library_scope([])
                await self.system("searching the whole library")
                return
            whole = " ".join(words)
            if await app.repo.get_collection(whole):
                names = [whole]                                   # /use UAP books
            elif "," in rest:
                names = [n.strip().strip("'\"") for n in rest.split(",") if n.strip()]   # /use AARO, UAP books
            else:
                names = words                                     # /use aaro books  or  /use "UAP books" aaro
            found, missing = await ds.resolve_many(app.repo, names)
            if missing:
                await self.system(f"no collection {', '.join(missing)}; see `/collections`", error=True)
                return
            await app.set_library_scope([c.id for c in found])
            await self.system(f"searches now use: {', '.join(c.name for c in found)} (`/use all` to undo)")
            return
        # /collection new …
        if words[0] == "new":
            if len(words) < 2:
                await self.system("usage: /collection new <name> [--kind books] [--description …] [--source URL]",
                                  error=True)
                return
            opts = {"kind": None, "description": "", "source": None}
            name_parts, i = [], 1
            while i < len(words):
                w = words[i]
                if w.startswith("--") and w[2:] in opts and i + 1 < len(words):
                    opts[w[2:]] = words[i + 1]
                    i += 2
                    continue
                name_parts.append(w)
                i += 1
            if opts["kind"] and opts["kind"] not in COLLECTION_KINDS:
                await self.system(f"kind must be one of {', '.join(COLLECTION_KINDS)}", error=True)
                return
            name = " ".join(name_parts)
            if await app.repo.get_collection(name):
                await self.system(f"collection {name} already exists", error=True)
                return
            c = await app.repo.ensure_collection(name, opts["kind"], opts["description"], opts["source"])
            await self.system(f"created **{c.name}** ({c.kind}). Import into it with "
                              f"`/import <folder> --collection \"{c.name}\"` or select it in the Library tab.")
            self.post_message(self.StateChanged("documents"))
            return
        # /collection <name> [verb args…]; the name may be several words
        verbs = {"info", "rename", "kind", "describe", "source", "set", "use", "retry", "graph", "enrich", "export",
                 "delete"}
        split = next((i for i, w in enumerate(words) if w in verbs and i > 0), len(words))
        name, verb, args = " ".join(words[:split]), (words[split] if split < len(words) else "info"), words[split + 1:]
        c = await app.repo.get_collection(name)
        if not c:
            await self.system(f"no collection '{name}'; see `/collections`", error=True)
            return
        progress_bubble = None

        async def progress(msg: str) -> None:
            nonlocal progress_bubble
            if progress_bubble is None:
                progress_bubble = await self.add_bubble("system", msg, f"/collection {c.name} {verb}")
            else:
                await progress_bubble.set_text(msg)
        try:
            if verb == "info":
                docs = await app.repo.list_documents(collection_id=c.id, limit=15,
                                                     order="author" if c.kind == "books" else "recent")
                body = ds.describe(c, app.workspace, c.id in app.rag.scope)
                if docs:
                    body += "\n\n" + "\n".join(f"- {d.id}: [{d.kind}] {d.citation} · {d.page_count} p." for d in docs)
                    if c.documents > len(docs):
                        body += f"\n- … {c.documents - len(docs)} more (Library tab)"
                await self.add_bubble("system", body, f"/collection {c.name}")
            elif verb == "rename":
                c = await app.repo.update_collection(c.id, name=" ".join(args))
                await self.system(f"renamed to **{c.name}**")
            elif verb == "kind":
                c = await app.repo.update_collection(c.id, kind=(args or [""])[0])
                await self.system(f"{c.name} is now {c.kind}")
            elif verb == "describe":
                await app.repo.update_collection(c.id, description=" ".join(args))
                await self.system("description saved")
            elif verb == "source":
                await app.repo.update_collection(c.id, source_url=(args or [""])[0])
                await self.system("source saved")
            elif verb == "set":
                settings = dict(c.settings)
                for kv in args:
                    k, _, v = kv.partition("=")
                    if k not in ("graph", "copy", "enrich", "vision", "transcribe", "ocr", "max_frames"):
                        await self.system(f"unknown setting {k}: graph, copy, enrich, vision, transcribe, ocr, "
                                          "max_frames", error=True)
                        return
                    settings[k] = (v.lower() in ("1", "on", "true", "yes")) if k not in ("ocr", "max_frames") else (
                        int(v) if k == "max_frames" else v)
                await app.repo.update_collection(c.id, settings=settings)
                await self.system("import defaults: " + ", ".join(f"{k}={v}" for k, v in settings.items()))
            elif verb == "use":
                await app.set_library_scope(app.rag.scope + [c.id])
                await self.system(f"searches now include {c.name}; using: {', '.join(app.scope_names)}")
            elif verb == "retry":
                res = await ds.retry_failed(app.repo, app.rag, app.workspace, c, progress)
                await self.system(f"retried {len([r for r in res if r.status != 'unsupported'])} file(s): "
                                  f"{sum(r.status == 'imported' for r in res)} imported")
            elif verb == "graph":
                scope_arg = next((x for x in args if not x.startswith("--")), None)
                await self.system(await ds.rebuild_graph(app.repo, app.rag, app.workspace, c, scope_arg, progress,
                                                         redo="--redo" in args))
            elif verb == "enrich":
                from ..books import enrich_document
                overwrite = "--overwrite" in args
                docs = [d for d in await app.repo.list_documents(collection_id=c.id, limit=5000)
                        if d.kind in ("pdf", "epub")]
                out = []
                for i, d in enumerate(docs, 1):
                    out.append(await enrich_document(app.repo, d, overwrite))
                    await progress(f"[{i}/{len(docs)}] {out[-1][:200]}")
                await self.add_bubble("system", "\n".join(f"- {o}" for o in out) or "no PDF or EPUB documents",
                                      f"/collection {c.name} enrich")
            elif verb == "export":
                path = await ds.export_collection(app.repo, app.workspace, c)
                await self.system(f"exported to `{path}` (catalog.csv, marks.md, graph.json)")
            elif verb == "delete":
                with_docs = "--with-docs" in args
                files = "--files" in args
                what = (f"Delete collection {c.name} AND its {c.documents} documents (pages, highlights, graph "
                        "evidence)?" if with_docs else f"Delete collection {c.name}? Its {c.documents} documents stay "
                        "in the library without a collection.") + (" Also remove its stored files." if files else "")
                if await app.push_screen_wait(ConfirmScreen(what)):
                    await self.system(await ds.delete(app.repo, app.workspace, c, with_docs, files))
                    if c.id in app.rag.scope:
                        await app.set_library_scope([i for i in app.rag.scope if i != c.id])
        except (ValueError, OSError) as exc:
            await self.system(f"{verb} failed: {exc}", error=True)
        self.post_message(self.StateChanged("documents"))

    @work(group="jobs")
    async def run_job(self, a) -> None:
        """A long import, fetch or research job, reported in one bubble that updates as it goes."""
        from collections import deque

        from ..cli import JOBS
        app = self.dixie
        app.import_stop = False
        lines: deque[str] = deque(maxlen=14)
        bubble = await self.add_bubble("system", f"**{a.cmd}** starting…", f"/{a.cmd}")
        last = [0.0]

        async def progress(msg: str) -> None:
            import time
            lines.append(msg)
            if time.monotonic() - last[0] > 1.0 or msg.startswith("done"):
                last[0] = time.monotonic()
                await bubble.set_text(f"**{a.cmd}**\n```\n" + "\n".join(lines) + "\n```")
        try:
            if a.cmd == "research":
                res = await JOBS["research"](app.repo, app.rag, app.workspace, a, progress)
            else:
                res = await JOBS[a.cmd](app.repo, app.rag, app.workspace, a, progress, stop=lambda: app.import_stop)
        except Exception as exc:
            await self.system(f"{a.cmd} failed: `{type(exc).__name__}: {exc}`", error=True)
            return
        finally:
            await bubble.set_text(f"**{a.cmd}**\n```\n" + "\n".join(lines) + "\n```")
            self.post_message(self.StateChanged("documents"))
            self.post_message(self.StateChanged("tasks"))
        if a.cmd == "research":
            await self.add_bubble("assistant", res.report, f"report · {res.path}")
            await self.system(f"saved to `{res.path}` and the library (doc {res.doc_id}); sources are tagged "
                              f"`#{res.tag}` with their quotes highlighted. Open with `/read {res.doc_id}`.")
        if app.query("GraphPane"):
            await app.query_one("GraphPane").refresh_graph()

    @work(group="ingest")
    async def ingest(self, raw: str) -> None:
        app = self.dixie
        await self.system(f"importing with `{app.settings.dixie_embedding_model}`…")

        async def progress(msg: str) -> None:
            await self.system(msg)
        ok, errors = await app.rag.import_text(raw, "you", progress=progress)
        for e in errors:
            await self.system(f"import failed: {e}", error=True)
        if ok:
            await self.system(f"imported {ok} document(s)")
            self.post_message(self.StateChanged("documents"))

    @work(group="search")
    async def search(self, query: str) -> None:
        app = self.dixie
        query, tags = app.rag.split_tag_query(query)
        try:
            chunks = await app.rag.search(query or " ".join(tags), tags=tags or None)
        except Exception as exc:
            await self.system(f"search failed: `{type(exc).__name__}: {exc}`", error=True)
            return
        if not chunks:
            await self.system("no matches - knowledge base empty?")
            return
        lines = [f"**[{i + 1}] doc {c.document_id} {c.document_title} #{c.idx}** (score {c.score:.2f}"
                 f"{f', relevance {c.relevance:.2f}' if c.relevance is not None else ''})"
                 f"{' ' + ' '.join('`#' + t + '`' for t in c.tags) if c.tags else ''}\n\n> "
                 + c.content[:400].replace("\n", "\n> ") for i, c in enumerate(chunks)]
        await self.add_bubble("system", "\n\n".join(lines))
