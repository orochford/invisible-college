"""Modal dialogs: task form, agent form, task detail, confirm."""
from __future__ import annotations

from textual.app import ComposeResult
from textual.containers import Horizontal, Vertical, VerticalScroll
from textual.screen import ModalScreen
from textual.widgets import (Button, Checkbox, DirectoryTree, Input, Label, Markdown, Select, SelectionList, Static,
                             TextArea)

from ..models import Agent, Task, TaskStatus
from ..tools import REGISTRY, default_tools_for


class ConfirmScreen(ModalScreen[bool]):
    BINDINGS = [("escape", "dismiss(False)", "Cancel"), ("y", "dismiss(True)", "Yes"), ("n", "dismiss(False)", "No")]

    def __init__(self, question: str) -> None:
        super().__init__()
        self.question = question

    def compose(self) -> ComposeResult:
        with Vertical(classes="dialog"):
            yield Static(self.question, classes="dialog-title")
            with Horizontal(classes="buttons"):
                yield Button("No", id="no")
                yield Button("Yes", variant="error", id="yes")

    def on_button_pressed(self, event: Button.Pressed) -> None:
        self.dismiss(event.button.id == "yes")


class TaskForm(ModalScreen[dict | None]):
    """Create or edit a task. Returns dict(title, description, agent_id, status) or None."""

    BINDINGS = [("escape", "dismiss(None)", "Cancel")]

    def __init__(self, agents: list[Agent], task: Task | None = None,
                 default_agent_id: int | None = None) -> None:
        super().__init__()
        self.agents = agents
        self.task_data = task
        self.default_agent_id = default_agent_id

    def compose(self) -> ComposeResult:
        t = self.task_data
        agent_options = [(a.name, a.id) for a in self.agents]
        agent_value = (t.agent_id if t else self.default_agent_id)
        if agent_value not in {a.id for a in self.agents}:
            agent_value = Select.BLANK
        with Vertical(classes="dialog"):
            yield Static("Edit task" if t else "New task", classes="dialog-title")
            yield Label("Title")
            yield Input(value=t.title if t else "", placeholder="What needs doing?", id="title")
            yield Label("Description / instructions for the agent")
            yield TextArea(t.description if t else "", id="description")
            yield Label("Agent")
            yield Select(agent_options, value=agent_value, allow_blank=True, prompt="(unassigned)", id="agent")
            yield Label("Column")
            yield Select([(s.label, s.value) for s in TaskStatus],
                         value=(t.status.value if t else TaskStatus.BACKLOG.value), allow_blank=False, id="status")
            with Horizontal(classes="buttons"):
                yield Button("Cancel", id="cancel")
                yield Button("Save", variant="primary", id="save")

    def on_mount(self) -> None:
        self.query_one("#title", Input).focus()

    def on_input_submitted(self, event: Input.Submitted) -> None:
        self._save()

    def on_button_pressed(self, event: Button.Pressed) -> None:
        if event.button.id == "save":
            self._save()
        else:
            self.dismiss(None)

    def _save(self) -> None:
        title = self.query_one("#title", Input).value.strip()
        if not title:
            self.notify("Title is required", severity="warning")
            return
        agent = self.query_one("#agent", Select).value
        self.dismiss({
            "title": title,
            "description": self.query_one("#description", TextArea).text,
            "agent_id": None if agent is Select.BLANK else int(agent),
            "status": TaskStatus(self.query_one("#status", Select).value),
        })


class AgentForm(ModalScreen[dict | None]):
    """Create or edit an agent. Returns dict(name, model, system_prompt, temperature, use_rag) or None."""

    BINDINGS = [("escape", "dismiss(None)", "Cancel")]

    def __init__(self, agent: Agent | None = None, default_model: str = "") -> None:
        super().__init__()
        self.agent = agent
        self.default_model = default_model

    def compose(self) -> ComposeResult:
        a = self.agent
        with Vertical(classes="dialog"):
            yield Static("Edit agent" if a else "New agent", classes="dialog-title")
            yield Label("Name")
            yield Input(value=a.name if a else "", placeholder="e.g. reviewer", id="name")
            yield Label(f"Model (LiteLLM string; blank = app default '{self.default_model}')")
            yield Input(value=(a.model or "") if a else "", placeholder="huggingface/zai-org/GLM-5.3 | claude-fable-5-1 | gpt-4o | ollama/llama3.1", id="model")
            yield Label("System prompt")
            yield TextArea(a.system_prompt if a else "", id="system_prompt")
            with Horizontal(classes="row"):
                yield Input(value=str(a.temperature if a else 0.7), placeholder="temperature", id="temperature")
                yield Checkbox("Use knowledge base (RAG)", value=a.use_rag if a else True, id="use_rag")
            yield Label("Tools (space to toggle; ⚠ = asks for approval)")
            enabled = set(a.tools) if a else set(default_tools_for(""))
            yield SelectionList[str](
                *[(f"{'⚠ ' if t.approval else ''}{name}", name, name in enabled) for name, t in sorted(REGISTRY.items())],
                id="tools",
            )
            with Horizontal(classes="buttons"):
                yield Button("Cancel", id="cancel")
                yield Button("Save", variant="primary", id="save")

    def on_mount(self) -> None:
        self.query_one("#name", Input).focus()

    def on_button_pressed(self, event: Button.Pressed) -> None:
        if event.button.id != "save":
            self.dismiss(None)
            return
        name = self.query_one("#name", Input).value.strip()
        if not name:
            self.notify("Name is required", severity="warning")
            return
        try:
            temperature = float(self.query_one("#temperature", Input).value or 0.7)
        except ValueError:
            self.notify("Temperature must be a number", severity="warning")
            return
        self.dismiss({
            "name": name,
            "model": self.query_one("#model", Input).value.strip() or None,
            "system_prompt": self.query_one("#system_prompt", TextArea).text,
            "temperature": temperature,
            "use_rag": self.query_one("#use_rag", Checkbox).value,
            "tools": list(self.query_one("#tools", SelectionList).selected),
        })


class TaskDetail(ModalScreen[str | None]):
    """Show a task with its result. Returns an action: 'run', 'done', 'edit', 'delete' or None."""

    BINDINGS = [
        ("escape", "dismiss(None)", "Close"),
        ("r", "dismiss('run')", "Run"),
        ("e", "dismiss('edit')", "Edit"),
        ("d", "dismiss('done')", "Mark done"),
    ]

    def __init__(self, task: Task) -> None:
        super().__init__()
        self.task_data = task

    def compose(self) -> ComposeResult:
        t = self.task_data
        meta = f"#{t.id} · {t.status.label} · agent: {t.agent_name or '(unassigned)'}"
        with Vertical(classes="dialog"):
            yield Static(t.title, classes="dialog-title")
            yield Static(meta, classes="msg-meta")
            if t.description:
                yield Static(t.description)
            with VerticalScroll(id="result"):
                yield Markdown(t.result or "_No result yet. Press **r** to run this task with its agent._")
            with Horizontal(classes="buttons"):
                yield Button("Close", id="close")
                yield Button("Edit", id="edit")
                yield Button("Mark done", id="done", variant="success")
                yield Button("Run with agent", id="run", variant="primary")

    def on_button_pressed(self, event: Button.Pressed) -> None:
        self.dismiss(None if event.button.id == "close" else event.button.id)


class ApproveScreen(ModalScreen[str]):
    """Ask the operator to approve a tool call. Returns 'allow', 'deny' or 'always'."""

    BINDINGS = [("y", "dismiss('allow')", "Allow"), ("n", "dismiss('deny')", "Deny"),
                ("escape", "dismiss('deny')", "Deny"), ("a", "dismiss('always')", "Allow all")]

    def __init__(self, agent: Agent, tool_name: str, args: dict) -> None:
        super().__init__()
        self.agent_data = agent
        self.tool_name = tool_name
        self.args = args

    def compose(self) -> ComposeResult:
        a = self.args
        if self.tool_name == "run_shell":
            body = f"```bash\n{a.get('command', '')}\n```"
        elif self.tool_name == "run_python":
            body = f"```python\n{a.get('code', '')}\n```"
        elif self.tool_name == "write_file":
            content = str(a.get("content", ""))
            body = f"**{a.get('path')}** ({len(content)} chars)\n\n```\n{content[:3000]}\n```"
        else:
            import json
            body = f"```json\n{json.dumps(a, indent=2)[:3000]}\n```"
        with Vertical(classes="dialog"):
            yield Static(f"⚠ {self.agent_data.name} wants to run {self.tool_name}", classes="dialog-title")
            with VerticalScroll(id="result"):
                yield Markdown(body)
            with Horizontal(classes="buttons"):
                yield Button("Deny (n)", id="deny", variant="error")
                yield Button("Allow all this session (a)", id="always")
                yield Button("Allow (y)", id="allow", variant="success")

    def on_mount(self) -> None:
        self.query_one("#deny", Button).focus()

    def on_button_pressed(self, event: Button.Pressed) -> None:
        self.dismiss(event.button.id)


class TextPrompt(ModalScreen[str | None]):
    """Single-line text input dialog."""

    BINDINGS = [("escape", "dismiss(None)", "Cancel")]

    def __init__(self, title: str, value: str = "") -> None:
        super().__init__()
        self.title_text = title
        self.value = value

    def compose(self) -> ComposeResult:
        with Vertical(classes="dialog"):
            yield Static(self.title_text, classes="dialog-title")
            yield Input(value=self.value, id="value")
            with Horizontal(classes="buttons"):
                yield Button("Cancel", id="cancel")
                yield Button("Save", variant="primary", id="save")

    def on_mount(self) -> None:
        self.query_one("#value", Input).focus()

    def on_input_submitted(self, event: Input.Submitted) -> None:
        self.dismiss(event.value)

    def on_button_pressed(self, event: Button.Pressed) -> None:
        self.dismiss(self.query_one("#value", Input).value if event.button.id == "save" else None)


class SecretPrompt(ModalScreen[str | None]):
    """Masked input for an API key. The value goes to the secrets file, never to chat or the database."""

    BINDINGS = [("escape", "dismiss(None)", "Cancel")]

    def __init__(self, name: str) -> None:
        super().__init__()
        self.key_name = name

    def compose(self) -> ComposeResult:
        with Vertical(classes="dialog"):
            yield Static(f"Set {self.key_name}", classes="dialog-title")
            yield Static("Stored in ~/.config/dixie/secrets.env (mode 600). Agents never see the value.",
                         classes="msg-meta")
            yield Input(password=True, placeholder="paste the key", id="value")
            with Horizontal(classes="buttons"):
                yield Button("Cancel", id="cancel")
                yield Button("Save", variant="primary", id="save")

    def on_mount(self) -> None:
        self.query_one("#value", Input).focus()

    def on_input_submitted(self, event: Input.Submitted) -> None:
        self.dismiss(event.value or None)

    def on_button_pressed(self, event: Button.Pressed) -> None:
        self.dismiss((self.query_one("#value", Input).value or None) if event.button.id == "save" else None)


class IntegrationForm(ModalScreen[dict | None]):
    """Add or edit an external API integration, optionally from a template."""

    BINDINGS = [("escape", "dismiss(None)", "Cancel")]

    def __init__(self, existing=None, templates: dict | None = None) -> None:
        super().__init__()
        self.existing = existing
        self.templates = templates or {}

    def compose(self) -> ComposeResult:
        i = self.existing
        with VerticalScroll(classes="dialog"):
            yield Static("Edit integration" if i else "New integration", classes="dialog-title")
            if not i and self.templates:
                yield Label("Start from a template")
                yield Select([(n, n) for n in self.templates], allow_blank=True, prompt="(blank)", id="template")
            yield Label("Name (lowercase, used by agents)")
            yield Input(value=i.name if i else "", id="name", disabled=bool(i))
            yield Label("What it's for (agents read this)")
            yield Input(value=i.description if i else "", id="description")
            yield Label("Base URL")
            yield Input(value=i.base_url if i else "", placeholder="https://api.example.com", id="base_url")
            with Horizontal(classes="row"):
                yield Input(value=i.auth_header if i else "Authorization", placeholder="auth header", id="auth_header")
                yield Input(value=i.auth_template if i else "Bearer {secret}", placeholder="Bearer {secret}",
                            id="auth_template")
            yield Label("Key name in secrets (UPPER_SNAKE_CASE) and value (blank keeps the current value)")
            with Horizontal(classes="row"):
                yield Input(value=(i.secret_name or "") if i else "", placeholder="EXAMPLE_API_KEY", id="secret_name")
                yield Input(password=True, placeholder="key value", id="secret_value")
            yield Label("Ask before calls")
            yield Select([("always (paid APIs)", "always"), ("writes only (non-GET)", "writes"), ("never", "never")],
                         value=i.approval if i else "writes", allow_blank=False, id="approval")
            yield Label("Docs: markdown file path or URL (ingested into the knowledge base)")
            yield Input(placeholder="~/docs/example-api.md", id="docs")
            with Horizontal(classes="buttons"):
                yield Button("Cancel", id="cancel")
                yield Button("Save", variant="primary", id="save")

    def on_select_changed(self, event: Select.Changed) -> None:
        if event.select.id != "template" or event.value is Select.BLANK:
            return
        from ..integrations import load_template
        tpl, docs = load_template(str(event.value))
        for field_id in ("name", "description", "base_url", "auth_header", "auth_template", "secret_name"):
            self.query_one(f"#{field_id}", Input).value = getattr(tpl, field_id) or ""
        self.query_one("#approval", Select).value = tpl.approval
        self.query_one("#docs", Input).value = str(docs) if docs else ""

    def on_button_pressed(self, event: Button.Pressed) -> None:
        if event.button.id != "save":
            self.dismiss(None)
            return
        v = {f: self.query_one(f"#{f}", Input).value.strip() for f in
             ("name", "description", "base_url", "auth_header", "auth_template", "secret_name", "secret_value", "docs")}
        if not v["name"] or not v["base_url"].startswith(("http://", "https://")):
            self.notify("Name and an http(s) base URL are required", severity="warning")
            return
        v["approval"] = self.query_one("#approval", Select).value
        self.dismiss(v)


class ReadableTree(DirectoryTree):
    """Folders plus the file types the library can read."""

    def filter_paths(self, paths):
        from ..importer import SUPPORTED
        return [p for p in paths if not p.name.startswith(".") and (p.is_dir() or p.suffix.lower() in SUPPORTED)]


class FilePicker(ModalScreen[tuple[str, list[str]] | None]):
    """Pick a file or folder (or type a URL) to import into the library, with optional #tags."""

    BINDINGS = [("escape", "dismiss(None)", "Cancel")]
    DEFAULT_CSS = """
    FilePicker .dialog { height: 90%; }
    FilePicker ReadableTree { height: 1fr; border: round $panel-lighten-2; }
    """

    def __init__(self, start: str) -> None:
        super().__init__()
        self.start = start

    def compose(self) -> ComposeResult:
        with Vertical(classes="dialog"):
            yield Static("Import into the library", classes="dialog-title")
            yield Label("Folder to browse, a file path, or a URL (enter to browse a folder)")
            yield Input(value=self.start, id="path")
            yield ReadableTree(self.start, id="tree")
            yield Label("Tags (space separated, optional)")
            yield Input(placeholder="#uap #primary", id="tags")
            with Horizontal(classes="buttons"):
                yield Button("Cancel", id="cancel")
                yield Button("Import", variant="primary", id="import")

    def on_mount(self) -> None:
        self.query_one("#tree").focus()

    def on_directory_tree_file_selected(self, event: DirectoryTree.FileSelected) -> None:
        self.query_one("#path", Input).value = str(event.path)
        self.query_one("#tags", Input).focus()

    def on_directory_tree_directory_selected(self, event: DirectoryTree.DirectorySelected) -> None:
        self.query_one("#path", Input).value = str(event.path)

    def on_input_submitted(self, event: Input.Submitted) -> None:
        from pathlib import Path
        if event.input.id == "path":
            p = Path(event.value).expanduser()
            if p.is_dir():
                self.query_one("#tree", ReadableTree).path = p
                return
        self._done()

    def on_button_pressed(self, event: Button.Pressed) -> None:
        if event.button.id == "import":
            self._done()
        else:
            self.dismiss(None)

    def _done(self) -> None:
        target = self.query_one("#path", Input).value.strip()
        tags = [t.lstrip("#") for t in self.query_one("#tags", Input).value.replace(",", " ").split() if t.strip("#")]
        if not target:
            self.notify("pick a file or folder, or type a URL", severity="warning")
            return
        self.dismiss((target, tags))


class OAuthScreen(ModalScreen[None]):
    """Finish an MCP server's OAuth login: open the URL, then paste the redirect (or let the listener catch it)."""

    BINDINGS = [("escape", "dismiss(None)", "Later")]

    def __init__(self, manager, state) -> None:
        super().__init__()
        self.manager = manager
        self.state = state

    def compose(self) -> ComposeResult:
        port = self.state.config.get("callback_port", 33418)
        with VerticalScroll(classes="dialog"):
            yield Static(f"Log in to MCP server '{self.state.name}'", classes="dialog-title")
            yield Static("1. Open this URL in your browser and sign in (c copies it to your clipboard over OSC 52):")
            yield TextArea(self.state.auth_url or "", read_only=True, soft_wrap=True, id="auth-url")
            yield Static(f"2. The browser is sent to http://localhost:{port}/callback. If that port reaches this "
                         f"machine (running locally, or ssh -L {port}:localhost:{port}) this closes by itself. "
                         "Otherwise the page will fail to load: copy the full address from the address bar and "
                         "paste it here.", classes="msg-meta")
            yield Input(placeholder=f"http://localhost:{port}/callback?code=…&state=…", id="pasted")
            with Horizontal(classes="buttons"):
                yield Button("Later", id="later")
                yield Button("Copy URL", id="copy")
                yield Button("Complete login", variant="primary", id="done")

    def on_mount(self) -> None:
        import os
        import webbrowser
        if os.environ.get("DISPLAY") or os.environ.get("WAYLAND_DISPLAY"):
            try:
                webbrowser.open(self.state.auth_url)
            except Exception:
                pass
        self.set_interval(0.5, self._check_done)
        self.query_one("#pasted", Input).focus()

    def _check_done(self) -> None:
        cb = self.state.callback
        if cb is not None and cb.done():
            self.notify(f"{self.state.name}: login received, connecting…")
            self.dismiss(None)

    def key_c(self) -> None:
        self.app.copy_to_clipboard(self.state.auth_url or "")
        self.notify("URL copied (if your terminal supports OSC 52)")

    def _finish(self) -> None:
        value = self.query_one("#pasted", Input).value.strip()
        if not value:
            self.notify("paste the address the browser was sent to", severity="warning")
            return
        try:
            self.manager.complete_login(self.state.name, value)
        except ValueError as exc:
            self.notify(str(exc), severity="error", timeout=8)
            return
        self.dismiss(None)

    def on_input_submitted(self, event: Input.Submitted) -> None:
        self._finish()

    def on_button_pressed(self, event: Button.Pressed) -> None:
        if event.button.id == "done":
            self._finish()
        elif event.button.id == "copy":
            self.key_c()
        else:
            self.dismiss(None)


class McpForm(ModalScreen[dict | None]):
    """Add or edit an MCP server."""

    BINDINGS = [("escape", "dismiss(None)", "Cancel")]

    def __init__(self, name: str = "", cfg: dict | None = None) -> None:
        super().__init__()
        self.server_name = name
        self.cfg = cfg or {}

    def compose(self) -> ComposeResult:
        c = self.cfg
        spec = c.get("url") or " ".join([c.get("command", ""), *map(str, c.get("args", []))]).strip()
        headers = "; ".join(f"{k}: {v}" for k, v in (c.get("headers") or {}).items())
        with VerticalScroll(classes="dialog"):
            yield Static("Edit MCP server" if self.server_name else "Add MCP server", classes="dialog-title")
            yield Label("Name (lowercase; tools appear as mcp__<name>__<tool>)")
            yield Input(value=self.server_name, id="name", disabled=bool(self.server_name))
            yield Label("URL for a remote server, or the command line for a local (stdio) one")
            yield Input(value=spec, placeholder="https://mcp.example.com/mcp   or   npx -y @scope/server --flag", id="spec")
            with Horizontal(classes="row"):
                yield Select([("streamable HTTP", "http"), ("SSE (legacy)", "sse")], value=c.get("transport", "http"),
                             allow_blank=False, id="transport")
                yield Select([("no auth / headers", "none"), ("OAuth login", "oauth")],
                             value=c.get("auth", "none") if c.get("auth") == "oauth" else "none", allow_blank=False,
                             id="auth")
            yield Label("Headers, 'Name: value; Name2: value2'. ${KEY} reads a key set with /key")
            yield Input(value=headers, placeholder="Authorization: Bearer ${MY_API_KEY}", id="headers")
            yield Label("OAuth scopes (optional, space separated)")
            yield Input(value=c.get("scope") or "", id="scope")
            yield Label("Approval for its tools")
            yield Select([("auto: ask unless the tool says read-only", "auto"), ("always ask", "ask"),
                          ("never ask", "never")], value=c.get("approval", "auto"), allow_blank=False, id="approval")
            with Horizontal(classes="buttons"):
                yield Button("Cancel", id="cancel")
                yield Button("Save and connect", variant="primary", id="save")

    def on_button_pressed(self, event: Button.Pressed) -> None:
        if event.button.id != "save":
            self.dismiss(None)
            return
        name = self.query_one("#name", Input).value.strip()
        spec = self.query_one("#spec", Input).value.strip()
        if not name or not spec:
            self.notify("name and URL or command are required", severity="warning")
            return
        headers = {}
        for part in self.query_one("#headers", Input).value.split(";"):
            if ":" in part:
                k, v = part.split(":", 1)
                headers[k.strip()] = v.strip()
        self.dismiss({"name": name, "spec": spec, "transport": self.query_one("#transport", Select).value,
                      "auth": self.query_one("#auth", Select).value, "headers": headers,
                      "scope": self.query_one("#scope", Input).value.strip(),
                      "approval": self.query_one("#approval", Select).value})


class CollectionForm(ModalScreen[dict | None]):
    """Create or edit a collection: name, kind, description, source and import defaults."""

    BINDINGS = [("escape", "dismiss(None)", "Cancel")]

    def __init__(self, existing=None) -> None:
        super().__init__()
        self.existing = existing

    def compose(self) -> ComposeResult:
        from ..models import COLLECTION_KINDS
        c = self.existing
        st = c.settings if c else {}
        with VerticalScroll(classes="dialog"):
            yield Static(f"Edit collection {c.name}" if c else "New collection", classes="dialog-title")
            yield Label("Name")
            yield Input(value=c.name if c else "", placeholder="UAP books", id="name")
            yield Label("Kind")
            yield Select([(k, k) for k in COLLECTION_KINDS], value=c.kind if c else "records", allow_blank=False,
                         id="kind")
            yield Label("Description (agents see it in list_collections)")
            yield Input(value=c.description if c else "", id="description")
            yield Label("Source (release page, site, shelf)")
            yield Input(value=(c.source_url or "") if c else "", placeholder="https://www.aaro.mil/…", id="source_url")
            yield Label("Import defaults")
            yield Checkbox("Extract into the graph on import (records)", value=bool(st.get("graph", False)), id="graph")
            yield Checkbox("Keep a copy of files under workspace/collections/", value=bool(st.get("copy", False)),
                           id="copy")
            yield Checkbox("Look up book details in Open Library (books)", value=bool(st.get("enrich", True)),
                           id="enrich")
            yield Checkbox("Describe images and video frames", value=bool(st.get("vision", True)), id="vision")
            yield Checkbox("Transcribe speech", value=bool(st.get("transcribe", True)), id="transcribe")
            yield Label("OCR for scanned pages")
            yield Select([("local (free, CPU)", "local"), ("hosted vision model", "hosted"), ("off", "off")],
                         value=st.get("ocr", "local"), allow_blank=False, id="ocr")
            with Horizontal(classes="buttons"):
                yield Button("Cancel", id="cancel")
                yield Button("Save", variant="primary", id="save")

    def on_button_pressed(self, event: Button.Pressed) -> None:
        if event.button.id != "save":
            self.dismiss(None)
            return
        name = self.query_one("#name", Input).value.strip()
        if not name:
            self.notify("a name is required", severity="warning")
            return
        settings = {k: self.query_one(f"#{k}", Checkbox).value for k in ("graph", "copy", "enrich", "vision", "transcribe")}
        settings["ocr"] = self.query_one("#ocr", Select).value
        self.dismiss({"name": name, "kind": self.query_one("#kind", Select).value,
                      "description": self.query_one("#description", Input).value.strip(),
                      "source_url": self.query_one("#source_url", Input).value.strip() or None, "settings": settings})


class BookForm(ModalScreen[dict | None]):
    """Edit a document's catalogue fields (books and records alike)."""

    BINDINGS = [("escape", "dismiss(None)", "Cancel")]
    FIELDS = (("title", "Title"), ("author", "Author(s)"), ("published", "Year or date"), ("publisher", "Publisher"),
              ("isbn", "ISBN"), ("series", "Series"), ("edition", "Edition"), ("language", "Language"),
              ("subjects", "Subjects (comma separated)"))

    def __init__(self, doc) -> None:
        super().__init__()
        self.doc = doc

    def compose(self) -> ComposeResult:
        d = self.doc
        book = d.meta.get("book") or {}
        values = {"title": d.title, "author": d.author or "", "published": d.published or "",
                  **{k: (", ".join(book[k]) if isinstance(book.get(k), list) else str(book.get(k) or ""))
                     for k in ("publisher", "isbn", "series", "edition", "language", "subjects")}}
        with VerticalScroll(classes="dialog"):
            yield Static(f"Catalogue: doc {d.id}", classes="dialog-title")
            for key, label in self.FIELDS:
                yield Label(label)
                yield Input(value=values.get(key, ""), id=f"f-{key}")
            if book.get("openlibrary"):
                yield Static(f"[dim]Open Library: {book['openlibrary']}[/]", markup=True)
            with Horizontal(classes="buttons"):
                yield Button("Cancel", id="cancel")
                yield Button("Look up", id="lookup")
                yield Button("Save", variant="primary", id="save")

    def on_button_pressed(self, event: Button.Pressed) -> None:
        if event.button.id == "cancel":
            self.dismiss(None)
            return
        v = {k: self.query_one(f"#f-{k}", Input).value.strip() for k, _ in self.FIELDS}
        v["lookup"] = event.button.id == "lookup"
        self.dismiss(v)


class ChoiceScreen(ModalScreen[str | None]):
    """A question with several labelled answers; returns the chosen key."""

    BINDINGS = [("escape", "dismiss(None)", "Cancel")]

    def __init__(self, question: str, choices: list[tuple[str, str, str]]) -> None:
        super().__init__()
        self.question = question
        self.choices = choices          # (key, label, variant)

    def compose(self) -> ComposeResult:
        with Vertical(classes="dialog"):
            yield Static(self.question, classes="dialog-title")
            with Horizontal(classes="buttons"):
                yield Button("Cancel", id="cancel")
                for key, label, variant in self.choices:
                    yield Button(label, variant=variant, id=f"c-{key}")

    def on_button_pressed(self, event: Button.Pressed) -> None:
        self.dismiss(None if event.button.id == "cancel" else event.button.id[2:])


class PickCollection(ModalScreen[str | None]):
    """Choose a collection (or type a new name); '' means no collection."""

    BINDINGS = [("escape", "dismiss(None)", "Cancel")]

    def __init__(self, title: str, names: list[str]) -> None:
        super().__init__()
        self.title_text = title
        self.names = names

    def compose(self) -> ComposeResult:
        with Vertical(classes="dialog"):
            yield Static(self.title_text, classes="dialog-title")
            yield Select([(n, n) for n in self.names] + [("(no collection)", "")], allow_blank=True,
                         prompt="pick a collection", id="pick")
            yield Label("…or a new collection name")
            yield Input(placeholder="new collection", id="new")
            with Horizontal(classes="buttons"):
                yield Button("Cancel", id="cancel")
                yield Button("Move", variant="primary", id="ok")

    def on_input_submitted(self, event: Input.Submitted) -> None:
        self._done()

    def on_button_pressed(self, event: Button.Pressed) -> None:
        if event.button.id == "ok":
            self._done()
        else:
            self.dismiss(None)

    def _done(self) -> None:
        new = self.query_one("#new", Input).value.strip()
        pick = self.query_one("#pick", Select).value
        if new:
            self.dismiss(new)
        elif pick is not Select.BLANK:
            self.dismiss(str(pick))
        else:
            self.notify("pick a collection or type a name", severity="warning")
