"""Tool registry for agents.

Each tool is an async function taking (ctx, **args) and returning a string for the model.
Tools flagged `approval=True` ask the user before running unless approvals are set to auto.
Filesystem and shell tools are confined to the workspace directory.
"""
from __future__ import annotations

import asyncio
import contextvars
import html
import json
import re
from collections.abc import Awaitable, Callable
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Any

from .models import Agent, TaskStatus

if TYPE_CHECKING:
    from .rag import RAG
    from .repo import Repo

MAX_OUTPUT = 12_000
MAX_DELEGATION_DEPTH = 2

ApproveFn = Callable[[Agent, str, dict], Awaitable[bool]]


class ToolError(Exception):
    """Raised by a tool for an expected failure; the message is shown to the model."""


@dataclass
class ToolContext:
    repo: "Repo"
    rag: "RAG | None"
    workspace: Path
    agent: Agent
    default_model: str | None
    approve: ApproveFn
    depth: int = 0
    task_id: int | None = None
    max_steps: int = 8
    scope: str | None = None
    kind: str = "chat"           # usage accounting: chat | task | delegate


@dataclass
class Tool:
    name: str
    description: str
    parameters: dict
    handler: Callable[..., Awaitable[str]]
    approval: bool = False
    summary_keys: tuple[str, ...] = field(default_factory=tuple)
    source: str = "built-in"
    self_approves: bool = False   # the handler runs its own approval check (e.g. call_api per integration)

    def schema(self) -> dict:
        return {"type": "function",
                "function": {"name": self.name, "description": self.description, "parameters": self.parameters}}

    def describe_call(self, args: dict) -> str:
        """Short human-readable rendering of a call, for logs and approval prompts."""
        keys = self.summary_keys or tuple(args.keys())
        parts = []
        for k in keys:
            if k in args:
                v = str(args[k]).replace("\n", " ")
                parts.append(f"{k}={v[:80] + '…' if len(v) > 80 else v}")
        return f"{self.name}({', '.join(parts)})"


REGISTRY: dict[str, Tool] = {}

# Operator overrides from the Tools tab: {name: {"enabled": bool, "approval": None|"always"|"never"}}.
OVERRIDES: dict[str, dict] = {}
# The overrides of the research area a tool call runs for (the worker serves several, each with its own
# database): set per request by tool_bridge.call_tool; unset, OVERRIDES applies.
_OVERRIDES_NOW: contextvars.ContextVar[dict | None] = contextvars.ContextVar("tool_overrides", default=None)


def use_overrides(ov: dict) -> None:
    """Overrides for the rest of this task (asyncio context): one research area's tool settings."""
    _OVERRIDES_NOW.set(ov)


def overrides() -> dict:
    ov = _OVERRIDES_NOW.get()
    return OVERRIDES if ov is None else ov


def is_enabled(name: str) -> bool:
    return overrides().get(name, {}).get("enabled", True) is not False


def needs_approval(name: str, default: bool) -> bool:
    mode = overrides().get(name, {}).get("approval")
    return True if mode == "always" else False if mode == "never" else default


def tool(name: str, description: str, properties: dict, required: list[str] | None = None,
         approval: bool = False, summary_keys: tuple[str, ...] = (), self_approves: bool = False):
    def deco(fn):
        REGISTRY[name] = Tool(
            name=name, description=description,
            parameters={"type": "object", "properties": properties, "required": required or []},
            handler=fn, approval=approval, summary_keys=summary_keys, self_approves=self_approves,
            source=("plugin:" + fn.__module__.removeprefix("dixie_plugin_")) if fn.__module__.startswith("dixie_plugin_")
            else "built-in",
        )
        return fn
    return deco


def truncate(text: str, limit: int = MAX_OUTPUT) -> str:
    if len(text) <= limit:
        return text
    return text[:limit] + f"\n\n[truncated {len(text) - limit} chars]"


SECRET_PATTERNS = (".env", ".env.*", "*.pem", "*.key", "id_rsa*", "id_ed25519*", "*.p12", "*.pfx",
                   ".netrc", ".pgpass", "credentials*", "*secret*")


def is_secret_file(p: Path) -> bool:
    return any(p.match(pat) for pat in SECRET_PATTERNS) or ".ssh" in p.parts or ".aws" in p.parts


def resolve_in_workspace(ctx: ToolContext, path: str) -> Path:
    root = ctx.workspace.resolve()
    p = (root / path).resolve() if not Path(path).is_absolute() else Path(path).resolve()
    if not p.is_relative_to(root):
        raise ToolError(f"path '{path}' is outside the workspace {root}")
    if is_secret_file(p):
        raise ToolError(f"'{path}' looks like a secrets file; agents may not read or write it")
    return p


# --------------------------------------------------------------- knowledge
def _kb(ctx: ToolContext):
    if ctx.rag is None:
        raise ToolError("knowledge base unavailable")
    return ctx.rag


TAGS_PARAM = {"type": "array", "items": {"type": "string"}}


@tool("search_knowledge", "Hybrid search over the knowledge base (meaning + exact keywords such as names, places "
      "and form numbers, re-ranked by a relevance model). Returns matching chunks with document id, title, page, "
      "tags, similarity score and relevance (0-1). By default searches the collections currently in use (all if none); "
      "restrict with tags and/or collections, or pass collections ['*'] for the whole library.",
      {"query": {"type": "string", "description": "What to look for"},
       "top_k": {"type": "integer", "description": "Number of chunks, default 5", "minimum": 1, "maximum": 20},
       "tags": {**TAGS_PARAM, "description": "Only search documents with at least one of these tags"},
       "collections": {"type": "array", "items": {"type": "string"},
                       "description": "Only these collections (names); ['*'] = everything"},
       "document_id": {"type": "integer", "description": "Only this document"}},
      ["query"], summary_keys=("query", "tags", "collections", "document_id"))
async def search_knowledge(ctx: ToolContext, query: str, top_k: int = 5, tags: list[str] | None = None,
                           collections: list[str] | None = None, document_id: int | None = None) -> str:
    ids = None
    docs = [int(document_id)] if document_id else ([] if collections else None)   # naming collections lifts a
    if collections:                                                                   # document default
        if collections == ["*"]:
            ids = []
        else:
            ids = []
            for name in collections:
                c = await ctx.repo.get_collection(name)
                if not c:
                    raise ToolError(f"no collection '{name}'; see list_collections")
                ids.append(c.id)
    chunks = await _kb(ctx).search(query, top_k, tags, ids, docs)
    if not chunks:
        return "No matches." + (" Try without the filters." if tags or collections or document_id
                                else " The knowledge base may be empty.")
    kb = _kb(ctx)
    note = f"(reranker unavailable, results in fused order: {kb.last_rerank_error})\n\n" \
        if getattr(kb, "last_rerank_error", None) else ""
    return note + "\n\n---\n\n".join(
        f"[doc {c.document_id}: {c.document_title}, {c.where}] score={c.score:.2f}"
        f"{f' relevance={c.relevance:.2f}' if c.relevance is not None else ''}"
        f"{' tags=' + ','.join(c.tags) if c.tags else ''}\n{c.content}" for c in chunks)


@tool("list_documents", "List documents in the knowledge base (id, title, tags, pages, author, collection, last "
      "update), newest first. Filter by tag, title or author substring, and/or collection.",
      {"tag": {"type": "string"}, "title_contains": {"type": "string"},
       "collection": {"type": "string", "description": "Collection name"},
       "limit": {"type": "integer", "description": "Default 50"}}, summary_keys=("tag", "title_contains", "collection"))
async def list_documents(ctx: ToolContext, tag: str | None = None, title_contains: str | None = None,
                         limit: int = 50, collection: str | None = None) -> str:
    cid = None
    if collection:
        c = await ctx.repo.get_collection(collection)
        if not c:
            raise ToolError(f"no collection '{collection}'; see list_collections")
        cid = c.id
    docs = await ctx.repo.list_documents(tag, title_contains, min(max(limit, 1), 500), collection_id=cid)
    if not docs:
        return "No documents match."
    return truncate("\n".join(
        f"{d.id}: [{d.kind}] {d.citation}" + (f" · in {d.collection_name}" if d.collection_name else "")
        + f" · tags [{', '.join(d.tags) or '-'}] · {d.page_count} pages · "
        f"{d.annotation_count} annotations · added by {d.created_by or 'you'} {d.updated_at:%Y-%m-%d}" for d in docs))


@tool("list_tags", "List all tags in the knowledge base with how many documents carry each.", {})
async def list_tags(ctx: ToolContext) -> str:
    tags = await ctx.repo.list_tags()
    return ", ".join(f"{t} ({n})" for t, n in tags) or "No tags yet."


@tool("read_document", "Read the full text of a knowledge-base document by id.",
      {"document_id": {"type": "integer"},
       "max_chars": {"type": "integer", "description": "Default 12000"}}, ["document_id"])
async def read_document(ctx: ToolContext, document_id: int, max_chars: int = 12000) -> str:
    found = await ctx.repo.get_document(document_id)
    if not found:
        raise ToolError(f"no document {document_id}")
    d, text = found
    head = f"doc {d.id}: {d.title}\ntags: {', '.join(d.tags) or '-'}\nsource: {d.source}\n\n"
    return truncate(head + text, max(500, min(max_chars, MAX_OUTPUT)))


@tool("save_note", "Save a new note into the knowledge base so any agent can retrieve it later. Saving again "
      "with the same title replaces that note.",
      {"title": {"type": "string"}, "text": {"type": "string"},
       "tags": {**TAGS_PARAM, "description": "e.g. ['osint', 'acme-corp', 'finding']"}},
      ["title", "text"], summary_keys=("title", "tags"))
async def save_note(ctx: ToolContext, title: str, text: str, tags: list[str] | None = None) -> str:
    doc_id, n = await _kb(ctx).ingest_text_id(title, f"note://{title}", text, tags, ctx.agent.name)
    return f"Saved note doc {doc_id} '{title}' ({n} chunk(s))" + (f" tags {tags}" if tags else "") + "."


COLLECTION_PARAM = {"type": "string", "description": "Collection to put it in (e.g. 'UFO books'); created if new. "
                                                     "Leave empty only for loose notes."}


async def _place(ctx: ToolContext, doc_id: int, collection: str | None) -> str:
    """Move a newly stored document into a collection and say where it is."""
    if collection:
        c = await ctx.repo.ensure_collection(collection.strip())
        await ctx.repo.set_document_collection([doc_id], c.id)
        return f" in collection '{c.name}'"
    async with ctx.repo.db.acquire() as conn:
        name = await conn.fetchval("SELECT c.name FROM documents d LEFT JOIN collections c ON c.id=d.collection_id "
                                   "WHERE d.id=$1", doc_id)
    return f" in collection '{name}'" if name else " (in no collection: use move_to_collection to shelve it)"


@tool("ingest_url", "Fetch a web article (clean text, title, author, date) and store it in the knowledge base.",
      {"url": {"type": "string"}, "tags": TAGS_PARAM, "collection": COLLECTION_PARAM}, ["url"],
      summary_keys=("url", "collection"))
async def ingest_url(ctx: ToolContext, url: str, tags: list[str] | None = None, title: str | None = None,
                     collection: str | None = None) -> str:
    if not url.startswith(("http://", "https://")):
        raise ToolError("only http(s) URLs")
    try:
        doc_id, n, src_title = await _kb(ctx).ingest_target(url, tags, ctx.agent.name)
    except ValueError as exc:
        raise ToolError(str(exc))
    if title and doc_id:
        await ctx.repo.update_document(doc_id, title=title)
    where = await _place(ctx, doc_id, collection) if doc_id else ""
    return f"Stored '{title or src_title}' as doc {doc_id} ({n} chunks){where}."


@tool("ingest_file", "Add a PDF, EPUB, Markdown, HTML or text file from the workspace to the knowledge base, "
      "keeping page or chapter structure.",
      {"path": {"type": "string", "description": "Path relative to the workspace"}, "tags": TAGS_PARAM,
       "collection": COLLECTION_PARAM},
      ["path"], summary_keys=("path", "collection"))
async def ingest_file(ctx: ToolContext, path: str, tags: list[str] | None = None, collection: str | None = None) -> str:
    p = resolve_in_workspace(ctx, path)
    if not p.is_file():
        raise ToolError(f"'{path}' is not a file")
    doc_id, n, title = await _kb(ctx).ingest_target(str(p), tags, ctx.agent.name)
    where = await _place(ctx, doc_id, collection) if doc_id else ""
    return f"Stored '{title}' as doc {doc_id} ({n} chunks){where}."


@tool("read_pages", "Read specific pages or chapters of a document, with their labels, for quoting and citing.",
      {"document_id": {"type": "integer"},
       "start": {"type": "integer", "description": "First page index, 1-based (default 1)"},
       "count": {"type": "integer", "description": "Number of pages (default 3)"}},
      ["document_id"], summary_keys=("document_id", "start", "count"))
async def read_pages(ctx: ToolContext, document_id: int, start: int = 1, count: int = 3) -> str:
    pages = await ctx.repo.get_pages(document_id)
    if not pages:
        raise ToolError(f"no document {document_id} or it has no text")
    sel = pages[max(start, 1) - 1:max(start, 1) - 1 + max(count, 1)]
    if not sel:
        raise ToolError(f"document {document_id} has {len(pages)} pages")
    return truncate(f"doc {document_id}: pages {sel[0][0] + 1}-{sel[-1][0] + 1} of {len(pages)}\n\n" + "\n\n".join(
        f"=== [{i + 1}] {'p. ' + label if label.isdigit() else label} ===\n{text}" for i, label, text in sel))


@tool("update_document", "Update a knowledge-base document: rename it, add or remove tags, or replace its text "
      "(re-embedded in place, same id).",
      {"document_id": {"type": "integer"}, "title": {"type": "string"},
       "add_tags": TAGS_PARAM, "remove_tags": TAGS_PARAM,
       "text": {"type": "string", "description": "New full text; replaces the old content"}},
      ["document_id"], summary_keys=("document_id", "title", "add_tags", "remove_tags"))
async def update_document(ctx: ToolContext, document_id: int, title: str | None = None,
                          add_tags: list[str] | None = None, remove_tags: list[str] | None = None,
                          text: str | None = None) -> str:
    d = await ctx.repo.update_document(document_id, title, add_tags, remove_tags)
    if d is None:
        raise ToolError(f"no document {document_id}")
    note = ""
    if text is not None:
        n = await _kb(ctx).rewrite(document_id, text)
        note = f", text replaced ({n} chunks)"
    return f"doc {d.id}: '{d.title}' tags [{', '.join(d.tags) or '-'}]{note}."



# --------------------------------------------------------------- annotations
def _norm(text: str) -> str:
    return re.sub(r"\s+", " ", text).strip().lower()


def locate_quote(pages: list[tuple[int, str, str]], quote: str, page_hint: int | None = None):
    """Find a quote in a document's pages: exact first, then whitespace/case-insensitive. -> (page_idx, start, end)."""
    order = sorted(pages, key=lambda p: (0 if page_hint is not None and p[0] == page_hint else 1, p[0]))
    for idx, _, text in order:
        pos = text.find(quote)
        if pos >= 0:
            return idx, pos, pos + len(quote)
    target = _norm(quote)
    if not target:
        return None
    for idx, _, text in order:
        # map normalized positions back to the original text
        norm_chars, mapping = [], []
        prev_space = False
        for i, ch in enumerate(text):
            if ch.isspace():
                if prev_space or not norm_chars:
                    continue
                norm_chars.append(" ")
                prev_space = True
            else:
                norm_chars.append(ch.lower())
                prev_space = False
            mapping.append(i)
        pos = "".join(norm_chars).find(target)
        if pos >= 0:
            return idx, mapping[pos], mapping[pos + len(target) - 1] + 1
    return None


def format_annotation(a) -> str:
    where = (f"p. {a.page_label}" if (a.page_label or "").isdigit() else a.page_label) or f"page {a.page_idx + 1}"
    quote = f' "{a.quote[:300]}"' if a.quote else ""
    note = f" — {a.note}" if a.note else ""
    tags = f" #{' #'.join(a.tags)}" if a.tags else ""
    return f"[ann {a.id}] {a.kind} · doc {a.document_id} {a.document_title}, {where}{quote}{note}{tags} (by {a.created_by})"


@tool("annotate", "Highlight a passage in a knowledge-base document and attach a note, kind and tags. The quote "
      "must be copied from the document text (read_pages); it is located automatically.",
      {"document_id": {"type": "integer"},
       "quote": {"type": "string", "description": "Exact passage from the document"},
       "note": {"type": "string"},
       "kind": {"type": "string", "enum": ["highlight", "note", "question"]},
       "tags": TAGS_PARAM,
       "page": {"type": "integer", "description": "Optional 1-based page index hint"}},
      ["document_id", "quote"], summary_keys=("document_id", "quote", "kind"))
async def annotate(ctx: ToolContext, document_id: int, quote: str, note: str = "", kind: str = "highlight",
                   tags: list[str] | None = None, page: int | None = None) -> str:
    pages = await ctx.repo.get_pages(document_id)
    if not pages:
        raise ToolError(f"no document {document_id}")
    loc = locate_quote(pages, quote, page - 1 if page else None)
    if loc is None:
        raise ToolError("quote not found in the document; copy it exactly from read_pages")
    page_idx, start, end = loc
    exact = pages[page_idx][2][start:end]
    vec = await _kb(ctx).embed_one(f"{exact}\n{note}") if ctx.rag else None
    ann_id = await ctx.repo.add_annotation(document_id, page_idx, exact, note, kind, tags, ctx.agent.name, start, end, vec)
    return format_annotation(await ctx.repo.get_annotation(ann_id))


@tool("list_annotations", "List highlights, notes and questions, optionally for one document, tag or kind.",
      {"document_id": {"type": "integer"}, "tag": {"type": "string"},
       "kind": {"type": "string", "enum": ["highlight", "note", "question"]},
       "limit": {"type": "integer", "description": "Default 50"}}, summary_keys=("document_id", "tag", "kind"))
async def list_annotations(ctx: ToolContext, document_id: int | None = None, tag: str | None = None,
                           kind: str | None = None, limit: int = 50) -> str:
    rows = await ctx.repo.list_annotations(document_id, tag, kind, min(max(limit, 1), 500))
    return truncate("\n".join(format_annotation(a) for a in rows) or "No annotations.")


@tool("search_annotations", "Semantic search over highlights and notes (what the operator and agents marked as "
      "important), optionally within one document.",
      {"query": {"type": "string"}, "document_id": {"type": "integer"},
       "top_k": {"type": "integer", "description": "Default 8"}}, ["query"], summary_keys=("query", "document_id"))
async def search_annotations(ctx: ToolContext, query: str, document_id: int | None = None, top_k: int = 8) -> str:
    vec = await _kb(ctx).embed_one(query)
    rows = await ctx.repo.search_annotations(vec, min(max(top_k, 1), 30), document_id)
    return truncate("\n".join(f"{a.score:.2f} {format_annotation(a)}" for a in rows) or "No annotations match.")


@tool("update_annotation", "Change an annotation's note or kind, or add/remove tags.",
      {"annotation_id": {"type": "integer"}, "note": {"type": "string"},
       "kind": {"type": "string", "enum": ["highlight", "note", "question"]},
       "add_tags": TAGS_PARAM, "remove_tags": TAGS_PARAM}, ["annotation_id"],
      summary_keys=("annotation_id", "kind", "add_tags"))
async def update_annotation(ctx: ToolContext, annotation_id: int, note: str | None = None, kind: str | None = None,
                            add_tags: list[str] | None = None, remove_tags: list[str] | None = None) -> str:
    cur = await ctx.repo.get_annotation(annotation_id)
    if not cur:
        raise ToolError(f"no annotation {annotation_id}")
    vec = await _kb(ctx).embed_one(f"{cur.quote}\n{note}") if (note is not None and ctx.rag) else None
    a = await ctx.repo.update_annotation(annotation_id, note, kind, add_tags, remove_tags, vec)
    return format_annotation(a)


@tool("delete_annotation", "Delete an annotation.", {"annotation_id": {"type": "integer"}}, ["annotation_id"],
      approval=True)
async def delete_annotation(ctx: ToolContext, annotation_id: int) -> str:
    if not await ctx.repo.delete_annotation(annotation_id):
        raise ToolError(f"no annotation {annotation_id}")
    return f"Deleted annotation {annotation_id}."


@tool("delete_document", "Permanently delete a knowledge-base document and its chunks.",
      {"document_id": {"type": "integer"}, "reason": {"type": "string"}},
      ["document_id"], approval=True, summary_keys=("document_id", "reason"))
async def delete_document(ctx: ToolContext, document_id: int, reason: str = "") -> str:
    found = await ctx.repo.get_document(document_id)
    if not found:
        raise ToolError(f"no document {document_id}")
    await ctx.repo.delete_document(document_id)
    return f"Deleted doc {document_id} '{found[0].title}'."


# ------------------------------------------------------------------- board
@tool("list_tasks", "List tasks on the kanban board, optionally filtered by status.",
      {"status": {"type": "string", "enum": [s.value for s in TaskStatus]}}, summary_keys=("status",))
async def list_tasks(ctx: ToolContext, status: str | None = None) -> str:
    tasks = await ctx.repo.list_tasks()
    if status:
        tasks = [t for t in tasks if t.status.value == status]
    if not tasks:
        return "No tasks."
    return "\n".join(f"#{t.id} [{t.status.value}] {t.title} (agent: {t.agent_name or '-'})"
                     + (" [has result]" if t.result else "") for t in tasks)


@tool("create_task", "Create a task on the kanban board, optionally assigned to an agent by name.",
      {"title": {"type": "string"}, "description": {"type": "string"},
       "agent": {"type": "string", "description": "Agent name to assign"},
       "status": {"type": "string", "enum": [s.value for s in TaskStatus]}},
      ["title"], summary_keys=("title", "agent"))
async def create_task(ctx: ToolContext, title: str, description: str = "", agent: str | None = None,
                      status: str = "backlog") -> str:
    agent_id = None
    if agent:
        a = await ctx.repo.get_agent_by_name(agent)
        if not a:
            raise ToolError(f"no agent named '{agent}'")
        agent_id = a.id
    t = await ctx.repo.create_task(title, description, agent_id, TaskStatus(status))
    return f"Created task #{t.id} '{t.title}' in {t.status.value}" + (f" for {t.agent_name}" if t.agent_name else "")


@tool("update_task", "Update a task: move it to another column, rename it, or append notes to its result.",
      {"task_id": {"type": "integer"},
       "status": {"type": "string", "enum": [s.value for s in TaskStatus]},
       "title": {"type": "string"},
       "append_result": {"type": "string", "description": "Markdown appended to the task's result"}},
      ["task_id"], summary_keys=("task_id", "status", "title"))
async def update_task(ctx: ToolContext, task_id: int, status: str | None = None, title: str | None = None,
                      append_result: str | None = None) -> str:
    t = await ctx.repo.get_task(task_id)
    if not t:
        raise ToolError(f"no task #{task_id}")
    if status:
        t.status = TaskStatus(status)
    if title:
        t.title = title
    if append_result:
        t.result = (t.result + "\n\n" if t.result else "") + append_result
    t = await ctx.repo.update_task(t)
    return f"Task #{t.id} is now '{t.title}' in {t.status.value}."


@tool("get_task", "Read a task's description and current result.",
      {"task_id": {"type": "integer"}}, ["task_id"])
async def get_task(ctx: ToolContext, task_id: int) -> str:
    t = await ctx.repo.get_task(task_id)
    if not t:
        raise ToolError(f"no task #{task_id}")
    return truncate(f"#{t.id} [{t.status.value}] {t.title}\nagent: {t.agent_name or '-'}\n\n"
                    f"Description:\n{t.description or '(none)'}\n\nResult:\n{t.result or '(none)'}")


# ------------------------------------------------------------------ agents
@tool("list_agents", "List the available agents with their models and purpose.", {})
async def list_agents(ctx: ToolContext) -> str:
    agents = await ctx.repo.list_agents()
    return "\n".join(f"- {a.name} (model: {a.model or 'default'}; tools: {', '.join(a.tools) or 'none'}): "
                     f"{a.system_prompt[:140]}" for a in agents)


@tool("delegate", "Hand a self-contained sub-task to another agent and get its answer back. The other agent "
      "does not see this conversation, so include all needed context in the prompt.",
      {"agent": {"type": "string", "description": "Agent name"},
       "prompt": {"type": "string", "description": "Complete instructions for the other agent"}},
      ["agent", "prompt"], summary_keys=("agent", "prompt"))
async def delegate(ctx: ToolContext, agent: str, prompt: str) -> str:
    from .agent_loop import Final, ToolCall, run_agent
    from . import llm
    from .runner import build_messages, resolve_model

    if ctx.depth >= MAX_DELEGATION_DEPTH:
        raise ToolError("delegation depth limit reached; do the work yourself")
    sub = await ctx.repo.get_agent_by_name(agent)
    if not sub:
        raise ToolError(f"no agent named '{agent}'")
    sub_ctx = ToolContext(repo=ctx.repo, rag=ctx.rag, workspace=ctx.workspace, agent=sub,
                          default_model=ctx.default_model, approve=ctx.approve, depth=ctx.depth + 1,
                          task_id=ctx.task_id, max_steps=ctx.max_steps, scope=ctx.scope, kind="delegate")
    messages, _ = await build_messages(sub, prompt, [], ctx.rag, use_rag=True, workspace=ctx.workspace,
                                       scope=ctx.scope)
    try:
        ref = await resolve_model(ctx.repo, sub, ctx.default_model)
    except llm.ModelUnavailable as exc:
        raise ToolError(str(exc))
    final, calls = "", 0
    async for ev in run_agent(ref, messages, sub_ctx, sub.temperature):
        if isinstance(ev, ToolCall):
            calls += 1
        elif isinstance(ev, Final):
            final = ev.text
    return truncate(f"[{sub.name} answered after {calls} tool call(s)]\n\n{final}")


# -------------------------------------------------------------- filesystem
@tool("list_dir", "List files and directories inside the workspace.",
      {"path": {"type": "string", "description": "Directory relative to the workspace, default '.'"}},
      summary_keys=("path",))
async def list_dir(ctx: ToolContext, path: str = ".") -> str:
    p = resolve_in_workspace(ctx, path)
    if not p.is_dir():
        raise ToolError(f"'{path}' is not a directory")
    entries = []
    for child in sorted(p.iterdir(), key=lambda c: (not c.is_dir(), c.name.lower())):
        if child.name in {".git", ".venv", "node_modules", "__pycache__"} or is_secret_file(child):
            continue
        entries.append(f"{child.name}/" if child.is_dir() else f"{child.name}  ({child.stat().st_size} B)")
    return truncate("\n".join(entries) or "(empty)")


@tool("read_file", "Read a text file inside the workspace. Returns numbered lines.",
      {"path": {"type": "string"},
       "start_line": {"type": "integer", "description": "1-based, default 1"},
       "max_lines": {"type": "integer", "description": "default 400"}},
      ["path"], summary_keys=("path", "start_line"))
async def read_file(ctx: ToolContext, path: str, start_line: int = 1, max_lines: int = 400) -> str:
    p = resolve_in_workspace(ctx, path)
    if not p.is_file():
        raise ToolError(f"'{path}' is not a file")
    lines = p.read_text(encoding="utf-8", errors="replace").splitlines()
    start = max(start_line, 1)
    chunk = lines[start - 1:start - 1 + max_lines]
    body = "\n".join(f"{start + i:5d}  {line}" for i, line in enumerate(chunk))
    more = len(lines) - (start - 1 + len(chunk))
    return truncate(body + (f"\n\n[{more} more lines]" if more > 0 else ""))


@tool("write_file", "Create or overwrite a text file inside the workspace.",
      {"path": {"type": "string"}, "content": {"type": "string"}},
      ["path", "content"], approval=True, summary_keys=("path",))
async def write_file(ctx: ToolContext, path: str, content: str) -> str:
    p = resolve_in_workspace(ctx, path)
    p.parent.mkdir(parents=True, exist_ok=True)
    p.write_text(content, encoding="utf-8")
    return f"Wrote {len(content)} chars to {p.relative_to(ctx.workspace.resolve())}."


@tool("run_shell", "Run a shell command (starting in the workspace directory) and return its exit code and output. "
      "Not sandboxed: the operator approves each command.",
      {"command": {"type": "string"},
       "timeout": {"type": "integer", "description": "Seconds, default 60, max 300"}},
      ["command"], approval=True, summary_keys=("command",))
async def run_shell(ctx: ToolContext, command: str, timeout: int = 60) -> str:
    timeout = max(1, min(int(timeout), 300))
    proc = await asyncio.create_subprocess_shell(
        command, cwd=str(ctx.workspace), stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.STDOUT)
    try:
        out, _ = await asyncio.wait_for(proc.communicate(), timeout)
    except asyncio.TimeoutError:
        proc.kill()
        await proc.wait()
        raise ToolError(f"command timed out after {timeout}s")
    return truncate(f"exit code {proc.returncode}\n\n{out.decode('utf-8', errors='replace')}")


# -------------------------------------------------------------------- web
_TAG_RE = re.compile(r"<(script|style|noscript)[^>]*>.*?</\1>|<[^>]+>", re.S | re.I)


@tool("http_get", "Fetch a URL over HTTP(S) and return its text content (HTML is stripped to text).",
      {"url": {"type": "string"}}, ["url"], summary_keys=("url",))
async def http_get(ctx: ToolContext, url: str) -> str:
    import httpx

    if not url.startswith(("http://", "https://")):
        raise ToolError("only http(s) URLs are allowed")
    async with httpx.AsyncClient(follow_redirects=True, timeout=20,
                                 headers={"User-Agent": "dixie-flatline/0.1"}) as client:
        r = await client.get(url)
    text = r.text
    if "html" in r.headers.get("content-type", ""):
        text = html.unescape(_TAG_RE.sub(" ", text))
        text = re.sub(r"[ \t]+", " ", text)
        text = re.sub(r"\n\s*\n+", "\n\n", text)
    return truncate(f"HTTP {r.status_code} {r.url}\n\n{text.strip()}")



# ------------------------------------------------------------------ models
@tool("list_models", "List the model aliases you can call with ask_model or decide, with what each is for and "
      "whether it is currently available.", {})
async def list_models(ctx: ToolContext) -> str:
    from .llm import expand_api_base

    lines = []
    for a in await ctx.repo.list_aliases():
        ok = not a.api_base or bool(expand_api_base(a.api_base))
        status = "available" if ok else f"UNAVAILABLE (set {a.api_base[4:]})"
        lines.append(f"- {a.alias}: {a.model} [{status}] {a.description}")
    return "\n".join(lines) or "No aliases configured. Raw LiteLLM model strings also work."


@tool("ask_model", "Send a one-shot prompt to another model and return its reply. Use the alias 'small' for "
      "cheap bulk work (summarise, extract, classify, translate, draft) to save cost. The other model sees "
      "only what you put in the prompt.",
      {"model": {"type": "string", "description": "Alias (small, big, jev, ...) or a LiteLLM model string"},
       "prompt": {"type": "string"},
       "system": {"type": "string", "description": "Optional system prompt"},
       "max_tokens": {"type": "integer", "description": "Default 1500"}},
      ["model", "prompt"], summary_keys=("model", "prompt"))
async def ask_model(ctx: ToolContext, model: str, prompt: str, system: str | None = None,
                    max_tokens: int = 1500) -> str:
    from . import llm

    try:
        ref = await llm.resolve(ctx.repo, model)
    except llm.ModelUnavailable as exc:
        raise ToolError(str(exc))
    messages = ([{"role": "system", "content": system}] if system else []) + [{"role": "user", "content": prompt}]
    from .agent_loop import hosted_down, mark_down, provider_down
    from .config import settings
    reason = hosted_down() if not ref.api_base and settings.dixie_fallback_model else None
    if not reason:
        try:
            text = await llm.complete(ref, messages, temperature=0.3, max_tokens=max_tokens,
                                      usage_meta=("ask_model", ctx.agent.name, ctx.task_id))
            return truncate(f"[{ref.label}]\n{text}")
        except Exception as exc:
            reason = provider_down(ref, exc)
            if not reason:
                raise
            mark_down(reason)
    off = await llm.resolve(ctx.repo, settings.dixie_fallback_model)
    text = await llm.complete(off, messages, temperature=0.3, max_tokens=min(max_tokens, settings.dixie_fallback_max_tokens),
                              usage_meta=("ask_model", ctx.agent.name, ctx.task_id))
    return truncate(f"[{off.label}, offline fallback: {ref.label} unavailable ({reason})]\n{text}")


LABELS = "ABCDEFGHIJKLMNOPQRST"
DECIDE_SYSTEM = "Make the requested decision from the supplied state. Follow the output format exactly."


def decision_messages(state: str, question: str, options: list[str], mode: str) -> list[dict]:
    """The OpenJev decision prompt (openjev.com worker.js), verbatim."""
    labels = LABELS[:len(options)]
    block = "\n".join(f"{l}. {o}" for l, o in zip(labels, options))
    if mode == "direct":
        instruction = f"Reply with exactly one option letter from: {', '.join(labels)}."
    else:
        instruction = (
            "Estimate the probability that each allowed option is the correct decision.\n"
            "Return only one JSON object mapping each option to its probability. Form every key as "
            "\"<label>: <full option text>\" using the allowed options above.\n"
            "For example, if the unrelated options were \"A. Route north\" and \"B. Route south\", valid output would be:\n"
            "{\"A: Route north\": 0.65, \"B: Route south\": 0.35}\n"
            "For the actual decision, include every supplied option exactly once and in order. Each value must be "
            "a JSON number from 0 to 1, and the probabilities must sum to 1. Output JSON only, with no markdown or "
            "explanation.")
    return [{"role": "system", "content": DECIDE_SYSTEM},
            {"role": "user", "content": f"State:\n{state}\n\nQuestion:\n{question}\n\nAllowed options:\n{block}\n\n{instruction}"}]


async def _decide_direct(ref, messages: list[dict], n: int, meta: tuple = ("decide", None, None)) -> list[float] | None:
    """Read option-letter logprobs in one token and softmax over the supplied options only."""
    import math

    import httpx
    from .llm import openai_compatible_endpoint

    ep = openai_compatible_endpoint(ref)
    if ep is None:
        return None
    base, model_id, key = ep
    labels = LABELS[:n]
    body = {"model": model_id, "messages": messages, "max_tokens": 1, "temperature": 1,
            "logprobs": True, "top_logprobs": 20, "chat_template_kwargs": {"enable_thinking": False}}
    if ref.api_base:  # self-hosted llama.cpp / LM Studio: constrain the sampled token to the labels, as OpenJev does
        body["grammar"] = "root ::= " + " | ".join(f'"{l}"' for l in labels)
    import time

    from . import usage as _usage
    started = time.monotonic()
    try:
        async with httpx.AsyncClient(timeout=120) as client:
            r = await client.post(f"{base}/chat/completions", headers={"Authorization": f"Bearer {key}"}, json=body)
    except httpx.HTTPError:
        return None
    try:
        u = r.json().get("usage") if r.status_code == 200 else None
    except ValueError:
        u = None
    await _usage.record(_usage.from_usage(u, ref.model, meta[0], meta[1], meta[2], started, ok=r.status_code == 200))
    if r.status_code != 200:
        return None
    try:
        tops = r.json()["choices"][0]["logprobs"]["content"][0]["top_logprobs"]
    except (KeyError, IndexError, TypeError):
        return None
    found = {}
    for t in tops:
        tok = t["token"].strip()
        if tok in labels and tok not in found:
            found[tok] = t["logprob"]
    if not found:
        return None
    # Options missing from top-20 get a floor below the smallest observed logprob.
    floor = min(t["logprob"] for t in tops) - 2.0
    logits = [found.get(l, floor) for l in labels]
    m = max(logits)
    ex = [math.exp(v - m) for v in logits]
    total = sum(ex)
    return [e / total for e in ex]


async def _decide_generate(ref, messages: list[dict], options: list[str],
                           meta: tuple = ("decide", None, None)) -> list[float]:
    import re as _re

    from . import llm

    text = await llm.complete(ref, messages, temperature=0, max_tokens=800, usage_meta=meta)
    text = _re.sub(r"^<think>[\s\S]*?</think>\s*", "", text.strip(), flags=_re.I)
    m = _re.search(r"\{[\s\S]*\}", text)
    if not m:
        raise ToolError(f"model did not return JSON probabilities: {text[:200]}")
    parsed = json.loads(m.group(0))
    labels = LABELS[:len(options)]
    probs = []
    for l, o in zip(labels, options):
        v = parsed.get(f"{l}: {o}")
        if v is None:  # tolerate keys that are just the label or just the option text
            v = next((val for k, val in parsed.items() if k.strip().startswith(f"{l}:") or k.strip() in {l, o}), 0)
        probs.append(max(float(v), 0.0))
    total = sum(probs) or 1.0
    return [p / total for p in probs]


@tool("decide", "Make a calibrated decision between explicit options (classification, triage, ranking a "
      "single choice, yes/no). Returns a probability for every option. Uses the OpenJev decision protocol: "
      "the local 'jev' model first, then a hosted logprob-capable fallback.",
      {"state": {"type": "string", "description": "All facts the decision depends on"},
       "question": {"type": "string"},
       "options": {"type": "array", "items": {"type": "string"}, "minItems": 2, "maxItems": 20},
       "model": {"type": "string", "description": "Optional alias/model override"}},
      ["state", "question", "options"], summary_keys=("question", "options"))
async def decide(ctx: ToolContext, state: str, question: str, options: list[str], model: str | None = None) -> str:
    from . import llm

    if not 2 <= len(options) <= 20:
        raise ToolError("decide needs between 2 and 20 options")
    candidates = [model] if model else ["jev", "decider", "small"]
    errors = []
    for name in candidates:
        try:
            ref = await llm.resolve(ctx.repo, name)
        except llm.ModelUnavailable as exc:
            errors.append(str(exc))
            continue
        meta = ("decide", ctx.agent.name, ctx.task_id)
        probs = await _decide_direct(ref, decision_messages(state, question, options, "direct"), len(options), meta)
        mode = "option logprobs"
        if probs is None:
            try:
                probs = await _decide_generate(ref, decision_messages(state, question, options, "generation"),
                                               options, meta)
                mode = "generated JSON"
            except Exception as exc:
                errors.append(f"{ref.label}: {exc}")
                continue
        ranked = sorted(zip(LABELS, options, probs), key=lambda x: -x[2])
        lines = [f"{l}. {o}: {p:.3f}" for l, o, p in ranked]
        return f"decision by {ref.label} via {mode}\n" + "\n".join(lines)
    raise ToolError("no decision model worked: " + "; ".join(errors))


# ---------------------------------------------------------------- recon
@tool("web_search", "Search the web (DuckDuckGo) and return titles, URLs and snippets.",
      {"query": {"type": "string"}, "max_results": {"type": "integer", "description": "Default 8, max 25"}},
      ["query"], summary_keys=("query",))
async def web_search(ctx: ToolContext, query: str, max_results: int = 8) -> str:
    import httpx
    from urllib.parse import parse_qs, unquote, urlparse

    async with httpx.AsyncClient(timeout=20, headers={"User-Agent": "dixie-flatline/0.1 (personal research tool)"}) as client:
        r = await client.post("https://html.duckduckgo.com/html/", data={"q": query})
    if r.status_code != 200:
        raise ToolError(f"search failed with HTTP {r.status_code}")
    results = []
    blocks = re.split(r'<div class="result results_links', r.text)[1:]
    for b in blocks:
        a = re.search(r'class="result__a"[^>]*href="([^"]+)"[^>]*>(.*?)</a>', b, re.S)
        if not a:
            continue
        href = html.unescape(a.group(1))
        if "uddg=" in href:
            href = unquote(parse_qs(urlparse(href).query).get("uddg", [href])[0])
        if "duckduckgo.com/y.js" in href:  # ads
            continue
        title = html.unescape(_TAG_RE.sub("", a.group(2))).strip()
        sn = re.search(r'class="result__snippet"[^>]*>(.*?)</a>', b, re.S)
        snippet = html.unescape(_TAG_RE.sub("", sn.group(1))).strip() if sn else ""
        results.append(f"{len(results) + 1}. {title}\n   {href}\n   {snippet}")
        if len(results) >= min(max_results, 25):
            break
    return "\n".join(results) or "No results."


@tool("dns_lookup", "Resolve DNS records for a hostname (A, AAAA, MX, NS, TXT, CNAME, SOA, CAA) or a PTR for an IP.",
      {"name": {"type": "string", "description": "Hostname or IP address"},
       "record_types": {"type": "array", "items": {"type": "string"},
                        "description": "Default A, AAAA, CNAME, MX, NS, TXT, SOA"}},
      ["name"], summary_keys=("name", "record_types"))
async def dns_lookup(ctx: ToolContext, name: str, record_types: list[str] | None = None) -> str:
    import ipaddress

    import dns.asyncresolver
    import dns.exception
    import dns.resolver
    import dns.reversename

    resolver = dns.asyncresolver.Resolver()
    resolver.lifetime = 8
    try:
        ipaddress.ip_address(name)
        targets = [(dns.reversename.from_address(name), "PTR")]
    except ValueError:
        types = [t.upper() for t in (record_types or ["A", "AAAA", "CNAME", "MX", "NS", "TXT", "SOA"])]
        targets = [(name, t) for t in types]
    out = []
    for qname, rtype in targets:
        try:
            ans = await resolver.resolve(qname, rtype)
            for rr in ans:
                out.append(f"{rtype:5} {rr.to_text()}  (ttl {ans.rrset.ttl})")
        except dns.resolver.NoAnswer:
            continue
        except dns.resolver.NXDOMAIN:
            return f"NXDOMAIN: {name} does not exist"
        except dns.exception.DNSException as exc:
            out.append(f"{rtype:5} error: {type(exc).__name__}")
    return "\n".join(out) or "No records."


@tool("rdap_lookup", "Registration data (modern WHOIS via RDAP) for a domain, IP address or ASN like AS13335: "
      "registrar, registrant org, dates, nameservers, network range, country.",
      {"query": {"type": "string"}}, ["query"], summary_keys=("query",))
async def rdap_lookup(ctx: ToolContext, query: str) -> str:
    import ipaddress

    import httpx

    q = query.strip()
    if q.upper().startswith("AS") and q[2:].isdigit():
        url = f"https://rdap.org/autnum/{q[2:]}"
    else:
        try:
            ipaddress.ip_address(q)
            url = f"https://rdap.org/ip/{q}"
        except ValueError:
            url = f"https://rdap.org/domain/{q}"
    async with httpx.AsyncClient(timeout=20, follow_redirects=True) as client:
        r = await client.get(url, headers={"Accept": "application/rdap+json"})
    if r.status_code == 404:
        return f"No RDAP record for {q}."
    if r.status_code != 200:
        raise ToolError(f"RDAP HTTP {r.status_code}")
    d = r.json()
    lines = [f"source: {r.url}"]
    for k in ("ldhName", "handle", "name", "startAddress", "endAddress", "country", "type"):
        if d.get(k):
            lines.append(f"{k}: {d[k]}")
    if d.get("cidr0_cidrs"):
        lines.append("cidr: " + ", ".join(f"{c.get('v4prefix') or c.get('v6prefix')}/{c['length']}" for c in d["cidr0_cidrs"]))
    if d.get("status"):
        lines.append("status: " + ", ".join(d["status"]))
    for ev in d.get("events", []):
        lines.append(f"{ev.get('eventAction')}: {ev.get('eventDate')}")
    for ns in d.get("nameservers", []):
        lines.append(f"nameserver: {ns.get('ldhName')}")

    def walk(entities, depth=0):
        for e in entities or []:
            roles = ",".join(e.get("roles", []))
            fn = org = email = None
            for item in (e.get("vcardArray") or [None, []])[1]:
                if item[0] == "fn":
                    fn = item[3]
                elif item[0] == "org":
                    org = item[3]
                elif item[0] == "email":
                    email = item[3]
            desc = " | ".join(x for x in (fn, org, email) if x and "REDACTED" not in str(x).upper())
            lines.append(f"{'  ' * depth}entity [{roles}] {e.get('handle', '')} {desc}".rstrip())
            walk(e.get("entities"), depth + 1)
    walk(d.get("entities"))
    return truncate("\n".join(lines))


@tool("run_python", "Run a Python 3 script in the workspace for data analysis (pandas/numpy if installed). "
      "Print what you need; stdout and stderr are returned.",
      {"code": {"type": "string"},
       "timeout": {"type": "integer", "description": "Seconds, default 120, max 600"}},
      ["code"], approval=True, summary_keys=("code",))
async def run_python(ctx: ToolContext, code: str, timeout: int = 120) -> str:
    import sys

    timeout = max(1, min(int(timeout), 600))
    proc = await asyncio.create_subprocess_exec(
        sys.executable, "-c", code, cwd=str(ctx.workspace),
        stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.STDOUT)
    try:
        out, _ = await asyncio.wait_for(proc.communicate(), timeout)
    except asyncio.TimeoutError:
        proc.kill()
        await proc.wait()
        raise ToolError(f"script timed out after {timeout}s")
    return truncate(f"exit code {proc.returncode}\n\n{out.decode('utf-8', errors='replace')}")


# ------------------------------------------------------------------ admin
SYSINFO_COMMANDS: dict[str, list[str]] = {
    "overview": ["hostname", "uname -srm", "uptime", "cat /etc/os-release | head -2"],
    "disk": ["df -h -x tmpfs -x devtmpfs -x squashfs -x overlay"],
    "memory": ["free -h"],
    "processes": ["ps -eo pid,user,%cpu,%mem,etime,comm --sort=-%mem | head -12"],
    "services": ["systemctl --failed --no-legend --no-pager || true",
                 "systemctl list-units --type=service --state=running --no-legend --no-pager | head -25"],
    "network": ["ip -brief addr", "ss -ltnH | awk '{print $4}' | sort -u | head -30"],
    "docker": ["docker ps --format '{{.Names}}  {{.Image}}  {{.Status}}'"],
    "logs": ["journalctl -p err -n 20 --no-pager 2>/dev/null || echo 'journal not readable'"],
}


@tool("system_info", "Read-only snapshot of this machine. Sections: overview, disk, memory, processes, "
      "services, network, docker, logs, all.",
      {"section": {"type": "string", "enum": list(SYSINFO_COMMANDS) + ["all"]}}, summary_keys=("section",))
async def system_info(ctx: ToolContext, section: str = "overview") -> str:
    sections = list(SYSINFO_COMMANDS) if section == "all" else [section]
    out = []
    for sec in sections:
        if sec not in SYSINFO_COMMANDS:
            raise ToolError(f"unknown section '{sec}'")
        out.append(f"## {sec}")
        for cmd in SYSINFO_COMMANDS[sec]:
            proc = await asyncio.create_subprocess_shell(
                cmd, stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.STDOUT)
            try:
                data, _ = await asyncio.wait_for(proc.communicate(), 15)
            except asyncio.TimeoutError:
                proc.kill()
                data = b"(timed out)"
            out.append(f"$ {cmd}\n{data.decode('utf-8', errors='replace').rstrip()}")
    return truncate("\n".join(out))



# ------------------------------------------------------------ integrations
@tool("list_integrations", "List the external APIs registered with the operator (name, base URL, what it is for, "
      "whether its key is set). Read an integration's docs before calling it.", {})
async def list_integrations(ctx: ToolContext) -> str:
    from . import secrets

    rows = await ctx.repo.list_integrations()
    if not rows:
        return "No integrations registered."
    return "\n".join(
        f"- {i.name}: {i.base_url} — {i.description or 'no description'} "
        f"[key {'set' if not i.secret_name or secrets.get(i.secret_name) else 'MISSING: ' + i.secret_name}; "
        f"approval {i.approval}; docs {'doc ' + str(i.docs_document_id) if i.docs_document_id else 'none'}]"
        for i in rows)


@tool("read_integration_docs", "Read the API documentation registered for an integration, or search it for a "
      "topic (endpoints, parameters, examples).",
      {"integration": {"type": "string"}, "query": {"type": "string", "description": "Optional topic to search for"}},
      ["integration"], summary_keys=("integration", "query"))
async def read_integration_docs(ctx: ToolContext, integration: str, query: str | None = None) -> str:
    i = await ctx.repo.get_integration(integration)
    if not i:
        raise ToolError(f"no integration '{integration}'")
    if not i.docs_document_id:
        return f"{i.name} has no docs registered. Base URL {i.base_url}. {i.description}"
    if query and ctx.rag is not None:
        chunks = [c for c in await ctx.rag.search(query, 6, [f"integration-{i.name.lower()}"])
                  if c.document_id == i.docs_document_id]
        if chunks:
            return truncate("\n\n---\n\n".join(c.content for c in chunks))
    found = await ctx.repo.get_document(i.docs_document_id)
    if not found:
        return "Docs document was deleted."
    return truncate(f"# {i.name} API docs (base {i.base_url})\n\n{found[1]}")


@tool("call_api", "Call a registered integration's HTTP API. Authentication is added for you; never put keys in "
      "arguments. `path` is relative to the integration's base URL.",
      {"integration": {"type": "string"},
       "method": {"type": "string", "enum": ["GET", "POST", "PUT", "PATCH", "DELETE"]},
       "path": {"type": "string", "description": "e.g. /request or /v1/items?limit=5"},
       "query": {"type": "object", "description": "Query-string parameters"},
       "json_body": {"type": "object", "description": "JSON request body"},
       "timeout": {"type": "integer", "description": "Seconds, default 60, max 300"}},
      ["integration", "method", "path"], summary_keys=("integration", "method", "path"), self_approves=True)
async def call_api(ctx: ToolContext, integration: str, method: str, path: str, query: dict | None = None,
                   json_body: dict | None = None, timeout: int = 60) -> str:
    from urllib.parse import urljoin, urlparse

    import httpx

    from . import secrets

    i = await ctx.repo.get_integration(integration)
    if not i:
        raise ToolError(f"no integration '{integration}'; see list_integrations")
    method = method.upper()
    base = i.base_url.rstrip("/") + "/"
    url = urljoin(base, path.lstrip("/"))
    if urlparse(url).netloc != urlparse(base).netloc or not url.startswith(base.rstrip("/")):
        raise ToolError("path must stay under the integration's base URL")
    secret = secrets.get(i.secret_name)
    if i.secret_name and not secret and not i.key_optional:
        raise ToolError(f"API key {i.secret_name} is not set; ask the operator to run /key {i.secret_name}")
    mode = overrides().get("call_api", {}).get("approval")
    ask = (mode == "always") or (mode != "never" and (i.approval == "always" or (i.approval == "writes" and method != "GET")))
    if ask and not await ctx.approve(ctx.agent, f"call_api:{i.name}",
                                     {"method": method, "url": url, "query": query, "json_body": json_body}):
        return "The operator denied this API call. Do not retry it."
    headers = {"User-Agent": "dixie/0.1"}
    if secret:
        headers[i.auth_header] = i.auth_template.replace("{secret}", secret)
    async with httpx.AsyncClient(timeout=max(1, min(int(timeout), 300)), follow_redirects=False) as client:
        r = await client.request(method, url, params=query, json=json_body, headers=headers)
    body = r.text
    if "json" in r.headers.get("content-type", ""):
        try:
            body = json.dumps(r.json(), indent=2, ensure_ascii=False)
        except ValueError:
            pass
    elif "html" in r.headers.get("content-type", ""):
        body = re.sub(r"\n\s*\n+", "\n\n", html.unescape(_TAG_RE.sub(" ", body)))
    if secret:
        body = body.replace(secret, "[redacted]")
    return truncate(f"HTTP {r.status_code} {method} {url}\ncontent-type: {r.headers.get('content-type', '-')}\n\n{body}")



# ------------------------------------------------------------ source checks
def _site(ctx: ToolContext) -> tuple[str, str]:
    dsn = ctx.repo.db.dsn
    return dsn, dsn.rsplit("/", 1)[-1].split("?")[0]


CITATION_SCHEMA = {"type": "object", "properties": {
    "url": {"type": "string"}, "claim": {"type": "string", "description": "The sentence attributed to the url"},
    "quote": {"type": "string", "description": "Verbatim words from the page; this is what earns 'verified'"},
    "title": {"type": "string", "description": "The title you print for the source"}},
    "required": ["url", "claim"]}
POLICY_PARAM = {"type": "string", "enum": ["open_web_research", "interactive_advisory", "customer_report_strict"],
                "description": "Default open_web_research"}


@tool("check_sources", "Verify citations by text matching against the cited pages (no model): is the page live, "
      "does the title match, is the quote in the article body as written, are the claim's figures, names and dates "
      "there. Verdicts: verified (quote found), partial (datapoints found, no quote), unsupported, unreachable, "
      "unchecked. Pages already in the knowledge base are checked against the stored text.",
      {"citations": {"type": "array", "items": CITATION_SCHEMA, "maxItems": 60}, "policy": POLICY_PARAM,
       "paraphrase": {"type": "boolean", "description": "Also ask the local jev model whether the page states the "
                                                        "claim in other words (slow; shown beside the verdict, never in it)"}},
      ["citations"], summary_keys=("citations",))
async def check_sources(ctx: ToolContext, citations: list[dict], policy: str = "open_web_research",
                        paraphrase: bool = False) -> str:
    from . import sourcecheck_host as sch

    dsn, site = _site(ctx)
    methods = ["exact_passage", "figures", "names", "dates", "regex_patterns", "jev_paraphrase"] if paraphrase else None
    try:
        res = await sch.check_citations(dsn, site, citations, policy=policy, methods=methods,
                                        document_ref=f"agent:{ctx.agent.name}", triggered_by=ctx.agent.name,
                                        deadline_s=180 if paraphrase else 90)
    except ValueError as exc:
        raise ToolError(str(exc))
    return truncate(json.dumps(sch.summarize(res), ensure_ascii=False, indent=1, default=str))


@tool("check_text", "Find every sentence with a markdown link [title](url) in a text (e.g. your draft or a report) "
      "and verify each against its page with check_sources.",
      {"text": {"type": "string"}, "policy": POLICY_PARAM}, ["text"])
async def check_text(ctx: ToolContext, text: str, policy: str = "open_web_research") -> str:
    from . import sourcecheck_host as sch

    cits = sch.citations_from_text(text)
    if not cits:
        return "No citations found: the text has no sentence with a markdown link [title](url)."
    return await check_sources(ctx, cits, policy)


@tool("check_page", "Fetch one URL through the source-check page layer: is it live (or dead, moved, paywalled, "
      "blocked, a soft 404), what text it holds, and whether it is in the knowledge base.",
      {"url": {"type": "string"}, "fresh": {"type": "boolean", "description": "Ignore recent captures"}},
      ["url"], summary_keys=("url",))
async def check_page(ctx: ToolContext, url: str, fresh: bool = False) -> str:
    from . import sourcecheck_host as sch

    dsn, site = _site(ctx)
    try:
        rec = await sch.check_page_url(dsn, site, url, fresh=fresh)
    except ValueError as exc:
        raise ToolError(str(exc))
    cap = rec.get("capture") or {}
    out = {k: rec.get(k) for k in ("url", "canonical_url", "final_url", "identity", "liveness", "quality", "page_title",
                                    "published", "article_id")}
    out["fetched_via"], out["chars"] = cap.get("method"), cap.get("chars")
    out["findings"] = [{"check": f["check"], "outcome": f["outcome"], "why": f["why"]} for f in rec.get("findings", [])]
    return json.dumps(out, ensure_ascii=False, indent=1, default=str)


# ----------------------------------------------------------------- defaults
READ_ONLY = ["search_knowledge", "list_documents", "list_tags", "list_collections", "collection_info",
             "read_document", "read_pages",
             "list_annotations", "search_annotations",
             "list_tasks", "get_task", "list_agents", "list_dir", "read_file", "sighting_search", "sighting_stats",
             "event_search", "event_get", "sky_check", "news_search", "news_feeds", "claim_lineage",
             "entity_timeline", "disputes"]
KB_WRITE = ["save_note", "update_document", "ingest_url", "ingest_file", "annotate", "update_annotation",
            "move_to_collection", "book_lookup", "news_subscribe", "news_refresh", "news_save", "news_watch"]
RECON = ["web_search", "http_get", "dns_lookup", "rdap_lookup"]
INTEGRATIONS = ["list_integrations", "read_integration_docs", "call_api"]
VERIFY = ["check_sources", "check_text", "check_page"]
GRAPH = ["graph_add", "graph_link", "graph_entity", "graph_search", "graph_neighbors", "graph_path", "graph_timeline",
         "graph_crossref", "graph_extract", "enrich_entity", "graph_audit"]
GRAPH_ADMIN = ["graph_merge", "graph_delete", "graph_unlink", "graph_cleanup", "sighting_reprocess",
               "graph_split"]
ANALYSIS = ["sighting_search", "sighting_stats", "event_search", "event_get", "sky_check",
            "case_dossier"]  # analysis_tools.py, dossier.py
MODELS = ["list_models", "ask_model", "decide"]
OSINT = ["username_search", "archive_lookup", "archive_snapshots", "archive_save", "subdomains", "ip_info",
         "reverse_ip", "web_fingerprint", "js_secrets", "leak_check", "email_headers", "reddit_user",
         "reddit_search", "social_lookup", "dork_suggest"]          # dixie/osint_tools.py
ARCHIVES = ["archive_lookup", "archive_snapshots", "archive_save"]
JOBS = ["import_folder", "fetch_files", "deep_research"]                # dixie/job_tools.py
DEFAULT_TOOLS: dict[str, list[str]] = {
    "dixie": READ_ONLY + RECON + MODELS + KB_WRITE + INTEGRATIONS + VERIFY + GRAPH + GRAPH_ADMIN + [
        "create_task", "update_task", "delegate", "delete_document", "delete_annotation"] + OSINT + JOBS,
    "researcher": READ_ONLY + KB_WRITE + VERIFY + GRAPH + ["web_search", "http_get", "ask_model", "decide"]
    + ARCHIVES + ["reddit_search", "social_lookup"] + JOBS,
    "coder": READ_ONLY + ["write_file", "run_shell", "run_python", "ask_model"],
    "grunt": ["search_knowledge", "read_file", "http_get"],
    "osint": READ_ONLY + RECON + KB_WRITE + INTEGRATIONS + VERIFY + GRAPH + ["ask_model", "decide", "run_shell",
                                                                             "create_task"] + OSINT + ["fetch_files", "import_folder"],
    "analyst": READ_ONLY + KB_WRITE + GRAPH + ["run_python", "write_file", "ask_model", "decide"],
    "admin": ["system_info", "run_shell"],
}


PRESETS: dict[str, list[str]] = {
    "read_only": READ_ONLY, "kb_write": KB_WRITE, "recon": RECON, "models": MODELS, "integrations": INTEGRATIONS,
    "verify": VERIFY, "graph": GRAPH, "graph_admin": GRAPH_ADMIN, "osint": OSINT, "archives": ARCHIVES, "jobs": JOBS,
    "analysis": ANALYSIS,
    "board": ["list_tasks", "get_task", "create_task", "update_task"],
}


TOOL_GROUPS: list[tuple[str, list[str]]] = [
    ("osint", OSINT), ("recon", RECON), ("analysis", ANALYSIS), ("library", READ_ONLY), ("library edit", KB_WRITE), ("graph", GRAPH + GRAPH_ADMIN),
    ("verify", VERIFY), ("jobs", JOBS), ("models", MODELS), ("integrations", INTEGRATIONS),
    ("board", ["create_task", "update_task", "delegate"]),
]


def tool_group(name: str) -> str:
    """The Tools screen's group for a tool: its preset, or 'other'."""
    for label, names in TOOL_GROUPS:
        if name in names:
            return label
    return "other"


def expand_tool_presets(names: list[str]) -> list[str]:
    """Expand preset names (read_only, kb_write, recon, models, board) and dedupe, keeping order."""
    out: list[str] = []
    for n in names:
        for t in PRESETS.get(n, [n]):
            if t not in out:
                out.append(t)
    return out


def default_tools_for(name: str) -> list[str]:
    return list(DEFAULT_TOOLS.get(name, READ_ONLY))


def expand_grants(names: list[str]) -> list[str]:
    """Agent tool lists may name a whole MCP server as 'mcp:<server>'; expand it to that server's tools."""
    out: list[str] = []
    for n in names:
        if n.startswith("mcp:"):
            out.extend(t for t, spec in REGISTRY.items() if spec.source == n and t not in out)
        elif n not in out:
            out.append(n)
    return out


def schemas_for(names: list[str]) -> list[dict]:
    return [REGISTRY[n].schema() for n in expand_grants(names) if n in REGISTRY and is_enabled(n)]


async def execute(ctx: ToolContext, name: str, raw_args: str | dict) -> tuple[bool, str, dict]:
    """Run a tool call. Returns (ok, output, parsed_args). Never raises for tool-level failures."""
    if name not in REGISTRY or name not in expand_grants(ctx.agent.tools):
        return False, f"Error: tool '{name}' is not available to this agent.", {}
    if not is_enabled(name):
        return False, f"Error: tool '{name}' has been disabled by the operator.", {}
    t = REGISTRY[name]
    try:
        args: dict[str, Any] = json.loads(raw_args) if isinstance(raw_args, str) and raw_args.strip() else (
            raw_args if isinstance(raw_args, dict) else {})
    except json.JSONDecodeError as exc:
        return False, f"Error: arguments were not valid JSON ({exc}).", {}
    if not t.self_approves and needs_approval(name, t.approval) and not await ctx.approve(ctx.agent, name, args):
        return False, "The user denied this action. Do not retry it; continue without it or ask the user.", args
    try:
        return True, await t.handler(ctx, **args), args
    except ToolError as exc:
        return False, f"Error: {exc}", args
    except TypeError as exc:
        return False, f"Error: bad arguments for {name}: {exc}", args
    except Exception as exc:  # surface unexpected failures to the model instead of crashing the turn
        return False, f"Error: {type(exc).__name__}: {exc}", args


# Tools defined in other modules register on import.
from . import graph_tools  # noqa: E402,F401
from . import osint_tools  # noqa: E402,F401
from . import job_tools  # noqa: E402,F401
from . import collection_tools  # noqa: E402,F401
from . import analysis_tools  # noqa: E402,F401
from . import news_tools  # noqa: E402,F401
from . import dossier  # noqa: E402,F401
from . import claims  # noqa: E402,F401
from . import disputes  # noqa: E402,F401
from . import timelines  # noqa: E402,F401
