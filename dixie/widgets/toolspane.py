"""Tools tab: grant tools to agents, set approval and on/off per tool, manage integrations and API keys."""
from __future__ import annotations

from typing import TYPE_CHECKING

from textual import work
from textual.app import ComposeResult
from textual.binding import Binding
from textual.containers import Vertical
from textual.widgets import DataTable, Static

from .. import secrets
from .. import tools as toolkit
from ..integrations import install, list_templates
from ..models import Integration
from .forms import ConfirmScreen, IntegrationForm, McpForm, SecretPrompt

if TYPE_CHECKING:
    from ..app import DixieApp

APPROVAL_CYCLE = [None, "always", "never"]


class ToolsPane(Vertical):
    BINDINGS = [
        Binding("space", "toggle_grant", "Grant/revoke", show=True),
        Binding("a", "cycle_approval", "Approval"),
        Binding("x", "toggle_enabled", "On/off"),
        Binding("n", "new_integration", "New API"),
        Binding("e", "edit_integration", "Edit API"),
        Binding("k", "set_key", "Set key"),
        Binding("d", "delete_integration", "Delete API"),
        Binding("c", "mcp_connect", "MCP connect", show=False),
        Binding("l", "mcp_login", "MCP login", show=False),
        Binding("g", "mcp_grant", "Grant server", show=False),
    ]

    @property
    def dixie(self) -> "DixieApp":
        return self.app  # type: ignore[return-value]

    def compose(self) -> ComposeResult:
        yield Static("Tools · space grant/revoke for the current agent · a approval (default/always ask/never ask) "
                     "· x disable/enable everywhere", classes="pane-help", id="tools-help")
        t = DataTable(id="tools-table", cursor_type="row", zebra_stripes=True)
        t.add_columns("", "group", "tool", "approval", "status", "agents")
        yield t
        yield Static("Integrations (external APIs) · n new · e edit · k set key · d delete", classes="pane-help")
        i = DataTable(id="integrations-table", cursor_type="row", zebra_stripes=True)
        i.add_columns("name", "base url", "key", "approval", "docs")
        yield i
        yield Static("MCP servers · n add · e edit · c (re)connect · l log in again · x enable/disable · "
                     "g grant all its tools to the current agent · d remove", classes="pane-help")
        m = DataTable(id="mcp-table", cursor_type="row", zebra_stripes=True)
        m.add_columns("server", "status", "tools", "auth", "transport / command")
        yield m

    async def on_mount(self) -> None:
        await self.refresh_all()

    async def refresh_all(self) -> None:
        await self.refresh_tools()
        await self.refresh_integrations()
        await self.refresh_mcp()

    async def refresh_mcp(self) -> None:
        from ..mcp_client import FileTokenStorage, describe_config, load_config
        table = self.query_one("#mcp-table", DataTable)
        table.clear()
        mgr = getattr(self.dixie, "mcp", None)
        for name, cfg in load_config().items():
            st = mgr.servers.get(name) if mgr else None
            status = st.status if st else ("disabled" if not cfg.get("enabled", True) else "disconnected")
            color = {"connected": "green", "error": "red", "login": "yellow", "connecting": "yellow"}.get(status, "dim")
            shown = f"[{color}]{status}[/]" + (f" {st.error[:60]}" if st and st.error else "")
            auth = "oauth" + (" ✓" if FileTokenStorage(name).has_tokens else "") if cfg.get("auth") == "oauth" else (
                "headers" if cfg.get("headers") else "-")
            table.add_row(name, shown, str(len(st.tools)) if st else "-", auth, describe_config(cfg)[:60], key=name)

    async def refresh_tools(self) -> None:
        app = self.dixie
        table = self.query_one("#tools-table", DataTable)
        row = table.cursor_row
        table.clear()
        agents = await app.repo.list_agents()
        current = app.current_agent
        self.query_one("#tools-help", Static).update(
            f"Tools · current agent [b]{current.name if current else '-'}[/b] · space grant/revoke · "
            "a approval (default → always ask → never ask) · x disable/enable everywhere")
        order = {g: i for i, (g, _) in enumerate(toolkit.TOOL_GROUPS)}

        def group(name, t):
            return toolkit.tool_group(name) if t.source == "built-in" else t.source

        for name, t in sorted(toolkit.REGISTRY.items(),
                              key=lambda kv: (kv[1].source != "built-in", order.get(group(*kv), 99), kv[0])):
            ov = toolkit.OVERRIDES.get(name, {})
            ask = toolkit.needs_approval(name, t.approval)
            approval = ("ask" if ask else "auto") + (" *" if ov.get("approval") else "")
            if name == "call_api" and not ov.get("approval"):
                approval = "per API"
            table.add_row("✓" if current and name in current.tools else "", group(name, t), name, approval,
                          "on" if toolkit.is_enabled(name) else "[red]off[/]",
                          str(sum(1 for a in agents if name in a.tools)), key=name)
        if table.row_count:
            table.move_cursor(row=min(row, table.row_count - 1))

    async def refresh_integrations(self) -> None:
        table = self.query_one("#integrations-table", DataTable)
        table.clear()
        self.integrations = await self.dixie.repo.list_integrations()
        for i in self.integrations:
            key = "-" if not i.secret_name else (
                f"[green]{i.secret_name}[/]" if secrets.get(i.secret_name) else
                f"[dim]{i.secret_name} optional · k[/]" if i.key_optional else f"[red]{i.secret_name} missing · k[/]")
            table.add_row(i.name, i.base_url, key, i.approval, f"doc {i.docs_document_id}" if i.docs_document_id else "-",
                          key=i.name)

    def _focused(self) -> str | None:
        for tid in ("tools-table", "integrations-table", "mcp-table"):
            if self.query_one(f"#{tid}", DataTable).has_focus:
                return tid
        return None

    def _selected(self, tid: str) -> str | None:
        table = self.query_one(f"#{tid}", DataTable)
        if table.row_count == 0:
            return None
        return table.coordinate_to_cell_key(table.cursor_coordinate).row_key.value

    # ---------------------------------------------------------- tool actions
    async def action_toggle_grant(self) -> None:
        app = self.dixie
        name = self._selected("tools-table") if self._focused() == "tools-table" else None
        if not name or not app.current_agent:
            return
        granted = name not in app.current_agent.tools
        await app.repo.set_agent_tool(app.current_agent.id, name, granted)
        await app.set_current_agent(await app.repo.get_agent(app.current_agent.id))
        self.notify(f"{'granted' if granted else 'revoked'} {name} for {app.current_agent.name}")
        await self.refresh_tools()

    async def action_cycle_approval(self) -> None:
        name = self._selected("tools-table") if self._focused() == "tools-table" else None
        if not name:
            return
        cur = toolkit.OVERRIDES.get(name, {}).get("approval")
        nxt = APPROVAL_CYCLE[(APPROVAL_CYCLE.index(cur) + 1) % len(APPROVAL_CYCLE)]
        await self.dixie.repo.set_tool_setting(name, approval=nxt)
        await self.dixie.reload_tool_settings()
        self.notify(f"{name}: approval {nxt or 'default'}")
        await self.refresh_tools()

    async def action_toggle_enabled(self) -> None:
        if self._focused() == "mcp-table":
            await self.mcp_toggle()
            return
        name = self._selected("tools-table") if self._focused() == "tools-table" else None
        if not name:
            return
        enabled = not toolkit.is_enabled(name)
        await self.dixie.repo.set_tool_setting(name, enabled=enabled)
        await self.dixie.reload_tool_settings()
        self.notify(f"{name} {'enabled' if enabled else 'disabled for every agent'}")
        await self.refresh_tools()

    # --------------------------------------------------- integration actions
    def action_new_integration(self) -> None:
        if self._focused() == "mcp-table":
            self.edit_mcp(None)
            return
        self.edit_integration(None)

    def action_edit_integration(self) -> None:
        if self._focused() == "mcp-table" and (name := self._selected("mcp-table")):
            self.edit_mcp(name)
            return
        if self._focused() == "integrations-table" and (name := self._selected("integrations-table")):
            self.edit_integration(next(i for i in self.integrations if i.name == name))

    @work
    async def edit_integration(self, existing: Integration | None) -> None:
        app = self.dixie
        data = await app.push_screen_wait(IntegrationForm(existing, list_templates()))
        if not data:
            return
        if data["secret_name"] and data["secret_value"]:
            try:
                secrets.set_secret(data["secret_name"], data["secret_value"])
            except ValueError as exc:
                self.notify(str(exc), severity="error")
                return
        integ = Integration(name=data["name"].lower(), description=data["description"], base_url=data["base_url"],
                            auth_header=data["auth_header"] or "Authorization",
                            auth_template=data["auth_template"] or "Bearer {secret}",
                            secret_name=data["secret_name"] or None, approval=data["approval"],
                            docs_document_id=existing.docs_document_id if existing else None)
        try:
            await install(app.repo, app.rag, integ, data["docs"] or None)
        except Exception as exc:
            self.notify(f"could not save integration: {exc}", severity="error", timeout=10)
            return
        self.notify(f"integration {integ.name} saved")
        await self.refresh_integrations()
        await app.refresh_knowledge()

    def action_set_key(self) -> None:
        """Set the selected integration's key; from elsewhere in the tab, the only one still missing."""
        if self._focused() == "integrations-table" and (name := self._selected("integrations-table")):
            i = next(x for x in self.integrations if x.name == name)
        else:
            missing = [x for x in self.integrations if x.secret_name and not secrets.get(x.secret_name)]
            if len(missing) != 1:
                self.query_one("#integrations-table", DataTable).focus()
                self.notify("pick an integration in the Integrations table, then press k", severity="warning")
                return
            i = missing[0]
        if i.secret_name:
            self.set_key(i.secret_name)
        else:
            self.notify(f"{i.name} has no key name; e to edit it", severity="warning")

    @work
    async def set_key(self, key_name: str) -> None:
        value = await self.dixie.push_screen_wait(SecretPrompt(key_name))
        if value:
            try:
                secrets.set_secret(key_name, value)
            except (ValueError, OSError) as exc:
                self.notify(f"could not save {key_name}: {exc}", severity="error", timeout=10)
                return
            self.notify(f"{key_name} saved to {secrets.SECRETS_FILE}")
            await self.refresh_integrations()

    def action_delete_integration(self) -> None:
        if self._focused() == "mcp-table" and (name := self._selected("mcp-table")):
            self.remove_mcp(name)
            return
        if self._focused() == "integrations-table" and (name := self._selected("integrations-table")):
            self.delete_integration(name)

    @work
    async def delete_integration(self, name: str) -> None:
        if await self.dixie.push_screen_wait(ConfirmScreen(f"Remove integration '{name}'? Its key stays in secrets.")):
            await self.dixie.repo.delete_integration(name)
            await self.refresh_integrations()

    # ------------------------------------------------------------------- MCP
    @work
    async def edit_mcp(self, name: str | None) -> None:
        from .. import mcp_client as mc
        app = self.dixie
        cfg = mc.load_config().get(name, {}) if name else {}
        data = await app.push_screen_wait(McpForm(name or "", cfg))
        if not data:
            return
        try:
            new = mc.add_server(data["name"], data["spec"], oauth=data["auth"] == "oauth", headers=data["headers"] or None,
                                transport=data["transport"] if data["spec"].startswith("http") else None)
        except ValueError as exc:
            self.notify(str(exc), severity="error")
            return
        servers = mc.load_config()
        if data["scope"]:
            servers[data["name"]]["scope"] = data["scope"]
        if data["approval"] != "auto":
            servers[data["name"]]["approval"] = data["approval"]
        mc.save_config(servers)
        await app.mcp.reconnect(data["name"])
        self.notify(f"MCP {data['name']}: connecting ({mc.describe_config(new)})")
        await self.refresh_mcp()

    async def action_mcp_connect(self) -> None:
        if self._focused() == "mcp-table" and (name := self._selected("mcp-table")):
            await self.dixie.mcp.reconnect(name)
            await self.refresh_mcp()

    async def action_mcp_login(self) -> None:
        if self._focused() == "mcp-table" and (name := self._selected("mcp-table")):
            self.dixie.mcp.logout(name)
            await self.dixie.mcp.reconnect(name)
            self.notify(f"{name}: tokens cleared, starting a fresh login")

    async def mcp_toggle(self) -> None:
        from .. import mcp_client as mc
        name = self._selected("mcp-table")
        if not name:
            return
        servers = mc.load_config()
        enabled = not servers[name].get("enabled", True)
        servers[name]["enabled"] = enabled
        mc.save_config(servers)
        if enabled:
            self.dixie.mcp.connect(name)
        else:
            await self.dixie.mcp.disconnect(name)
            self.dixie.mcp.servers[name].status = "disabled"
        await self.refresh_mcp()

    async def action_mcp_grant(self) -> None:
        app = self.dixie
        if self._focused() != "mcp-table" or not app.current_agent:
            return
        name = self._selected("mcp-table")
        if not name:
            return
        grant = f"mcp:{name}"
        granted = grant not in app.current_agent.tools
        await app.repo.set_agent_tool(app.current_agent.id, grant, granted)
        await app.set_current_agent(await app.repo.get_agent(app.current_agent.id))
        self.notify(f"{'granted' if granted else 'revoked'} every {name} tool for {app.current_agent.name}")
        await self.refresh_tools()

    @work
    async def remove_mcp(self, name: str) -> None:
        from .. import mcp_client as mc
        if await self.dixie.push_screen_wait(ConfirmScreen(f"Remove MCP server '{name}' and its stored login?")):
            await self.dixie.mcp.disconnect(name)
            self.dixie.mcp.servers.pop(name, None)
            mc.remove_server(name)
            await self.refresh_all()
