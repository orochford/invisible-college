"""Web UI: chat with the profile's agent in the browser.

/chat                            the chat page
GET  /chat/list                  conversations, newest first
GET  /chat/c/<id>                one conversation's messages
POST /chat/new                   {title?} -> {id}
POST /chat/send                  {conversation_id, text} -> the turn as a stream of JSON lines
GET  /chat/c/<id>/live?from=N    re-attach to a turn still running (after a page reload)
POST /chat/approve               {id, allow}: answer a tool approval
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

PAGE = ("chat", "Chat", "Talk to the agent from the browser: the same agent, tools, library and history as the "
                        "terminal chat. Tools that change things ask you first.")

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
    await repo.add_message(conv_id, "user", text)
    try:
        ref = await resolve_model(repo, agent, cfg["default_model"])
    except llm.ModelUnavailable as exc:
        await turn.emit({"t": "error", "v": str(exc)})
        return
    await turn.emit({"t": "meta", "agent": agent.name, "model": ref.label,
                     "note": (f"MCP tools ({', '.join(dropped)}) only work in the terminal." if dropped else "")})
    messages, n_ctx = await build_messages(agent, text, history, rag, True, workspace=workspace,
                                           scope=cfg["scope"])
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
            await repo.add_message(conv_id, "assistant", "".join(buf), agent.id, ref.label)
            buf.clear()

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
    except Exception as exc:
        await flush_think()
        await flush_text()
        msg = f"{type(exc).__name__}: {exc}"
        await repo.add_message(conv_id, "system", f"**Error:** `{msg}`")
        await turn.emit({"t": "error", "v": msg})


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
        html = (CHAT.replace("__TITLE__", _h(env.title)).replace("__T__", _h(request.query_params["t"]))
                .replace("__CFG__", json.dumps({"token": request.query_params["t"], "agent": name,
                                                "home": profile().conversation})
                         .replace("<", "\\u003c")))
        return HTMLResponse(env.skeleton(html), headers=env.headers)

    async def conv_list(request):
        if not env.authorized(request):
            return env.denied()
        repo, _, _ = await ctx()
        async with repo.db.acquire() as c:
            rows = await c.fetch(
                "SELECT c.id, c.title, c.document_id, c.created_at, count(m.id) AS n, max(m.created_at) AS last, "
                "(SELECT content FROM messages u WHERE u.conversation_id=c.id AND u.role='user' "
                " ORDER BY u.id DESC LIMIT 1) AS last_user "
                "FROM conversations c LEFT JOIN messages m ON m.conversation_id=c.id "
                "GROUP BY c.id ORDER BY coalesce(max(m.created_at), c.created_at) DESC LIMIT 200")
        running = {cid for cid, t in state["turns"].items() if not t.done}
        return JSONResponse(_jsonable([{**dict(r), "last_user": (r["last_user"] or "")[:120],
                                        "running": r["id"] in running} for r in rows]), headers=env.headers)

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
        msgs = [{"id": m.id, "role": m.role, "content": m.content, "agent": names.get(m.agent_id),
                 "model": m.model, "at": m.created_at} for m in conv.messages[-400:]]
        return JSONResponse(_jsonable({"id": conv.id, "title": conv.title, "messages": msgs,
                                       "running": bool(t and not t.done)}), headers=env.headers)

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
            Route("/doc/{doc_id:int}/chat", doc_chat),
            Route("/doc/{doc_id:int}/note", save_note, methods=["POST"])]


def _h(s: str) -> str:
    import html
    return html.escape(str(s), quote=True)


CHAT = r"""<title>Chat · __TITLE__</title>
<style>
:root { --paper: #eef1f2; --surface: #fbfcfc; --ink: #14202a; --ink-2: #45525d; --rule: #d3dadd;
  --accent: #1f5f8f; --you: #e3edf5; --warn: #8a5a00; --warn-bg: #fff4dc; --bad: #a3262a; --ok: #2c6e3f;
  --code: #e8ecee }
@media (prefers-color-scheme: dark) { :root { --paper: #10171d; --surface: #151e25; --ink: #e6ecef;
  --ink-2: #aab7c0; --rule: #2a3741; --accent: #78b6e6; --you: #1b2c3a; --warn: #f0c060; --warn-bg: #2e2510;
  --bad: #f08a8a; --ok: #8fd19e; --code: #0c1217 } }
* { box-sizing: border-box }
html, body { height: 100% }
body { background: var(--paper); color: var(--ink); font: 16px/1.6 "Helvetica Neue", Arial, sans-serif }
a { color: var(--accent) }
.app { display: grid; grid-template-columns: 260px 1fr; height: 100dvh }
aside { border-right: 1px solid var(--rule); background: var(--surface); display: flex; flex-direction: column;
  min-height: 0 }
aside header { padding: 14px 16px; display: grid; gap: 8px; border-bottom: 1px solid var(--rule) }
aside header a.home { font-size: 13px; text-decoration: none; color: var(--ink-2) }
aside h1 { margin: 0; font-size: 18px }
button { font: inherit; font-size: 14px; padding: 7px 12px; border-radius: 6px; border: 1px solid var(--rule);
  background: var(--surface); color: var(--ink); cursor: pointer }
button.primary { background: var(--accent); color: #fff; border-color: var(--accent) }
@media (prefers-color-scheme: dark) { button.primary { color: #0b1620 } }
button:focus-visible, textarea:focus-visible, .conv:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px }
#convs { overflow-y: auto; flex: 1; padding: 6px }
.conv { display: block; width: 100%; text-align: left; border: 0; background: none; padding: 9px 10px;
  border-radius: 6px; margin-bottom: 2px }
.conv b { display: block; font-size: 14px; font-weight: 600 }
.conv span { display: block; font-size: 12.5px; color: var(--ink-2); white-space: nowrap; overflow: hidden;
  text-overflow: ellipsis }
.conv[aria-current="true"] { background: var(--you) }
main { display: flex; flex-direction: column; min-height: 0; min-width: 0 }
.top { padding: 10px 20px; border-bottom: 1px solid var(--rule); display: flex; gap: 12px; align-items: center;
  background: var(--surface) }
.top .who { font-size: 14px; color: var(--ink-2); flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis;
  white-space: nowrap }
#toggle { display: none }
#log { flex: 1; overflow-y: auto; padding: 24px 20px 40px }
.msg { max-width: 75ch; margin: 0 auto 22px }
.msg .who { font-size: 13px; font-weight: 700; letter-spacing: .03em; text-transform: uppercase; color: var(--ink-2);
  margin-bottom: 4px }
.msg.user .body { background: var(--you); border-radius: 8px; padding: 10px 14px }
.msg.system .body { color: var(--bad) }
.body p { margin: 0 0 .8em } .body p:last-child { margin-bottom: 0 }
.body h2, .body h3, .body h4 { margin: 1.1em 0 .4em; line-height: 1.3 } .body h2 { font-size: 1.2em }
.body h3 { font-size: 1.08em } .body h4 { font-size: 1em }
.body ul, .body ol { margin: 0 0 .8em; padding-left: 1.4em } .body li { margin: .2em 0 }
.body code { font: 14px ui-monospace, Menlo, Consolas, monospace; background: var(--code); padding: 1px 4px;
  border-radius: 4px }
.body pre { background: var(--code); padding: 10px 12px; border-radius: 6px; overflow-x: auto; margin: 0 0 .8em }
.body pre code { background: none; padding: 0; font-size: 13.5px; line-height: 1.45 }
.body blockquote { margin: 0 0 .8em; padding-left: 12px; border-left: 3px solid var(--rule); color: var(--ink-2) }
.body table { border-collapse: collapse; margin: 0 0 .8em; font-size: 14px; display: block; overflow-x: auto }
.body th, .body td { border: 1px solid var(--rule); padding: 4px 8px; text-align: left; vertical-align: top }
details.act { max-width: 75ch; margin: 0 auto 10px; font-size: 14px; color: var(--ink-2);
  border-left: 3px solid var(--rule); padding: 2px 0 2px 10px }
details.act summary { cursor: pointer; overflow: hidden; text-overflow: ellipsis; white-space: nowrap }
details.act pre { white-space: pre-wrap; word-break: break-word; font: 13px/1.45 ui-monospace, Menlo, monospace;
  background: var(--code); padding: 8px 10px; border-radius: 6px; max-height: 360px; overflow: auto; color: var(--ink) }
details.act.bad summary { color: var(--bad) }
.approve { max-width: 75ch; margin: 0 auto 16px; background: var(--warn-bg); border: 1px solid var(--warn);
  border-radius: 8px; padding: 12px 14px; display: grid; gap: 8px }
.approve b { color: var(--warn) }
.approve pre { margin: 0; white-space: pre-wrap; word-break: break-word; font: 13px ui-monospace, Menlo, monospace;
  max-height: 220px; overflow: auto }
.approve .row { display: flex; gap: 8px; align-items: center; flex-wrap: wrap }
.approve .done { font-size: 14px }
.note { max-width: 75ch; margin: 0 auto 12px; font-size: 13.5px; color: var(--ink-2) }
.empty { max-width: 75ch; margin: 15vh auto 0; color: var(--ink-2); text-align: center }
form { border-top: 1px solid var(--rule); background: var(--surface); padding: 12px 20px 16px }
.compose { max-width: 75ch; margin: 0 auto; display: flex; gap: 10px; align-items: flex-end }
textarea { flex: 1; font: inherit; color: var(--ink); background: var(--paper); border: 1px solid var(--rule);
  border-radius: 8px; padding: 10px 12px; resize: none; min-height: 46px; max-height: 40vh }
.hint { max-width: 75ch; margin: 6px auto 0; font-size: 12.5px; color: var(--ink-2) }
.typing::after { content: "▍"; animation: blink 1s steps(1) infinite } @keyframes blink { 50% { opacity: 0 } }
@media (max-width: 760px) {
  .app { grid-template-columns: 1fr }
  aside { display: none; position: fixed; inset: 0 25% 0 0; z-index: 5; box-shadow: 0 0 30px rgba(0,0,0,.3) }
  .app.side aside { display: flex }
  #toggle { display: inline-block }
  #log { padding: 16px 16px 32px } form { padding: 10px 16px 12px } .top { padding: 10px 16px }
}
</style>
<div class="app" id="app">
  <aside>
    <header>
      <a class="home" href="/?t=__T__">← __TITLE__</a>
      <h1>Chat</h1>
      <button class="primary" id="new" type="button">New conversation</button>
    </header>
    <nav id="convs" aria-label="Conversations"></nav>
  </aside>
  <main>
    <div class="top"><button id="toggle" type="button" aria-label="Conversations">☰</button>
      <div class="who" id="who"></div></div>
    <div id="log" aria-live="polite"></div>
    <form id="form">
      <div class="compose">
        <textarea id="text" rows="1" placeholder="Message  (/model to switch models)" aria-label="Message"></textarea>
        <button class="primary" id="send" type="submit">Send</button>
      </div>
      <div class="hint">Enter sends · Shift+Enter for a new line · tools that change things ask you first</div>
    </form>
  </main>
</div>
<script>
const CFG = __CFG__;
const T = encodeURIComponent(CFG.token);
const $ = s => document.querySelector(s);
const log = $("#log"), text = $("#text"), sendBtn = $("#send");
let current = null, busy = false, convs = [];

// ---- safe markdown: everything is escaped first, then a small subset is turned into tags
function esc(s) { return String(s).replace(/[&<>"']/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[c])); }
function inline(s) {
  const codes = [];
  s = s.replace(/`([^`\n]+)`/g, (m, c) => { codes.push(c); return "\u0000" + (codes.length - 1) + "\u0000"; });
  s = esc(s);
  s = s.replace(/\[([^\]\n]+)\]\((https?:\/\/[^\s)]+)\)/g, (m, t, u) =>
        `<a href="${u}" target="_blank" rel="noopener noreferrer">${t}</a>`);
  s = s.replace(/(^|[\s(])(https?:\/\/[^\s<)]+)/g, (m, p, u) =>
        `${p}<a href="${u}" target="_blank" rel="noopener noreferrer">${u}</a>`);
  s = s.replace(/\*\*([^*\n]+)\*\*/g, "<strong>$1</strong>").replace(/(^|[^*\w])\*([^*\n]+)\*(?!\w)/g, "$1<em>$2</em>")
       .replace(/(^|[^_\w])_([^_\n]+)_(?!\w)/g, "$1<em>$2</em>");
  return s.replace(/\u0000(\d+)\u0000/g, (m, i) => `<code>${esc(codes[+i])}</code>`);
}
function md(src) {
  const lines = String(src || "").replace(/\r/g, "").split("\n"), out = [];
  let i = 0;
  while (i < lines.length) {
    const l = lines[i];
    if (/^```/.test(l)) {
      const buf = []; i++;
      while (i < lines.length && !/^```/.test(lines[i])) buf.push(lines[i++]);
      i++; out.push(`<pre><code>${esc(buf.join("\n"))}</code></pre>`); continue;
    }
    let m = l.match(/^(#{1,4})\s+(.*)$/);
    if (m) { const n = Math.min(4, m[1].length + 1); out.push(`<h${n}>${inline(m[2])}</h${n}>`); i++; continue; }
    if (/^\s*>/.test(l)) {
      const buf = []; while (i < lines.length && /^\s*>/.test(lines[i])) buf.push(lines[i++].replace(/^\s*>\s?/, ""));
      out.push(`<blockquote>${md(buf.join("\n"))}</blockquote>`); continue;
    }
    if (/^\s*\|.*\|\s*$/.test(l) && i + 1 < lines.length && /^\s*\|[\s:|-]+\|\s*$/.test(lines[i + 1])) {
      const row = r => r.trim().replace(/^\||\|$/g, "").split("|").map(c => inline(c.trim()));
      let h = `<table><thead><tr>${row(l).map(c => `<th>${c}</th>`).join("")}</tr></thead><tbody>`; i += 2;
      while (i < lines.length && /^\s*\|.*\|\s*$/.test(lines[i])) h += `<tr>${row(lines[i++]).map(c => `<td>${c}</td>`).join("")}</tr>`;
      out.push(h + "</tbody></table>"); continue;
    }
    if (/^\s*([-*+]|\d+[.)])\s+/.test(l)) {
      const ordered = /^\s*\d/.test(l), tag = ordered ? "ol" : "ul", items = [];
      while (i < lines.length && /^\s*([-*+]|\d+[.)])\s+/.test(lines[i])) {
        let item = lines[i++].replace(/^\s*([-*+]|\d+[.)])\s+/, "");
        while (i < lines.length && /^\s{2,}\S/.test(lines[i]) && !/^\s*([-*+]|\d+[.)])\s+/.test(lines[i])) item += " " + lines[i++].trim();
        items.push(`<li>${inline(item)}</li>`);
      }
      out.push(`<${tag}>${items.join("")}</${tag}>`); continue;
    }
    if (!l.trim()) { i++; continue; }
    const buf = [];
    while (i < lines.length && lines[i].trim() && !/^(```|#{1,4}\s|\s*>|\s*([-*+]|\d+[.)])\s+)/.test(lines[i])) buf.push(lines[i++]);
    out.push(`<p>${buf.map(inline).join("<br>")}</p>`);
  }
  return out.join("");
}

// ---- rendering
function el(tag, cls, html) { const e = document.createElement(tag); if (cls) e.className = cls; if (html != null) e.innerHTML = html; return e; }
function nearBottom() { return log.scrollHeight - log.scrollTop - log.clientHeight < 120; }
function scroll(force) { if (force || nearBottom()) log.scrollTop = log.scrollHeight; }
function bubble(role, content, who) {
  const m = el("div", "msg " + role);
  m.append(el("div", "who", esc(role === "user" ? "You" : role === "system" ? "Notice" : (who || CFG.agent))));
  const b = el("div", "body", md(content)); m.append(b); log.append(m); return b;
}
function activity(summary, body, bad) {
  const d = el("details", "act" + (bad ? " bad" : ""));
  const s = el("summary"); s.textContent = summary; d.append(s);
  if (body != null) { const p = el("pre"); p.textContent = body; d.append(p); }
  log.append(d); return d;
}
function renderStored(m) {
  if (m.role === "user" || m.role === "assistant" || m.role === "system") return bubble(m.role, m.content, m.agent);
  if (m.role === "reasoning") return activity("Thinking", m.content);
  if (m.role === "tool") {
    const first = m.content.split("\n")[0].replace(/\*\*/g, "");
    const rest = m.content.split("\n").slice(1).join("\n").replace(/^\s*```\n?|\n?```\s*$/g, "").trim();
    return activity(first, rest, first.startsWith("✗"));
  }
}

async function api(path, data) {
  const opt = data ? {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(data)} : {};
  const r = await fetch(path + (path.includes("?") ? "&" : "?") + "t=" + T, opt);
  if (!r.ok) throw new Error((await r.json().catch(() => ({}))).error || r.statusText);
  return r;
}

async function loadList() {
  convs = await (await api("/chat/list")).json();
  const nav = $("#convs"); nav.innerHTML = "";
  for (const c of convs) {
    const b = el("button", "conv"); b.type = "button";
    b.setAttribute("aria-current", String(c.id === current));
    const when = c.last ? new Date(c.last).toLocaleString([], {day: "numeric", month: "short", hour: "2-digit", minute: "2-digit"}) : "";
    b.innerHTML = `<b>${esc(c.title)}${c.running ? " · replying" : ""}</b><span>${esc(when)}${c.n ? " · " + c.n + " messages" : ""}</span>` +
                  (c.last_user ? `<span>${esc(c.last_user)}</span>` : "");
    b.onclick = () => { open(c.id); $("#app").classList.remove("side"); };
    nav.append(b);
  }
}

async function open(id) {
  current = id;
  try { localStorage.setItem("dixie-chat", String(id)); } catch (e) {}
  const c = await (await api("/chat/c/" + id)).json();
  $("#who").textContent = `${c.title} · ${CFG.agent}`;
  log.innerHTML = "";
  if (!c.messages.length) log.append(el("div", "empty", `Ask ${esc(CFG.agent)} anything about the library.`));
  for (const m of c.messages) renderStored(m);
  scroll(true); loadList();
  if (c.running) { const r = await api(`/chat/c/${id}/live?from=0`).catch(() => null); if (r) await follow(r, true); }
}

// ---- a turn as it streams
async function follow(resp, replay) {
  busy = true; sendBtn.disabled = true;
  let textEl = null, buf = "", think = null, thinkBuf = "", calls = {};
  const reader = resp.body.getReader(), dec = new TextDecoder();
  let rest = "";
  const handle = ev => {
    if (ev.t === "meta") { if (ev.note) log.append(el("div", "note", esc(ev.note))); }
    else if (ev.t === "think") {
      if (!think) { think = activity("Thinking…", ""); thinkBuf = ""; }
      thinkBuf += ev.v; think.querySelector("pre").textContent = thinkBuf;
    } else if (ev.t === "text") {
      if (think) { think.querySelector("summary").textContent = "Thinking"; think = null; }
      if (!textEl) { textEl = bubble("assistant", ""); buf = ""; textEl.classList.add("typing"); }
      buf += ev.v; textEl.innerHTML = md(buf); textEl.classList.add("typing");
    } else if (ev.t === "call") {
      if (textEl) { textEl.classList.remove("typing"); textEl = null; }
      if (think) { think.querySelector("summary").textContent = "Thinking"; think = null; }
      calls[ev.id] = activity("⚙ " + ev.label + " …", null);
    } else if (ev.t === "result") {
      const d = calls[ev.id] || activity(ev.id, null);
      d.querySelector("summary").textContent = (ev.ok ? "⚙ " : "✗ ") + d.querySelector("summary").textContent.replace(/^⚙ /, "").replace(/ …$/, "");
      if (!ev.ok) d.classList.add("bad");
      const p = el("pre"); p.textContent = ev.v + (ev.more ? `\n… ${ev.more} more characters` : ""); d.append(p);
    } else if (ev.t === "approve") { approval(ev); }
    else if (ev.t === "approved") {
      const box = document.getElementById("ap-" + ev.id);
      if (box) { box.querySelector(".row").innerHTML = `<span class="done">${ev.ok ? "Allowed" : "Denied"}</span>`; }
    } else if (ev.t === "final") {
      if (ev.budget_hit) log.append(el("div", "note", `This turn used all ${ev.max_steps} tool steps. Send “continue” to carry on.`));
    } else if (ev.t === "error") { bubble("system", "**Error:** `" + ev.v.replace(/`/g, "'") + "`"); }
    scroll();
  };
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
  } catch (e) { bubble("system", "Connection lost: " + e.message + ". The reply keeps going on the server; reopen the conversation to see it."); }
  if (textEl) textEl.classList.remove("typing");
  busy = false; sendBtn.disabled = false; loadList(); scroll();
}

function approval(ev) {
  const box = el("div", "approve"); box.id = "ap-" + ev.id;
  box.innerHTML = `<div><b>${esc(CFG.agent)} wants to run a tool that needs your approval</b></div>
    <div><code>${esc(ev.label)}</code></div><pre></pre>
    <div class="row"><button class="primary" type="button">Allow once</button><button type="button">Deny</button>
    <span class="done">Denied automatically after ${Math.round(ev.timeout / 60)} minutes.</span></div>`;
  box.querySelector("pre").textContent = ev.args;
  const [allow, deny] = box.querySelectorAll("button");
  const answer = async ok => {
    allow.disabled = deny.disabled = true;
    try { await api("/chat/approve", {id: ev.id, allow: ok}); }
    catch (e) { box.querySelector(".row").innerHTML = `<span class="done">${esc(e.message)}</span>`; }
  };
  allow.onclick = () => answer(true); deny.onclick = () => answer(false);
  log.append(box); scroll(true); allow.focus();
}

async function send() {
  const v = text.value.trim();
  if (!v || busy) return;
  if (current == null) await newConv();
  text.value = ""; grow();
  log.querySelector(".empty")?.remove();
  bubble("user", v); scroll(true);
  try { await follow(await api("/chat/send", {conversation_id: current, text: v})); }
  catch (e) { bubble("system", "Could not send: " + e.message); busy = false; sendBtn.disabled = false; }
}
async function newConv() {
  const c = await (await api("/chat/new", {})).json();
  await open(c.id);
}
function grow() { text.style.height = "auto"; text.style.height = Math.min(text.scrollHeight, innerHeight * .4) + "px"; }

$("#form").onsubmit = e => { e.preventDefault(); send(); };
text.addEventListener("keydown", e => { if (e.key === "Enter" && !e.shiftKey && !e.isComposing) { e.preventDefault(); send(); } });
text.addEventListener("input", grow);
$("#new").onclick = () => newConv();
$("#toggle").onclick = () => $("#app").classList.toggle("side");

(async () => {
  await loadList();
  let id = null;
  try { id = +localStorage.getItem("dixie-chat") || null; } catch (e) {}
  if (!convs.some(c => c.id === id)) id = (convs.find(c => c.title === CFG.home) || convs[0] || {}).id ?? null;
  if (id != null) await open(id); else log.append(el("div", "empty", `Start a conversation with ${esc(CFG.agent)}.`));
  text.focus();
})();
</script>"""
