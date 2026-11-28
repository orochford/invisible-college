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
"""
from __future__ import annotations

import asyncio
import dataclasses
import json
import re
import secrets
import time
from urllib.parse import urlsplit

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




CHAT = r"""<title>Chat · __TITLE__</title>
<style>
__STYLE__
:root { --col: 860px; --code: #eee9de; --grey: color-mix(in srgb, var(--ink) 5%, var(--surface));
  --grey-2: color-mix(in srgb, var(--ink) 9%, var(--surface)) }
@media (prefers-color-scheme: dark) { :root:not([data-theme="light"]) { --code: #0e1117 } }
:root[data-theme="dark"] { --code: #0e1117 }
html, body { height: 100% }
body { display: grid; grid-template-rows: auto minmax(0, 1fr); height: 100dvh; overflow: hidden; font-size: 15px;
  line-height: 1.55 }
:focus-visible { outline: 2px solid var(--accent-2); outline-offset: 2px }
button:focus-visible, input:focus-visible, textarea:focus-visible, select:focus-visible, a:focus-visible {
  outline: 2px solid var(--accent-2); outline-offset: 2px }
.topbar .tb { font: 13px/1 "Helvetica Neue", Arial, sans-serif; background: var(--surface); border: 1px solid var(--rule);
  color: var(--ink); border-radius: 8px; height: 34px; padding: 0 12px; white-space: nowrap; cursor: pointer }
.topbar .tb:hover { border-color: var(--accent); color: var(--accent) }
[hidden] { display: none !important }
svg.i { width: 16px; height: 16px; flex: none; fill: none; stroke: currentColor; stroke-width: 1.8; stroke-linecap: round;
  stroke-linejoin: round }
.sr { position: absolute; width: 1px; height: 1px; overflow: hidden; clip: rect(0 0 0 0); white-space: nowrap }
.dark { background: var(--ink); color: var(--surface); border: 1px solid var(--ink); font-weight: 600 }
.dark:hover, .dark:focus-visible { filter: brightness(1.15); border-color: var(--ink) }
.ghost { background: none; border-color: transparent; color: var(--ink-2) }
.ghost:hover { background: var(--grey); color: var(--ink); border-color: transparent }

/* ── layout: conversation column + conversation card (as in the ARTEX chat) */
.app { display: grid; grid-template-columns: 300px minmax(0, 1fr); gap: 16px; padding: 16px; min-height: 0;
  position: relative }
.app.collapsed { grid-template-columns: minmax(0, 1fr) } .app.collapsed > #side { display: none }
.col { background: var(--surface); border: 1px solid var(--rule); border-radius: 12px; min-height: 0; min-width: 0;
  display: flex; flex-direction: column; overflow: hidden }

/* conversation column */
#side { padding: 10px 0 0 }
.sidetop { display: grid; gap: 8px; padding: 0 10px 8px }
.newrow { display: flex }
.newrow .dark { height: 34px; border-radius: 8px; display: inline-flex; align-items: center; justify-content: center;
  gap: 6px; font-size: 13.5px }
#new { flex: 1; border-radius: 8px 0 0 8px } #newPick { width: 34px; padding: 0; border-radius: 0 8px 8px 0;
  border-left-color: color-mix(in srgb, var(--surface) 30%, var(--ink)) }
.agsel { display: flex; align-items: center; gap: 8px; border: 1px solid var(--rule); border-radius: 8px; padding: 0 10px;
  height: 34px; color: var(--ink-2) }
.agsel select { flex: 1; border: 0; background: none; padding: 0; height: 32px; text-align: center; min-width: 0;
  font-size: 13.5px; cursor: pointer }
.agsel:focus-within { border-color: var(--accent) }
.agsel select:focus-visible { outline: none }
#q { height: 32px; border-radius: 8px; padding: 0 10px; font-size: 13.5px; width: 100%; background: var(--paper) }
.countrow { display: flex; align-items: center; justify-content: space-between; font-size: 12.5px; color: var(--ink-2);
  padding: 2px 2px 0 }
.countrow button, .selbar button { font-size: 12.5px; padding: 2px 8px; border-radius: 6px; display: inline-flex;
  align-items: center; gap: 4px }
.selbar { display: flex; align-items: center; gap: 6px; font-size: 12.5px; padding: 6px 10px; background: var(--grey);
  border-top: 1px solid var(--rule); border-bottom: 1px solid var(--rule) }
.selbar span { flex: 1 }
.selbar .danger { background: var(--bad); color: #fff; border-color: var(--bad) }
#convs { overflow-y: auto; flex: 1; padding: 6px 6px 16px; border-top: 1px solid var(--rule) }
.grp { display: flex; align-items: center; gap: 6px; width: 100%; border: 0; background: none; font-size: 12px;
  color: var(--ink-2); padding: 8px 8px 4px; border-radius: 6px; text-align: left }
.grp:hover { color: var(--ink) } .grp .n { margin-left: auto; font-variant-numeric: tabular-nums }
.grp .chev { transition: transform .12s; display: inline-block; width: 10px } .grp[aria-expanded="false"] .chev { transform: rotate(-90deg) }
.conv { display: flex; align-items: center; gap: 4px; border-radius: 8px; position: relative; margin: 1px 0 }
.conv:hover, .conv:focus-within { background: var(--grey) }
.conv[aria-current="true"] { background: var(--grey-2) }
.conv input[type=checkbox] { margin: 0 0 0 8px; width: 15px; height: 15px; accent-color: var(--ink); flex: none }
.conv .cmain { flex: 1; min-width: 0; display: grid; gap: 1px; text-align: left; border: 0; background: none;
  padding: 7px 4px 7px 10px; border-radius: 8px; color: var(--ink) }
.conv .ct { font-size: 13.5px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; display: flex; gap: 5px;
  align-items: center; min-width: 0 }
.conv .ct span { overflow: hidden; text-overflow: ellipsis }
.conv .ct svg { width: 13px; height: 13px; color: var(--ink-2) }
.conv .cm { font-size: 11.5px; color: var(--ink-2); overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
  display: flex; gap: 5px; align-items: center }
.conv .cm .id { color: var(--ink-3) }
.conv .prev { font-size: 12px; color: var(--ink-2); overflow: hidden; text-overflow: ellipsis; white-space: nowrap }
.conv .prev mark { background: var(--mark); color: var(--ink); border-radius: 2px }
.conv .cmore { border: 0; background: none; color: var(--ink-2); width: 28px; height: 28px; padding: 0; border-radius: 6px;
  flex: none; margin-right: 4px; opacity: 0; font-size: 16px; line-height: 1 }
.conv:hover .cmore, .conv:focus-within .cmore, .conv[aria-current="true"] .cmore { opacity: 1 }
@media (hover: none) { .conv .cmore { opacity: 1 } }
.conv .cmore:hover { background: var(--grey-2); color: var(--ink) }
.conv input.rename { font-size: 13.5px; padding: 2px 6px; border-radius: 6px; width: 100%; border-color: var(--accent) }
.live-dot { width: 7px; height: 7px; border-radius: 50%; background: var(--hue-2); display: inline-block; flex: none }
.side-empty { padding: 12px; font-size: 13px; color: var(--ink-2) }
.scrim { display: none }

/* conversation card */
main.col { display: grid; grid-template-rows: auto minmax(0, 1fr) auto auto; grid-template-columns: minmax(0, 1fr) }
.chead { display: flex; align-items: center; gap: 8px; padding: 10px 16px; border-bottom: 1px solid var(--rule);
  min-width: 0; font-size: 13.5px }
.chead > svg { color: var(--ink-2) }
.agentbtn { border: 0; background: none; padding: 3px 6px; border-radius: 6px; display: inline-flex; align-items: baseline;
  gap: 8px; min-width: 0; max-width: 50%; white-space: nowrap }
.agentbtn:hover { background: var(--grey) }
.agentbtn b { font-size: 14.5px; overflow: hidden; text-overflow: ellipsis }
.agentbtn .slug { font: 12px ui-monospace, Menlo, monospace; color: var(--ink-2) }
.agentbtn .caret { color: var(--ink-2); font-size: 11px }
.adesc { color: var(--ink-2); font-size: 12.5px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; flex: 1;
  min-width: 0 }
.sidebtn { display: inline-flex; align-items: center; gap: 6px; font-size: 13px; padding: 5px 10px; border-radius: 8px;
  white-space: nowrap; flex: none }
#log, .slog { overflow-y: auto; padding: 18px 20px 24px; overflow-anchor: auto; position: relative }
.turn { position: relative }
.turn, .notice, .trim, .empty { max-width: var(--col); margin: 0 auto 16px }

/* your messages: dark bubbles on the right, an initial avatar, the time under them */
.turn.user { display: grid; justify-items: end; gap: 3px }
.urow { display: flex; align-items: flex-start; gap: 8px; max-width: 100%; justify-content: flex-end }
.bubble { background: var(--ink); color: var(--surface); border-radius: 10px; padding: 7px 12px; white-space: pre-wrap;
  overflow-wrap: anywhere; max-width: min(640px, 100%); font-size: 14.5px; line-height: 1.5 }
.avatar { width: 26px; height: 26px; border-radius: 50%; border: 1px solid var(--rule); display: inline-grid;
  place-items: center; font-size: 11.5px; color: var(--ink-2); flex: none; margin-top: 2px; background: var(--surface) }
.ufoot { display: flex; align-items: center; gap: 8px; font-size: 11.5px; color: var(--ink-3); margin-right: 34px }
.mchip { display: inline-flex; align-items: baseline; gap: 3px; border-radius: 5px; padding: 0 5px; font-size: .92em;
  background: color-mix(in srgb, var(--surface) 18%, transparent); color: inherit; text-decoration: none;
  border: 1px solid color-mix(in srgb, var(--surface) 35%, transparent) }
.mchip:hover { text-decoration: underline }
.mchip i { font-style: normal; opacity: .75; font-size: .85em }

/* the assistant: light grey blocks, tool calls as one-line rows, the time under them */
.turn.bot .flow { display: grid; gap: 6px }
.blk { background: var(--grey); border-radius: 10px; padding: 9px 14px; overflow-wrap: anywhere; font-size: 14.5px }
.blk:empty { display: none }
.mfoot { display: flex; align-items: center; gap: 8px; margin-top: 4px; font-size: 11.5px; color: var(--ink-3);
  flex-wrap: wrap; min-height: 24px }
.mfoot .acts { margin-left: auto }
.acts { display: flex; gap: 2px; opacity: 0; transition: opacity .12s }
.turn:hover .acts, .turn:focus-within .acts { opacity: 1 }
@media (hover: none) { .acts { opacity: 1 } }
.acts button { font-size: 12px; padding: 1px 7px; border-radius: 5px; background: none; border-color: transparent;
  color: var(--ink-2) }
.acts button:hover { background: var(--grey); color: var(--ink); border-color: var(--rule) }
.acts button[aria-pressed="true"] { background: var(--accent-soft); border-color: var(--accent); color: var(--accent) }
.tool { font-size: 12.5px; min-width: 0 }
.trow { display: flex; align-items: center; gap: 7px; width: 100%; text-align: left; border: 0; background: none;
  padding: 3px 4px; border-radius: 6px; color: var(--ink-2); min-width: 0 }
.trow:hover { background: var(--grey) }
.trow .chev { width: 10px; transition: transform .12s; flex: none; color: var(--ink-3) }
.trow[aria-expanded="true"] .chev { transform: rotate(90deg) }
.apill { background: var(--ink); color: var(--surface); border-radius: 4px; padding: 0 6px; font-size: 10.5px;
  font-weight: 600; line-height: 16px; flex: none; max-width: 120px; overflow: hidden; text-overflow: ellipsis;
  white-space: nowrap }
.tname { color: var(--accent); font-weight: 600; flex: none; font-family: ui-monospace, Menlo, monospace }
.targs { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; flex: 1; min-width: 0;
  font-family: ui-monospace, Menlo, monospace; font-size: 12px }
.tst { flex: none; width: 16px; text-align: center; font-weight: 700 }
.tool.ok .tst { color: var(--ok) } .tool.bad .tst { color: var(--bad) } .tool.bad .tname { color: var(--bad) }
.tool.run .tst::after { content: "…"; color: var(--ink-2); animation: pulse 1.2s ease-in-out infinite }
.tool.think .tname { color: var(--hue-4) }
.tdet { margin: 4px 0 6px 21px; display: grid; gap: 3px }
.tdet .lab { font-size: 11px; text-transform: uppercase; letter-spacing: .06em; color: var(--ink-3) }
.tdet pre { white-space: pre-wrap; word-break: break-word; font: 12px/1.45 ui-monospace, Menlo, monospace; margin: 0;
  background: var(--code); padding: 7px 9px; border-radius: 6px; max-height: 320px; overflow: auto; color: var(--ink) }

.body p { margin: 0 0 .7em } .body p:last-child { margin-bottom: 0 }
.body h2, .body h3, .body h4 { margin: 1em 0 .35em; line-height: 1.3 } .body h2 { font-size: 1.15em }
.body h3 { font-size: 1.05em } .body h4 { font-size: 1em } .body > :first-child { margin-top: 0 }
.body ul, .body ol { margin: 0 0 .7em; padding-left: 1.4em } .body li { margin: .15em 0 }
.body code { font: 13px ui-monospace, Menlo, Consolas, monospace; background: var(--code); padding: 1px 4px;
  border-radius: 4px }
.body pre { background: var(--code); padding: 10px 12px; border-radius: 6px; overflow-x: auto; margin: 0 0 .7em }
.body pre code { background: none; padding: 0; font-size: 13px; line-height: 1.45 }
.body blockquote { margin: 0 0 .7em; padding: 6px 12px; border-left: 3px solid var(--accent-2);
  background: var(--surface); border-radius: 0 6px 6px 0 }
.body blockquote p { margin-bottom: .4em }
.body table { border-collapse: collapse; margin: 0 0 .7em; font-size: 13.5px; display: block; overflow-x: auto }
.body th, .body td { border: 1px solid var(--rule); padding: 4px 8px; text-align: left; vertical-align: top }
.body th { background: var(--surface) }
.cap { position: relative; max-height: 340px; overflow: hidden; margin: 0 0 .7em }
.cap > pre, .cap > table { margin: 0 }
.cap::after { content: ""; position: absolute; left: 0; right: 0; bottom: 0; height: 48px;
  background: linear-gradient(transparent, var(--grey)); pointer-events: none }
.cap.open { max-height: none; overflow: visible } .cap.open::after { display: none }
button.expand { display: block; margin: -4px 0 .7em; font-size: 12px; padding: 2px 10px }
.typing > :last-child::after, .typing:empty::after { content: "▍"; animation: blink 1s steps(1) infinite;
  color: var(--accent) }
.typing:empty { display: block }
@keyframes blink { 50% { opacity: 0 } }
@keyframes pulse { 50% { opacity: .25 } }
@media (prefers-reduced-motion: reduce) { .typing > :last-child::after, .tool.run .tst::after { animation: none } }

sup.cite { line-height: 0 }
sup.cite a { font-size: 10.5px; font-weight: 700; text-decoration: none; background: var(--accent-soft);
  color: var(--accent); border-radius: 3px; padding: 0 4px; margin-left: 1px }
sup.cite a:hover { background: var(--accent); color: var(--surface) }
ol.sources { list-style: none; margin: 8px 0 0; padding: 0; display: grid; gap: 8px;
  grid-template-columns: repeat(auto-fill, minmax(220px, 1fr)) }
ol.sources li { display: grid; gap: 2px; align-content: start; padding: 8px 10px; background: var(--surface);
  border: 1px solid var(--rule); border-left: 3px solid var(--hue-3); border-radius: 0 8px 8px 0; font-size: 12.5px;
  scroll-margin: 80px; min-width: 0 }
ol.sources li.hl { border-color: var(--accent-2); box-shadow: 0 0 0 2px var(--accent-2) }
ol.sources li.more { background: none; border: 0; padding: 0; align-content: center }
ol.sources li.more button { font-size: 12.5px; padding: 4px 10px; border-radius: 6px }
ol.sources .n { font-weight: 700; color: var(--accent) }
ol.sources a { font-weight: 600; text-decoration: none; color: var(--ink); overflow-wrap: anywhere }
ol.sources a:hover { color: var(--accent) }
ol.sources .pg { color: var(--ink-2) }
ol.sources q { color: var(--ink-2); font-style: italic; display: -webkit-box; -webkit-line-clamp: 4;
  -webkit-box-orient: vertical; overflow: hidden }

.approve { background: var(--surface); border: 1px solid var(--warn); border-left-width: 4px;
  border-radius: 8px; padding: 10px 12px; display: grid; gap: 6px; font-size: 13.5px }
.approve pre { margin: 0; white-space: pre-wrap; word-break: break-word; font: 12px ui-monospace, Menlo, monospace;
  max-height: 200px; overflow: auto }
.approve .row { display: flex; gap: 8px; align-items: center; flex-wrap: wrap }
.approve .row button { border-radius: 6px; padding: 4px 12px }
.notice { padding: 8px 12px; border-radius: 8px; border-left: 4px solid var(--bad); background: var(--grey);
  font-size: 13.5px; display: flex; gap: 10px; align-items: center; flex-wrap: wrap }
.notice.info { border-left-color: var(--hue-3) } .notice .body { flex: 1 }
.notice button { font-size: 12.5px; padding: 2px 8px; border-radius: 5px }
.trim { font-size: 12.5px; color: var(--ink-2); text-align: center; display: flex; gap: 10px; align-items: center }
.trim::before, .trim::after { content: ""; flex: 1; border-top: 1px dashed var(--rule) }
.empty { margin-top: 6vh; text-align: center }
.empty h2 { margin: 0 0 4px; font-size: 21px } .empty p { margin: 0 0 18px; color: var(--ink-2) }
.sugg { display: grid; gap: 8px; grid-template-columns: repeat(auto-fit, minmax(230px, 1fr)); text-align: left }
.sugg button { padding: 10px 12px; border-radius: 8px; text-align: left; line-height: 1.4; font-size: 13.5px;
  border-top: 3px solid var(--hue, var(--accent)) }
.sugg button:nth-child(4n+1) { --hue: var(--hue-1) } .sugg button:nth-child(4n+2) { --hue: var(--hue-2) }
.sugg button:nth-child(4n+3) { --hue: var(--hue-3) } .sugg button:nth-child(4n+4) { --hue: var(--hue-4) }
.sugg button:hover { border-color: var(--hue) }
.jump { position: absolute; left: 50%; transform: translateX(-50%); bottom: 6px; display: none; border-radius: 14px;
  font-size: 12.5px; box-shadow: 0 2px 10px rgba(0,0,0,.15) }
.statusrow { position: relative; padding: 0 16px }
.status { min-height: 20px; font-size: 12.5px; color: var(--ink-2); display: flex; align-items: center; gap: 8px;
  max-width: var(--col); margin: 0 auto }
.status.on::before { content: ""; width: 8px; height: 8px; border-radius: 50%; background: var(--accent-2);
  animation: pulse 1.2s ease-in-out infinite; flex: none }
.status.bad { color: var(--bad) }

/* composer: paperclip, textarea, round send button; model + tasks under it */
.composer { border-top: 1px solid var(--rule); padding: 10px 16px 8px }
.composer > * { max-width: var(--col); margin-left: auto; margin-right: auto }
.editing { margin-bottom: 8px; font-size: 12.5px; padding: 6px 10px; border-radius: 8px;
  background: var(--accent-soft); display: flex; gap: 10px; align-items: center }
.editing button { font-size: 12px; padding: 1px 8px; border-radius: 5px }
.chips { display: flex; flex-wrap: wrap; gap: 6px; margin-bottom: 6px }
.chips:empty { display: none }
.chip { display: inline-flex; align-items: center; gap: 5px; max-width: 100%; font-size: 12px; padding: 2px 4px 2px 8px;
  border-radius: 999px; border: 1px solid var(--rule); background: var(--grey); color: var(--ink-2); min-width: 0 }
.chip b { font-weight: 600; color: var(--ink); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; min-width: 0 }
.chip.bad { color: var(--bad); border-color: var(--bad) } .chip.ok b::before { content: "✓ "; color: var(--ok) }
.chip button { border: 0; background: none; padding: 0 4px; font-size: 13px; color: var(--ink-2); border-radius: 50% }
.crow { display: flex; gap: 8px; align-items: flex-end }
.clip { width: 36px; height: 40px; border: 0; background: none; padding: 0; display: inline-grid; place-items: center;
  color: var(--ink-2); border-radius: 8px; flex: none }
.clip:hover { background: var(--grey); color: var(--ink) }
.clip svg { width: 18px; height: 18px }
.tawrap { flex: 1; min-width: 0; position: relative }
textarea { display: block; width: 100%; font: inherit; font-size: 14.5px; color: var(--ink); background: var(--surface);
  border: 1px solid var(--rule); border-radius: 10px; padding: 9px 12px; resize: none; min-height: 40px; max-height: 40vh;
  line-height: 1.45 }
textarea:focus { border-color: var(--accent); outline: none }
.sendbtn { width: 38px; height: 38px; border-radius: 50%; padding: 0; display: inline-grid; place-items: center; flex: none;
  margin-bottom: 1px; background: var(--ink); color: var(--surface); border-color: var(--ink) }
.sendbtn svg { width: 18px; height: 18px; stroke-width: 2.2 }
.sendbtn:disabled { opacity: .35 }
.sendbtn.stop { background: var(--bad); border-color: var(--bad); color: #fff }
.cfoot { display: flex; align-items: center; gap: 14px; font-size: 12px; color: var(--ink-2); padding: 6px 0 0 44px;
  min-width: 0 }
.cfoot .mdl { display: inline-flex; align-items: center; gap: 5px; min-width: 0 }
.cfoot .mdl > span { overflow: hidden; text-overflow: ellipsis; white-space: nowrap }
.cfoot button { border: 0; background: none; padding: 1px 4px; font-size: 12px; border-radius: 5px; display: inline-flex;
  align-items: center; gap: 4px; color: var(--ink); font-weight: 600; white-space: nowrap }
.cfoot button:hover { background: var(--grey) }
.cfoot .todo { color: var(--ink-2); font-weight: 400 }
.cfoot .todo:disabled { opacity: .45 }
.cfoot .hint { margin-left: auto; color: var(--ink-3); white-space: nowrap; overflow: hidden; text-overflow: ellipsis }
.cfoot svg { width: 13px; height: 13px }

/* @ picker */
.mpick { position: absolute; left: 0; right: 0; bottom: calc(100% + 6px); background: var(--surface);
  border: 1px solid var(--rule); border-radius: 10px; box-shadow: 0 8px 28px rgba(0,0,0,.16); max-height: 300px;
  overflow-y: auto; padding: 4px; z-index: 20 }
.mpick .mk { font-size: 11px; text-transform: uppercase; letter-spacing: .06em; color: var(--ink-3); padding: 6px 8px 2px }
.mpick .mi { display: grid; gap: 0; width: 100%; text-align: left; border: 0; background: none; padding: 5px 8px;
  border-radius: 6px; min-width: 0 }
.mpick .mi b { font-weight: 500; font-size: 13.5px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap }
.mpick .mi span { font-size: 12px; color: var(--ink-2); overflow: hidden; text-overflow: ellipsis; white-space: nowrap }
.mpick .mi[aria-selected="true"] { background: var(--accent-soft) }
.mpick .none { padding: 8px; font-size: 12.5px; color: var(--ink-2) }

/* menus and the confirm dialog */
.menu { position: fixed; z-index: 60; min-width: 200px; max-width: min(360px, calc(100vw - 16px)); max-height: 60vh;
  overflow-y: auto; background: var(--surface); border: 1px solid var(--rule); border-radius: 10px; padding: 4px;
  box-shadow: 0 10px 32px rgba(0,0,0,.18); font-size: 13.5px }
.menu .mh { font-size: 11px; text-transform: uppercase; letter-spacing: .06em; color: var(--ink-3); padding: 6px 10px 3px }
.menu button { display: grid; grid-template-columns: 16px minmax(0, 1fr); column-gap: 6px; width: 100%; text-align: left;
  border: 0; background: none; padding: 6px 10px 6px 6px; border-radius: 6px; color: var(--ink) }
.menu button:hover, .menu button:focus-visible { background: var(--grey); outline: none }
.menu button .ck { color: var(--accent); font-weight: 700 }
.menu button small { grid-column: 2; color: var(--ink-2); font-size: 12px; overflow: hidden; text-overflow: ellipsis;
  white-space: nowrap }
.menu button.danger { color: var(--bad) }
.menu hr { border: 0; border-top: 1px solid var(--rule); margin: 4px 0 }
dialog.confirm { border: 1px solid var(--rule); border-radius: 12px; background: var(--surface); color: var(--ink);
  padding: 18px 20px; max-width: min(420px, calc(100vw - 32px)) }
dialog.confirm::backdrop { background: rgba(0,0,0,.35) }
dialog.confirm h3 { margin: 0 0 6px; font-size: 16px } dialog.confirm p { margin: 0 0 16px; color: var(--ink-2); font-size: 14px }
dialog.confirm .row { display: flex; justify-content: flex-end; gap: 8px }
dialog.confirm button { border-radius: 8px; padding: 6px 14px }
dialog.confirm .danger { background: var(--bad); color: #fff; border-color: var(--bad); font-weight: 600 }

/* side question: a slide-over panel on the right */
.sq { position: fixed; top: 0; right: 0; bottom: 0; width: min(460px, 100vw); z-index: 50; background: var(--surface);
  border-left: 1px solid var(--rule); box-shadow: -12px 0 40px rgba(0,0,0,.16); display: grid;
  grid-template-rows: auto minmax(0, 1fr) auto auto; transform: translateX(105%); transition: transform .18s ease-out;
  visibility: hidden }
.sq.open { transform: none; visibility: visible }
@media (prefers-reduced-motion: reduce) { .sq { transition: none } }
.sq > header { display: flex; align-items: flex-start; gap: 8px; padding: 12px 14px; border-bottom: 1px solid var(--rule) }
.sq > header > div { flex: 1; min-width: 0 }
.sq > header b { display: flex; align-items: center; gap: 6px; font-size: 14.5px }
.sq > header p { margin: 2px 0 0; font-size: 12.5px; color: var(--ink-2) }
.sq > header button { font-size: 12.5px; padding: 3px 9px; border-radius: 6px }
.sq .slog { padding: 14px }
.sq .turn, .sq .notice, .sq .empty { max-width: none }
.sq .empty { margin-top: 3vh; font-size: 13.5px; color: var(--ink-2) }
.sq form { border-top: 1px solid var(--rule); padding: 10px 14px 14px; display: flex; gap: 8px; align-items: flex-end }
.sq .statusrow { padding: 0 14px }
.sqscrim { position: fixed; inset: 0; z-index: 49; background: rgba(0,0,0,.18) }

@media (max-width: 760px) {
  .app, .app.collapsed { grid-template-columns: minmax(0, 1fr); padding: 0; gap: 0 }
  .app.collapsed > #side { display: flex }
  main.col { border: 0; border-radius: 0 }
  #side { display: none; position: absolute; inset: 0 auto 0 0; width: min(86vw, 330px); z-index: 6; border-radius: 0;
    box-shadow: 0 0 30px rgba(0,0,0,.35) }
  .app.side #side { display: flex } .app.side .scrim { display: block; position: absolute; inset: 0; z-index: 5;
    background: rgba(0,0,0,.35) }
  #log { padding: 14px 12px 20px } .composer { padding: 8px 10px 8px } .chead { padding: 8px 10px }
  .statusrow { padding: 0 12px }
  .adesc, .agentbtn .slug, .cfoot .hint { display: none }
  .agentbtn { max-width: none; flex: 1; justify-content: flex-start }
  .sidebtn .lbl, .topbar .tb .tbl { display: none }
  .cfoot { padding-left: 4px }
  .ufoot { margin-right: 0 }
  .bubble { max-width: calc(100% - 34px) }
}
</style>
__TOPBAR__
<div class="app" id="app">
  <aside id="side" class="col" aria-label="Conversations">
    <div class="sidetop">
      <div class="newrow">
        <button class="dark" id="new" type="button"><svg class="i" viewBox="0 0 24 24"><path d="M12 5v14M5 12h14"/></svg>New conversation</button>
        <button class="dark" id="newPick" type="button" aria-haspopup="menu" aria-label="New conversation with another agent" title="Choose the agent">▾</button>
      </div>
      <label class="agsel"><svg class="i" viewBox="0 0 24 24" aria-hidden="true"><rect x="4" y="8" width="16" height="12" rx="2"/><path d="M12 8V4"/><circle cx="12" cy="3.5" r=".6"/><path d="M9 13.5v1M15 13.5v1"/></svg>
        <select id="agentFilter" aria-label="Show the conversations of"><option value="">All agents</option></select></label>
      <input type="search" id="q" placeholder="Search conversations" aria-label="Search conversations" autocomplete="off">
      <div class="countrow"><span id="count"></span>
        <button type="button" id="selBtn" class="ghost" aria-pressed="false"><svg class="i" viewBox="0 0 24 24"><path d="M9 6h11M9 12h11M9 18h11"/><path d="M3.5 6l1.2 1.2L7 5M3.5 12l1.2 1.2L7 11"/></svg>Select</button></div>
    </div>
    <div class="selbar" id="selbar" hidden><span id="selN">0 selected</span>
      <button type="button" id="selAll">All</button><button type="button" id="selDel" class="danger">Delete</button>
      <button type="button" id="selCancel">Done</button></div>
    <nav id="convs" aria-label="Conversation list"></nav>
  </aside>
  <div class="scrim" id="scrim"></div>
  <main class="col" id="main">
    <header class="chead">
      <svg class="i" viewBox="0 0 24 24" aria-hidden="true"><rect x="4" y="8" width="16" height="12" rx="2"/><path d="M12 8V4"/><circle cx="12" cy="3.5" r=".6"/><path d="M9 13.5v1M15 13.5v1"/></svg>
      <button type="button" class="agentbtn" id="agentBtn" aria-haspopup="menu" title="Change this conversation's agent"><b id="aname"></b><span class="slug" id="aslug"></span><span class="caret">▾</span></button>
      <span class="adesc" id="adesc"></span>
      <button type="button" class="sidebtn" id="sideBtn" aria-controls="sq" aria-expanded="false" title="Ask something on the side: it is not added to this conversation"><svg class="i" viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/><path d="M9.5 9.5a2.5 2.5 0 1 1 3.5 2.3c-.6.3-1 .8-1 1.5v.4M12 17h.01"/></svg><span class="lbl">Side question</span></button>
    </header>
    <div id="log" aria-live="polite" aria-atomic="false" aria-relevant="additions"></div>
    <div class="statusrow"><button class="jump" id="jump" type="button">↓ New text below</button>
      <div class="status" id="status" role="status" aria-live="polite"></div></div>
    <form id="form" class="composer">
      <div class="editing" id="editing" hidden><span>Editing an earlier prompt: sending replaces it and every
        message after it.</span><button type="button" id="cancelEdit">Cancel</button></div>
      <div class="chips" id="chips" aria-label="Attachments and references"></div>
      <div class="crow">
        <button type="button" class="clip" id="attach" title="Add files to the library (collection “Chat uploads”) and reference them" aria-label="Attach files"><svg class="i" viewBox="0 0 24 24"><path d="M21.4 11.1l-9.2 9.2a6 6 0 0 1-8.5-8.5l9.2-9.2a4 4 0 0 1 5.7 5.7l-9.2 9.2a2 2 0 0 1-2.8-2.8l8.5-8.5"/></svg></button>
        <input type="file" id="file" multiple hidden accept=".pdf,.epub,.png,.jpg,.jpeg,.gif,.tif,.tiff,.webp,.docx,.xlsx,.pptx,.txt,.md,.csv,.json,.html,.htm,.xml">
        <div class="tawrap">
          <textarea id="text" rows="1" aria-label="Message" aria-autocomplete="list" aria-controls="mpick"
            placeholder="Type a message, @ to reference records, Enter to send"></textarea>
          <div class="mpick" id="mpick" role="listbox" aria-label="Records" hidden></div>
        </div>
        <button class="sendbtn" id="send" type="submit" aria-label="Send"></button>
      </div>
      <div class="cfoot">
        <span class="mdl"><svg class="i" viewBox="0 0 24 24" aria-hidden="true"><path d="M12 3l1.8 5.2L19 10l-5.2 1.8L12 17l-1.8-5.2L5 10l5.2-1.8z"/></svg><span id="mname"></span>
          <button type="button" id="mchange" aria-haspopup="menu" title="The model this conversation uses">Change ▾</button></span>
        <button type="button" class="todo" id="todoBtn" aria-haspopup="menu"><svg class="i" viewBox="0 0 24 24"><path d="M10 6h10M10 12h10M10 18h10"/><rect x="3" y="4.5" width="3.5" height="3.5" rx=".5"/><rect x="3" y="10.5" width="3.5" height="3.5" rx=".5"/><rect x="3" y="16.5" width="3.5" height="3.5" rx=".5"/></svg><span id="todoN">Tasks</span></button>
        <span class="hint">Shift+Enter new line · /model lists models · tools that change things ask first</span>
      </div>
    </form>
  </main>
</div>
<div class="sqscrim" id="sqscrim" hidden></div>
<aside class="sq" id="sq" aria-label="Side question" aria-hidden="true">
  <header><div><b><svg class="i" viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/><path d="M9.5 9.5a2.5 2.5 0 1 1 3.5 2.3c-.6.3-1 .8-1 1.5v.4M12 17h.01"/></svg>Side question</b>
    <p id="sqsub">Uses this conversation's recent messages as context. Nothing asked here is added to it.</p></div>
    <button type="button" id="sqClear" title="Delete this side thread">Clear</button>
    <button type="button" id="sqClose" aria-label="Close the side question panel">✕</button></header>
  <div class="slog" id="sqlog" aria-live="polite"></div>
  <div class="statusrow"><div class="status" id="sqstatus" role="status" aria-live="polite"></div></div>
  <form id="sqform"><div class="tawrap"><textarea id="sqtext" rows="1" aria-label="Side question"
    placeholder="Ask on the side, Enter to send"></textarea></div><button class="sendbtn" id="sqsend" type="submit" aria-label="Send"></button></form>
</aside>
<div class="menu" id="menu" role="menu" hidden></div>
<dialog class="confirm" id="confirm"><h3 id="cfH"></h3><p id="cfP"></p>
  <div class="row"><button type="button" id="cfNo">Cancel</button><button type="button" class="danger" id="cfYes">Delete</button></div></dialog>
<script>
const CFG = __CFG__;
const T = encodeURIComponent(CFG.token);
const $ = s => document.querySelector(s);
const app = $("#app"), text = $("#text");
const ICON = {
  up: '<svg class="i" viewBox="0 0 24 24"><path d="M12 19V5M5 12l7-7 7 7"/></svg>',
  stop: '<svg class="i" viewBox="0 0 24 24"><rect x="7" y="7" width="10" height="10" rx="1.5" fill="currentColor"/></svg>',
  pin: '<svg class="i" viewBox="0 0 24 24"><path d="M9 4h6l-1 6 3 3H7l3-3zM12 13v7"/></svg>',
  bot: '<svg class="i" viewBox="0 0 24 24"><rect x="4" y="8" width="16" height="12" rx="2"/><path d="M12 8V4M9 13.5v1M15 13.5v1"/></svg>'};
const SUGGEST = [
  "What does the library say about Rendlesham?",
  "Which incidents appear in 3+ documents this month?",
  "Where do the sources disagree about the Socorro landing? Cite the pages.",
  "Find first-hand witness descriptions of triangular craft, with quotes.",
  "What did the 1967 Pentacle letter propose, and who cites it?",
  "Which documents were added this week, and what is new in them?"];
const AGENTS = CFG.agents || [];
const agentById = id => AGENTS.find(a => a.id === id) || null;
// one transcript = a view: the main conversation, and the side-question panel
const MV = {log: $("#log"), statusEl: $("#status"), sendBtn: $("#send"), jump: $("#jump"), busy: false, live: null, side: false};
const SV = {log: $("#sqlog"), statusEl: $("#sqstatus"), sendBtn: $("#sqsend"), jump: null, busy: false, live: null, side: true};
let current = null, conv = null, currentDoc = null, convs = [], editing = null, uid = 0, sideId = null;
let selecting = false, selected = new Set(), pendingAgent = null, pendingModel = undefined;
let drafts = {}, collapsedGroups = {};
try { drafts = JSON.parse(localStorage.getItem("dixie-chat-drafts") || "{}") || {}; } catch (e) {}
try { collapsedGroups = JSON.parse(localStorage.getItem("dixie-chat-groups") || "{}") || {}; } catch (e) {}
function saveDrafts() { try { localStorage.setItem("dixie-chat-drafts", JSON.stringify(drafts)); } catch (e) {} }
try { const f = localStorage.getItem("dixie-chat-agent"); if (f && agentById(+f)) $("#agentFilter").dataset.want = f; } catch (e) {}

// ---- safe markdown: everything is escaped first, then a small subset is turned into tags
function esc(s) { return String(s).replace(/[&<>"']/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[c])); }
// "doc 12, p. 3", "[doc 12 p. 3]", "(doc 12: Some title, p. 3)" (the retrieved-passage header), "doc 12"
const CITE = /\bdoc\.?\s+(\d{1,7})(?:(?::\s*[^()\[\]\n]{1,200}?)?\s*,?\s*(?:pp?\.|page)\s*([0-9A-Za-z][\w\-–]*))?/gi;
function cite(C, doc, page, before) {
  const key = doc + ":" + (page || "");
  if (!(key in C.map)) {
    before = before.split(/\bdoc\.?\s+\d|\[pp?\.\s/i).pop();      // only the text since the previous citation
    const qs = [...before.matchAll(/[“"]([^”"\n]{12,300})[”"]/g)];
    C.list.push({doc: +doc, page: page || "", quote: qs.length ? qs[qs.length - 1][1] : ""});
    C.map[key] = C.list.length;
  }
  return "\u0001" + C.map[key] + "\u0001";
}
function inline(s, C) {
  const codes = [];
  s = s.replace(/`([^`\n]+)`/g, (m, c) => { codes.push(c); return "\u0000" + (codes.length - 1) + "\u0000"; });
  if (C) {
    s = s.replace(CITE, (m, d, p, off, all) => cite(C, d, p, all.slice(0, off)));
    if (C.doc) s = s.replace(/\[pp?\.\s*([0-9A-Za-z][\w\-–]*)\]/g, (m, p, off, all) => cite(C, C.doc, p, all.slice(0, off)));
    s = s.replace(/[(\[]\s*((?:\u0001\d+\u0001[\s,;]*)+)[)\]]/g, (m, x) => x.replace(/[\s,;]+/g, ""));
  }
  s = esc(s);
  s = s.replace(/\[([^\]\n]+)\]\((https?:\/\/[^\s)]+)\)/g, (m, t, u) =>
        `<a href="${u}" target="_blank" rel="noopener noreferrer">${t}</a>`);
  s = s.replace(/(^|[\s(])(https?:\/\/[^\s<)]+)/g, (m, p, u) =>
        `${p}<a href="${u}" target="_blank" rel="noopener noreferrer">${u}</a>`);
  s = s.replace(/\*\*([^*\n]+)\*\*/g, "<strong>$1</strong>").replace(/(^|[^*\w])\*([^*\n]+)\*(?!\w)/g, "$1<em>$2</em>")
       .replace(/(^|[^_\w])_([^_\n]+)_(?!\w)/g, "$1<em>$2</em>");
  s = s.replace(/\u0001(\d+)\u0001/g, (m, n) =>
        `<sup class="cite"><a href="#src-${C.id}-${n}" data-n="${n}" aria-label="source ${n}">${n}</a></sup>`);
  return s.replace(/\u0000(\d+)\u0000/g, (m, i) => `<code>${esc(codes[+i])}</code>`);
}
function md(src, C) {
  const lines = String(src || "").replace(/\r/g, "").split("\n"), out = [];
  const il = s => inline(s, C);
  let i = 0;
  while (i < lines.length) {
    const l = lines[i];
    if (/^```/.test(l)) {
      const buf = []; i++;
      while (i < lines.length && !/^```/.test(lines[i])) buf.push(lines[i++]);
      i++; out.push(`<pre><code>${esc(buf.join("\n"))}</code></pre>`); continue;
    }
    let m = l.match(/^(#{1,4})\s+(.*)$/);
    if (m) { const n = Math.min(4, m[1].length + 1); out.push(`<h${n}>${il(m[2])}</h${n}>`); i++; continue; }
    if (/^\s*>/.test(l)) {
      const buf = []; while (i < lines.length && /^\s*>/.test(lines[i])) buf.push(lines[i++].replace(/^\s*>\s?/, ""));
      out.push(`<blockquote>${md(buf.join("\n"), C)}</blockquote>`); continue;
    }
    if (/^\s*\|.*\|\s*$/.test(l) && i + 1 < lines.length && /^\s*\|[\s:|-]+\|\s*$/.test(lines[i + 1])) {
      const row = r => r.trim().replace(/^\||\|$/g, "").split("|").map(c => il(c.trim()));
      let h = `<table><thead><tr>${row(l).map(c => `<th>${c}</th>`).join("")}</tr></thead><tbody>`; i += 2;
      while (i < lines.length && /^\s*\|.*\|\s*$/.test(lines[i])) h += `<tr>${row(lines[i++]).map(c => `<td>${c}</td>`).join("")}</tr>`;
      out.push(h + "</tbody></table>"); continue;
    }
    if (/^\s*([-*+]|\d+[.)])\s+/.test(l)) {
      const ordered = /^\s*\d/.test(l), tag = ordered ? "ol" : "ul", items = [];
      while (i < lines.length && /^\s*([-*+]|\d+[.)])\s+/.test(lines[i])) {
        let item = lines[i++].replace(/^\s*([-*+]|\d+[.)])\s+/, "");
        while (i < lines.length && /^\s{2,}\S/.test(lines[i]) && !/^\s*([-*+]|\d+[.)])\s+/.test(lines[i])) item += " " + lines[i++].trim();
        items.push(`<li>${il(item)}</li>`);
      }
      out.push(`<${tag}>${items.join("")}</${tag}>`); continue;
    }
    if (!l.trim()) { i++; continue; }
    const buf = [];
    while (i < lines.length && lines[i].trim() && !/^(```|#{1,4}\s|\s*>|\s*([-*+]|\d+[.)])\s+)/.test(lines[i])) buf.push(lines[i++]);
    out.push(`<p>${buf.map(il).join("<br>")}</p>`);
  }
  return out.join("");
}
// while streaming: hold back the unfinished last line's half-open markup so the layout doesn't jump
function stable(s) {
  const k = s.lastIndexOf("\n");
  let head = s.slice(0, k + 1), tail = s.slice(k + 1);
  if (/^\s*(\||`)/.test(tail)) tail = "";
  if ((tail.match(/`/g) || []).length % 2) tail = tail.slice(0, tail.lastIndexOf("`"));
  if ((tail.match(/\*\*/g) || []).length % 2) tail = tail.slice(0, tail.lastIndexOf("**"));
  tail = tail.replace(/\[[^\]]*$/, "").replace(/\(?\bdoc\.?\s*\d*[,\s]*(pp?\.?\s*\w*)?$/i, "");
  return head + tail;
}
// @[doc 12: Title] tokens in your messages become links to the record
const MTOKEN = /@\[(doc|entity|incident) (\d{1,9})(?::\s*([^\]\n]*))?\]/g;
function userHtml(s) {
  return esc(s).replace(MTOKEN, (m, k, id, label) => {
    const href = k === "doc" ? `/doc/${id}?t=${T}` : k === "entity" ? `/graph/entity/${id}?t=${T}` : "";
    const inner = `<i>${k}</i> ${label || "#" + id}`;
    return href ? `<a class="mchip" href="${href}">${inner}</a>` : `<span class="mchip">${inner}</span>`;
  });
}

// ---- small helpers
function el(tag, cls, html) { const e = document.createElement(tag); if (cls) e.className = cls; if (html != null) e.innerHTML = html; return e; }
function btn(label, title, fn) { const b = el("button"); b.type = "button"; b.textContent = label; if (title) b.title = b.ariaLabel = title; b.onclick = fn; return b; }
function nearBottom(V) { const L = V.log; return L.scrollHeight - L.scrollTop - L.clientHeight < 140; }
function scroll(V, force) { if (force || nearBottom(V)) V.log.scrollTop = V.log.scrollHeight; if (V.jump) V.jump.style.display = nearBottom(V) ? "none" : "block"; }
MV.log.addEventListener("scroll", () => { if (nearBottom(MV)) MV.jump.style.display = "none"; });
MV.jump.onclick = () => scroll(MV, true);
function when(at) {
  if (!at) return "";
  const d = new Date(at), today = new Date().toDateString() === d.toDateString();
  return d.toLocaleString([], today ? {hour: "2-digit", minute: "2-digit"} : {day: "numeric", month: "short", hour: "2-digit", minute: "2-digit"});
}
function status(V, msg, kind) { V.statusEl.textContent = msg || ""; V.statusEl.className = "status " + (kind || ""); }
async function copyText(s, b) {
  try { await navigator.clipboard.writeText(s); }
  catch (e) { const t = el("textarea"); t.value = s; t.style.position = "fixed"; t.style.opacity = "0"; document.body.append(t);
    t.select(); document.execCommand("copy"); t.remove(); }
  const old = b.textContent; b.textContent = "Copied"; setTimeout(() => b.textContent = old, 1200);
}
async function api(path, data, signal) {
  const opt = data ? {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(data)} : {};
  if (signal) opt.signal = signal;
  const r = await fetch(path + (path.includes("?") ? "&" : "?") + "t=" + T, opt);
  if (!r.ok) { const e = new Error((await r.json().catch(() => ({}))).error || r.statusText); e.status = r.status; throw e; }
  return r;
}

// ---- one shared popover menu: items [{label, sub, check, danger, disabled, fn} | "-" | {head}]
const menuEl = $("#menu"); let menuFrom = null;
function menu(anchor, items, up) {
  closeMenu(); menuEl.innerHTML = "";
  for (const it of items) {
    if (it === "-") { menuEl.append(el("hr")); continue; }
    if (it.head) { menuEl.append(el("div", "mh", esc(it.head))); continue; }
    const b = el("button", it.danger ? "danger" : ""); b.type = "button"; b.setAttribute("role", "menuitem");
    b.innerHTML = `<span class="ck">${it.check ? "✓" : ""}</span><span>${esc(it.label)}</span>` + (it.sub ? `<small>${esc(it.sub)}</small>` : "");
    if (it.disabled) b.disabled = true;
    b.onclick = () => { closeMenu(); it.fn && it.fn(); };
    menuEl.append(b);
  }
  menuEl.hidden = false; menuFrom = anchor; anchor.setAttribute("aria-expanded", "true");
  const r = anchor.getBoundingClientRect(), w = menuEl.offsetWidth, h = menuEl.offsetHeight;
  let x = Math.min(r.left, innerWidth - w - 8), y = r.bottom + 4;
  if (up || y + h > innerHeight - 8) y = Math.max(8, r.top - h - 4);
  menuEl.style.left = Math.max(8, x) + "px"; menuEl.style.top = y + "px";
  (menuEl.querySelector("button:not(:disabled)") || menuEl).focus({preventScroll: true});
}
function closeMenu() { if (menuEl.hidden) return; menuEl.hidden = true; if (menuFrom) { menuFrom.setAttribute("aria-expanded", "false"); menuFrom = null; } }
document.addEventListener("mousedown", e => { if (!menuEl.hidden && !menuEl.contains(e.target) && !(menuFrom && menuFrom.contains(e.target))) closeMenu(); });
menuEl.addEventListener("keydown", e => {
  const bs = [...menuEl.querySelectorAll("button:not(:disabled)")], i = bs.indexOf(document.activeElement);
  if (e.key === "ArrowDown") { e.preventDefault(); bs[(i + 1) % bs.length]?.focus(); }
  else if (e.key === "ArrowUp") { e.preventDefault(); bs[(i - 1 + bs.length) % bs.length]?.focus(); }
  else if (e.key === "Tab") closeMenu();
});
function confirmBox(head, body, yes) {
  const d = $("#confirm"); $("#cfH").textContent = head; $("#cfP").textContent = body; $("#cfYes").textContent = yes || "Delete";
  return new Promise(res => {
    const done = v => { d.close(); $("#cfYes").onclick = $("#cfNo").onclick = null; res(v); };
    $("#cfYes").onclick = () => done(true); $("#cfNo").onclick = () => done(false);
    d.onclose = () => res(false);
    d.showModal(); $("#cfNo").focus();
  });
}

// ---- messages: yours
function userCard(V, content, id, at) {
  const m = el("div", "turn user"); if (id) m.dataset.id = id; m.dataset.raw = content;
  const row = el("div", "urow"), b = el("div", "bubble", userHtml(content));
  row.append(b, el("span", "avatar", esc(CFG.initial || "Y"))); row.lastChild.setAttribute("aria-hidden", "true");
  const f = el("div", "ufoot"), acts = el("span", "acts");
  if (!V.side) acts.append(btn("Edit", "Edit this prompt and ask again", () => startEdit(m)));
  acts.append(btn("Copy", "Copy this prompt", e => copyText(m.dataset.raw, e.currentTarget)));
  f.append(acts, el("time", "", esc(when(at || Date.now()))));
  m.append(el("span", "sr", "You said:"), row, f); V.log.append(m); return m;
}
// ---- the assistant's reply to one prompt: text blocks and tool rows in the order they happened
function botCard(V) {
  const c = {V, id: ++uid, segs: [], blocks: [], cur: "", curEl: null, ids: [], model: "", agent: conv?.agent || CFG.agent,
             at: null, nsteps: 0, nbad: 0, think: 0};
  const m = c.el = el("div", "turn bot");
  c.flow = el("div", "flow"); c.sources = el("ol", "sources"); c.sources.hidden = true;
  c.sources.setAttribute("aria-label", "Sources");
  const f = el("div", "mfoot"); c.meta = el("span", "meta"); c.acts = el("span", "acts"); f.append(c.meta, c.acts);
  m.append(el("span", "sr", "The assistant said:"), c.flow, c.sources, f);
  V.log.append(m); setMeta(c); return c;
}
function setMeta(c) { c.meta.textContent = [when(c.at), c.agent, c.model].filter(Boolean).join(" · "); }
function answerText(c) { return c.segs.concat(c.cur ? [c.cur] : []).filter(s => s.trim()).join("\n\n"); }
function renderBody(c, streaming) {
  c.C = {id: c.id, list: [], map: {}, doc: c.V.side ? null : currentDoc};
  c.segs.forEach((s, i) => { c.blocks[i].innerHTML = md(s, c.C); });
  if (c.curEl) c.curEl.innerHTML = md(streaming ? stable(c.cur) : c.cur, c.C);
}
function textBlock(c) { const b = el("div", "blk body"); c.flow.append(b); return b; }
function closeSeg(c) {                                // the text so far becomes its own block
  if (c.curEl) { if (c.cur.trim()) { c.segs.push(c.cur); c.blocks.push(c.curEl); c.curEl.classList.remove("typing"); } else c.curEl.remove(); }
  c.cur = ""; c.curEl = null;
}
function splitLabel(label) {                            // "search_knowledge(query=x, k=3)" -> name, args
  const k = label.indexOf("(");
  return k > 0 ? [label.slice(0, k), label.slice(k + 1).replace(/\)\s*$/, "")] : [label, ""];
}
function toolRow(c, name, args, kind) {
  const d = el("div", "tool " + (kind || "run"));
  const r = el("button", "trow"); r.type = "button"; r.setAttribute("aria-expanded", "false");
  r.innerHTML = `<span class="chev" aria-hidden="true">›</span><span class="apill">${esc(c.agent || "agent")}</span>` +
                `<span class="tname">${esc(name)}</span><span class="targs">${esc(args)}</span><span class="tst"></span>`;
  const det = el("div", "tdet"); det.hidden = true;
  det.innerHTML = `<div class="lab">Input</div><pre class="tin"></pre><div class="lab">Output</div><pre class="tout"></pre>`;
  det.querySelector(".tin").textContent = args ? name + "(" + args + ")" : name;
  r.onclick = () => { det.hidden = !det.hidden; r.setAttribute("aria-expanded", String(!det.hidden)); };
  d.append(r, det); c.flow.append(d); return d;
}
function toolDone(d, ok, out) {
  d.classList.remove("run"); d.classList.add(ok ? "ok" : "bad");
  d.querySelector(".tst").textContent = ok ? "✓" : "✗";
  d.querySelector(".tst").setAttribute("aria-label", ok ? "done" : "failed");
  d.querySelector(".tout").textContent = out || "(no output)";
}
function thinkRow(c, body) {
  const d = toolRow(c, "reasoning", "", "think ok");
  d.querySelectorAll(".lab")[0].hidden = d.querySelector(".tin").hidden = true;
  d.querySelectorAll(".lab")[1].textContent = "Reasoning";
  d.querySelector(".tout").textContent = body; d.querySelector(".targs").textContent = body.replace(/\s+/g, " ").slice(0, 160);
  return d;
}
function finishCard(c, retryable) {
  c.el.removeAttribute("aria-busy");
  closeSeg(c);
  renderBody(c, false);
  for (const b of c.blocks) capTall(b);
  sourceCards(c);
  c.acts.innerHTML = "";
  const raw = answerText(c);
  if (raw) c.acts.append(btn("Copy", "Copy the answer", e => copyText(raw, e.currentTarget)));
  if (retryable && !c.V.side) c.acts.append(btn("Retry", "Ask again for a new answer", () => retry()));
  const mid = c.ids[c.ids.length - 1];
  if (mid) {
    const up = btn("👍", "Good answer", () => vote(1)), down = btn("👎", "Poor answer", () => vote(-1));
    const show = v => { up.setAttribute("aria-pressed", String(v === 1)); down.setAttribute("aria-pressed", String(v === -1)); };
    const vote = async v => { const nv = c.fb === v ? 0 : v;
      try { await api("/chat/feedback", {message_id: mid, value: nv}); c.fb = nv; show(nv); } catch (e) { status(c.V, "Feedback not saved: " + e.message, "bad"); } };
    show(c.fb); c.acts.append(up, down);
  }
  if (!raw && !c.flow.children.length) c.el.remove();
}
function capTall(body) {
  for (const x of body.querySelectorAll(":scope > pre, :scope > table, blockquote > pre, li > pre")) {
    if (x.scrollHeight < 380 || x.parentElement.classList.contains("cap")) continue;
    const w = el("div", "cap"); x.replaceWith(w); w.append(x);
    const b = btn("Expand", null, () => { const o = w.classList.toggle("open"); b.textContent = o ? "Collapse" : "Expand";
      b.setAttribute("aria-expanded", String(o)); });
    b.className = "expand"; b.setAttribute("aria-expanded", "false"); w.after(b);
  }
}
async function sourceCards(c) {
  const list = c.C && c.C.list;
  if (!list || !list.length) { c.sources.hidden = true; return; }
  c.sources.hidden = false; c.sources.innerHTML = "";
  const li = list.map((s, i) => {
    const e = el("li"); e.id = `src-${c.id}-${i + 1}`;
    e.innerHTML = `<span><span class="n">${i + 1}</span> <a href="/doc/${s.doc}?t=${T}${s.page ? "&label=" + encodeURIComponent(s.page) : ""}">doc ${s.doc}</a></span>` +
                  (s.page ? `<span class="pg">p. ${esc(s.page)}</span>` : "");
    if (i >= 4) e.hidden = true;
    c.sources.append(e); return e;
  });
  if (list.length > 4) {
    const more = el("li", "more"); more.append(btn(`Show all ${list.length} sources`, null, () => {
      li.forEach(x => x.hidden = false); more.remove(); }));
    c.sources.append(more);
  }
  try {
    const cards = await (await api("/chat/sources?refs=" + encodeURIComponent(JSON.stringify(list)))).json();
    cards.forEach((k, i) => {
      if (!li[i]) return;
      let href = `/doc/${k.doc}?t=${T}`;
      if (k.idx != null) href += "&p=" + k.idx; else if (k.page) href += "&label=" + encodeURIComponent(k.page);
      if (k.found && list[i].quote) href += "&hq=" + encodeURIComponent(list[i].quote);
      li[i].innerHTML = `<span><span class="n">${i + 1}</span> <a href="${href}">${esc(k.title || "doc " + k.doc)}</a></span>` +
        `<span class="pg">doc ${k.doc}${k.page ? " · p. " + esc(k.page) : ""}${k.page && k.idx == null && k.title ? " (page not found)" : ""}</span>` +
        (k.excerpt ? `<q>${esc(k.excerpt)}</q>` : "");
    });
  } catch (e) {}
}
for (const L of [MV.log, SV.log]) L.addEventListener("click", e => {
  const a = e.target.closest("sup.cite a"); if (!a) return;
  const t = document.getElementById(a.getAttribute("href").slice(1)); if (!t) return;
  e.preventDefault(); if (t.hidden) t.parentElement.querySelector("li.more button")?.click(); t.scrollIntoView({block: "nearest", behavior: "smooth"});
  t.classList.add("hl"); setTimeout(() => t.classList.remove("hl"), 1600); t.querySelector("a")?.focus({preventScroll: true});
});
function notice(V, msg, kind, withRetry) {
  const n = el("div", "notice" + (kind ? " " + kind : "")); n.setAttribute("role", "note");
  n.append(el("div", "body", md(msg)));
  if (withRetry && !V.side) n.append(btn("Retry", "Ask the last prompt again", () => retry()));
  V.log.append(n); return n;
}
function emptyState() {
  const e = el("div", "empty"), a = conv?.agent || CFG.agent;
  e.innerHTML = `<h2>Ask the library</h2><p>${esc(a)} searches the documents and cites the pages it uses. Type <b>@</b> to point at a document, entity or incident. Try one of these:</p>`;
  const g = el("div", "sugg");
  for (const s of SUGGEST) g.append(btn(s, null, () => { text.value = s; grow(text); text.focus(); }));
  e.append(g); MV.log.append(e);
}
function trimNote(n) {
  return `Messages above this line are not sent to the model: it sees the last ${CFG.history || 30} messages of a conversation (${n} earlier left out).`;
}
function renderStored(V, c) {
  V.log.innerHTML = "";
  let card = null; const users = [];
  for (const m of c.messages) {
    if (c.context_from && m.id === c.context_from) V.log.append(el("div", "trim", esc(trimNote(c.trimmed))));
    if (m.role === "user") { if (card) finishCard(card, false); card = null; users.push(userCard(V, m.content, m.id, m.at)); continue; }
    if (m.role === "system") { if (card) { finishCard(card, false); card = null; } notice(V, m.content, /stopped/i.test(m.content) ? "info" : ""); continue; }
    if (!card) card = botCard(V);
    if (m.agent) card.agent = m.agent; if (m.model) card.model = m.model; card.at = m.at; setMeta(card);
    if (m.role === "assistant") { closeSeg(card); card.curEl = textBlock(card); card.cur = m.content; closeSeg(card); card.ids.push(m.id); card.fb = m.feedback || 0; }
    else if (m.role === "reasoning") { card.think++; thinkRow(card, m.content); }
    else if (m.role === "tool") {
      const first = m.content.split("\n")[0], lm = first.match(/\*\*(.+?)\*\*/);
      const rest = m.content.split("\n").slice(1).join("\n").replace(/^\s*```\n?|\n?```\s*$/g, "").trim();
      const ok = !first.startsWith("✗"); card.nsteps++; if (!ok) card.nbad++;
      const [name, args] = splitLabel(lm ? lm[1] : first.replace(/^\S+\s*/, ""));
      toolDone(toolRow(card, name, args), ok, rest);
    }
  }
  if (card) finishCard(card, false);
  const last = V.log.lastElementChild;
  if (!V.side && last && last.classList.contains("bot") && !c.running) {
    const acts = last.querySelector(".acts"), b = btn("Retry", "Ask again for a new answer", () => retry());
    acts.insertBefore(b, acts.children[1] || null);
  } else if (!V.side && last && last.classList.contains("notice") && !c.running && !last.querySelector("button")) {
    last.append(btn("Retry", "Ask the last prompt again", () => retry()));
  }
  return users;
}

// ---- the conversation column
function agentName(id) { return agentById(id)?.name || (id == null ? "No agent" : "agent " + id); }
async function loadList() {
  const q = $("#q").value.trim(), ag = $("#agentFilter").value;
  const qs = [q ? "q=" + encodeURIComponent(q) : "", ag ? "agent=" + ag : ""].filter(Boolean).join("&");
  try { convs = await (await api("/chat/list" + (qs ? "?" + qs : ""))).json(); } catch (e) { return; }
  for (const id of [...selected]) if (!convs.some(c => c.id === id)) selected.delete(id);
  renderList();
}
function renderList() {
  const nav = $("#convs"), q = $("#q").value.trim(); nav.innerHTML = "";
  $("#count").textContent = `${convs.length} total`;
  if (!convs.length) nav.append(el("div", "side-empty", q ? `No conversation mentions “${esc(q)}”.` : "No conversations yet."));
  const pinned = convs.filter(c => c.pinned), groups = new Map();
  for (const c of convs) if (!c.pinned) { const k = c.agent_id ?? "none"; if (!groups.has(k)) groups.set(k, []); groups.get(k).push(c); }
  for (const c of pinned) nav.append(convRow(c, q));
  for (const [k, list] of groups) {
    const key = String(k), open = !collapsedGroups[key];
    const g = el("button", "grp"); g.type = "button"; g.setAttribute("aria-expanded", String(open));
    g.innerHTML = `<span class="chev" aria-hidden="true">▾</span>${ICON.bot}<span>${esc(agentName(k === "none" ? null : k))}</span><span class="n">${list.length}</span>`;
    const box = el("div", "grpbox"); box.hidden = !open; box.setAttribute("role", "list");
    g.onclick = () => { const o = box.hidden; box.hidden = !o; g.setAttribute("aria-expanded", String(o));
      if (o) delete collapsedGroups[key]; else collapsedGroups[key] = 1;
      try { localStorage.setItem("dixie-chat-groups", JSON.stringify(collapsedGroups)); } catch (e) {} };
    for (const c of list) box.append(convRow(c, q));
    nav.append(g, box);
  }
  $("#selN").textContent = `${selected.size} selected`; $("#selDel").disabled = !selected.size;
}
function convRow(c, q) {
  const row = el("div", "conv"); row.setAttribute("role", "listitem"); row.dataset.id = c.id;
  row.setAttribute("aria-current", String(c.id === current));
  if (selecting) {
    const cb = el("input"); cb.type = "checkbox"; cb.checked = selected.has(c.id); cb.setAttribute("aria-label", "Select " + c.title);
    cb.onchange = () => { cb.checked ? selected.add(c.id) : selected.delete(c.id); $("#selN").textContent = `${selected.size} selected`; $("#selDel").disabled = !selected.size; };
    row.append(cb);
  }
  const b = el("button", "cmain"); b.type = "button"; b.title = "Open · double-click to rename";
  let prev = c.match ? esc(c.match) : "";
  if (prev && q) prev = prev.replace(new RegExp(esc(q).replace(/[.*+?^${}()|[\]\\]/g, "\\$&"), "ig"), x => `<mark>${x}</mark>`);
  b.innerHTML = `<span class="ct">${c.pinned ? ICON.pin : ""}<span>${esc(c.title)}</span></span>` +
    `<span class="cm">${c.running ? '<span class="live-dot" title="replying"></span>' : ""}<span>${esc(agentName(c.agent_id))} · ${esc(when(c.last || c.created_at))}</span><span class="id">#${c.id}</span></span>` +
    (prev ? `<span class="prev">${prev}</span>` : "");
  b.onclick = () => { if (selecting) { const cb = row.querySelector("input"); cb.checked = !cb.checked; cb.onchange(); return; } open(c.id); drawer(false); };
  b.ondblclick = e => { e.preventDefault(); if (!selecting) rename(c, row); };
  const more = el("button", "cmore", "⋯"); more.type = "button"; more.setAttribute("aria-haspopup", "menu");
  more.setAttribute("aria-label", "Actions for " + c.title);
  more.onclick = () => menu(more, [
    {label: "Rename", fn: () => rename(c, row)},
    {label: c.pinned ? "Unpin" : "Pin to the top", fn: () => update(c.id, {pinned: !c.pinned})},
    "-", {label: "Delete…", danger: true, fn: () => removeConvs([c.id], `“${c.title}”`)}]);
  row.append(b, more); return row;
}
function rename(c, row) {
  const ct = row.querySelector(".ct"), inp = el("input", "rename"); inp.value = c.title; inp.setAttribute("aria-label", "New title");
  ct.replaceWith(inp); inp.focus(); inp.select();
  let done = false;
  const finish = async save => {
    if (done) return; done = true;
    const v = inp.value.trim();
    if (save && v && v !== c.title) await update(c.id, {title: v}); else renderList();
  };
  inp.onkeydown = e => { e.stopPropagation(); if (e.key === "Enter") { e.preventDefault(); finish(true); } else if (e.key === "Escape") { e.preventDefault(); finish(false); } };
  inp.onblur = () => finish(true);
  inp.onclick = inp.ondblclick = e => e.stopPropagation();
}
async function update(id, fields) {
  try {
    const r = await (await api("/chat/update", {id, ...fields})).json();
    if (id === current && conv) { Object.assign(conv, {title: r.title, pinned: r.pinned, own_agent: r.agent_id, model: r.model});
      if ("agent_id" in fields) conv.agent_id = r.agent_id ?? CFG.agent_id, conv.agent = agentName(conv.agent_id);
      header(); }
    await loadList(); return r;
  } catch (e) { status(MV, "Not saved: " + e.message, "bad"); }
}
async function removeConvs(ids, what) {
  if (!await confirmBox(ids.length > 1 ? `Delete ${ids.length} conversations?` : "Delete this conversation?",
      `${what} and every message in ${ids.length > 1 ? "them" : "it"} (with any side questions) will be deleted. This can't be undone.`)) return;
  try {
    const r = await (await api("/chat/delete", {ids})).json();
    for (const id of r.deleted) { selected.delete(id); delete drafts[String(id)]; }
    saveDrafts();
    if (r.deleted.includes(current)) { current = conv = null; try { localStorage.removeItem("dixie-chat"); } catch (e) {} blank(); }
    await loadList();
    status(MV, r.deleted.length > 1 ? `Deleted ${r.deleted.length} conversations` : "Deleted");
  } catch (e) { status(MV, "Not deleted: " + e.message, "bad"); }
}
let qTimer = null;
$("#q").addEventListener("input", () => { clearTimeout(qTimer); qTimer = setTimeout(loadList, 250); });
for (const a of AGENTS) { const o = el("option"); o.value = a.id; o.textContent = a.name; $("#agentFilter").append(o); }
if ($("#agentFilter").dataset.want) $("#agentFilter").value = $("#agentFilter").dataset.want;
$("#agentFilter").onchange = () => { try { localStorage.setItem("dixie-chat-agent", $("#agentFilter").value); } catch (e) {} loadList(); };
function setSelecting(on) {
  selecting = on; if (!on) selected.clear();
  $("#selbar").hidden = !on; $("#selBtn").setAttribute("aria-pressed", String(on)); renderList();
}
$("#selBtn").onclick = () => setSelecting(!selecting);
$("#selCancel").onclick = () => setSelecting(false);
$("#selAll").onclick = () => { const all = selected.size === convs.length; selected = new Set(all ? [] : convs.map(c => c.id)); renderList(); };
$("#selDel").onclick = async () => { if (selected.size) { await removeConvs([...selected], `${selected.size} conversation${selected.size > 1 ? "s" : ""}`); if (!selected.size) setSelecting(false); } };

// ---- the open conversation: header (agent), composer (model)
function effAgent() { return conv ? agentById(conv.agent_id) : agentById(pendingAgent ?? defaultAgentId()); }
function defaultAgentId() { return +$("#agentFilter").value || CFG.agent_id; }
function header() {
  const a = effAgent();
  $("#aname").textContent = a ? a.name : (CFG.agent || "No agent");
  $("#aslug").textContent = a ? a.slug : "";
  $("#adesc").textContent = a ? a.desc : "";
  $("#adesc").title = a ? a.desc : "";
  const own = conv ? conv.model : pendingModel;
  const label = own || (a && a.model) || CFG.default_model;
  $("#mname").textContent = label + (own ? "" : " (agent default)");
  $("#sideBtn").disabled = !conv;
}
$("#agentBtn").onclick = () => {
  const ownId = conv ? conv.own_agent : pendingAgent, eff = effAgent();
  const items = [{head: "Agent for this conversation"}];
  for (const a of AGENTS) items.push({label: a.name, sub: a.desc, check: eff && a.id === eff.id && ownId != null,
    fn: () => conv ? update(current, {agent_id: a.id}) : (pendingAgent = a.id, header())});
  const d = agentById(CFG.agent_id);
  items.push("-", {label: `Follow the current agent${d ? " (" + d.name + ")" : ""}`, check: ownId == null,
    fn: () => conv ? update(current, {agent_id: null}) : (pendingAgent = null, header())});
  menu($("#agentBtn"), items);
};
$("#mchange").onclick = () => {
  const own = conv ? conv.model : pendingModel, a = effAgent();
  const items = [{head: "Model for this conversation"},
    {label: "Agent default", sub: (a && a.model) || CFG.default_model, check: !own,
     fn: () => conv ? update(current, {model: null}) : (pendingModel = undefined, header())}, "-"];
  for (const m of CFG.models || []) items.push({label: m.alias, sub: m.ok ? m.desc : "not set up · " + m.desc, check: own === m.alias,
    disabled: !m.ok, fn: () => conv ? update(current, {model: m.alias}) : (pendingModel = m.alias, header())});
  menu($("#mchange"), items, true);
};
async function loadTodos() {
  try {
    const t = await (await api("/chat/todos")).json();
    $("#todoN").textContent = t.length ? `${t.length} task${t.length > 1 ? "s" : ""}` : "Tasks";
    $("#todoBtn").disabled = !t.length; $("#todoBtn").title = t.length ? "Open tasks on the board" : "No open tasks";
    $("#todoBtn").onclick = () => menu($("#todoBtn"), [{head: "Open tasks"}, ...t.map(x => ({
      label: x.title, sub: [x.status.replace("_", " "), x.agent].filter(Boolean).join(" · "), check: x.status === "in_progress"}))], true);
  } catch (e) {}
}

function keepDraft() {
  const k = current == null ? "new" : String(current);
  if (text.value.trim()) drafts[k] = text.value; else delete drafts[k];
  saveDrafts();
}
function blank() {
  conv = null; currentDoc = null; MV.log.innerHTML = ""; emptyState(); header(); closeSide();
  document.title = "Chat"; text.value = drafts["new"] || ""; grow(text);
}
async function open(id) {
  if (MV.busy && id !== current) { MV.live?.abort(); }   // the reply keeps going on the server; we just stop watching
  keepDraft(); endEdit(); closeSide();
  current = id; pendingAgent = null; pendingModel = undefined;
  try { localStorage.setItem("dixie-chat", String(id)); } catch (e) {}
  text.value = drafts[String(id)] || ""; grow(text);
  let c;
  try { c = await (await api("/chat/c/" + id)).json(); } catch (e) { status(MV, "Could not open the conversation: " + e.message, "bad"); return; }
  if (current !== id) return;
  conv = c; sideId = c.side_id;
  currentDoc = c.document_id || null; CFG.history = c.history;
  header();
  document.title = `${c.title} · Chat`;
  if (c.running) {                                   // re-attach: stored up to the running prompt, then replay the turn
    const k = c.messages.map(m => m.role).lastIndexOf("user");
    c.messages = c.messages.slice(0, k + 1);
  }
  const users = renderStored(MV, c);
  if (!c.messages.length) emptyState();
  status(MV, c.trimmed ? `The model sees the last ${c.history} messages (${c.trimmed} older left out)` : "");
  scroll(MV, true); renderList();
  if (c.running) {
    const ctl = new AbortController();
    const r = await api(`/chat/c/${id}/live?from=0`, null, ctl.signal).catch(() => null);
    if (r && current === id) await follow(MV, r, users[users.length - 1], ctl);
  }
}

// ---- a turn as it streams
async function follow(V, resp, uCard, ctl) {
  V.busy = true; V.live = ctl; setBusy(V, true);
  const c = botCard(V); c.el.setAttribute("aria-busy", "true");
  const calls = {};
  let ended = null, frame = 0, nctx = null, steps = 0;
  const paint = () => { frame = 0; if (!c.curEl) return; renderBody(c, true); c.curEl.classList.add("typing"); scroll(V); };
  const repaint = () => { if (!frame) frame = requestAnimationFrame(paint); };
  const handle = ev => {
    if (ev.t === "meta") {
      c.agent = ev.agent; c.model = ev.model; setMeta(c);
      if (uCard && ev.user_id) uCard.dataset.id = ev.user_id;
      if (V.side && ev.conversation_id) sideId = ev.conversation_id;
      if (ev.note) notice(V, ev.note, "info");
      status(V, "Searching the library…", "on");
    } else if (ev.t === "ctx") {
      nctx = ev.n; status(V, ev.n ? `Found ${ev.n} passages in the library · thinking…` : "Thinking…", "on");
    } else if (ev.t === "think") {
      if (!c.thinkEl) { closeSeg(c); c.think++; c.thinkBuf = ""; c.thinkEl = thinkRow(c, ""); }
      c.thinkBuf += ev.v; c.thinkEl.querySelector(".tout").textContent = c.thinkBuf;
      c.thinkEl.querySelector(".targs").textContent = c.thinkBuf.replace(/\s+/g, " ").slice(-160);
      status(V, "Thinking…", "on");
    } else if (ev.t === "text") {
      c.thinkEl = null;
      if (!c.curEl) { c.curEl = textBlock(c); c.curEl.classList.add("typing"); }
      c.cur += ev.v; repaint(); status(V, "Writing the answer…", "on");
    } else if (ev.t === "call") {
      c.thinkEl = null; if (frame) { cancelAnimationFrame(frame); frame = 0; }
      closeSeg(c); renderBody(c, false);
      steps++; c.nsteps++;
      const [name, args] = splitLabel(ev.label);
      calls[ev.id] = toolRow(c, ev.name || name, args);
      status(V, `Step ${steps}: ${ev.label}${nctx ? ` · ${nctx} passages read so far` : ""}`, "on");
    } else if (ev.t === "result") {
      const d = calls[ev.id] || toolRow(c, ev.id, "");
      if (!ev.ok) c.nbad++;
      toolDone(d, ev.ok, ev.v + (ev.more ? `\n… ${ev.more} more characters` : ""));
      status(V, "Thinking…", "on");
    } else if (ev.t === "saved") {
      c.ids.push(ev.id); c.at = ev.at; setMeta(c);
    } else if (ev.t === "approve") { approval(c, ev); status(V, "Waiting for your approval", "on"); }
    else if (ev.t === "approved") {
      const box = document.getElementById("ap-" + ev.id);
      if (box) box.querySelector(".row").innerHTML = `<span>${ev.ok ? "Allowed" : "Denied"}</span>`;
    } else if (ev.t === "final") {
      ended = "final";
      if (ev.budget_hit) notice(V, `This turn used all ${ev.max_steps} tool steps. Send “continue” to carry on.`, "info");
    } else if (ev.t === "error") { ended = "error"; c.errorMsg = ev.v; }
    else if (ev.t === "stopped") { ended = "stopped"; }
    scroll(V);
  };
  const reader = resp.body.getReader(), dec = new TextDecoder();
  let rest = "";
  try {
    for (;;) {
      const {done, value} = await reader.read();
      if (done) break;
      rest += dec.decode(value, {stream: true});
      let k;
      while ((k = rest.indexOf("\n")) >= 0) {
        const line = rest.slice(0, k); rest = rest.slice(k + 1);
        if (line.trim()) handle(JSON.parse(line));
      }
    }
  } catch (e) { if (e.name !== "AbortError") ended = ended || "lost"; else ended = ended || "detached"; }
  if (frame) cancelAnimationFrame(frame);
  for (const b of c.flow.querySelectorAll(".approve button")) b.disabled = true;
  for (const d of c.flow.querySelectorAll(".tool.run")) { d.classList.remove("run"); d.querySelector(".tst").textContent = "–"; }
  if (ended === "detached") { V.busy = false; V.live = null; setBusy(V, false); return; }
  if (!c.at) c.at = new Date().toISOString(); setMeta(c);
  finishCard(c, ended === "final" || ended == null);
  if (ended === "final") status(V, steps ? `Done · ${steps} tool step${steps > 1 ? "s" : ""}` : "");
  else if (ended === "stopped") { notice(V, "_Stopped before the reply was finished._", "info", true); status(V, "Stopped"); }
  else if (ended === "error") { notice(V, "**Error:** `" + String(c.errorMsg).replace(/`/g, "'") + "`", "", true); status(V, "Failed: " + c.errorMsg, "bad"); }
  else if (ended === "lost") { notice(V, "Connection lost. The reply keeps going on the server; reopen the conversation to see it.", ""); status(V, "Connection lost", "bad"); }
  else status(V, "");
  V.busy = false; V.live = null; setBusy(V, false); if (!V.side) loadList(); scroll(V);
}
function setBusy(V, on) {
  V.sendBtn.innerHTML = on ? ICON.stop : ICON.up;
  V.sendBtn.classList.toggle("stop", on);
  V.sendBtn.setAttribute("aria-label", on ? "Stop the reply" : "Send");
  V.sendBtn.title = on ? "Stop the reply" : "Send (Enter)";
}
function approval(c, ev) {
  const box = el("div", "approve"); box.id = "ap-" + ev.id; box.setAttribute("role", "group");
  box.innerHTML = `<div><b>⚠ ${esc(c.agent || "The agent")} wants to run a tool that needs your approval</b></div>
    <div><code>${esc(ev.label)}</code></div><pre></pre>
    <div class="row"><button class="dark" type="button">Allow once</button><button type="button">Deny</button>
    <span>Denied automatically after ${Math.round(ev.timeout / 60)} minutes.</span></div>`;
  box.querySelector("pre").textContent = ev.args;
  const [allow, deny] = box.querySelectorAll("button");
  const answer = async ok => {
    allow.disabled = deny.disabled = true;
    try { await api("/chat/approve", {id: ev.id, allow: ok}); }
    catch (e) { box.querySelector(".row").innerHTML = `<span>${esc(e.message)}</span>`; }
  };
  allow.onclick = () => answer(true); deny.onclick = () => answer(false);
  c.flow.append(box); scroll(c.V, true);
  if (document.activeElement === document.body) allow.focus({preventScroll: true});
}
function cutFrom(node) { while (node) { const n = node.nextElementSibling; node.remove(); node = n; } }
function lastUser() { const u = MV.log.querySelectorAll(".turn.user[data-id]"); return u[u.length - 1]; }

async function send(opts) {
  opts = opts || {};
  if (MV.busy) return;
  if (uploading()) { status(MV, "Wait for the attached files to finish importing", "bad"); return; }
  const fromEdit = !opts.text && editing;
  const v = (opts.text != null ? opts.text : text.value).trim();
  if (!v) return;
  const fromCard = opts.from || (fromEdit ? editing : null);
  if (opts.text == null) { text.value = ""; grow(text); clearChips(); }
  endEdit(); closePicker();
  if (current == null) { if (!await newConv(true)) { text.value = v; grow(text); return; } }
  delete drafts[String(current)]; saveDrafts();
  MV.log.querySelector(".empty")?.remove();
  if (fromCard) cutFrom(fromCard);
  const u = userCard(MV, v, null); scroll(MV, true);
  status(MV, "Sending…", "on");
  const ctl = new AbortController();
  let resp;
  try {
    resp = await api("/chat/send", {conversation_id: current, text: v, ...(fromCard ? {from: +fromCard.dataset.id} : {})}, ctl.signal);
  } catch (e) {
    u.remove(); if (opts.text == null && !text.value) { text.value = v; grow(text); }
    status(MV, "Could not send: " + e.message, "bad");
    if (fromCard) open(current);
    return;
  }
  await follow(MV, resp, u, ctl);
}
function retry() { const u = lastUser(); if (!u || MV.busy) return; send({text: u.dataset.raw, from: u}); }
function startEdit(card) {
  if (MV.busy || !card.dataset.id) return;
  editing = card; text.value = card.dataset.raw; grow(text); $("#editing").hidden = false; text.focus();
}
function endEdit() { editing = null; $("#editing").hidden = true; }
$("#cancelEdit").onclick = () => { endEdit(); text.value = ""; grow(text); text.focus(); };
async function stop(V) {
  status(V, "Stopping…", "on");
  try { await api("/chat/stop", {conversation_id: V.side ? sideId : current}); }
  catch (e) { V.live?.abort(); }
}
// a new conversation with the given agent (default: the filter's agent, else the current agent)
async function newConv(keep, agentId) {
  const body = {agent_id: agentId ?? pendingAgent ?? defaultAgentId()};
  if (pendingModel) body.model = pendingModel;
  let c;
  try { c = await (await api("/chat/new", body)).json(); } catch (e) { status(MV, "Could not start a conversation: " + e.message, "bad"); return null; }
  if (keep) {
    current = c.id; pendingAgent = null; pendingModel = undefined;
    const a = agentById(c.agent_id);
    conv = {id: c.id, title: c.title, agent_id: c.agent_id ?? CFG.agent_id, agent: a ? a.name : CFG.agent, own_agent: c.agent_id,
            model: c.model || null, pinned: false, messages: []};
    currentDoc = null; MV.log.innerHTML = ""; header(); loadList();
    try { localStorage.setItem("dixie-chat", String(c.id)); } catch (e) {}
    return c;
  }
  await open(c.id); text.focus(); return c;
}
function grow(t) { t.style.height = "auto"; t.style.height = Math.min(t.scrollHeight + 2, innerHeight * .4) + "px"; }

$("#new").onclick = () => { keepDraft(); newConv(false); drawer(false); };
$("#newPick").onclick = () => menu($("#newPick"), [{head: "New conversation with"}, ...AGENTS.map(a => ({
  label: a.name, sub: a.desc, check: a.id === defaultAgentId(), fn: () => { keepDraft(); newConv(false, a.id); drawer(false); }}))]);

// ---- @ mentions: a picker over documents, graph entities and incidents
const picker = $("#mpick"); let pick = {items: [], i: 0, start: -1, q: null}, mTimer = null, mSeq = 0;
function activeMention(t) {
  const before = t.value.slice(0, t.selectionStart), s = before.lastIndexOf("@");
  if (s < 0 || (s > 0 && /[\w.+/-]/.test(before[s - 1]))) return null;
  const q = before.slice(s + 1);
  if (/[\[\]\n@]/.test(q) || q.length > 60) return null;
  return {start: s, q};
}
function closePicker() { picker.hidden = true; pick = {items: [], i: 0, start: -1, q: null}; text.removeAttribute("aria-activedescendant"); }
function onMentionInput() {
  const m = activeMention(text);
  if (!m) { closePicker(); return; }
  pick.start = m.start;
  if (m.q.trim().length < 2) { pick.items = []; pick.q = m.q; picker.innerHTML = '<div class="none">Type 2+ letters to find a document, entity or incident</div>'; picker.hidden = false; return; }
  if (m.q === pick.q) return;
  pick.q = m.q; clearTimeout(mTimer);
  if (!pick.items.length) { picker.innerHTML = '<div class="none">Searching…</div>'; picker.hidden = false; }
  mTimer = setTimeout(async () => {
    const seq = ++mSeq;
    let items = [];
    try { items = await (await api("/chat/mentions?q=" + encodeURIComponent(m.q.trim()))).json(); } catch (e) { return; }
    if (seq !== mSeq || pick.start < 0) return;
    pick.items = items; pick.i = 0; drawPicker();
  }, 180);
}
function drawPicker() {
  picker.innerHTML = "";
  if (!pick.items.length) { picker.innerHTML = `<div class="none">Nothing matches “${esc(pick.q.trim())}”</div>`; picker.hidden = false; return; }
  const names = {doc: "Documents", entity: "Graph entities", incident: "Incidents"};
  let kind = null;
  pick.items.forEach((it, i) => {
    if (it.kind !== kind) { kind = it.kind; picker.append(el("div", "mk", names[kind] || kind)); }
    const b = el("button", "mi"); b.type = "button"; b.id = "mi-" + i; b.setAttribute("role", "option");
    b.setAttribute("aria-selected", String(i === pick.i)); b.tabIndex = -1;
    b.innerHTML = `<b>${esc(it.label)}</b><span>${esc(it.kind + " " + it.id + (it.sub ? " · " + it.sub : ""))}</span>`;
    b.onmousedown = e => { e.preventDefault(); choose(i); };
    picker.append(b);
  });
  picker.hidden = false; text.setAttribute("aria-activedescendant", "mi-" + pick.i);
  picker.querySelector('[aria-selected="true"]')?.scrollIntoView({block: "nearest"});
}
function token(kind, id, label) {
  return `@[${kind} ${id}: ${String(label || "").replace(/[\[\]]/g, c => c === "[" ? "(" : ")").replace(/\s+/g, " ").trim().slice(0, 80)}]`;
}
function insertAt(t, start, end, s) {
  t.value = t.value.slice(0, start) + s + t.value.slice(end);
  const p = start + s.length; t.setSelectionRange(p, p); grow(t); t.focus(); refChips();
}
function choose(i) {
  const it = pick.items[i]; if (!it) return;
  insertAt(text, pick.start, text.selectionStart, token(it.kind, it.id, it.label) + " ");
  closePicker();
}
text.addEventListener("keydown", e => {
  if (!picker.hidden && pick.items.length) {
    if (e.key === "ArrowDown" || e.key === "ArrowUp") { e.preventDefault(); pick.i = (pick.i + (e.key === "ArrowDown" ? 1 : -1) + pick.items.length) % pick.items.length; drawPicker(); return; }
    if ((e.key === "Enter" || e.key === "Tab") && !e.shiftKey && !e.isComposing) { e.preventDefault(); choose(pick.i); return; }
  }
  if (!picker.hidden && e.key === "Escape") { e.preventDefault(); e.stopPropagation(); closePicker(); return; }
  if (e.key === "Enter" && !e.shiftKey && !e.isComposing) { e.preventDefault(); if (!MV.busy) send(); }
});
text.addEventListener("input", () => { grow(text); onMentionInput(); refChips(); });
text.addEventListener("click", onMentionInput);
text.addEventListener("blur", () => setTimeout(closePicker, 150));

// ---- chips above the box: files being imported, and the records the message references
const ups = [];          // {name, chip, state: "up"|"wait"|"ok"|"bad", doc}
function uploading() { return ups.some(u => u.state === "up" || u.state === "wait"); }
function clearChips() { for (let i = ups.length - 1; i >= 0; i--) if (ups[i].state !== "up" && ups[i].state !== "wait") ups.splice(i, 1); refChips(); }
function refChips() {
  const box = $("#chips"); box.innerHTML = "";
  for (const u of ups) box.append(u.chip);
  const seen = new Set();
  for (const m of text.value.matchAll(MTOKEN)) {
    const key = m[1] + m[2]; if (seen.has(key) || ups.some(u => u.doc == m[2] && m[1] === "doc")) continue; seen.add(key);
    const c = el("span", "chip"); c.innerHTML = `${esc(m[1])} ${m[2]} <b>${esc(m[3] || "")}</b>`;
    const x = btn("×", "Remove this reference", () => { text.value = text.value.replace(m[0] + " ", "").replace(m[0], ""); grow(text); refChips(); });
    c.append(x); box.append(c);
  }
}
$("#attach").onclick = () => $("#file").click();
$("#file").onchange = () => { for (const f of $("#file").files) upload(f); $("#file").value = ""; };
async function upload(f) {
  const u = {name: f.name, state: "up", doc: null, chip: el("span", "chip")};
  const say = (msg, state) => { if (state) u.state = state; u.chip.className = "chip" + (u.state === "ok" ? " ok" : u.state === "bad" ? " bad" : "");
    u.chip.innerHTML = `<b>${esc(u.name)}</b> <span>${esc(msg)}</span>`;
    if (u.state !== "up" && u.state !== "wait") u.chip.append(btn("×", "Dismiss", () => { ups.splice(ups.indexOf(u), 1); refChips(); })); };
  ups.push(u); say("uploading…"); refChips();
  const done = (id, title) => { u.doc = id; say(`doc ${id} · referenced`, "ok");
    const t = token("doc", id, title || f.name.replace(/\.[^.]+$/, ""));
    insertAt(text, text.value.length, text.value.length, (text.value && !/\s$/.test(text.value) ? " " : "") + t + " "); };
  let j;
  try {
    const r = await fetch(`/add/upload?t=${T}&name=${encodeURIComponent(f.name)}&collection=${encodeURIComponent("Chat uploads")}`,
                          {method: "POST", headers: {"Content-Type": "application/octet-stream"}, body: f});
    j = await r.json().catch(() => ({}));
    if (!r.ok) { say(j.error || r.statusText, "bad"); refChips(); return; }
  } catch (e) { say("upload failed: " + e.message, "bad"); refChips(); return; }
  if (j.status === "duplicate" && j.doc_id) { done(j.doc_id, j.title); refChips(); return; }
  say("importing… (OCR can take a while)", "wait"); refChips();
  for (let i = 0; i < 900; i++) {
    await new Promise(r => setTimeout(r, 2000));
    let s;
    try { s = (await (await api("/add/status?ids=" + j.id)).json()).jobs[0]; } catch (e) { continue; }
    if (!s) { say("lost track of the import; see Add documents", "bad"); break; }
    if ((s.status === "done" || s.status === "duplicate" || s.status === "waiting to process" || s.status === "processing") && s.doc_id) { done(s.doc_id, s.title); break; }
    if (s.status === "failed" || (s.status === "done" && !s.doc_id)) { say(s.message || "import failed", "bad"); break; }
    say(s.status + "…", "wait");
  }
  refChips();
}

// ---- side question: a slide-over panel; its thread is kept apart from the conversation
const sq = $("#sq");
async function openSide() {
  if (!conv) return;
  sq.classList.add("open"); sq.setAttribute("aria-hidden", "false"); $("#sqscrim").hidden = false;
  $("#sideBtn").setAttribute("aria-expanded", "true");
  $("#sqsub").textContent = `Uses the last messages of “${conv.title}” as context. Nothing asked here is added to it.`;
  SV.log.innerHTML = ""; status(SV, "");
  let s;
  try { s = await (await api(`/chat/c/${current}/side`)).json(); } catch (e) { status(SV, e.message, "bad"); return; }
  sideId = s.id;
  if (s.messages.length) renderStored(SV, s);
  else SV.log.append(el("div", "empty", "Ask something without derailing the conversation: a definition, a quick check, a “what did we say about…”. The answer uses read-only tools."));
  $("#sqClear").disabled = !s.id;
  scroll(SV, true);
  $("#sqtext").focus();
  if (s.running) {
    const ctl = new AbortController();
    const r = await api(`/chat/c/${s.id}/live?from=0`, null, ctl.signal).catch(() => null);
    if (r) await follow(SV, r, null, ctl);
  }
}
function closeSide() {
  if (!sq.classList.contains("open")) return;
  if (SV.busy) SV.live?.abort();
  sq.classList.remove("open"); sq.setAttribute("aria-hidden", "true"); $("#sqscrim").hidden = true;
  $("#sideBtn").setAttribute("aria-expanded", "false");
}
$("#sideBtn").onclick = () => sq.classList.contains("open") ? closeSide() : openSide();
$("#sqClose").onclick = () => { closeSide(); $("#sideBtn").focus(); };
$("#sqscrim").onclick = closeSide;
$("#sqClear").onclick = async () => {
  if (!sideId || SV.busy) return;
  if (!await confirmBox("Clear the side questions?", "The side thread of this conversation is deleted. The conversation itself is not touched.", "Clear")) return;
  try { await api("/chat/delete", {ids: [sideId]}); sideId = null; openSide(); } catch (e) { status(SV, e.message, "bad"); }
};
async function sendSide() {
  const t = $("#sqtext"), v = t.value.trim();
  if (!v || SV.busy || !current) return;
  t.value = ""; grow(t);
  SV.log.querySelector(".empty")?.remove();
  const u = userCard(SV, v, null); scroll(SV, true); status(SV, "Sending…", "on");
  const ctl = new AbortController();
  let resp;
  try { resp = await api("/chat/send", {side_of: current, text: v}, ctl.signal); }
  catch (e) { u.remove(); t.value = v; grow(t); status(SV, "Could not send: " + e.message, "bad"); return; }
  $("#sqClear").disabled = false;
  await follow(SV, resp, u, ctl);
}
$("#sqform").onsubmit = e => { e.preventDefault(); SV.busy ? stop(SV) : sendSide(); };
$("#sqtext").addEventListener("keydown", e => { if (e.key === "Enter" && !e.shiftKey && !e.isComposing) { e.preventDefault(); if (!SV.busy) sendSide(); } });
$("#sqtext").addEventListener("input", () => grow($("#sqtext")));

// ---- the conversation drawer (phone) / collapsible column (desktop)
function drawer(on) {
  const phone = matchMedia("(max-width: 760px)").matches;
  if (phone) {
    app.classList.toggle("side", on);
    $("#toggle").setAttribute("aria-expanded", String(on));
    if (on) $("#q").focus(); else if (document.activeElement && $("#side").contains(document.activeElement)) $("#toggle").focus();
  } else {
    app.classList.toggle("collapsed", !on);
    $("#toggle").setAttribute("aria-expanded", String(on));
    try { localStorage.setItem("dixie-chat-side", on ? "open" : "closed"); } catch (e) {}
  }
}
$("#toggle").onclick = () => {
  const phone = matchMedia("(max-width: 760px)").matches;
  drawer(phone ? !app.classList.contains("side") : app.classList.contains("collapsed"));
};
$("#scrim").onclick = () => drawer(false);
document.addEventListener("keydown", e => {
  if (e.key !== "Escape") return;
  if (!menuEl.hidden) { const f = menuFrom; closeMenu(); f?.focus(); return; }
  if ($("#confirm").open) return;
  if (sq.classList.contains("open")) { closeSide(); $("#sideBtn").focus(); return; }
  if (app.classList.contains("side")) { drawer(false); return; }
  if (selecting) { setSelecting(false); return; }
  const opened = MV.log.querySelectorAll(".cap.open, .trow[aria-expanded='true']");
  if (opened.length) {
    for (const x of opened) { if (x.classList.contains("trow")) x.click(); else { x.classList.remove("open");
      const b = x.nextElementSibling; if (b) { b.textContent = "Expand"; b.setAttribute("aria-expanded", "false"); } } }
    return;
  }
  if (editing) { $("#cancelEdit").click(); }
});
$("#form").onsubmit = e => { e.preventDefault(); MV.busy ? stop(MV) : send(); };
addEventListener("beforeunload", keepDraft);
addEventListener("resize", closeMenu);
setBusy(MV, false); setBusy(SV, false);

(async () => {
  try { if (localStorage.getItem("dixie-chat-side") === "closed" && !matchMedia("(max-width: 760px)").matches) drawer(false); } catch (e) {}
  if (matchMedia("(max-width: 760px)").matches) $("#toggle").setAttribute("aria-expanded", "false");
  header(); loadTodos();
  await loadList();
  const want = new URLSearchParams(location.search).get("c");     // ?c=<id> opens one, ?c=new starts empty
  let id = +want || null;
  if (!want) {
    try { id = +localStorage.getItem("dixie-chat") || null; } catch (e) {}
    if (!convs.some(c => c.id === id)) id = (convs.find(c => c.title === CFG.home) || convs[0] || {}).id ?? null;
  }
  if (id != null) await open(id);
  else blank();
  if (!matchMedia("(hover: none)").matches) text.focus();
})();
</script>"""
