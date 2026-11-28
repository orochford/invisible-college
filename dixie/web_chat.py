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


async def run_turn(repo, rag, workspace, profile, conv_id: int, text: str, turn: Turn, approve,
                   doc: dict | None = None) -> None:
    """One chat turn through the terminal's agent loop; events go to `turn`, messages to the database.
    With doc ({id, page}) it is the reader's Ask panel: document context, document-first search, read-only."""
    from . import llm
    from . import tools as toolkit
    from .agent_loop import Final, ReasoningDelta, TextDelta, ToolCall, ToolResult, run_agent
    from .runner import build_messages, resolve_model

    if not toolkit.OVERRIDES:      # headless `dixie web`: the Tools tab's settings aren't loaded yet
        toolkit.OVERRIDES.update(await repo.get_tool_settings())
    cfg = await chat_settings(repo, profile)
    if cfg["agent"] is None:
        await turn.emit({"t": "error", "v": "No agent is set up. Create one in the terminal's Agents tab."})
        return
    if text.strip().split(" ", 1)[0] == "/model":
        await turn.emit({"t": "text", "v": await model_command(repo, cfg, text.strip()[6:].strip())})
        return
    agent, dropped = web_agent(cfg["agent"])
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
    umsg = await repo.add_message(conv_id, "user", text)
    try:
        ref = await resolve_model(repo, agent, cfg["default_model"])
    except llm.ModelUnavailable as exc:
        await turn.emit({"t": "error", "v": str(exc)})
        return
    await turn.emit({"t": "meta", "agent": agent.name, "model": ref.label, "user_id": umsg.id,
                     "trimmed": trimmed_count(conv.messages),
                     "note": (f"MCP tools ({', '.join(dropped)}) only work in the terminal." if dropped else "")})
    messages, n_ctx = await build_messages(agent, text, history, rag, True, workspace=workspace,
                                           scope=cfg["scope"])
    await turn.emit({"t": "ctx", "n": n_ctx})
    if dctx:
        messages[0]["content"] += "\n\n" + doc_note(dctx, scope)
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
                await turn.emit({"t": "call", "id": ev.id, "label": ev.label})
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


async def list_conversations(repo, q: str = "", limit: int = 200) -> list[dict]:
    """Conversations newest first with their last prompt; with q, only those whose title or messages contain it
    (case-insensitive), each with a snippet around the first matching message."""
    pat = "%" + q.replace("\\", "\\\\").replace("%", "\\%").replace("_", "\\_") + "%" if q else None
    async with repo.db.acquire() as c:
        rows = await c.fetch(
            "SELECT c.id, c.title, c.document_id, c.created_at, count(m.id) AS n, max(m.created_at) AS last, "
            "(SELECT content FROM messages u WHERE u.conversation_id=c.id AND u.role='user' "
            " ORDER BY u.id DESC LIMIT 1) AS last_user, "
            "(SELECT content FROM messages h WHERE $1::text IS NOT NULL AND h.conversation_id=c.id "
            " AND h.role IN ('user','assistant') AND h.content ILIKE $1 ORDER BY h.id DESC LIMIT 1) AS hit "
            "FROM conversations c LEFT JOIN messages m ON m.conversation_id=c.id "
            "WHERE $1::text IS NULL OR c.title ILIKE $1 OR EXISTS (SELECT 1 FROM messages s WHERE "
            " s.conversation_id=c.id AND s.role IN ('user','assistant') AND s.content ILIKE $1) "
            "GROUP BY c.id ORDER BY coalesce(max(m.created_at), c.created_at) DESC LIMIT $2", pat, limit)
    out = []
    for r in rows:
        d = {k: r[k] for k in ("id", "title", "document_id", "created_at", "n", "last")}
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

    async def page(request):
        if not env.authorized(request):
            return env.denied()
        repo, _, _ = await ctx()
        cfg = await chat_settings(repo, profile())
        name = cfg["agent"].name if cfg["agent"] else "agent"
        from .pageview import STYLE
        from .web_nav import TOPBAR_CSS, topbar
        tok = request.query_params["t"]
        bar = TOPBAR_CSS + topbar(tok, "Chat", active="chat", site=env.title, extra=(
            '<button id="toggle" class="tb" type="button" aria-controls="side" aria-expanded="true">'
            '☰ Conversations</button>'))
        html = (CHAT.replace("__STYLE__", STYLE).replace("__TOPBAR__", bar)
                .replace("__TITLE__", _h(env.title)).replace("__T__", _h(tok))
                .replace("__CFG__", json.dumps({"token": request.query_params["t"], "agent": name,
                                                "home": profile().conversation})
                         .replace("<", "\\u003c")))
        return HTMLResponse(env.skeleton(html), headers=env.headers)

    async def conv_list(request):
        if not env.authorized(request):
            return env.denied()
        repo, _, _ = await ctx()
        q = request.query_params.get("q", "").strip()[:200]
        rows = await list_conversations(repo, q)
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
            doc_id = await c.fetchval("SELECT document_id FROM conversations WHERE id=$1", cid)
        msgs = [{"id": m.id, "role": m.role, "content": m.content, "agent": names.get(m.agent_id),
                 "model": m.model, "at": m.created_at, "feedback": fb.get(m.id)} for m in shown]
        trimmed = trimmed_count(conv.messages)
        return JSONResponse(_jsonable({"id": conv.id, "title": conv.title, "messages": msgs, "document_id": doc_id,
                                       "running": bool(t and not t.done), "history": HISTORY, "trimmed": trimmed,
                                       "context_from": conv.messages[-HISTORY].id if trimmed else None}),
                            headers=env.headers)

    async def conv_new(request):
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        title = str(data.get("title") or "").strip()[:120] or f"web {time.strftime('%d %b %H:%M')}"
        repo, _, _ = await ctx()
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
            cid = await c.fetchval("INSERT INTO conversations(title, document_id) VALUES($1, $2) RETURNING id",
                                   title, doc_id)
        return JSONResponse({"id": cid, "title": title}, headers=env.headers)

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
        try:
            cid = int(data.get("conversation_id"))
        except (TypeError, ValueError):
            return bad("conversation_id needed")
        if not text:
            return bad("empty message")
        repo, rag, ws = await ctx()
        if await repo.get_conversation(cid) is None:
            return bad("no such conversation", 404)
        doc = data.get("doc")
        if doc is not None:
            try:
                doc = {"id": int(doc["id"]), "page": None if doc.get("page") is None else int(doc["page"]),
                       "scope": doc.get("scope") if doc.get("scope") in ("doc", "collection", "library") else "doc"}
            except (TypeError, ValueError, KeyError):
                return bad("doc must be {id, page}")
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
        turn = Turn(cid)
        state["turns"][cid] = turn

        async def approve(agent, tool_name: str, args: dict) -> bool:
            from . import tools as toolkit
            if doc is not None:          # the Ask panel only has read-only tools; never approve anything else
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
            Route("/chat/sources", sources),
            Route("/doc/{doc_id:int}/chat", doc_chat),
            Route("/doc/{doc_id:int}/note", save_note, methods=["POST"])]


def _h(s: str) -> str:
    import html
    return html.escape(str(s), quote=True)




CHAT = r"""<title>Chat · __TITLE__</title>
<style>
__STYLE__
:root { --col: 720px; --on-accent: #ffffff; --code: #eee9de; --you: var(--accent-soft) }
@media (prefers-color-scheme: dark) { :root:not([data-theme="light"]) { --on-accent: #0d1424; --code: #0e1117 } }
:root[data-theme="dark"] { --on-accent: #0d1424; --code: #0e1117 }
html, body { height: 100% }
body { display: grid; grid-template-rows: auto minmax(0, 1fr); height: 100dvh; overflow: hidden; font-size: 16px;
  line-height: 1.6 }
:focus-visible { outline: 2px solid var(--accent-2); outline-offset: 2px }
button:focus-visible, input:focus-visible, textarea:focus-visible, a:focus-visible, summary:focus-visible {
  outline: 2px solid var(--accent-2); outline-offset: 2px }
.topbar .tb { font: 12px ui-monospace, Menlo, monospace; background: none; border: 1px solid rgba(255,255,255,.25);
  color: var(--band-ink); border-radius: 4px; padding: 2px 7px; white-space: nowrap }
button.primary { background: var(--accent); color: var(--on-accent); border-color: var(--accent); font-weight: 600 }
button.primary:hover { filter: brightness(1.08) }
button.stop { background: var(--bad); color: var(--on-accent); border-color: var(--bad); font-weight: 600 }
[hidden] { display: none !important }
.sr { position: absolute; width: 1px; height: 1px; overflow: hidden; clip: rect(0 0 0 0); white-space: nowrap }

.app { display: grid; grid-template-columns: 290px minmax(0, 1fr); min-height: 0; position: relative }
.app.collapsed { grid-template-columns: 0 minmax(0, 1fr) } .app.collapsed aside { visibility: hidden }
aside { background: var(--surface); border-right: 1px solid var(--rule); display: flex; flex-direction: column;
  min-height: 0; overflow: hidden }
.side-head { padding: 12px; display: grid; gap: 8px; border-bottom: 1px solid var(--rule) }
.side-head button { padding: 8px 12px; border-radius: 6px }
.side-head input { padding: 7px 10px; border-radius: 6px; width: 100%; background: var(--paper) }
#convs { overflow-y: auto; flex: 1; padding: 6px 8px 16px; display: grid; align-content: start; gap: 2px }
.conv { display: grid; gap: 1px; width: 100%; text-align: left; border: 0; border-left: 3px solid transparent;
  background: none; padding: 8px 10px; border-radius: 0 6px 6px 0; color: var(--ink) }
.conv:hover { background: var(--paper) }
.conv b { font-size: 14px; font-weight: 600; overflow: hidden; text-overflow: ellipsis; white-space: nowrap }
.conv .when { font-size: 12px; color: var(--ink-2); display: flex; gap: 6px; align-items: center }
.conv .prev { font-size: 13px; color: var(--ink-2); overflow: hidden; text-overflow: ellipsis; white-space: nowrap }
.conv .prev mark { background: var(--mark); color: var(--ink); border-radius: 2px }
.conv[aria-current="true"] { background: var(--accent-soft); border-left-color: var(--accent) }
.live-dot { width: 7px; height: 7px; border-radius: 50%; background: var(--hue-2); display: inline-block }
.side-empty { padding: 12px; font-size: 13px; color: var(--ink-2) }
.scrim { display: none }

main { display: grid; grid-template-rows: auto minmax(0, 1fr) auto auto; grid-template-columns: minmax(0, 1fr);
  min-height: 0; min-width: 0 }
.convbar { padding: 8px 20px; border-bottom: 1px solid var(--rule); background: var(--surface); display: flex;
  gap: 4px 12px; align-items: baseline; flex-wrap: wrap; font-size: 14px }
.convbar b { font-size: 15px } .convbar span { color: var(--ink-2) }
#log { overflow-y: auto; padding: 22px 20px 32px; overflow-anchor: auto }
.msg, .notice, .trim, .empty { max-width: var(--col); margin: 0 auto 18px }
.msg { border-radius: 8px; position: relative }
.msg > header { display: flex; align-items: center; gap: 8px; font-size: 12.5px; color: var(--ink-2);
  margin-bottom: 4px; min-height: 26px }
.msg .who { font-weight: 700; letter-spacing: .06em; text-transform: uppercase; color: var(--ink);
  display: inline-flex; align-items: center; gap: 6px }
.msg .who::before { content: ""; width: 8px; height: 8px; border-radius: 2px; background: var(--accent) }
.msg.bot .who::before { background: var(--accent-2) }
.msg.user .body { background: var(--you); border-radius: 8px; padding: 10px 14px; white-space: pre-wrap;
  overflow-wrap: anywhere }
.msg.bot { background: var(--surface); border: 1px solid var(--rule); border-top: 3px solid var(--accent-2);
  padding: 10px 16px 12px }
.msg.bot .body:empty { display: none }
.acts { margin-left: auto; display: flex; gap: 4px; opacity: 0; transition: opacity .12s }
.msg:hover .acts, .msg:focus-within .acts { opacity: 1 }
@media (hover: none) { .acts { opacity: 1 } }
.acts button, .notice button { font-size: 12.5px; padding: 2px 8px; border-radius: 4px; background: var(--surface) }
.acts button[aria-pressed="true"] { background: var(--accent-soft); border-color: var(--accent); color: var(--accent) }
.msg.bot > footer { display: flex; align-items: center; gap: 8px; margin-top: 6px; flex-wrap: wrap }
.msg.bot > footer .acts { margin-left: auto }

.body { overflow-wrap: anywhere }
.body p { margin: 0 0 .75em } .body p:last-child { margin-bottom: 0 }
.body h2, .body h3, .body h4 { margin: 1em 0 .35em; line-height: 1.3 } .body h2 { font-size: 1.2em }
.body h3 { font-size: 1.07em } .body h4 { font-size: 1em } .body > :first-child { margin-top: 0 }
.body ul, .body ol { margin: 0 0 .75em; padding-left: 1.4em } .body li { margin: .2em 0 }
.body code { font: 14px ui-monospace, Menlo, Consolas, monospace; background: var(--code); padding: 1px 4px;
  border-radius: 4px }
.body pre { background: var(--code); padding: 10px 12px; border-radius: 6px; overflow-x: auto; margin: 0 0 .75em }
.body pre code { background: none; padding: 0; font-size: 13.5px; line-height: 1.45 }
.body blockquote { margin: 0 0 .75em; padding: 8px 12px; border-left: 3px solid var(--accent-2);
  background: var(--paper); border-radius: 0 6px 6px 0 }
.body blockquote p { margin-bottom: .4em }
.body table { border-collapse: collapse; margin: 0 0 .75em; font-size: 14px; display: block; overflow-x: auto }
.body th, .body td { border: 1px solid var(--rule); padding: 4px 8px; text-align: left; vertical-align: top }
.body th { background: var(--paper) }
.cap { position: relative; max-height: 340px; overflow: hidden; margin: 0 0 .75em }
.cap > pre, .cap > table { margin: 0 }
.cap::after { content: ""; position: absolute; left: 0; right: 0; bottom: 0; height: 48px;
  background: linear-gradient(transparent, var(--surface)); pointer-events: none }
.cap.open { max-height: none; overflow: visible } .cap.open::after { display: none }
button.expand { display: block; margin: -6px 0 .75em; font-size: 12.5px; padding: 2px 10px }
.typing > :last-child::after, .typing:empty::after { content: "▍"; animation: blink 1s steps(1) infinite;
  color: var(--accent) }
@keyframes blink { 50% { opacity: 0 } }
@media (prefers-reduced-motion: reduce) { .typing > :last-child::after { animation: none } }

sup.cite { line-height: 0 }
sup.cite a { font-size: 11px; font-weight: 700; text-decoration: none; background: var(--accent-soft);
  color: var(--accent); border-radius: 3px; padding: 0 4px; margin-left: 1px }
sup.cite a:hover { background: var(--accent); color: var(--on-accent) }
ol.sources { list-style: none; margin: 12px 0 0; padding: 10px 0 0; border-top: 1px dashed var(--rule);
  display: grid; gap: 8px; grid-template-columns: repeat(auto-fill, minmax(230px, 1fr)) }
ol.sources li { display: grid; gap: 2px; align-content: start; padding: 8px 10px; background: var(--paper);
  border: 1px solid var(--rule); border-left: 3px solid var(--hue-3); border-radius: 0 6px 6px 0; font-size: 13px;
  scroll-margin: 80px }
ol.sources li.hl { border-color: var(--accent-2); box-shadow: 0 0 0 2px var(--accent-2) }
ol.sources li.more { background: none; border: 0; padding: 0; align-content: center }
ol.sources li.more button { font-size: 13px; padding: 4px 10px; border-radius: 4px }
ol.sources .n { font-weight: 700; color: var(--accent) }
ol.sources a { font-weight: 600; text-decoration: none; color: var(--ink) } ol.sources a:hover { color: var(--accent) }
ol.sources .pg { color: var(--ink-2) }
ol.sources q { color: var(--ink-2); font-style: italic; display: -webkit-box; -webkit-line-clamp: 4;
  -webkit-box-orient: vertical; overflow: hidden }

details.steps { font-size: 13.5px; color: var(--ink-2) }
details.steps > summary { cursor: pointer; display: inline-flex; gap: 6px; align-items: center; padding: 2px 8px;
  border: 1px solid var(--rule); border-radius: 12px; background: var(--paper) }
details.steps[open] { flex-basis: 100%; order: 3 }
details.steps .list { margin-top: 8px; display: grid; gap: 4px; border-left: 3px solid var(--hue-4); padding-left: 10px }
details.step summary { cursor: pointer; overflow: hidden; text-overflow: ellipsis; white-space: nowrap }
details.step.bad summary { color: var(--bad) }
details.step pre { white-space: pre-wrap; word-break: break-word; font: 12.5px/1.45 ui-monospace, Menlo, monospace;
  background: var(--code); padding: 8px 10px; border-radius: 6px; max-height: 320px; overflow: auto; color: var(--ink);
  margin: 4px 0 }
.approve { margin: 4px 0 10px; background: var(--paper); border: 1px solid var(--warn); border-left-width: 4px;
  border-radius: 6px; padding: 10px 12px; display: grid; gap: 6px }
.approve b { color: var(--ink) }
.approve pre { margin: 0; white-space: pre-wrap; word-break: break-word; font: 12.5px ui-monospace, Menlo, monospace;
  max-height: 200px; overflow: auto }
.approve .row { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; font-size: 13.5px }
.notice { padding: 8px 12px; border-radius: 6px; border-left: 4px solid var(--bad); background: var(--surface);
  font-size: 14px; display: flex; gap: 10px; align-items: center; flex-wrap: wrap }
.notice.info { border-left-color: var(--hue-3) } .notice .body { flex: 1 }
.trim { font-size: 13px; color: var(--ink-2); text-align: center; display: flex; gap: 10px; align-items: center }
.trim::before, .trim::after { content: ""; flex: 1; border-top: 1px dashed var(--rule) }
.empty { margin-top: 8vh; text-align: center }
.empty h2 { margin: 0 0 4px; font-size: 22px } .empty p { margin: 0 0 18px; color: var(--ink-2) }
.sugg { display: grid; gap: 8px; grid-template-columns: repeat(auto-fit, minmax(240px, 1fr)); text-align: left }
.sugg button { padding: 10px 12px; border-radius: 6px; text-align: left; line-height: 1.4; font-size: 14px;
  border-top: 3px solid var(--hue, var(--accent)) }
.sugg button:nth-child(4n+1) { --hue: var(--hue-1) } .sugg button:nth-child(4n+2) { --hue: var(--hue-2) }
.sugg button:nth-child(4n+3) { --hue: var(--hue-3) } .sugg button:nth-child(4n+4) { --hue: var(--hue-4) }
.sugg button:hover { border-color: var(--hue) }
#jump { position: absolute; left: 50%; transform: translateX(-50%); bottom: 8px; display: none; border-radius: 14px;
  font-size: 13px; box-shadow: 0 2px 10px rgba(0,0,0,.15) }
.statusrow { position: relative; max-width: calc(var(--col) + 40px); width: 100%; margin: 0 auto; padding: 0 20px }
#status { min-height: 22px; font-size: 13.5px; color: var(--ink-2); display: flex; align-items: center; gap: 8px }
#status.on::before { content: ""; width: 8px; height: 8px; border-radius: 50%; background: var(--accent-2);
  animation: pulse 1.2s ease-in-out infinite }
#status.bad { color: var(--bad) }
@keyframes pulse { 50% { opacity: .25 } }
form { background: var(--surface); border-top: 1px solid var(--rule); padding: 10px 20px 12px }
.editing { max-width: var(--col); margin: 0 auto 8px; font-size: 13px; padding: 6px 10px; border-radius: 6px;
  background: var(--accent-soft); display: flex; gap: 10px; align-items: center }
.editing[hidden] { display: none }
.compose { max-width: var(--col); margin: 0 auto; display: flex; gap: 10px; align-items: flex-end }
textarea { flex: 1; font: inherit; color: var(--ink); background: var(--paper); border: 1px solid var(--rule);
  border-radius: 8px; padding: 10px 12px; resize: none; min-height: 48px; max-height: 40vh; line-height: 1.45 }
textarea:focus { border-color: var(--accent) }
#send { min-width: 84px; padding: 11px 16px; border-radius: 8px }
.hint { max-width: var(--col); margin: 6px auto 0; font-size: 12.5px; color: var(--ink-2) }
@media (max-width: 760px) {
  .app, .app.collapsed { grid-template-columns: minmax(0, 1fr) }
  .app.collapsed aside { visibility: visible }
  aside { display: none; position: absolute; inset: 0 auto 0 0; width: min(86vw, 340px); z-index: 6;
    box-shadow: 0 0 30px rgba(0,0,0,.35) }
  .app.side aside { display: flex } .app.side .scrim { display: block; position: absolute; inset: 0; z-index: 5;
    background: rgba(0,0,0,.35) }
  #log { padding: 14px 12px 24px } form { padding: 8px 12px 10px } .convbar { padding: 6px 12px }
  .statusrow { padding: 0 12px }
  .convbar { flex-wrap: nowrap } .convbar span { overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
    min-width: 0; font-size: 13px } .convbar b { white-space: nowrap; overflow: hidden; text-overflow: ellipsis;
    max-width: 55% } .msg.bot { padding: 8px 12px 10px } .hint { display: none }
}
</style>
__TOPBAR__
<div class="app" id="app">
  <aside id="side" aria-label="Conversations">
    <div class="side-head">
      <button class="primary" id="new" type="button">+ New conversation</button>
      <input type="search" id="q" placeholder="Search conversations" aria-label="Search conversations" autocomplete="off">
    </div>
    <nav id="convs" aria-label="Conversation list"></nav>
  </aside>
  <div class="scrim" id="scrim"></div>
  <main>
    <div class="convbar"><b id="ctitle">Chat</b><span id="cinfo"></span></div>
    <div id="log" aria-live="polite" aria-atomic="false" aria-relevant="additions"></div>
    <div class="statusrow"><button id="jump" type="button">↓ New text below</button>
      <div id="status" role="status" aria-live="polite"></div></div>
    <form id="form">
      <div class="editing" id="editing" hidden><span>Editing an earlier prompt: sending replaces it and every
        message after it.</span><button type="button" id="cancelEdit">Cancel</button></div>
      <div class="compose">
        <textarea id="text" rows="1" aria-label="Message" aria-describedby="hint"
          placeholder="Ask about a case, person, place or document, e.g. “What do the sources say about Socorro?”"></textarea>
        <button class="primary" id="send" type="submit">Send</button>
      </div>
      <div class="hint" id="hint">Enter sends · Shift+Enter new line · /model switches models · tools that change
        things ask you first</div>
    </form>
  </main>
</div>
<script>
const CFG = __CFG__;
const T = encodeURIComponent(CFG.token);
const $ = s => document.querySelector(s);
const log = $("#log"), text = $("#text"), sendBtn = $("#send"), app = $("#app"), statusEl = $("#status");
const SUGGEST = [
  "What does the library say about Rendlesham?",
  "Which incidents appear in 3+ documents this month?",
  "Where do the sources disagree about the Socorro landing? Cite the pages.",
  "Find first-hand witness descriptions of triangular craft, with quotes.",
  "What did the 1967 Pentacle letter propose, and who cites it?",
  "Which documents were added this week, and what is new in them?"];
let current = null, currentDoc = null, busy = false, convs = [], editing = null, live = null, uid = 0;
let drafts = {};
try { drafts = JSON.parse(localStorage.getItem("dixie-chat-drafts") || "{}") || {}; } catch (e) {}
function saveDrafts() { try { localStorage.setItem("dixie-chat-drafts", JSON.stringify(drafts)); } catch (e) {} }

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
    // "(doc 12, p. 3)" / "[doc 12 p. 3; doc 4 p. 1]" -> just the markers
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

// ---- small helpers
function el(tag, cls, html) { const e = document.createElement(tag); if (cls) e.className = cls; if (html != null) e.innerHTML = html; return e; }
function btn(label, title, fn) { const b = el("button"); b.type = "button"; b.textContent = label; if (title) b.title = b.ariaLabel = title; b.onclick = fn; return b; }
function nearBottom() { return log.scrollHeight - log.scrollTop - log.clientHeight < 140; }
function scroll(force) { if (force || nearBottom()) log.scrollTop = log.scrollHeight; $("#jump").style.display = nearBottom() ? "none" : "block"; }
log.addEventListener("scroll", () => { if (nearBottom()) $("#jump").style.display = "none"; });
$("#jump").onclick = () => scroll(true);
function when(at) {
  if (!at) return "";
  const d = new Date(at), today = new Date().toDateString() === d.toDateString();
  return d.toLocaleString([], today ? {hour: "2-digit", minute: "2-digit"} : {day: "numeric", month: "short", hour: "2-digit", minute: "2-digit"});
}
function status(msg, kind) {
  statusEl.textContent = msg || "";
  statusEl.className = kind || "";
}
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

// ---- messages
function userCard(content, id, at) {
  const m = el("article", "msg user"); if (id) m.dataset.id = id;
  const h = el("header"); h.append(el("span", "who", "You"), el("time", "", esc(when(at || Date.now()))));
  const acts = el("span", "acts");
  acts.append(btn("Edit", "Edit this prompt and ask again", () => startEdit(m)),
              btn("Copy", "Copy this prompt", e => copyText(m.dataset.raw, e.currentTarget)));
  h.append(acts); m.dataset.raw = content;
  const b = el("div", "body"); b.textContent = content; m.append(h, b); log.append(m); return m;
}
// one assistant reply: answer text (all of the turn's text segments), sources, folded steps, actions
function botCard() {
  const c = {id: ++uid, segs: [], cur: "", ids: [], model: "", agent: CFG.agent, at: null, nsteps: 0, nbad: 0, think: 0};
  const m = c.el = el("article", "msg bot");
  const h = el("header"); c.meta = el("span", "meta");
  h.append(el("span", "who", "Assistant"), c.meta); m.append(h);
  c.approvals = el("div"); c.body = el("div", "body"); c.sources = el("ol", "sources"); c.sources.hidden = true;
  c.sources.setAttribute("aria-label", "Sources");
  const f = el("footer");
  c.steps = el("details", "steps"); c.steps.hidden = true;
  c.steps.append(el("summary"), el("div", "list"));
  c.acts = el("span", "acts");
  f.append(c.steps, c.acts);
  m.append(c.approvals, c.body, c.sources, f);
  log.append(m); setMeta(c); return c;
}
function setMeta(c) {
  c.meta.textContent = [c.agent, c.model, when(c.at)].filter(Boolean).join(" · ");
}
function answerText(c) { return c.segs.concat(c.cur ? [c.cur] : []).filter(s => s.trim()).join("\n\n"); }
function renderBody(c, streaming) {
  c.C = {id: c.id, list: [], map: {}, doc: currentDoc};
  const src = answerText(c);
  c.body.innerHTML = md(streaming ? stable(src) : src, c.C);
}
function addStep(c, summary, body, bad) {
  c.steps.hidden = false;
  const d = el("details", "step" + (bad ? " bad" : ""));
  const s = el("summary"); s.textContent = summary; d.append(s);
  const p = el("pre"); if (body != null) p.textContent = body; else p.hidden = true; d.append(p);
  c.steps.querySelector(".list").append(d); stepSummary(c); return d;
}
function stepSummary(c) {
  const parts = [];
  if (c.nsteps) parts.push(`${c.nsteps} tool call${c.nsteps > 1 ? "s" : ""}` + (c.nbad ? ` (${c.nbad} failed)` : ""));
  if (c.think) parts.push("reasoning");
  c.steps.querySelector("summary").textContent = "⚙ " + (parts.join(" · ") || "steps");
}
function finishCard(c, retryable) {
  c.el.removeAttribute("aria-busy");
  c.body.classList.remove("typing");
  renderBody(c, false);
  capTall(c.body);
  sourceCards(c);
  c.acts.innerHTML = "";
  const raw = answerText(c);
  if (raw) c.acts.append(btn("Copy", "Copy the answer", e => copyText(raw, e.currentTarget)));
  if (retryable) c.acts.append(btn("Retry", "Ask again for a new answer", () => retry()));
  const mid = c.ids[c.ids.length - 1];
  if (mid) {
    const up = btn("👍", "Good answer", () => vote(1)), down = btn("👎", "Poor answer", () => vote(-1));
    const show = v => { up.setAttribute("aria-pressed", String(v === 1)); down.setAttribute("aria-pressed", String(v === -1)); };
    const vote = async v => { const nv = c.fb === v ? 0 : v;
      try { await api("/chat/feedback", {message_id: mid, value: nv}); c.fb = nv; show(nv); } catch (e) { status("Feedback not saved: " + e.message, "bad"); } };
    show(c.fb); c.acts.append(up, down);
  }
  if (!raw && !c.nsteps && !c.think && !c.approvals.children.length) c.el.remove();
}
// long code blocks and tables get a fixed height and an Expand button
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
    if (i >= 4) e.hidden = true;                      // the first four; the rest behind "Show all"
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
log.addEventListener("click", e => {
  const a = e.target.closest("sup.cite a"); if (!a) return;
  const t = document.getElementById(a.getAttribute("href").slice(1)); if (!t) return;
  e.preventDefault(); if (t.hidden) t.parentElement.querySelector("li.more button")?.click(); t.scrollIntoView({block: "nearest", behavior: "smooth"});
  t.classList.add("hl"); setTimeout(() => t.classList.remove("hl"), 1600); t.querySelector("a")?.focus({preventScroll: true});
});
function notice(msg, kind, withRetry) {
  const n = el("div", "notice" + (kind ? " " + kind : "")); n.setAttribute("role", "note");
  n.append(el("div", "body", md(msg)));
  if (withRetry) n.append(btn("Retry", "Ask the last prompt again", () => retry()));
  log.append(n); return n;
}
function emptyState() {
  const e = el("div", "empty");
  e.innerHTML = `<h2>Ask the library</h2><p>${esc(CFG.agent)} searches the documents and cites the pages it uses. Try one of these:</p>`;
  const g = el("div", "sugg");
  for (const s of SUGGEST) g.append(btn(s, null, () => { text.value = s; grow(); text.focus(); }));
  e.append(g); log.append(e);
}
function trimNote(n) {
  return `Messages above this line are not sent to the model: it sees the last ${CFG.history || 30} messages of a conversation (${n} earlier left out).`;
}

function renderStored(c) {
  log.innerHTML = "";
  let card = null, users = [];
  const msgs = c.messages;
  for (const m of msgs) {
    if (c.context_from && m.id === c.context_from) log.append(el("div", "trim", esc(trimNote(c.trimmed))));
    if (m.role === "user") { if (card) finishCard(card, false); card = null; users.push(userCard(m.content, m.id, m.at)); continue; }
    if (m.role === "system") { if (card) { finishCard(card, false); card = null; } notice(m.content, /stopped/i.test(m.content) ? "info" : ""); continue; }
    if (!card) card = botCard();
    if (m.agent) card.agent = m.agent; if (m.model) card.model = m.model; card.at = m.at; setMeta(card);
    if (m.role === "assistant") { card.segs.push(m.content); card.ids.push(m.id); card.fb = m.feedback || 0; }
    else if (m.role === "reasoning") { card.think++; stepSummary(card); addStep(card, "Reasoning", m.content); }
    else if (m.role === "tool") {
      const first = m.content.split("\n")[0].replace(/\*\*/g, "");
      const rest = m.content.split("\n").slice(1).join("\n").replace(/^\s*```\n?|\n?```\s*$/g, "").trim();
      const bad = first.startsWith("✗"); card.nsteps++; if (bad) card.nbad++;
      addStep(card, first, rest, bad);
    }
  }
  if (card) finishCard(card, false);
  // Retry goes on the last reply (or the last error), when the conversation ends with one
  const last = log.lastElementChild;
  if (last && last.classList.contains("bot") && !c.running) {
    const acts = last.querySelector(".acts"), b = btn("Retry", "Ask again for a new answer", () => retry());
    acts.insertBefore(b, acts.children[1] || null);
  } else if (last && last.classList.contains("notice") && !c.running && !last.querySelector("button")) {
    last.append(btn("Retry", "Ask the last prompt again", () => retry()));
  }
  return users;
}

// ---- conversations
async function loadList() {
  const q = $("#q").value.trim();
  try { convs = await (await api("/chat/list" + (q ? "?q=" + encodeURIComponent(q) : ""))).json(); } catch (e) { return; }
  const nav = $("#convs"); nav.innerHTML = "";
  if (!convs.length) nav.append(el("div", "side-empty", q ? `No conversation mentions “${esc(q)}”.` : "No conversations yet."));
  for (const c of convs) {
    const b = el("button", "conv"); b.type = "button";
    b.setAttribute("aria-current", String(c.id === current));
    let prev = esc(c.match || c.last_user || "");
    if (c.match && q) prev = prev.replace(new RegExp(q.replace(/[.*+?^${}()|[\]\\]/g, "\\$&").replace(/&/g, "&amp;"), "ig"), x => `<mark>${x}</mark>`);
    b.innerHTML = `<b>${esc(c.title)}</b><span class="when">${c.running ? '<span class="live-dot" title="replying"></span><span>replying ·</span>' : ""}` +
                  `<span>${esc(when(c.last || c.created_at))}${c.n ? " · " + c.n + " messages" : ""}</span></span>` +
                  (prev ? `<span class="prev">${prev}</span>` : "");
    b.onclick = () => { open(c.id); drawer(false); };
    nav.append(b);
  }
}
let qTimer = null;
$("#q").addEventListener("input", () => { clearTimeout(qTimer); qTimer = setTimeout(loadList, 250); });

function keepDraft() {
  const k = current == null ? "new" : String(current);
  if (text.value.trim()) drafts[k] = text.value; else delete drafts[k];
  saveDrafts();
}
async function open(id) {
  if (busy && id !== current) { live?.abort(); }      // the reply keeps going on the server; we just stop watching
  keepDraft(); endEdit();
  current = id;
  try { localStorage.setItem("dixie-chat", String(id)); } catch (e) {}
  text.value = drafts[String(id)] || ""; grow();
  let c;
  try { c = await (await api("/chat/c/" + id)).json(); } catch (e) { status("Could not open the conversation: " + e.message, "bad"); return; }
  if (current !== id) return;
  currentDoc = c.document_id || null; CFG.history = c.history;
  $("#ctitle").textContent = c.title;
  $("#cinfo").textContent = `${CFG.agent}` + (c.trimmed ? ` · the model sees the last ${c.history} messages (${c.trimmed} older left out)` : "");
  document.title = `${c.title} · Chat`;
  let msgs = c.messages;
  if (c.running) {                                   // re-attach: stored up to the running prompt, then replay the turn
    const k = msgs.map(m => m.role).lastIndexOf("user");
    c.messages = msgs.slice(0, k + 1);
  }
  const users = renderStored(c);
  if (!c.messages.length) emptyState();
  status("");
  scroll(true); loadList();
  if (c.running) {
    const ctl = new AbortController();
    const r = await api(`/chat/c/${id}/live?from=0`, null, ctl.signal).catch(() => null);
    if (r && current === id) await follow(r, users[users.length - 1], ctl);
  }
}

// ---- a turn as it streams
async function follow(resp, uCard, ctl) {
  busy = true; live = ctl; setBusy(true);
  const c = botCard(); c.el.setAttribute("aria-busy", "true"); c.body.classList.add("typing");
  const calls = {};
  let ended = null, frame = 0, nctx = null, steps = 0;
  const paint = () => { frame = 0; renderBody(c, true); c.body.classList.add("typing"); scroll(); };
  const repaint = () => { if (!frame) frame = requestAnimationFrame(paint); };
  const handle = ev => {
    if (ev.t === "meta") {
      c.agent = ev.agent; c.model = ev.model; setMeta(c);
      if (uCard && ev.user_id) uCard.dataset.id = ev.user_id;
      if (ev.note) notice(ev.note, "info");
      status("Searching the library…", "on");
    } else if (ev.t === "ctx") {
      nctx = ev.n; status(ev.n ? `Found ${ev.n} passages in the library · thinking…` : "Thinking…", "on");
    } else if (ev.t === "think") {
      if (!c.thinkEl) { c.think++; c.thinkEl = addStep(c, "Reasoning", ""); c.thinkBuf = ""; }
      c.thinkBuf += ev.v; c.thinkEl.querySelector("pre").textContent = c.thinkBuf;
      status("Thinking…", "on");
    } else if (ev.t === "text") {
      c.thinkEl = null;
      c.cur += ev.v; repaint(); status("Writing the answer…", "on");
    } else if (ev.t === "call") {
      c.thinkEl = null;
      if (c.cur.trim()) { c.segs.push(c.cur); } c.cur = ""; repaint();
      steps++; c.nsteps++;
      calls[ev.id] = addStep(c, "⚙ " + ev.label + " …", null);
      status(`Step ${steps}: ${ev.label}${nctx ? ` · ${nctx} passages read so far` : ""}`, "on");
    } else if (ev.t === "result") {
      const d = calls[ev.id] || addStep(c, ev.id, null);
      const s = d.querySelector("summary");
      s.textContent = (ev.ok ? "⚙ " : "✗ ") + s.textContent.replace(/^⚙ /, "").replace(/ …$/, "");
      if (!ev.ok) { d.classList.add("bad"); c.nbad++; stepSummary(c); }
      const p = d.querySelector("pre"); p.hidden = false; p.textContent = ev.v + (ev.more ? `\n… ${ev.more} more characters` : "");
      status("Thinking…", "on");
    } else if (ev.t === "saved") {
      c.ids.push(ev.id); c.at = ev.at; setMeta(c);
    } else if (ev.t === "approve") { approval(c, ev); status("Waiting for your approval", "on"); }
    else if (ev.t === "approved") {
      const box = document.getElementById("ap-" + ev.id);
      if (box) box.querySelector(".row").innerHTML = `<span>${ev.ok ? "Allowed" : "Denied"}</span>`;
    } else if (ev.t === "final") {
      ended = "final";
      if (ev.budget_hit) notice(`This turn used all ${ev.max_steps} tool steps. Send “continue” to carry on.`, "info");
    } else if (ev.t === "error") { ended = "error"; c.errorMsg = ev.v; }
    else if (ev.t === "stopped") { ended = "stopped"; }
    scroll();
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
  if (c.cur.trim()) c.segs.push(c.cur); c.cur = "";
  for (const b of c.approvals.querySelectorAll("button")) b.disabled = true;
  if (ended === "detached") { busy = false; live = null; setBusy(false); return; }   // switched conversation
  finishCard(c, ended === "final" || ended == null);
  if (ended === "final") status(steps ? `Done · ${steps} tool step${steps > 1 ? "s" : ""}` : "");
  else if (ended === "stopped") { notice("_Stopped before the reply was finished._", "info", true); status("Stopped"); }
  else if (ended === "error") { notice("**Error:** `" + String(c.errorMsg).replace(/`/g, "'") + "`", "", true); status("Failed: " + c.errorMsg, "bad"); }
  else if (ended === "lost") { notice("Connection lost. The reply keeps going on the server; reopen the conversation to see it.", ""); status("Connection lost", "bad"); }
  else status("");
  busy = false; live = null; setBusy(false); loadList(); scroll();
}
function setBusy(on) {
  sendBtn.textContent = on ? "Stop" : "Send";
  sendBtn.className = on ? "stop" : "primary";
  sendBtn.setAttribute("aria-label", on ? "Stop the reply" : "Send");
}

function approval(c, ev) {
  const box = el("div", "approve"); box.id = "ap-" + ev.id; box.setAttribute("role", "group");
  box.innerHTML = `<div><b>⚠ ${esc(CFG.agent)} wants to run a tool that needs your approval</b></div>
    <div><code>${esc(ev.label)}</code></div><pre></pre>
    <div class="row"><button class="primary" type="button">Allow once</button><button type="button">Deny</button>
    <span>Denied automatically after ${Math.round(ev.timeout / 60)} minutes.</span></div>`;
  box.querySelector("pre").textContent = ev.args;
  const [allow, deny] = box.querySelectorAll("button");
  const answer = async ok => {
    allow.disabled = deny.disabled = true;
    try { await api("/chat/approve", {id: ev.id, allow: ok}); }
    catch (e) { box.querySelector(".row").innerHTML = `<span>${esc(e.message)}</span>`; }
  };
  allow.onclick = () => answer(true); deny.onclick = () => answer(false);
  c.approvals.append(box); scroll(true);
  if (document.activeElement === document.body) allow.focus({preventScroll: true});   // never pull focus from typing
}

// remove an article and everything after it (retry / edit replace them)
function cutFrom(node) { while (node) { const n = node.nextElementSibling; node.remove(); node = n; } }
function lastUser() { const u = log.querySelectorAll("article.user[data-id]"); return u[u.length - 1]; }

async function send(opts) {
  opts = opts || {};
  if (busy) return;
  const fromEdit = !opts.text && editing;
  const v = (opts.text != null ? opts.text : text.value).trim();
  if (!v) return;
  const fromCard = opts.from || (fromEdit ? editing : null);
  if (opts.text == null) { text.value = ""; grow(); }
  endEdit();
  if (current == null) await newConv(true);
  delete drafts[String(current)]; saveDrafts();
  log.querySelector(".empty")?.remove();
  if (fromCard) cutFrom(fromCard);
  const u = userCard(v, null); scroll(true);
  status("Sending…", "on");
  const ctl = new AbortController();
  let resp;
  try {
    resp = await api("/chat/send", {conversation_id: current, text: v, ...(fromCard ? {from: +fromCard.dataset.id} : {})}, ctl.signal);
  } catch (e) {
    u.remove(); if (opts.text == null && !text.value) { text.value = v; grow(); }   // keep what was typed
    status("Could not send: " + e.message, "bad");
    if (fromCard) open(current);
    return;
  }
  await follow(resp, u, ctl);
}
function retry() {
  const u = lastUser(); if (!u || busy) return;
  send({text: u.dataset.raw, from: u});
}
function startEdit(card) {
  if (busy || !card.dataset.id) return;
  editing = card; text.value = card.dataset.raw; grow(); $("#editing").hidden = false; text.focus();
}
function endEdit() { editing = null; $("#editing").hidden = true; }
$("#cancelEdit").onclick = () => { endEdit(); text.value = ""; grow(); text.focus(); };

async function stop() {
  status("Stopping…", "on");
  try { await api("/chat/stop", {conversation_id: current}); }
  catch (e) { live?.abort(); }
}
async function newConv(keep) {
  const c = await (await api("/chat/new", {})).json();
  if (keep) { current = c.id; $("#ctitle").textContent = c.title; currentDoc = null; log.innerHTML = ""; loadList(); return; }
  await open(c.id); text.focus();
}
function grow() { text.style.height = "auto"; text.style.height = Math.min(text.scrollHeight + 2, innerHeight * .4) + "px"; }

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
  if (app.classList.contains("side")) { drawer(false); return; }
  const open = log.querySelectorAll(".cap.open, details.steps[open], details.step[open]");
  if (open.length) {
    for (const x of open) { if (x.tagName === "DETAILS") x.open = false; else { x.classList.remove("open");
      const b = x.nextElementSibling; if (b) { b.textContent = "Expand"; b.setAttribute("aria-expanded", "false"); } } }
    return;
  }
  if (editing) { $("#cancelEdit").click(); }
});

$("#form").onsubmit = e => { e.preventDefault(); busy ? stop() : send(); };
text.addEventListener("keydown", e => { if (e.key === "Enter" && !e.shiftKey && !e.isComposing) { e.preventDefault(); if (!busy) send(); } });
text.addEventListener("input", () => { grow(); });
addEventListener("beforeunload", keepDraft);
$("#new").onclick = () => { keepDraft(); newConv(); drawer(false); };

(async () => {
  try { if (localStorage.getItem("dixie-chat-side") === "closed" && !matchMedia("(max-width: 760px)").matches) drawer(false); } catch (e) {}
  if (matchMedia("(max-width: 760px)").matches) $("#toggle").setAttribute("aria-expanded", "false");
  await loadList();
  const want = new URLSearchParams(location.search).get("c");     // ?c=<id> opens one, ?c=new starts empty
  let id = +want || null;
  if (!want) {
    try { id = +localStorage.getItem("dixie-chat") || null; } catch (e) {}
    if (!convs.some(c => c.id === id)) id = (convs.find(c => c.title === CFG.home) || convs[0] || {}).id ?? null;
  }
  if (id != null) await open(id);
  else { text.value = drafts["new"] || ""; grow(); emptyState(); }
  if (!matchMedia("(hover: none)").matches) text.focus();      // no on-screen keyboard popping up on phones
})();
</script>"""
