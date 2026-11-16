"""Headless end-to-end smoke test against the docker-compose Postgres."""
import os
import uuid

import asyncpg
import pytest

from dixie.app import DixieApp
from dixie.models import TaskStatus
from dixie.widgets.chat import ChatBubble, ChatPane
from dixie.widgets.kanban import KanbanBoard, TaskCard
from dixie.widgets.agents import AgentsPane

async def test_boot_and_navigate(dsn):
    app = DixieApp(dsn=dsn)
    async with app.run_test(size=(160, 50)) as pilot:
        await pilot.pause()
        assert app.current_agent is not None and app.current_agent.name == "dixie"
        assert len(await app.repo.list_agents()) == 7

        # slash command creates a task; the board picks it up
        chat_input = app.query_one("#chat-input")
        chat_input.focus()
        await pilot.press(*"/task Write the README :: cover install and keys")
        await pilot.press("enter")
        await pilot.pause()
        tasks = await app.repo.list_tasks()
        assert [t.title for t in tasks] == ["Write the README"]
        assert tasks[0].agent_name == "dixie"
        board = app.query_one(KanbanBoard)
        await pilot.pause()
        assert len(board.query(TaskCard)) == 1

        # move it right with the board focused
        await pilot.press("f2")
        await pilot.pause()
        board.query_one("#list-backlog").focus()
        await pilot.press("right_square_bracket")
        await pilot.pause(0.2)
        t = await app.repo.get_task(tasks[0].id)
        assert t.status == TaskStatus.IN_PROGRESS

        # agent switching + model setting via slash commands
        chat_input.focus()
        await pilot.press(*"/agent coder")
        await pilot.press("enter")
        await pilot.pause()
        assert app.current_agent.name == "coder"
        await pilot.press(*"/model ollama/llama3.1")
        await pilot.press("enter")
        await pilot.pause()
        assert app.default_model == "ollama/llama3.1"
        assert await app.repo.get_setting("default_model") == "ollama/llama3.1"

        # tabs render without exploding
        for key in ("f3", "f4", "f5", "f1"):
            await pilot.press(key)
            await pilot.pause()
        assert app.query_one(AgentsPane).query_one("#agents-table").row_count == 7

        # a chat turn with an unreachable model surfaces an error bubble instead of crashing
        await pilot.press(*"hello there")
        await pilot.press("enter")
        await pilot.pause(2.0)
        await app.workers.wait_for_complete()
        bubbles = app.query(ChatBubble)
        assert any("msg-error" in b.classes for b in bubbles)
        # the user message was persisted
        conv = await app.repo.get_or_create_conversation("console")
        assert [m.role for m in conv.messages] == ["user"]


async def test_rag_roundtrip_with_fake_embeddings(dsn, monkeypatch):
    """Ingest + search through pgvector using a deterministic fake embedder."""
    import dixie.llm as llm
    from dixie.config import settings

    dim = settings.dixie_embedding_dim

    async def fake_embed(model, texts):
        out = []
        for t in texts:
            v = [0.0] * dim
            for i, ch in enumerate(t.encode()):
                v[(i * 31 + ch) % dim] += 1.0
            out.append(v)
        return out

    monkeypatch.setattr(llm, "embed", fake_embed)
    app = DixieApp(dsn=dsn)
    async with app.run_test(size=(160, 50)) as pilot:
        await pilot.pause()
        n = await app.rag.ingest_text("notes", "mem://notes", "The flatline laughed.\n\nCase jacked in.")
        assert n == 1
        docs = await app.repo.list_documents()
        assert docs[0].title == "notes" and docs[0].chunk_count == 1
        hits = await app.rag.search("The flatline laughed.")
        assert hits and hits[0].document_title == "notes"
        assert 0.0 <= hits[0].score <= 1.0001


async def test_knowledge_crud_tools(dsn, monkeypatch):
    """Agents can create, list, read, tag, rename, rewrite, filter and delete knowledge documents."""
    import dixie.llm as llm
    from dixie import tools as T
    from dixie.config import settings

    dim = settings.dixie_embedding_dim

    async def fake_embed(model, texts):
        out = []
        for t in texts:
            v = [0.0] * dim
            for i, ch in enumerate(t.lower().encode()):
                v[(i * 7 + ch) % dim] += 1.0
            out.append(v)
        return out

    monkeypatch.setattr(llm, "embed", fake_embed)
    app = DixieApp(dsn=dsn)
    async with app.run_test(size=(160, 50)) as pilot:
        await pilot.pause()
        agent = await app.repo.get_agent_by_name("dixie")
        approvals = []

        async def approve(a, name, args):
            approvals.append(name)
            return True

        ctx = T.ToolContext(repo=app.repo, rag=app.rag, workspace=app.workspace, agent=agent,
                            default_model=None, approve=approve)
        ok, out, _ = await T.execute(ctx, "save_note", {"title": "Acme subdomains",
                                                        "text": "vpn.acme.test and mail.acme.test resolve.",
                                                        "tags": ["OSINT", "#acme"]})
        assert ok, out
        doc_id = int(out.split("doc ")[1].split()[0])
        await T.execute(ctx, "save_note", {"title": "Unrelated", "text": "Cooking pasta takes ten minutes.",
                                           "tags": ["misc"]})

        ok, out, _ = await T.execute(ctx, "list_documents", {"tag": "acme"})
        assert ok and "Acme subdomains" in out and "Unrelated" not in out and "by dixie" in out
        ok, out, _ = await T.execute(ctx, "list_tags", {})
        assert "osint (1)" in out and "acme (1)" in out

        ok, out, _ = await T.execute(ctx, "search_knowledge", {"query": "pasta", "tags": ["acme"]})
        assert ok and "Unrelated" not in out and "Acme subdomains" in out

        ok, out, _ = await T.execute(ctx, "update_document", {"document_id": doc_id, "title": "Acme hosts",
                                                              "add_tags": ["confirmed"], "remove_tags": ["osint"],
                                                              "text": "vpn.acme.test is a Fortinet VPN."})
        assert ok and "Acme hosts" in out and "confirmed" in out and "osint" not in out
        ok, out, _ = await T.execute(ctx, "read_document", {"document_id": doc_id})
        assert "Fortinet" in out and "mail.acme" not in out

        ok, out, _ = await T.execute(ctx, "delete_document", {"document_id": doc_id, "reason": "test"})
        assert ok and approvals == ["delete_document"]
        assert await app.repo.get_document(doc_id) is None


async def test_models_tab_default_dropdown(dsn, monkeypatch):
    from textual.widgets import Select
    from dixie.widgets.modelpicker import ModelsPane
    monkeypatch.setenv("OFFLINE_API_BASE", "http://127.0.0.1:8083/v1")
    app = DixieApp(dsn=dsn)
    async with app.run_test(size=(160, 50)) as pilot:
        await pilot.pause(0.5)
        pane = app.query_one(ModelsPane)
        await pane.refresh_aliases()
        sel = pane.query_one("#default-select", Select)
        values = [v for _, v in sel._options if v is not Select.NULL]
        assert "offline" in values and "big" in values
        assert sel.value == app.default_model                      # shows the current default
        sel.value = "offline"                                      # what picking it from the list does
        await pilot.pause(0.5)
        assert app.default_model == "offline"
        assert await app.repo.get_setting("default_model") == "offline"
        app.default_model = "big"
        await app.set_default_model("big")                          # /model elsewhere keeps the list in step
        await pilot.pause(0.5)
        assert sel.value == "big"
