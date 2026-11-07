"""Agent management pane."""
from __future__ import annotations

from typing import TYPE_CHECKING

from textual import work
from textual.app import ComposeResult
from textual.binding import Binding
from textual.containers import Vertical
from textual.message import Message as TMessage
from textual.widgets import DataTable, Static

from ..models import Agent, AgentState
from .forms import AgentForm, ConfirmScreen

if TYPE_CHECKING:
    from ..app import DixieApp

STATE_GLYPH = {AgentState.IDLE: "[green]●[/] idle", AgentState.RUNNING: "[yellow]⟳[/] running",
               AgentState.ERROR: "[red]✗[/] error"}


class AgentsPane(Vertical):
    BINDINGS = [
        Binding("n", "new_agent", "New"),
        Binding("e", "edit_agent", "Edit"),
        Binding("d", "delete_agent", "Delete"),
        Binding("s", "select_agent", "Chat with"),
    ]

    class AgentsChanged(TMessage):
        pass

    @property
    def dixie(self) -> "DixieApp":
        return self.app  # type: ignore[return-value]

    def compose(self) -> ComposeResult:
        yield Static("n new · e edit · d delete · s / enter: make this the chat agent", classes="pane-help")
        table = DataTable(id="agents-table", cursor_type="row", zebra_stripes=True)
        table.add_columns("", "name", "model", "rag", "temp", "tools", "state")
        yield table

    async def on_mount(self) -> None:
        await self.refresh_agents()

    async def refresh_agents(self) -> None:
        app = self.dixie
        table = self.query_one(DataTable)
        table.clear()
        self.agents = await app.repo.list_agents()
        current = app.current_agent.id if app.current_agent else None
        for a in self.agents:
            table.add_row(
                "▶" if a.id == current else "",
                a.name,
                a.model or f"[dim]{app.default_model}[/]",
                "on" if a.use_rag else "off",
                f"{a.temperature:.1f}",
                str(len(a.tools)) + (" ⚠" if {"run_shell", "run_python", "write_file"} & set(a.tools) else ""),
                STATE_GLYPH[a.state],
                key=str(a.id),
            )

    def _selected(self) -> Agent | None:
        table = self.query_one(DataTable)
        if table.row_count == 0:
            return None
        key = table.coordinate_to_cell_key(table.cursor_coordinate).row_key.value
        return next((a for a in self.agents if str(a.id) == key), None)

    def action_new_agent(self) -> None:
        self.new_agent()

    @work
    async def new_agent(self) -> None:
        app = self.dixie
        data = await app.push_screen_wait(AgentForm(default_model=app.default_model))
        if not data:
            return
        try:
            await app.repo.create_agent(**data)
        except Exception as exc:
            self.notify(f"could not create agent: {exc}", severity="error")
            return
        await self.refresh_agents()
        self.post_message(self.AgentsChanged())

    def action_edit_agent(self) -> None:
        if a := self._selected():
            self.edit_agent(a)

    @work
    async def edit_agent(self, agent: Agent) -> None:
        app = self.dixie
        data = await app.push_screen_wait(AgentForm(agent, default_model=app.default_model))
        if not data:
            return
        for k, v in data.items():
            setattr(agent, k, v)
        updated = await app.repo.update_agent(agent)
        if app.current_agent and app.current_agent.id == updated.id:
            await app.set_current_agent(updated)
        await self.refresh_agents()
        self.post_message(self.AgentsChanged())

    def action_delete_agent(self) -> None:
        if a := self._selected():
            self.delete_agent(a)

    @work
    async def delete_agent(self, agent: Agent) -> None:
        app = self.dixie
        if await app.push_screen_wait(ConfirmScreen(f"Delete agent '{agent.name}'? Tasks keep their results.")):
            await app.repo.delete_agent(agent.id)
            if app.current_agent and app.current_agent.id == agent.id:
                remaining = await app.repo.list_agents()
                await app.set_current_agent(remaining[0] if remaining else None)
            await self.refresh_agents()
            self.post_message(self.AgentsChanged())

    def action_select_agent(self) -> None:
        if a := self._selected():
            self.run_worker(self._select(a))

    async def _select(self, agent: Agent) -> None:
        await self.dixie.set_current_agent(agent)
        await self.refresh_agents()
        self.notify(f"chat agent: {agent.name}")

    def on_data_table_row_selected(self, event: DataTable.RowSelected) -> None:
        self.action_select_agent()
