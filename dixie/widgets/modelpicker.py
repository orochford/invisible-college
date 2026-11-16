"""Model selection: LiteLLM providers + HuggingFace Hub search."""
from __future__ import annotations

from typing import TYPE_CHECKING

from textual import work
from textual.app import ComposeResult
from textual.binding import Binding
from textual.containers import Horizontal, Vertical
from textual.widgets import Button, DataTable, Input, ListItem, ListView, Select, Static

from .. import llm
from ..llm import expand_api_base
from ..hf import search_models

if TYPE_CHECKING:
    from ..app import DixieApp


class ProviderItem(ListItem):
    def __init__(self, label: str, ok: bool, examples: list[str]) -> None:
        super().__init__()
        self.model_example = examples[0] if examples else ""
        self.label_text = label
        self.ok = ok
        self.examples = examples

    def compose(self) -> ComposeResult:
        mark = "[green]●[/]" if self.ok else "[dim]○[/]"
        yield Static(f"{mark} [b]{self.label_text}[/b]  [dim]{', '.join(self.examples[:3])}[/]", markup=True)


class ModelsPane(Vertical):
    BINDINGS = [Binding("ctrl+s", "set_default", "Set default", show=True)]

    @property
    def dixie(self) -> "DixieApp":
        return self.app  # type: ignore[return-value]

    def compose(self) -> ComposeResult:
        yield Static(
            "Choose the default model from the list (local models run on this machine, hosted ones need "
            "Hugging Face credits), or type any model string below, then set it as the "
            "default or assign it to the current chat agent. Provider keys come from .env (● = configured).",
            classes="pane-help",
        )
        with Horizontal(classes="row", id="default-row"):
            yield Static("Default model:", classes="row-label")
            yield Select([], prompt="choose a model", allow_blank=True, id="default-select")
        with Horizontal(classes="row"):
            yield Input(value=self.dixie.default_model, placeholder="LiteLLM model string", id="model-input")
            yield Button("Set default", variant="primary", id="set-default")
            yield Button("→ agent", id="set-agent")
        yield Static("Aliases (agents and tools can use these names; edit with /alias in chat)", classes="pane-help")
        aliases = DataTable(id="aliases", cursor_type="row", zebra_stripes=True)
        aliases.add_columns("alias", "model", "status", "purpose")
        yield aliases
        yield ListView(id="providers")
        with Horizontal(classes="row"):
            yield Input(placeholder="Search HuggingFace Hub (text-generation, sorted by downloads)…", id="hf-query")
            yield Button("Search", id="hf-search")
        table = DataTable(id="hf-results", cursor_type="row", zebra_stripes=True)
        table.add_columns("repo", "downloads", "likes", "task", "inference")
        yield table

    async def on_mount(self) -> None:
        lv = self.query_one("#providers", ListView)
        await lv.extend([ProviderItem(label, ok, ex) for label, ok, ex in llm.configured_providers()])
        await self.refresh_aliases()

    _syncing = False

    async def refresh_aliases(self) -> None:
        table = self.query_one("#aliases", DataTable)
        table.clear()
        aliases = await self.dixie.repo.list_aliases()
        current = self.dixie.default_model
        for a in aliases:
            ok = not a.api_base or bool(expand_api_base(a.api_base))
            name = f"[b]● {a.alias}[/]" if a.alias == current else a.alias
            table.add_row(name, a.model, "[green]ready[/]" if ok else "[red]no endpoint[/]",
                          a.description, key=a.alias)
        options = []
        for a in aliases:
            ok = not a.api_base or bool(expand_api_base(a.api_base))
            where = "local" if a.api_base else "hosted"
            options.append((f"{a.alias}  ({where}{'' if ok else ', not set up'})  {a.model}", a.alias))
        if current and current not in {a.alias for a in aliases}:
            options.insert(0, (f"{current}  (model string)", current))
        sel = self.query_one("#default-select", Select)
        self._syncing = True
        try:
            sel.set_options(options)
            if current:
                sel.value = current
        finally:
            self._syncing = False

    def refresh_model(self) -> None:
        self.query_one("#model-input", Input).value = self.dixie.default_model
        self.run_worker(self.refresh_aliases(), exclusive=True, group="aliases")

    async def on_select_changed(self, event: Select.Changed) -> None:
        if event.select.id != "default-select" or self._syncing or event.value is Select.NULL:
            return
        model = str(event.value)
        if model == self.dixie.default_model:
            return
        await self.dixie.set_default_model(model)
        self.notify(f"default model: {model}")

    def on_list_view_selected(self, event: ListView.Selected) -> None:
        if isinstance(event.item, ProviderItem) and event.item.model_example:
            self.query_one("#model-input", Input).value = event.item.model_example

    def on_data_table_row_selected(self, event: DataTable.RowSelected) -> None:
        if event.row_key is None or not event.row_key.value:
            return
        if event.data_table.id == "aliases":
            self.query_one("#model-input", Input).value = event.row_key.value
        else:
            self.query_one("#model-input", Input).value = f"huggingface/{event.row_key.value}"

    async def on_input_submitted(self, event: Input.Submitted) -> None:
        if event.input.id == "hf-query":
            self.hf_search(event.value)
        elif event.input.id == "model-input":
            await self.action_set_default()

    async def on_button_pressed(self, event: Button.Pressed) -> None:
        if event.button.id == "set-default":
            await self.action_set_default()
        elif event.button.id == "set-agent":
            await self.assign_to_agent()
        elif event.button.id == "hf-search":
            self.hf_search(self.query_one("#hf-query", Input).value)

    async def action_set_default(self) -> None:
        model = self.query_one("#model-input", Input).value.strip()
        if not model:
            return
        await self.dixie.set_default_model(model)
        self.notify(f"default model: {model}")

    async def assign_to_agent(self) -> None:
        app = self.dixie
        model = self.query_one("#model-input", Input).value.strip()
        if not model or app.current_agent is None:
            self.notify("No model or no current agent", severity="warning")
            return
        app.current_agent.model = model
        updated = await app.repo.update_agent(app.current_agent)
        await app.set_current_agent(updated)
        self.notify(f"{updated.name} now uses {model}")

    @work(exclusive=True, group="hf")
    async def hf_search(self, query: str) -> None:
        table = self.query_one("#hf-results", DataTable)
        table.loading = True
        try:
            models = await search_models(query, task="text-generation", limit=30)
        except Exception as exc:
            self.notify(f"HuggingFace search failed: {exc}", severity="error")
            return
        finally:
            table.loading = False
        table.clear()
        for m in models:
            table.add_row(m.repo_id, f"{m.downloads:,}", str(m.likes), m.pipeline_tag or "",
                          "yes" if m.inference_ready else "", key=m.repo_id)
        if not models:
            self.notify("no models found", severity="warning")
