"""Kanban board for tasks, with agent dispatch."""
from __future__ import annotations

from typing import TYPE_CHECKING

from textual import work
from textual.app import ComposeResult
from textual.binding import Binding
from textual.containers import Horizontal, Vertical
from textual.message import Message as TMessage
from textual.widgets import ListItem, ListView, Static

from ..models import AgentState, Task, TaskStatus
from ..agent_loop import TextDelta, ToolCall, ToolResult
from ..runner import run_task
from .forms import ConfirmScreen, TaskDetail, TaskForm

if TYPE_CHECKING:
    from ..app import DixieApp

STATUS_GLYPH = {
    TaskStatus.BACKLOG: "○",
    TaskStatus.IN_PROGRESS: "◐",
    TaskStatus.REVIEW: "◉",
    TaskStatus.DONE: "●",
}


class TaskCard(ListItem):
    def __init__(self, task: Task, running: bool = False) -> None:
        super().__init__()
        self.task_data = task
        self.running = running

    def compose(self) -> ComposeResult:
        t = self.task_data
        glyph = "[yellow]⟳[/]" if self.running else STATUS_GLYPH[t.status]
        agent = f"[cyan]@{t.agent_name}[/]" if t.agent_name else "[dim]@-[/]"
        tail = " [green]✓ result[/]" if t.result and t.status != TaskStatus.DONE else ""
        yield Static(f"{glyph} [b]#{t.id}[/b] {t.title}\n  {agent}{tail}", markup=True)


class Column(Vertical):
    def __init__(self, status: TaskStatus) -> None:
        super().__init__(classes="column")
        self.status = status

    def compose(self) -> ComposeResult:
        yield Static(self.status.label, classes="column-title", id=f"title-{self.status.value}")
        yield ListView(id=f"list-{self.status.value}")


class KanbanBoard(Vertical):
    BINDINGS = [
        Binding("n", "new_task", "New"),
        Binding("e", "edit_task", "Edit"),
        Binding("d", "delete_task", "Delete"),
        Binding("r", "run_task", "Run w/ agent"),
        Binding("left", "focus_column(-1)", "◀ col", show=False),
        Binding("right", "focus_column(1)", "col ▶", show=False),
        Binding("shift+left,left_square_bracket", "move_task(-1)", "Move ◀"),
        Binding("shift+right,right_square_bracket", "move_task(1)", "Move ▶"),
        Binding("f5", "refresh_board", "Refresh", show=False),
    ]

    class TasksChanged(TMessage):
        pass

    class TaskEvent(TMessage):
        """Something happened to a task that the chat log should mention."""

        def __init__(self, text: str, error: bool = False) -> None:
            super().__init__()
            self.text = text
            self.error = error

    def __init__(self) -> None:
        super().__init__()
        self.running: set[int] = set()

    @property
    def dixie(self) -> "DixieApp":
        return self.app  # type: ignore[return-value]

    def compose(self) -> ComposeResult:
        with Horizontal(id="columns"):
            for status in TaskStatus:
                yield Column(status)
        yield Static("n new · e edit · d delete · r run · ←/→ columns · [ ] move task · enter details",
                     classes="board-help")

    async def on_mount(self) -> None:
        await self.refresh_board()

    # ------------------------------------------------------------ rendering
    async def refresh_board(self) -> None:
        tasks = await self.dixie.repo.list_tasks()
        by_status: dict[TaskStatus, list[Task]] = {s: [] for s in TaskStatus}
        for t in tasks:
            by_status[t.status].append(t)
        for status, items in by_status.items():
            lv = self.query_one(f"#list-{status.value}", ListView)
            old_index = lv.index
            await lv.clear()
            await lv.extend([TaskCard(t, running=t.id in self.running) for t in items])
            self.query_one(f"#title-{status.value}", Static).update(f"{status.label} ({len(items)})")
            if items:
                lv.index = min(old_index or 0, len(items) - 1)

    def action_refresh_board(self) -> None:
        self.run_worker(self.refresh_board())

    def _lists(self) -> list[ListView]:
        return list(self.query(ListView))

    def _focused_list(self) -> ListView | None:
        for lv in self._lists():
            if lv.has_focus:
                return lv
        return None

    def selected_task(self) -> Task | None:
        lv = self._focused_list()
        if lv is None or lv.highlighted_child is None:
            return None
        card = lv.highlighted_child
        return card.task_data if isinstance(card, TaskCard) else None

    # ------------------------------------------------------------- actions
    def action_focus_column(self, delta: int) -> None:
        lists = self._lists()
        cur = self._focused_list()
        idx = lists.index(cur) if cur in lists else 0
        lists[(idx + delta) % len(lists)].focus()

    def action_new_task(self) -> None:
        self.new_task()

    @work
    async def new_task(self) -> None:
        app = self.dixie
        agents = await app.repo.list_agents()
        data = await app.push_screen_wait(
            TaskForm(agents, default_agent_id=app.current_agent.id if app.current_agent else None)
        )
        if data:
            t = await app.repo.create_task(data["title"], data["description"], data["agent_id"], data["status"])
            await self.refresh_board()
            self.post_message(self.TaskEvent(f"task #{t.id} **{t.title}** created in {t.status.label}"))

    def action_edit_task(self) -> None:
        if task := self.selected_task():
            self.edit_task(task)

    @work
    async def edit_task(self, task: Task) -> None:
        app = self.dixie
        agents = await app.repo.list_agents()
        data = await app.push_screen_wait(TaskForm(agents, task))
        if data:
            task.title, task.description = data["title"], data["description"]
            task.agent_id, task.status = data["agent_id"], data["status"]
            await app.repo.update_task(task)
            await self.refresh_board()

    def action_delete_task(self) -> None:
        if task := self.selected_task():
            self.delete_task(task)

    @work
    async def delete_task(self, task: Task) -> None:
        if await self.dixie.push_screen_wait(ConfirmScreen(f"Delete task #{task.id} '{task.title}'?")):
            await self.dixie.repo.delete_task(task.id)
            await self.refresh_board()

    def action_move_task(self, delta: int) -> None:
        if task := self.selected_task():
            new = task.status.next() if delta > 0 else task.status.prev()
            if new != task.status:
                self.run_worker(self._move(task, new))

    async def _move(self, task: Task, status: TaskStatus) -> None:
        await self.dixie.repo.move_task(task.id, status)
        await self.refresh_board()
        self.query_one(f"#list-{status.value}", ListView).focus()

    async def on_list_view_selected(self, event: ListView.Selected) -> None:
        if isinstance(event.item, TaskCard):
            self.open_task(event.item.task_data.id)

    @work
    async def open_task(self, task_id: int) -> None:
        app = self.dixie
        task = await app.repo.get_task(task_id)
        if not task:
            return
        action = await app.push_screen_wait(TaskDetail(task))
        if action == "run":
            self.run_task(task)
        elif action == "edit":
            self.edit_task(task)
        elif action == "done":
            await app.repo.move_task(task.id, TaskStatus.DONE)
            await self.refresh_board()

    def action_run_task(self) -> None:
        if task := self.selected_task():
            self.run_task(task)

    @work(group="run", exit_on_error=False)
    async def run_task(self, task: Task) -> None:
        app = self.dixie
        if task.id in self.running:
            self.notify(f"task #{task.id} is already running", severity="warning")
            return
        agent = await app.repo.get_agent(task.agent_id) if task.agent_id else app.current_agent
        if agent is None:
            self.notify("Assign an agent to the task first (e)", severity="warning")
            return
        self.running.add(task.id)
        await self.refresh_board()
        self.post_message(self.TaskEvent(f"**{agent.name}** picked up task #{task.id} _{task.title}_"))
        self.post_message(self.TasksChanged())
        chars = calls = 0
        labels: dict[str, str] = {}
        try:
            async for ev in run_task(app.repo, app.rag, task, agent, app.default_model,
                                     approve=app.approve, workspace=app.workspace, scope=app.scope):
                if isinstance(ev, TextDelta):
                    chars += len(ev.text)
                elif isinstance(ev, ToolCall):
                    calls += 1
                    labels[ev.id] = ev.label
                elif isinstance(ev, ToolResult):
                    mark = "⚙" if ev.ok else "✗"
                    self.post_message(self.TaskEvent(f"{mark} #{task.id} {agent.name}: `{labels.get(ev.id, ev.name)}`"))
                    await self.refresh_board()  # tools may have created or moved tasks
        except Exception as exc:
            self.post_message(self.TaskEvent(
                f"**{agent.name}** failed task #{task.id}: `{type(exc).__name__}: {exc}`", error=True))
        else:
            self.post_message(self.TaskEvent(
                f"**{agent.name}** finished task #{task.id} _{task.title}_ ({chars} chars, {calls} tool calls) → Review. "
                f"Open it on the board to read the result."))
        finally:
            self.running.discard(task.id)
            await self.refresh_board()
            self.post_message(self.TasksChanged())
