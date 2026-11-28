"""Web UI: chat with the profile's agent in the browser.

/chat                            the chat page
GET  /chat/list                  conversations, newest first
GET  /chat/c/<id>                one conversation's messages
POST /chat/new                   {title?} -> {id}
POST /chat/send                  {conversation_id, text} -> the turn as a stream of JSON lines
GET  /chat/c/<id>/live?from=N    re-attach to a turn still running (after a page reload)
POST /chat/approve               {id, allow}: answer a tool approval
POST /chat/stop                  {conversation_id}: stop the running turn (what was written so far is kept)
POST /chat/feedback              {message_id, value: 1 | -1 | 0}: thumbs up/down on an answer (message_feedback)
GET  /chat/sources?refs=[...]    source cards (title, page, excerpt) for an answer's [doc N p. X] citations
GET  /chat/list?q=...            conversations whose title or messages contain q, with a snippet
GET  /chat/list?agent=<id>       one agent's conversations (those without their own agent count as the current one's)
POST /chat/new                   also takes {agent_id?, model?}: the conversation's own agent and model alias
POST /chat/update                {id, title?, pinned?, agent_id?, model?}: rename, pin, set or clear (null) agent/model
POST /chat/delete                {ids: [...]}: delete conversations, their messages and side questions
GET  /chat/mentions?q=...        the @ picker: documents, graph entities, incidents (web_home.search)
GET  /chat/c/<id>/side           the conversation's side-question thread
GET  /chat/todos                 open tasks on the kanban board (the composer's task indicator)

A conversation runs with its own agent and model when set (conversations.agent_id / model, migration 0004), else
the current agent and the agent's model or the default model. @[doc 12: Title], @[entity 5: Name] and
@[incident 9: Place] tokens in a prompt are spelled out for the model in the system message (expand_mentions).
/chat/send with `side_of: <conversation id>` (instead of conversation_id) asks a side question: it goes into that
conversation's side thread (conversations.parent_id), sees the parent's last SIDE_CONTEXT messages, runs
read-only, and adds nothing to the parent. The paperclip uploads through /add/upload (collection "Chat uploads").

/chat/send also takes `from: <message id>` (one of the conversation's prompts): that prompt and everything after
it are deleted first, which is how the page retries the last answer and edits an earlier prompt.
GET  /doc/<id>/chat              the reader's Ask panel: that document's latest conversation (or none yet)
POST /doc/<id>/note              {page, question, answer, model}: keep an Ask answer as a note on that page

The reader's Ask panel uses the same send/stream routes with `doc: {id, page}`: the turn gets the document and
the page being read as context, searches that document by default (the whole library when asked), and runs
with read-only tools only, so it never asks for approval. Those conversations carry conversations.document_id.

The turn runs the same agent loop as the terminal chat (runner.build_messages + agent_loop.run_agent) with
the profile's current agent, model, library scope and settings, and saves to the same conversations table, so
the terminal sees web turns and the other way round.

Approvals: the web asks for every tool that needs approval, even when the terminal is set to approve
automatically, so it is never more permissive than the terminal. Unanswered requests are denied after
APPROVAL_TIMEOUT seconds. Tools of MCP servers run on the terminal's own connections and are not offered here.

Every route needs the token; POSTs must be JSON and come from this page's own origin.

The Go server serves these routes now (internal/web/pages_chat.go, chat_turn.go; the agent.run job in
chat_trigger.go), with the page template in webassets/chat.html. This module still answers when the setting
go_routes_off sends /chat/ back to Python, and jobs_runner.run_agent_run (--kinds agent.run) uses run_turn.
"""
from __future__ import annotations

import asyncio
import dataclasses
import json
import re
import secrets
import time
from urllib.parse import urlsplit

from .assets import asset

PAGE = ("chat", "Chat", "Talk to the agent: the same tools, library and history as the terminal.")

APPROVAL_TIMEOUT = 600
HISTORY = 30             # user/assistant messages sent back to the model, as in the terminal
RESULT_CHARS = 4000      # tool output shown in the page


def _jsonable(d):
    return json.loads(json.dumps(d, default=str))


class Turn:
    """One running agent turn: its events, so a reloaded page can pick up where it was."""

    def __init__(self, conv_id: int) -> None:
        self.conv_id = conv_id
        self.events: list[dict] = []
        self.done = False
        self.cond = asyncio.Condition()
        self.task: asyncio.Task | None = None

    async def emit(self, ev: dict) -> None:
        async with self.cond:
            self.events.append(ev)
            self.cond.notify_all()

    async def finish(self) -> None:
        async with self.cond:
            self.done = True
            self.cond.notify_all()

    async def stream(self, start: int = 0):
        i = start
        while True:
            async with self.cond:
                while i >= len(self.events) and not self.done:
                    await self.cond.wait()
                batch, done = self.events[i:], self.done
            for ev in batch:
                yield json.dumps(ev, default=str) + "\n"
            i += len(batch)
            if done and i >= len(self.events):
                return


def history_from(messages) -> list[dict]:
    """User/assistant history for the model, merging consecutive assistant segments (as the terminal does)."""
    out: list[dict] = []
    for m in messages[-HISTORY:]:
        if m.role not in {"user", "assistant"}:
            continue
        if out and out[-1]["role"] == m.role == "assistant":
            out[-1]["content"] += "\n\n" + m.content
        else:
            out.append({"role": m.role, "content": m.content})
    return out


def trimmed_count(messages) -> int:
    """How many earlier user/assistant messages history_from leaves out of what the model sees."""
    return sum(1 for m in messages[:-HISTORY] if m.role in {"user", "assistant"}) if len(messages) > HISTORY else 0


def web_agent(agent):
    """The agent with tools the web can't run removed: MCP tools live on the terminal's connections."""
    from . import tools as toolkit
    names = toolkit.expand_grants(agent.tools)
    keep = [n for n in names if not str(getattr(toolkit.REGISTRY.get(n), "source", "")).startswith("mcp:")]
    return dataclasses.replace(agent, tools=keep), sorted(set(names) - set(keep))


async def chat_settings(repo, profile) -> dict:
    """The terminal's chat settings, read fresh: agent, model, scopes, step allowance."""
    from .config import settings
    agent_name = await repo.get_setting(profile.setting_key("current_agent"), profile.default_agent)
    agents = await repo.list_agents()
    agent = next((a for a in agents if a.name == agent_name), agents[0] if agents else None)
    base = profile.default_model or settings.dixie_default_model
    lib = []
    try:
        lib = [int(i) for i in json.loads(await repo.get_setting("library_scope", "[]") or "[]")]
    except (ValueError, TypeError):
        pass
    try:
        steps = int(await repo.get_setting("max_tool_steps", str(settings.dixie_max_tool_steps))
                    or settings.dixie_max_tool_steps)
    except ValueError:
        steps = settings.dixie_max_tool_steps
    return {"agent": agent, "default_model": await repo.get_setting("default_model", base) or base,
            "scope": await repo.get_setting("scope") or None, "library_scope": lib, "max_steps": steps}


async def model_command(repo, cfg: dict, arg: str) -> str:
    """`/model` lists the choices; `/model <alias>` sets the default model the terminal uses too."""
    from . import llm
    if arg:
        try:
            ref = await llm.resolve(repo, arg)
        except llm.ModelUnavailable as exc:
            return f"Can't use `{arg}`: {exc}"
        await repo.set_setting("default_model", arg)
        return (f"Default model set to **{arg}** (`{ref.model}`). The terminal picks this up when it next starts "
                f"(or use `/model` there).")
    lines = [f"Current default model: **{cfg['default_model']}**", "", "Choose with `/model <name>`:"]
    for a in await repo.list_aliases():
        ok = not a.api_base or bool(llm.expand_api_base(a.api_base))
        where = "local" if a.api_base else "hosted"
        lines.append(f"- **{a.alias}** ({where}{'' if ok else ', not set up'}): {a.description}")
    return "\n".join(lines)


DOC_PAGE_CHARS = 6000


async def doc_context(repo, doc_id: int, page_idx: int | None) -> dict | None:
    """What the Ask panel tells the model about the open document and the page on screen."""
    async with repo.db.acquire() as c:
        d = await c.fetchrow("SELECT d.id, d.title, d.author, d.published, d.kind, c.name AS collection, "
                             "d.collection_id, (SELECT count(*) FROM documents x WHERE x.collection_id=d.collection_id) "
                             "AS coll_docs, "
                             "(SELECT count(*) FROM doc_pages p WHERE p.document_id=d.id) AS pages "
                             "FROM documents d LEFT JOIN collections c ON c.id=d.collection_id WHERE d.id=$1", doc_id)
        if d is None:
            return None
        p = None
        if page_idx is not None:
            p = await c.fetchrow("SELECT idx, label, text FROM doc_pages WHERE document_id=$1 AND idx=$2",
                                 doc_id, page_idx)
    return {**dict(d), "page": dict(p) if p else None}


def doc_note(d: dict, scope: str = "doc") -> str:
    who = ", ".join(str(x) for x in (d.get("author"), d.get("published")) if x)
    head = (f"The user is reading document {d['id']}: \"{d['title']}\"" + (f" ({who})" if who else "")
            + f", {d['pages']} page(s), in {d.get('collection') or 'no collection'}.")
    page = ""
    if d.get("page"):
        text = (d["page"]["text"] or "").strip()
        if len(text) > DOC_PAGE_CHARS:
            text = text[:DOC_PAGE_CHARS] + "\n[… page continues]"
        page = (f"\n\nThe page on screen is p. {d['page']['label']} (page index {d['page']['idx']}):\n"
                f"<page>\n{text}\n</page>")
    cite = ("Cite pages of this document as [p. LABEL] with the page label exactly as shown, e.g. [p. 12], and "
            "pages of other documents as [doc ID p. LABEL], e.g. [doc 451 p. 426].")
    if scope == "collection":
        return (f"{head}{page}\n\nThe user is asking about the whole collection \"{d.get('collection')}\" "
                f"({d.get('coll_docs')} documents), not just this document. search_knowledge searches that "
                "collection by default; list_documents(collection=...) and read_pages(document_id=..., start=...) "
                "read its documents. Answer across the collection and say which documents each point comes from. "
                f"{cite} Search everything with search_knowledge(collections=['*']) only when asked, and say so. "
                "If the collection doesn't answer it, say so.")
    if scope == "library":
        return (f"{head}{page}\n\nThe user is asking about the whole library, starting from this document. "
                "search_knowledge searches everything. Say which documents each point comes from. "
                f"{cite} If the library doesn't answer it, say so.")
    return (f"{head}{page}\n\nAnswer from this document first. search_knowledge searches this document by "
            f"default; read_pages(document_id={d['id']}, start=<page number>) reads other parts of it. {cite} When "
            "the document doesn't answer, or the user asks about the wider library, search everything with "
            "search_knowledge(collections=['*']) and say plainly that the answer comes from other documents. "
            "If neither has it, say so.")


def reader_agent(agent):
    """The Ask panel's agent: the current agent's prompt and model with read-only tools that need no approval."""
    from . import tools as toolkit
    keep = [n for n in toolkit.READ_ONLY if n in toolkit.REGISTRY
            and not toolkit.needs_approval(n, toolkit.REGISTRY[n].approval)]
    return dataclasses.replace(agent, tools=keep)


CONV_COLS = "id, title, document_id, agent_id, model, pinned, parent_id, created_at, updated_at"


async def conv_row(repo, cid: int) -> dict | None:
    async with repo.db.acquire() as c:
        r = await c.fetchrow(f"SELECT {CONV_COLS} FROM conversations WHERE id=$1", cid)
    return dict(r) if r else None


async def conv_settings(repo, profile, conv: dict | None) -> dict:
    """chat_settings with the conversation's own agent and model applied: its agent_id when set (and the agent
    still exists), else the current agent; its model when set, else the agent's model or the default model."""
    cfg = await chat_settings(repo, profile)
    cfg["default_agent"] = cfg["agent"]
    cfg["model_override"] = None
    if conv and conv.get("agent_id"):
        a = await repo.get_agent(conv["agent_id"])
        if a is not None:
            cfg["agent"] = a
    if conv and conv.get("model") and cfg["agent"] is not None:
        cfg["model_override"] = conv["model"]
        cfg["agent"] = dataclasses.replace(cfg["agent"], model=conv["model"])
    return cfg


MENTION = re.compile(r"@\[(doc|entity|incident) (\d{1,9})(?::[^\]\n]*)?\]")
MENTION_MAX = 8
ENTITY_CARD_CHARS = 3000


async def expand_mentions(repo, text: str) -> str:
    """What the model is told about the records the message references with @[doc 12: Title], @[entity 5: Name]
    or @[incident 9: Place]: a document's title, collection and how to read it; an entity's card; an incident's
    summary. Empty when the message has none (or none that exist)."""
    seen, out = set(), []
    for kind, rid in MENTION.findall(text):
        if (kind, rid) in seen or len(seen) >= MENTION_MAX:
            continue
        seen.add((kind, rid))
        rid = int(rid)
        async with repo.db.acquire() as c:
            if kind == "doc":
                d = await c.fetchrow(
                    "SELECT d.id, d.title, d.author, d.published, coalesce(c.name, '') AS coll, "
                    "(SELECT count(*) FROM doc_pages p WHERE p.document_id=d.id) AS pages "
                    "FROM documents d LEFT JOIN collections c ON c.id=d.collection_id WHERE d.id=$1", rid)
                if d is None:
                    out.append(f"- @[doc {rid}]: no such document.")
                    continue
                who = ", ".join(str(x) for x in (d["author"], d["published"]) if x)
                out.append(f"- @[doc {rid}] is document {rid}: \"{d['title']}\"" + (f" ({who})" if who else "")
                           + f", {d['pages']} page(s), in {d['coll'] or 'no collection'}. Read it with "
                           f"read_pages(document_id={rid}, start=1) or read_document(document_id={rid}); "
                           f"cite its pages as [doc {rid} p. LABEL].")
            elif kind == "entity":
                from .graph import GraphStore, format_entity_card
                g = GraphStore(repo.db)
                e = await g.get(rid)
                if e is None:
                    out.append(f"- @[entity {rid}]: no such graph entity.")
                    continue
                card = format_entity_card(e, await g.edges(e.id), await g.evidence_around(e.id))
                if len(card) > ENTITY_CARD_CHARS:
                    card = card[:ENTITY_CARD_CHARS] + "\n[… more: graph_entity(entity=\"%d\")]" % rid
                out.append(f"- @[entity {rid}] is graph entity {rid}:\n<entity>\n{card}\n</entity>")
            else:
                if not await c.fetchval("SELECT to_regclass('events') IS NOT NULL"):
                    continue
                ev = await c.fetchrow(
                    "SELECT id, date, place, country, n_reports, n_documents, summary, "
                    "(SELECT array_agg(DISTINCT s.document_id) FROM event_sightings es JOIN sightings s "
                    " ON s.id=es.sighting_id WHERE es.event_id=events.id) AS docs FROM events WHERE id=$1", rid)
                if ev is None:
                    out.append(f"- @[incident {rid}]: no such incident.")
                    continue
                docs = sorted(x for x in (ev["docs"] or []) if x is not None)[:20]
                where = ", ".join(x for x in (ev["place"], ev["country"]) if x) or "(no place)"
                out.append(f"- @[incident {rid}] is incident {rid}: {where}, {ev['date'] or 'undated'}; "
                           f"{ev['n_reports']} report(s) in {ev['n_documents']} document(s)"
                           + (f" (documents {', '.join(map(str, docs))})" if docs else "") + "."
                           + (f"\n  Summary: {ev['summary']}" if ev["summary"] else ""))
    if not out:
        return ""
    return ("The user's message refers to these records with @[...] tokens; this is exactly what they mean:\n"
            + "\n".join(out))


SIDE_CONTEXT = 12        # messages of the main conversation a side question sees
SIDE_NOTE = ("This is a side question asked next to the conversation above. Answer it briefly and directly; it "
             "is kept apart and is not added to that conversation. Use the conversation as context.")


async def run_turn(repo, rag, workspace, profile, conv_id: int, text: str, turn: Turn, approve,
                   doc: dict | None = None) -> None:
    """One chat turn through the terminal's agent loop; events go to `turn`, messages to the database.
    With doc ({id, page}) it is the reader's Ask panel: document context, document-first search, read-only.
    The conversation's own agent and model are used when set. A side-question thread (parent_id set) sees its
    parent's recent messages, uses the parent's agent and model, and runs read-only."""
    from . import llm
    from . import tools as toolkit
    from .agent_loop import Final, ReasoningDelta, TextDelta, ToolCall, ToolResult, run_agent
    from .runner import build_messages, resolve_model

    # tool on/off and approval overrides (System → Tools): re-read each turn so changes apply at once
    fresh = await repo.get_tool_settings()
    toolkit.OVERRIDES.clear()
    toolkit.OVERRIDES.update(fresh)
    from . import usage as _usage
    await _usage.load_prices(repo)  # alias prices (System → Models) for this turn's cost
    crow = await conv_row(repo, conv_id)
    parent = await conv_row(repo, crow["parent_id"]) if crow and crow.get("parent_id") else None
    cfg = await conv_settings(repo, profile, parent or crow)
    if cfg["agent"] is None:
        await turn.emit({"t": "error", "v": "No agent is set up. Create one in the terminal's Agents tab."})
        return
    if text.strip().split(" ", 1)[0] == "/model":
        await turn.emit({"t": "text", "v": await model_command(repo, cfg, text.strip()[6:].strip())})
        return
    agent, dropped = web_agent(cfg["agent"])
    if parent:
        agent, dropped = reader_agent(agent), []
    dctx = None
    if doc:
        from .rag import RAG
        dctx = await doc_context(repo, int(doc["id"]), doc.get("page"))
        if dctx is None:
            await turn.emit({"t": "error", "v": f"No document {doc['id']}."})
            return
        agent, dropped = reader_agent(agent), []
        rag = RAG(repo, workspace)          # this turn's own: the shared one keeps the terminal's scope
        scope = doc.get("scope") or "doc"
        if scope == "collection" and dctx.get("collection_id"):
            rag.scope, rag.documents = [dctx["collection_id"]], []
        elif scope == "library":
            rag.scope, rag.documents = [], []
        else:
            scope = "doc"
            rag.scope, rag.documents = [], [dctx["id"]]
    else:
        rag.scope = cfg["library_scope"]
    conv = await repo.get_conversation(conv_id)
    history = history_from(conv.messages)
    if parent:
        main = await repo.get_conversation(parent["id"])
        history = history_from(main.messages[-SIDE_CONTEXT:]) + history
    umsg = await repo.add_message(conv_id, "user", text)
    try:
        ref = await resolve_model(repo, agent, cfg["default_model"])
    except llm.ModelUnavailable as exc:
        await turn.emit({"t": "error", "v": str(exc)})
        return
    await turn.emit({"t": "meta", "agent": agent.name, "agent_id": agent.id, "model": ref.label,
                     "user_id": umsg.id, "conversation_id": conv_id,
                     "trimmed": trimmed_count(conv.messages),
                     "note": (f"MCP tools ({', '.join(dropped)}) only work in the terminal." if dropped else "")})
    messages, n_ctx = await build_messages(agent, text, history, rag, True, workspace=workspace,
                                           scope=cfg["scope"])
    await turn.emit({"t": "ctx", "n": n_ctx})
    if dctx:
        messages[0]["content"] += "\n\n" + doc_note(dctx, scope)
    if parent:
        messages[0]["content"] += "\n\n" + SIDE_NOTE
    mentioned = await expand_mentions(repo, text)
    if mentioned:
        messages[0]["content"] += "\n\n" + mentioned
    ctx = toolkit.ToolContext(repo=repo, rag=rag, workspace=workspace, agent=agent,
                              default_model=cfg["default_model"], approve=approve, max_steps=cfg["max_steps"],
                              scope=cfg["scope"])
    buf: list[str] = []
    think: list[str] = []
    labels: dict[str, str] = {}

    async def flush_text() -> None:
        if buf:
            m = await repo.add_message(conv_id, "assistant", "".join(buf), agent.id, ref.label)
            buf.clear()
            await turn.emit({"t": "saved", "id": m.id, "at": m.created_at})

    async def flush_think() -> None:
        t = "".join(think).strip()
        if t:
            await repo.add_message(conv_id, "reasoning", t, agent.id, ref.label)
        think.clear()

    try:
        async for ev in run_agent(ref, messages, ctx, agent.temperature):
            if isinstance(ev, ReasoningDelta):
                think.append(ev.text)
                await turn.emit({"t": "think", "v": ev.text})
            elif isinstance(ev, TextDelta):
                await flush_think()
                buf.append(ev.text)
                await turn.emit({"t": "text", "v": ev.text})
            elif isinstance(ev, ToolCall):
                await flush_think()
                await flush_text()
                labels[ev.id] = ev.label
                await turn.emit({"t": "call", "id": ev.id, "name": ev.name, "label": ev.label})
            elif isinstance(ev, ToolResult):
                out = ev.output.strip()
                first = out.splitlines()[0][:160] if out else ""
                note = (f"{'⚙' if ev.ok else '✗'} **{labels.get(ev.id, ev.name)}** — {first}\n\n"
                        f"```\n{out[:700]}\n```")       # the terminal's format, so both show it the same
                await repo.add_message(conv_id, "tool", note, agent.id, ref.label)
                await turn.emit({"t": "result", "id": ev.id, "ok": ev.ok, "v": out[:RESULT_CHARS],
                                 "more": max(0, len(out) - RESULT_CHARS)})
            elif isinstance(ev, Final):
                await flush_think()
                await flush_text()
                await turn.emit({"t": "final", "steps": ev.steps, "budget_hit": ev.budget_hit,
                                 "max_steps": ctx.max_steps})
    except asyncio.CancelledError:          # Stop: keep what was written so far, then let the turn end
        await flush_think()
        await flush_text()
        raise
    except Exception as exc:
        await flush_think()
        await flush_text()
        msg = f"{type(exc).__name__}: {exc}"
        await repo.add_message(conv_id, "system", f"**Error:** `{msg}`")
        await turn.emit({"t": "error", "v": msg})


async def list_conversations(repo, q: str = "", limit: int = 200, agent_id: int | None = None,
                             default_agent_id: int | None = None) -> list[dict]:
    """Conversations, pinned first, then newest first, with their last prompt and agent; with q, only those whose
    title or messages contain it (case-insensitive), each with a snippet around the first matching message.
    agent_id keeps one agent's conversations; those without their own agent belong to default_agent_id (the
    current agent). Side-question threads are not listed: they show in their conversation's side panel."""
    pat = "%" + q.replace("\\", "\\\\").replace("%", "\\%").replace("_", "\\_") + "%" if q else None
    async with repo.db.acquire() as c:
        rows = await c.fetch(
            "SELECT c.id, c.title, c.document_id, c.created_at, c.pinned, c.model, c.agent_id AS own_agent, "
            "coalesce(c.agent_id, $4::int) AS agent_id, count(m.id) AS n, max(m.created_at) AS last, "
            "(SELECT content FROM messages u WHERE u.conversation_id=c.id AND u.role='user' "
            " ORDER BY u.id DESC LIMIT 1) AS last_user, "
            "(SELECT content FROM messages h WHERE $1::text IS NOT NULL AND h.conversation_id=c.id "
            " AND h.role IN ('user','assistant') AND h.content ILIKE $1 ORDER BY h.id DESC LIMIT 1) AS hit "
            "FROM conversations c LEFT JOIN messages m ON m.conversation_id=c.id "
            "WHERE c.parent_id IS NULL AND ($3::int IS NULL OR coalesce(c.agent_id, $4::int) = $3::int) "
            "AND ($1::text IS NULL OR c.title ILIKE $1 OR EXISTS (SELECT 1 FROM messages s WHERE "
            " s.conversation_id=c.id AND s.role IN ('user','assistant') AND s.content ILIKE $1)) "
            "GROUP BY c.id ORDER BY c.pinned DESC, greatest(max(m.created_at), c.updated_at, c.created_at) DESC "
            "LIMIT $2", pat, limit, agent_id, default_agent_id)
    out = []
    for r in rows:
        d = {k: r[k] for k in ("id", "title", "document_id", "created_at", "n", "last", "pinned", "model",
                               "agent_id", "own_agent")}
        d["last_user"] = " ".join((r["last_user"] or "").split())[:120]
        if q and r["hit"]:
            d["match"] = snippet(r["hit"], q)
        out.append(d)
    return out


def snippet(text: str, q: str, width: int = 110) -> str:
    flat = " ".join(text.split())
    i = flat.lower().find(q.lower())
    if i < 0:
        return flat[:width]
    a = max(0, i - width // 2)
    return ("…" if a else "") + flat[a:a + width] + ("…" if a + width < len(flat) else "")


async def source_cards(repo, refs: list) -> list[dict]:
    """Title, page index and an excerpt for each cited (document, page label); the excerpt is centred on the
    quote the answer gave when that quote is on the page, else the page's opening lines."""
    out = []
    async with repo.db.acquire() as c:
        for r in refs:
            if not isinstance(r, dict):
                continue
            try:
                doc = int(r.get("doc"))
            except (TypeError, ValueError):
                continue
            label = str(r.get("page") or "").strip()[:20]
            quote = " ".join(str(r.get("quote") or "").split())[:300]
            d = await c.fetchrow("SELECT title, author, published FROM documents WHERE id=$1", doc)
            card = {"doc": doc, "page": label, "title": d["title"] if d else None, "idx": None, "excerpt": "",
                    "found": False}
            if d and label:
                p = await c.fetchrow("SELECT idx, text FROM doc_pages WHERE document_id=$1 AND label=$2 "
                                     "ORDER BY idx LIMIT 1", doc, label)
                if p:
                    flat = " ".join((p["text"] or "").split())
                    card["idx"] = p["idx"]
                    i = flat.lower().find(quote.lower()) if len(quote) >= 12 else -1
                    if i >= 0:
                        a = max(0, i - 80)
                        card["excerpt"] = ("…" if a else "") + flat[a:i + len(quote) + 80] + "…"
                        card["found"] = True
                    else:
                        card["excerpt"] = flat[:260] + ("…" if len(flat) > 260 else "")
            out.append(card)
    return out


def agent_blurb(prompt: str, n: int = 140) -> str:
    """One line describing an agent: the first sentence of its system prompt."""
    flat = " ".join((prompt or "").split())
    m = re.match(r"(.+?[.!?])(\s|$)", flat)
    line = m.group(1) if m else flat
    return line if len(line) <= n else line[:n].rsplit(" ", 1)[0] + "…"


async def mention_search(repo, q: str, limit: int = 6) -> list[dict]:
    """Records the @ picker offers for q: documents by title, graph entities, incidents (web_home.search)."""
    from .web_home import search
    r = await search(repo, q, limit=limit)
    out = [{"kind": "doc", "id": d["id"], "label": d["title"],
            "sub": " · ".join(x for x in (d.get("author") or "", d.get("coll") or "") if x)} for d in r["docs"]]
    out += [{"kind": "entity", "id": e["id"], "label": e["name"],
             "sub": f"{e['type']} · {e['degree']:,} links" + (f" · alias {e['via']}" if e.get("via") else "")}
            for e in r["entities"]]
    out += [{"kind": "incident", "id": i["id"],
             "label": ", ".join(x for x in (i.get("place"), i.get("country")) if x) or "(no place)",
             "sub": f"{i.get('date') or 'undated'} · {i['n_documents']} document{'s' if i['n_documents'] != 1 else ''}"
                    + (f" · {' '.join((i.get('summary') or '').split())[:90]}" if i.get("summary") else "")}
            for i in r["incidents"]]
    return out


def same_origin(request) -> bool:
    """POSTs must come from a page served by this server: Origin (or Referer) host equals Host."""
    host = request.headers.get("host", "")
    origin = request.headers.get("origin") or request.headers.get("referer") or ""
    if not host or not origin or origin == "null":
        return False
    return urlsplit(origin).netloc == host


def routes(env) -> list:
    from starlette.responses import HTMLResponse, JSONResponse, StreamingResponse
    from starlette.routing import Route

    from . import usage
    from .profile import load_profile
    from .rag import RAG

    state: dict = {"turns": {}, "approvals": {}}

    def bad(msg: str, code: int = 400):
        return JSONResponse({"error": msg}, status_code=code, headers=env.headers)

    def profile():
        if "profile" not in state:
            state["profile"] = env.profile or load_profile(None)
        return state["profile"]

    async def ctx():
        repo = await env.repo()
        if "rag" not in state:
            ws = profile().workspace_path
            state["ws"], state["rag"] = ws, RAG(repo, ws)
        return repo, state["rag"], state["ws"]

    async def body(request) -> dict | None:
        if not env.authorized(request):
            return None
        if not same_origin(request):
            return None
        if not request.headers.get("content-type", "").startswith("application/json"):
            return None
        try:
            data = await request.json()
        except ValueError:
            return None
        return data if isinstance(data, dict) else None

    async def options(repo) -> dict:
        """Agents and models the page offers: each agent with a slug and a one-line description."""
        cfg = await chat_settings(repo, profile())
        from . import llm
        agents = [{"id": a.id, "name": a.name, "slug": re.sub(r"[^a-z0-9]+", "-", a.name.lower()).strip("-"),
                   "model": a.model, "desc": agent_blurb(a.system_prompt)} for a in await repo.list_agents()]
        models = [{"alias": a.alias, "desc": a.description or "",
                   "ok": not a.api_base or bool(llm.expand_api_base(a.api_base))} for a in await repo.list_aliases()]
        return {"agents": agents, "models": models, "agent_id": cfg["agent"].id if cfg["agent"] else None,
                "agent": cfg["agent"].name if cfg["agent"] else "agent", "default_model": cfg["default_model"]}

    async def page(request):
        if not env.authorized(request):
            return env.denied()
        repo, _, _ = await ctx()
        from .pageview import STYLE
        from .web_nav import TOPBAR_CSS, topbar
        tok = request.query_params["t"]
        bar = TOPBAR_CSS + topbar(tok, "Chat", active="chat", site=env.title, extra=(
            '<button id="toggle" class="tb" type="button" aria-controls="side" aria-expanded="true">'
            '☰<span class="tbl"> Conversations</span></button>'))
        site = env.title or "Dixie"
        cfg = {"token": tok, "home": profile().conversation, "initial": site[:1].upper(), **await options(repo)}
        html = (CHAT.replace("__STYLE__", STYLE).replace("__TOPBAR__", bar)
                .replace("__TITLE__", _h(env.title)).replace("__T__", _h(tok))
                .replace("__CFG__", json.dumps(cfg).replace("<", "\\u003c")))
        return HTMLResponse(env.skeleton(html), headers=env.headers)

    async def conv_list(request):
        if not env.authorized(request):
            return env.denied()
        repo, _, _ = await ctx()
        q = request.query_params.get("q", "").strip()[:200]
        try:
            agent = int(request.query_params["agent"]) if request.query_params.get("agent") else None
        except ValueError:
            return bad("bad agent")
        cfg = await chat_settings(repo, profile())
        rows = await list_conversations(repo, q, agent_id=agent,
                                        default_agent_id=cfg["agent"].id if cfg["agent"] else None)
        running = {cid for cid, t in state["turns"].items() if not t.done}
        return JSONResponse(_jsonable([{**r, "running": r["id"] in running} for r in rows]), headers=env.headers)

    async def conv_get(request):
        if not env.authorized(request):
            return env.denied()
        try:
            cid = int(request.path_params["cid"])
        except ValueError:
            return bad("bad id")
        repo, _, _ = await ctx()
        conv = await repo.get_conversation(cid)
        if conv is None:
            return bad("no such conversation", 404)
        names = {a.id: a.name for a in await repo.list_agents()}
        t = state["turns"].get(cid)
        shown = conv.messages[-400:]
        async with repo.db.acquire() as c:
            fb = {r["message_id"]: r["value"] for r in await c.fetch(
                "SELECT message_id, value FROM message_feedback WHERE message_id = ANY($1::int[])",
                [m.id for m in shown if m.role == "assistant"])}
            row = dict(await c.fetchrow(f"SELECT {CONV_COLS} FROM conversations WHERE id=$1", cid))
            side = await c.fetchval("SELECT id FROM conversations WHERE parent_id=$1 ORDER BY id DESC LIMIT 1", cid)
        doc_id = row["document_id"]
        cfg = await conv_settings(repo, profile(), row)
        from .runner import model_name
        msgs = [{"id": m.id, "role": m.role, "content": m.content, "agent": names.get(m.agent_id),
                 "model": m.model, "at": m.created_at, "feedback": fb.get(m.id)} for m in shown]
        trimmed = trimmed_count(conv.messages)
        a = cfg["agent"]
        return JSONResponse(_jsonable({"id": conv.id, "title": conv.title, "messages": msgs, "document_id": doc_id,
                                       "agent_id": a.id if a else None, "agent": a.name if a else None,
                                       "own_agent": row["agent_id"], "model": row["model"],
                                       "model_label": model_name(a, cfg["default_model"]) if a else None,
                                       "pinned": row["pinned"], "parent_id": row["parent_id"], "side_id": side,
                                       "running": bool(t and not t.done), "history": HISTORY, "trimmed": trimmed,
                                       "context_from": conv.messages[-HISTORY].id if trimmed else None}),
                            headers=env.headers)

    async def check_agent_model(repo, data: dict) -> tuple[dict, str | None]:
        """The agent_id / model fields of a request, checked: {field: value} for those given, or an error.
        null (or "") clears one: the conversation then follows the current agent / the agent's model."""
        out: dict = {}
        if "agent_id" in data:
            if data["agent_id"] in (None, ""):
                out["agent_id"] = None
            else:
                try:
                    aid = int(data["agent_id"])
                except (TypeError, ValueError):
                    return {}, "bad agent_id"
                if await repo.get_agent(aid) is None:
                    return {}, "no such agent"
                out["agent_id"] = aid
        if "model" in data:
            m = str(data["model"] or "").strip()[:120]
            if m and await repo.get_alias(m) is None:
                return {}, "no such model alias"
            out["model"] = m or None
        return out, None

    async def conv_new(request):
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        title = str(data.get("title") or "").strip()[:120] or f"web {time.strftime('%d %b %H:%M')}"
        repo, _, _ = await ctx()
        am, err = await check_agent_model(repo, data)
        if err:
            return bad(err, 404 if err.startswith("no such") else 400)
        doc_id = None
        if data.get("doc_id") is not None:
            try:
                doc_id = int(data["doc_id"])
            except (TypeError, ValueError):
                return bad("bad doc_id")
            async with repo.db.acquire() as c:
                dtitle = await c.fetchval("SELECT title FROM documents WHERE id=$1", doc_id)
            if dtitle is None:
                return bad("no such document", 404)
            title = f"📖 {dtitle}"[:120]
        async with repo.db.acquire() as c:
            cid = await c.fetchval("INSERT INTO conversations(title, document_id, agent_id, model, updated_at) "
                                   "VALUES($1, $2, $3, $4, now()) RETURNING id",
                                   title, doc_id, am.get("agent_id"), am.get("model"))
        return JSONResponse({"id": cid, "title": title, **am}, headers=env.headers)

    async def conv_update(request):
        """{id, title?, pinned?, agent_id?, model?}: rename, pin/unpin, or set the conversation's agent/model."""
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        try:
            cid = int(data.get("id"))
        except (TypeError, ValueError):
            return bad("id needed")
        repo, _, _ = await ctx()
        am, err = await check_agent_model(repo, data)
        if err:
            return bad(err, 404 if err.startswith("no such") else 400)
        sets = dict(am)
        if "title" in data:
            t = " ".join(str(data["title"] or "").split())[:120]
            if not t:
                return bad("the title can't be empty")
            sets["title"] = t
        if "pinned" in data:
            if not isinstance(data["pinned"], bool):
                return bad("pinned is true or false")
            sets["pinned"] = data["pinned"]
        if not sets:
            return bad("nothing to change")
        cols = list(sets)
        async with repo.db.acquire() as c:
            r = await c.fetchrow(
                f"UPDATE conversations SET {', '.join(f'{k}=${i + 2}' for i, k in enumerate(cols))}, updated_at=now() "
                f"WHERE id=$1 RETURNING {CONV_COLS}", cid, *[sets[k] for k in cols])
        if r is None:
            return bad("no such conversation", 404)
        return JSONResponse(_jsonable(dict(r)), headers=env.headers)

    async def conv_delete(request):
        """{ids: [...]}: delete conversations with their messages and side questions. A conversation with a
        reply still being written is refused (stop it first)."""
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        try:
            ids = sorted({int(x) for x in data.get("ids") or []})
        except (TypeError, ValueError):
            return bad("ids must be a list of numbers")
        if not ids or len(ids) > 500:
            return bad("give 1 to 500 ids")
        running = [i for i, t in state["turns"].items() if not t.done]
        repo, _, _ = await ctx()
        async with repo.db.acquire() as c:
            busy = await c.fetch("SELECT id FROM conversations WHERE (id = ANY($1::int[]) OR parent_id = ANY($1::int[])) "
                                 "AND id = ANY($2::int[])", ids, running)
            if busy:
                return bad("a reply is still being written in conversation " + ", ".join(str(r["id"]) for r in busy), 409)
            gone = [r["id"] for r in await c.fetch("DELETE FROM conversations WHERE id = ANY($1::int[]) RETURNING id", ids)]
        for i in gone:
            state["turns"].pop(i, None)
        return JSONResponse({"deleted": gone}, headers=env.headers)

    async def mentions(request):
        """@-mention picker: documents (title), graph entities and incidents matching q."""
        if not env.authorized(request):
            return env.denied()
        repo, _, _ = await ctx()
        return JSONResponse(_jsonable(await mention_search(repo, request.query_params.get("q", ""))),
                            headers=env.headers)

    async def side_get(request):
        """A conversation's side-question thread (the latest), or none yet."""
        if not env.authorized(request):
            return env.denied()
        try:
            cid = int(request.path_params["cid"])
        except ValueError:
            return bad("bad id")
        repo, _, _ = await ctx()
        async with repo.db.acquire() as c:
            sid = await c.fetchval("SELECT id FROM conversations WHERE parent_id=$1 ORDER BY id DESC LIMIT 1", cid)
        if sid is None:
            return JSONResponse({"id": None, "messages": [], "running": False}, headers=env.headers)
        conv = await repo.get_conversation(sid)
        t = state["turns"].get(sid)
        msgs = [{"id": m.id, "role": m.role, "content": m.content, "model": m.model, "at": m.created_at}
                for m in conv.messages[-200:]]
        return JSONResponse(_jsonable({"id": sid, "messages": msgs, "running": bool(t and not t.done)}),
                            headers=env.headers)

    async def todos(request):
        """Open tasks on the kanban board (the agents' create_task / list_tasks), for the composer's indicator."""
        if not env.authorized(request):
            return env.denied()
        repo, _, _ = await ctx()
        async with repo.db.acquire() as c:
            rows = await c.fetch("SELECT t.id, t.title, t.status, a.name AS agent FROM tasks t LEFT JOIN agents a "
                                 "ON a.id=t.agent_id WHERE t.status <> 'done' "
                                 "ORDER BY (t.status='in_progress') DESC, t.position, t.id LIMIT 30")
        return JSONResponse(_jsonable([dict(r) for r in rows]), headers=env.headers)

    async def save_note(request):
        """Keep an Ask answer with the document: a note on the page it was asked from (tag `ask`)."""
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        try:
            doc_id, idx = request.path_params["doc_id"], int(data.get("page"))
        except (TypeError, ValueError):
            return bad("page needed")
        question = str(data.get("question") or "").strip()[:1000]
        answer = str(data.get("answer") or "").strip()
        if not answer:
            return bad("nothing to save")
        repo, _, _ = await ctx()
        async with repo.db.acquire() as c:
            if not await c.fetchval("SELECT 1 FROM doc_pages WHERE document_id=$1 AND idx=$2", doc_id, idx):
                return bad("no such page", 404)
        model = str(data.get("model") or "").strip()[:80]
        note = answer + f"\n\n(Ask panel{', ' + model if model else ''}, {time.strftime('%Y-%m-%d')})"
        vec = None
        try:
            from . import llm
            from .config import settings
            [vec] = await llm.embed(settings.dixie_embedding_model, [f"{question}\n{answer}"[:4000]])
        except Exception:
            pass                                 # saved either way; only annotation search misses it
        nid = await repo.add_annotation(doc_id, idx, question or "(Ask panel)", note, kind="note", tags=["ask"],
                                        created_by="ask panel", embedding=vec)
        return JSONResponse({"id": nid}, headers=env.headers)

    async def doc_chat(request):
        if not env.authorized(request):
            return env.denied()
        repo, _, _ = await ctx()
        async with repo.db.acquire() as c:
            cid = await c.fetchval("SELECT id FROM conversations WHERE document_id=$1 ORDER BY id DESC LIMIT 1",
                                   request.path_params["doc_id"])
        if cid is None:
            return JSONResponse({"id": None, "messages": [], "running": False}, headers=env.headers)
        conv = await repo.get_conversation(cid)
        t = state["turns"].get(cid)
        msgs = [{"id": m.id, "role": m.role, "content": m.content, "model": m.model, "at": m.created_at}
                for m in conv.messages[-200:] if m.role in ("user", "assistant", "tool", "system")]
        return JSONResponse(_jsonable({"id": cid, "messages": msgs, "running": bool(t and not t.done)}),
                            headers=env.headers)

    def stream(turn: Turn, start: int = 0):
        return StreamingResponse(turn.stream(start), media_type="application/x-ndjson",
                                 headers={**env.headers, "X-Accel-Buffering": "no"})

    async def send(request):
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        text = str(data.get("text") or "").strip()
        repo, rag, ws = await ctx()
        if data.get("side_of") is not None:      # a side question: into the conversation's side thread
            try:
                parent = await conv_row(repo, int(data["side_of"]))
            except (TypeError, ValueError):
                return bad("bad side_of")
            if parent is None or parent["parent_id"] is not None:
                return bad("no such conversation", 404)
            if data.get("doc") is not None:
                return bad("side questions don't take doc")
            if not text:
                return bad("empty message")
            async with repo.db.acquire() as c:
                cid = await c.fetchval("SELECT id FROM conversations WHERE parent_id=$1 ORDER BY id DESC LIMIT 1",
                                       parent["id"])
                if cid is None:
                    cid = await c.fetchval("INSERT INTO conversations(title, parent_id, updated_at) "
                                           "VALUES($1, $2, now()) RETURNING id",
                                           ("Side question · " + parent["title"])[:120], parent["id"])
        else:
            try:
                cid = int(data.get("conversation_id"))
            except (TypeError, ValueError):
                return bad("conversation_id needed")
            if not text:
                return bad("empty message")
            if await repo.get_conversation(cid) is None:
                return bad("no such conversation", 404)
        doc = data.get("doc")
        if doc is not None:
            try:
                doc = {"id": int(doc["id"]), "page": None if doc.get("page") is None else int(doc["page"]),
                       "scope": doc.get("scope") if doc.get("scope") in ("doc", "collection", "library") else "doc"}
            except (TypeError, ValueError, KeyError):
                return bad("doc must be {id, page}")
        side = data.get("side_of") is not None
        old = state["turns"].get(cid)
        if old and not old.done:
            return bad("a reply is still being written in this conversation", 409)
        if data.get("from") is not None:        # retry / edit: replace that prompt and everything after it
            try:
                from_id = int(data["from"])
            except (TypeError, ValueError):
                return bad("bad from")
            async with repo.db.acquire() as c:
                role = await c.fetchval("SELECT role FROM messages WHERE id=$1 AND conversation_id=$2", from_id, cid)
                if role != "user":
                    return bad("from must be one of this conversation's prompts", 404)
                await c.execute("DELETE FROM messages WHERE conversation_id=$1 AND id >= $2", cid, from_id)
        async with repo.db.acquire() as c:
            await c.execute("UPDATE conversations SET updated_at=now() WHERE id=$1", cid)
        turn = Turn(cid)
        state["turns"][cid] = turn

        async def approve(agent, tool_name: str, args: dict) -> bool:
            from . import tools as toolkit
            if doc is not None or side:  # the Ask panel and side questions only have read-only tools
                return False
            aid = secrets.token_urlsafe(9)
            fut = asyncio.get_running_loop().create_future()
            state["approvals"][aid] = (fut, cid)
            spec = toolkit.REGISTRY.get(tool_name.split(":")[0])
            label = spec.describe_call(args) if spec and isinstance(args, dict) else tool_name
            await turn.emit({"t": "approve", "id": aid, "tool": tool_name, "label": label,
                             "args": json.dumps(args, default=str, ensure_ascii=False, indent=1)[:3000],
                             "timeout": APPROVAL_TIMEOUT})
            try:
                ok = bool(await asyncio.wait_for(fut, APPROVAL_TIMEOUT))
            except asyncio.TimeoutError:
                ok = False
            finally:
                state["approvals"].pop(aid, None)
            await turn.emit({"t": "approved", "id": aid, "ok": ok})
            return ok

        async def go():
            usage.SINK_CTX.set(repo.record_usage)      # this loop's pool, not the terminal's
            try:
                await run_turn(repo, rag, ws, profile(), cid, text, turn, approve, doc=doc)
            except asyncio.CancelledError:              # /chat/stop
                await repo.add_message(cid, "system", "_Stopped before the reply was finished._")
                await turn.emit({"t": "stopped"})
            finally:
                await turn.finish()

        turn.task = asyncio.create_task(go())       # keeps going if the page is closed; saved as it goes
        return stream(turn)

    async def live(request):
        if not env.authorized(request):
            return env.denied()
        try:
            cid, start = int(request.path_params["cid"]), int(request.query_params.get("from", "0"))
        except ValueError:
            return bad("bad id")
        turn = state["turns"].get(cid)
        if turn is None or turn.done:
            return bad("nothing running", 404)
        return stream(turn, max(0, start))

    async def stop(request):
        """Stop the running turn: the model call is cancelled, what was written so far is kept."""
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        try:
            cid = int(data.get("conversation_id"))
        except (TypeError, ValueError):
            return bad("conversation_id needed")
        turn = state["turns"].get(cid)
        if turn is None or turn.done or turn.task is None:
            return bad("nothing running", 404)
        turn.task.cancel()                      # a pending approval is dropped with the turn
        return JSONResponse({"ok": True}, headers=env.headers)

    async def feedback(request):
        """Thumbs up (1) / down (-1) on an answer; 0 clears it."""
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        try:
            mid, value = int(data.get("message_id")), int(data.get("value"))
        except (TypeError, ValueError):
            return bad("message_id and value needed")
        if value not in (-1, 0, 1):
            return bad("value is 1, -1 or 0")
        repo, _, _ = await ctx()
        async with repo.db.acquire() as c:
            if await c.fetchval("SELECT role FROM messages WHERE id=$1", mid) != "assistant":
                return bad("no such answer", 404)
            if value:
                await c.execute("INSERT INTO message_feedback(message_id, value) VALUES($1, $2) ON CONFLICT "
                                "(message_id) DO UPDATE SET value=EXCLUDED.value, at=now()", mid, value)
            else:
                await c.execute("DELETE FROM message_feedback WHERE message_id=$1", mid)
        return JSONResponse({"ok": True}, headers=env.headers)

    async def sources(request):
        """Source cards for an answer's citations: ?refs=[{doc, page, quote}] -> [{doc, page, title, idx, excerpt}]."""
        if not env.authorized(request):
            return env.denied()
        try:
            refs = json.loads(request.query_params.get("refs", "[]"))
            assert isinstance(refs, list)
        except (ValueError, AssertionError):
            return bad("refs must be a JSON list")
        repo, _, _ = await ctx()
        return JSONResponse(_jsonable(await source_cards(repo, refs[:60])), headers=env.headers)

    async def answer(request):
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        item = state["approvals"].get(str(data.get("id") or ""))
        if item is None:
            return bad("no such request (already answered or timed out)", 404)
        fut, _ = item
        if not fut.done():
            fut.set_result(data.get("allow") is True)
        return JSONResponse({"ok": True}, headers=env.headers)

    return [Route("/chat", page), Route("/chat/list", conv_list), Route("/chat/c/{cid}", conv_get),
            Route("/chat/c/{cid}/live", live), Route("/chat/new", conv_new, methods=["POST"]),
            Route("/chat/send", send, methods=["POST"]), Route("/chat/approve", answer, methods=["POST"]),
            Route("/chat/stop", stop, methods=["POST"]), Route("/chat/feedback", feedback, methods=["POST"]),
            Route("/chat/sources", sources), Route("/chat/update", conv_update, methods=["POST"]),
            Route("/chat/delete", conv_delete, methods=["POST"]), Route("/chat/mentions", mentions),
            Route("/chat/c/{cid}/side", side_get), Route("/chat/todos", todos),
            Route("/doc/{doc_id:int}/chat", doc_chat),
            Route("/doc/{doc_id:int}/note", save_note, methods=["POST"])]


def _h(s: str) -> str:
    import html
    return html.escape(str(s), quote=True)


CHAT = asset("chat.html")
