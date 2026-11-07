"""Prompt assembly, model resolution and kanban task execution."""
from __future__ import annotations

from collections.abc import AsyncIterator
from pathlib import Path

from . import llm
from .agent_loop import Event, Final, ToolCall, ToolResult, run_agent
from .config import settings
from .models import Agent, AgentState, Task, TaskStatus
from .rag import RAG
from .repo import Repo
from .tools import ApproveFn, ToolContext

TASK_PROMPT = """You have been assigned task #{id} from the board.

Title: {title}

Description:
{description}

Complete the task fully. Return your deliverable as well-structured Markdown. If the task is
ambiguous, state the assumptions you made at the top and proceed anyway."""

ACTIVE_TOOLS = {"run_shell", "run_python", "http_get", "dns_lookup", "web_search", "rdap_lookup", "subdomains",
                "ip_info", "reverse_ip", "web_fingerprint", "js_secrets", "username_search", "leak_check"}
OSINT_TOOLS = {"username_search", "subdomains", "ip_info", "reverse_ip", "web_fingerprint", "js_secrets", "leak_check",
               "email_headers", "reddit_user", "social_lookup"}


def scope_block(scope: str | None) -> str:
    if scope and scope.strip():
        return ("Authorised engagement scope (set by the operator):\n" + scope.strip() + "\n"
                "Active testing, scanning and enumeration are permitted only against targets inside this scope. "
                "Passive research on public information is fine for anything. If a target's scope status is "
                "unclear, ask before touching it.")
    return ("No engagement scope is set. Passive research on public information is fine. Do not run active "
            "scans, probes or tests against systems; ask the operator to set a scope with /scope first.")


async def build_messages(agent: Agent, user_text: str, history: list[dict], rag: RAG | None,
                         use_rag: bool, workspace: Path | None = None,
                         scope: str | None = None) -> tuple[list[dict], int]:
    """Assemble the message list for an agent turn. Returns (messages, n_context_chunks)."""
    system = agent.system_prompt
    if agent.tools:
        system += (f"\n\nYou can call tools: {', '.join(agent.tools)}. Use them instead of guessing. "
                   f"File and shell tools operate inside the workspace {workspace or settings.workspace_path}. "
                   "Some tools need operator approval; if one is denied, carry on without it.")
        if "check_text" in agent.tools or "check_sources" in agent.tools:
            system += ("\n\nCite web sources as markdown links [title](url) in the sentence they support, and quote "
                       "the page verbatim where it matters (quotes are what earn 'verified'). For substantial answers "
                       "that cite sources, run check_text on your draft and fix or flag anything not verified or "
                       "partial before you answer.")
        if OSINT_TOOLS & set(agent.tools):
            from .osint_tools import EVIDENCE_RULES
            system += "\n\n" + EVIDENCE_RULES
        if ACTIVE_TOOLS & set(agent.tools):
            system += "\n\n" + scope_block(scope)
    n_ctx = 0
    if rag and use_rag and agent.use_rag:
        try:
            chunks = await rag.search(user_text)
        except Exception as exc:  # embedding provider missing etc. - degrade gracefully
            chunks = []
            system += f"\n\n(Knowledge base unavailable: {type(exc).__name__}: {exc})"
        if chunks:
            n_ctx = len(chunks)
            system += "\n\n" + RAG.format_context(chunks)
    messages = [{"role": "system", "content": system}, *history, {"role": "user", "content": user_text}]
    return messages, n_ctx


def model_name(agent: Agent, default_model: str | None) -> str:
    """Display name of the model an agent will use (alias or LiteLLM string)."""
    return agent.model or default_model or settings.dixie_default_model


async def resolve_model(repo: Repo, agent: Agent, default_model: str | None) -> llm.ModelRef:
    return await llm.resolve(repo, model_name(agent, default_model))


def format_tool_log(log: list[tuple[str, bool, str]]) -> str:
    if not log:
        return ""
    lines = [f"- {'✓' if ok else '✗'} `{label}` → {out.splitlines()[0][:120] if out else ''}" for label, ok, out in log]
    return "\n\n---\n**Tool calls**\n\n" + "\n".join(lines)


async def run_task(repo: Repo, rag: RAG | None, task: Task, agent: Agent, default_model: str | None,
                   approve: ApproveFn, workspace: Path, scope: str | None = None) -> AsyncIterator[Event]:
    """Run a task with an agent, yielding loop events. Persists state transitions on the task and agent."""
    await repo.set_agent_state(agent.id, AgentState.RUNNING)
    task = await repo.move_task(task.id, TaskStatus.IN_PROGRESS)
    log: list[tuple[str, bool, str]] = []
    pending: dict[str, str] = {}
    final_text = ""
    try:
        ref = await resolve_model(repo, agent, default_model)
        prompt = TASK_PROMPT.format(id=task.id, title=task.title, description=task.description or "(none)")
        messages, _ = await build_messages(agent, prompt, [], rag, use_rag=True, workspace=workspace, scope=scope)
        ctx = ToolContext(repo=repo, rag=rag, workspace=workspace, agent=agent, default_model=default_model,
                          approve=approve, task_id=task.id, max_steps=settings.dixie_max_tool_steps,
                          scope=scope, kind="task")
        async for ev in run_agent(ref, messages, ctx, agent.temperature):
            if isinstance(ev, ToolCall):
                pending[ev.id] = ev.label
            elif isinstance(ev, ToolResult):
                log.append((pending.pop(ev.id, ev.name), ev.ok, ev.output))
            elif isinstance(ev, Final):
                final_text = ev.full_text
            yield ev
    except Exception as exc:
        await repo.set_agent_state(agent.id, AgentState.ERROR)
        task = await repo.get_task(task.id) or task
        task.result = final_text + f"\n\n**Run failed:** `{type(exc).__name__}: {exc}`" + format_tool_log(log)
        task.status = TaskStatus.BACKLOG
        await repo.update_task(task)
        raise
    task = await repo.get_task(task.id) or task  # tools may have edited it during the run
    task.result = (final_text or "_(no text output)_") + format_tool_log(log)
    task.status = TaskStatus.REVIEW
    await repo.update_task(task)
    await repo.set_agent_state(agent.id, AgentState.IDLE)
