"""Web chat: the terminal's agent loop in the browser, with approvals that are never looser than the terminal's."""
import json
from types import SimpleNamespace

import httpx

from tests.test_analysis import _setup

PORT = 8797
BASE = f"http://127.0.0.1:{PORT}"
ORIGIN = {"Origin": BASE}


def test_same_origin():
    from dixie.web_chat import same_origin
    req = lambda **h: SimpleNamespace(headers=h)
    assert same_origin(req(host="127.0.0.1:8766", origin="http://127.0.0.1:8766"))
    assert not same_origin(req(host="127.0.0.1:8766", origin="http://evil.example"))
    assert not same_origin(req(host="127.0.0.1:8766"))
    assert not same_origin(req(host="127.0.0.1:8766", origin="null"))


def _fake_model(monkeypatch, calls):
    """Each model step: first a write_file call, then a plain answer."""
    import dixie.agent_loop as al
    import dixie.llm as llm
    import dixie.runner as runner

    async def fake_resolve(repo, agent, default):
        return llm.ModelRef("fake/model")

    async def fake_step(model, messages, temperature, tools, meta=None):
        calls.append([m["role"] for m in messages])
        if messages[-1]["role"] == "user":
            last = messages[-1]["content"]
            name = "first.txt" if "first" in last else "second.txt"
            yield al.ReasoningDelta("I should write the note.")
            yield al.TextDelta("Writing it.")
            tc = SimpleNamespace(id="c1", function=SimpleNamespace(
                name="write_file", arguments=json.dumps({"path": name, "content": "<b>hi</b>"})))
            yield SimpleNamespace(content="Writing it.", tool_calls=[tc])
        else:
            yield al.TextDelta("Done: **" + messages[-1]["content"][:30] + "**")
            yield SimpleNamespace(content="Done", tool_calls=None)
    monkeypatch.setattr(runner, "resolve_model", fake_resolve)
    monkeypatch.setattr(al, "_stream_step", fake_step)


async def _turn(h, cid, text, allow):
    events = []
    async with h.stream("POST", "/chat/send", params={"t": "tok"}, headers=ORIGIN,
                        json={"conversation_id": cid, "text": text}) as r:
        assert r.status_code == 200
        async for line in r.aiter_lines():
            if not line.strip():
                continue
            ev = json.loads(line)
            events.append(ev)
            if ev["t"] == "approve":
                busy = await h.post("/chat/send", params={"t": "tok"}, headers=ORIGIN,
                                    json={"conversation_id": cid, "text": "again"})
                assert busy.status_code == 409          # one reply at a time per conversation
                a = await h.post("/chat/approve", params={"t": "tok"}, headers=ORIGIN,
                                 json={"id": ev["id"], "allow": allow})
                assert a.status_code == 200
    return events


async def test_chat_turns_and_approvals(dsn, monkeypatch, tmp_path):
    from dixie.profile import Profile
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    calls: list = []
    _fake_model(monkeypatch, calls)
    try:
        await repo.create_agent("scribe", None, "You write notes.", tools=["write_file", "read_file"])
        await repo.set_setting("current_agent", "scribe")
        await repo.set_setting("approval_mode", "auto")     # the terminal approves everything; the web still asks
        w = WebUI(dsn, "tok", port=PORT, profile=Profile(workspace=tmp_path))
        w.start()
        try:
            async with httpx.AsyncClient(base_url=BASE, timeout=30) as h:
                assert (await h.get("/chat")).status_code == 403
                page = await h.get("/chat", params={"t": "tok"})
                assert page.status_code == 200 and "scribe" in page.text and "New conversation" in page.text
                assert "chat" in (await h.get("/", params={"t": "tok"})).text.lower()
                # POSTs need the token, JSON and this origin
                assert (await h.post("/chat/new", params={"t": "tok"}, json={})).status_code == 403
                assert (await h.post("/chat/new", params={"t": "tok"}, json={},
                                     headers={"Origin": "http://evil.example"})).status_code == 403
                assert (await h.post("/chat/new", params={"t": "bad"}, json={}, headers=ORIGIN)).status_code == 403
                cid = (await h.post("/chat/new", params={"t": "tok"}, json={"title": "notes"}, headers=ORIGIN)).json()["id"]

                ev = await _turn(h, cid, "write the first note", allow=True)
                kinds = [e["t"] for e in ev]
                assert kinds[0] == "meta" and "approve" in kinds and kinds[-1] == "final"
                assert kinds.index("think") < kinds.index("call") < kinds.index("approve") < kinds.index("result")
                res = next(e for e in ev if e["t"] == "result")
                assert res["ok"] and (tmp_path / "first.txt").read_text() == "<b>hi</b>"
                assert "".join(e["v"] for e in ev if e["t"] == "text").startswith("Writing it.Done")

                ev = await _turn(h, cid, "write the second note", allow=False)
                res = next(e for e in ev if e["t"] == "result")
                assert not res["ok"] and "denied" in res["v"] and not (tmp_path / "second.txt").exists()
                assert next(e for e in ev if e["t"] == "approved")["ok"] is False
                # the second turn's model call saw the first turn as history
                assert calls[2].count("user") >= 2 and "assistant" in calls[2]

                conv = (await h.get(f"/chat/c/{cid}", params={"t": "tok"})).json()
                roles = [m["role"] for m in conv["messages"]]
                assert roles.count("user") == 2 and "tool" in roles and "reasoning" in roles
                assert conv["messages"][0]["content"] == "write the first note" and not conv["running"]
                assert any(c["id"] == cid and c["n"] >= 6 for c in (await h.get("/chat/list", params={"t": "tok"})).json())
                assert (await h.post("/chat/approve", params={"t": "tok"}, headers=ORIGIN,
                                     json={"id": "nope", "allow": True})).status_code == 404
                assert (await h.get(f"/chat/c/{cid}/live", params={"t": "tok"})).status_code == 404
        finally:
            w.stop()
        # the terminal reads the same conversation
        stored = await repo.get_conversation(cid)
        assert [m.role for m in stored.messages][:2] == ["user", "reasoning"]
    finally:
        await db.close()


async def test_mcp_tools_are_not_offered():
    from dixie import tools as toolkit
    from dixie.models import Agent
    from dixie.web_chat import web_agent

    async def h(ctx, **kw):
        return ""
    toolkit.REGISTRY["mcp_x_search"] = toolkit.Tool("mcp_x_search", "d", {"type": "object", "properties": {}}, h,
                                                    source="mcp:x")
    try:
        a, dropped = web_agent(Agent(id=1, name="a", model=None, system_prompt="",
                                     tools=["read_file", "mcp_x_search"]))
        assert "read_file" in a.tools and "mcp_x_search" not in a.tools and dropped == ["mcp_x_search"]
    finally:
        toolkit.REGISTRY.pop("mcp_x_search", None)


def test_every_page_slug_is_relative():
    """A slug with a leading slash makes the home page link '//slug/', which browsers read as a host name."""
    from dixie.webui import extra_pages
    for slug, name, _ in extra_pages():
        assert slug and not slug.startswith("/") and "/" not in slug, (slug, name)


async def test_reader_ask_panel_turn(dsn, monkeypatch, tmp_path):
    """The reader's Ask panel: document + page context, this document's passages only, read-only tools."""
    import pymupdf
    import dixie.agent_loop as al
    import dixie.llm as llm
    import dixie.runner as runner
    from dixie.profile import Profile
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    seen: list = []

    async def fake_resolve(repo, agent, default):
        return llm.ModelRef("fake/model")

    async def fake_step(model, messages, temperature, tools, meta=None, max_tokens=None):
        seen.append({"messages": messages, "tools": [t["function"]["name"] for t in tools or []]})
        yield al.TextDelta("Zamora saw it [p. 1].")
        yield SimpleNamespace(content="Zamora saw it [p. 1].", tool_calls=None)
    monkeypatch.setattr(runner, "resolve_model", fake_resolve)
    monkeypatch.setattr(al, "_stream_step", fake_step)
    try:
        ids = []
        for name, text in (("book.pdf", "Lonnie Zamora saw a craft at Socorro"), ("other.pdf", "Lonnie Zamora at Socorro, elsewhere")):
            d = pymupdf.open()
            d.new_page().insert_text((72, 100), text, fontsize=14)
            d.save(tmp_path / name)
            ids.append((await rag.ingest_target(str(tmp_path / name)))[0])
        book, other = ids
        await repo.create_agent("scribe", None, "You help.", tools=["write_file", "read_file", "search_knowledge"])
        await repo.set_setting("current_agent", "scribe")
        w = WebUI(dsn, "tok", port=PORT, profile=Profile(workspace=tmp_path))
        w.start()
        try:
            async with httpx.AsyncClient(base_url=BASE, timeout=30) as h:
                assert (await h.post("/chat/new", params={"t": "tok"}, headers=ORIGIN,
                                     json={"doc_id": 999999})).status_code == 404
                new = (await h.post("/chat/new", params={"t": "tok"}, headers=ORIGIN, json={"doc_id": book})).json()
                assert new["title"].startswith("📖 ")
                bad = await h.post("/chat/send", params={"t": "tok"}, headers=ORIGIN,
                                   json={"conversation_id": new["id"], "text": "q", "doc": {"id": "x"}})
                assert bad.status_code == 400
                events = []
                async with h.stream("POST", "/chat/send", params={"t": "tok"}, headers=ORIGIN,
                                    json={"conversation_id": new["id"], "text": "Who saw it?",
                                          "doc": {"id": book, "page": 0}}) as r:
                    async for line in r.aiter_lines():
                        if line.strip():
                            events.append(json.loads(line))
                assert events[-1]["t"] == "final"
                system = seen[0]["messages"][0]["content"]
                assert f"reading document {book}" in system and "Lonnie Zamora saw a craft" in system   # page text
                assert "[p. LABEL]" in system and "collections=['*']" in system
                # auto-retrieval came from this document only
                assert f"(doc {book}:" in system and f"(doc {other}:" not in system
                # read-only tools: no write_file, even though the agent has it
                assert "write_file" not in seen[0]["tools"] and "search_knowledge" in seen[0]["tools"]
                got = (await h.get(f"/doc/{book}/chat", params={"t": "tok"})).json()
                assert got["id"] == new["id"] and [m["role"] for m in got["messages"]] == ["user", "assistant"]
                assert (await h.get(f"/doc/{other}/chat", params={"t": "tok"})).json()["id"] is None
        finally:
            w.stop()
        assert rag.documents == []            # the shared RAG was not narrowed
    finally:
        await db.close()


def test_doc_note_scopes():
    from dixie.web_chat import doc_note
    d = {"id": 7, "title": "Release 8 file", "author": None, "published": None, "pages": 3,
         "collection": "PURSUE releases", "coll_docs": 520, "page": {"idx": 0, "label": "1", "text": "page text"}}
    assert "Answer from this document first" in doc_note(d) and "page text" in doc_note(d)
    c = doc_note(d, "collection")
    assert 'whole collection "PURSUE releases" (520 documents)' in c and "[doc ID p. LABEL]" in c
    assert "searches everything" in doc_note(d, "library")


async def test_ask_answer_saved_as_page_note(dsn, monkeypatch, tmp_path):
    import pymupdf
    from dixie.profile import Profile
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        d = pymupdf.open()
        d.new_page().insert_text((72, 100), "Lonnie Zamora at Socorro", fontsize=14)
        d.save(tmp_path / "b.pdf")
        doc = (await rag.ingest_target(str(tmp_path / "b.pdf")))[0]
        w = WebUI(dsn, "tok", port=PORT, profile=Profile(workspace=tmp_path))
        w.start()
        try:
            async with httpx.AsyncClient(base_url=BASE, timeout=30) as h:
                post = lambda body: h.post(f"/doc/{doc}/note", params={"t": "tok"}, headers=ORIGIN, json=body)
                assert (await h.post(f"/doc/{doc}/note", params={"t": "tok"}, json={"page": 0, "answer": "x"})).status_code == 403
                assert (await post({"page": 9, "question": "q", "answer": "a"})).status_code == 404
                assert (await post({"page": 0, "question": "q", "answer": " "})).status_code == 400
                r = await post({"page": 0, "question": "Who saw it?", "answer": "Zamora [p. 1].", "model": "sonnet"})
                assert r.status_code == 200
        finally:
            w.stop()
        async with db.acquire() as c:
            n = await c.fetchrow("SELECT * FROM annotations WHERE id=$1", r.json()["id"])
        assert n["kind"] == "note" and n["quote"] == "Who saw it?" and n["note"].startswith("Zamora [p. 1].")
        assert "Ask panel, sonnet" in n["note"] and list(n["tags"]) == ["ask"] and n["embedding"] is not None
    finally:
        await db.close()


async def test_stop_retry_search_feedback_sources(dsn, monkeypatch, tmp_path):
    """Stop keeps the partial answer; `from` replaces a prompt and what follows; search, feedback, source cards."""
    import asyncio
    import pymupdf
    import dixie.agent_loop as al
    import dixie.llm as llm
    import dixie.runner as runner
    from dixie.profile import Profile
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)

    async def fake_resolve(repo, agent, default):
        return llm.ModelRef("fake/model")

    async def fake_step(model, messages, temperature, tools, meta=None, max_tokens=None):
        last = messages[-1]["content"]
        if "slow" in last:
            yield al.TextDelta("Partial answer")
            await asyncio.sleep(30)                 # stopped long before this
        yield al.TextDelta(f"About {last}: “Lonnie Zamora saw a craft” (doc {doc}, p. 1).")
        yield SimpleNamespace(content="ok", tool_calls=None)
    monkeypatch.setattr(runner, "resolve_model", fake_resolve)
    monkeypatch.setattr(al, "_stream_step", fake_step)
    try:
        d = pymupdf.open()
        d.new_page().insert_text((72, 100), "On that day Lonnie Zamora saw a craft at Socorro", fontsize=12)
        d.save(tmp_path / "z.pdf")
        doc = (await rag.ingest_target(str(tmp_path / "z.pdf")))[0]
        await repo.create_agent("scribe", None, "You help.", tools=["read_file"])
        await repo.set_setting("current_agent", "scribe")
        w = WebUI(dsn, "tok", port=PORT, profile=Profile(workspace=tmp_path))
        w.start()
        try:
            async with httpx.AsyncClient(base_url=BASE, timeout=30) as h:
                P = {"t": "tok"}
                cid = (await h.post("/chat/new", params=P, json={"title": "socorro"}, headers=ORIGIN)).json()["id"]
                other = (await h.post("/chat/new", params=P, json={"title": "misc"}, headers=ORIGIN)).json()["id"]
                assert (await h.post("/chat/stop", params=P, headers=ORIGIN,
                                     json={"conversation_id": cid})).status_code == 404
                # stop a running turn
                events = []
                async with h.stream("POST", "/chat/send", params=P, headers=ORIGIN,
                                    json={"conversation_id": cid, "text": "slow question"}) as r:
                    async for line in r.aiter_lines():
                        if not line.strip():
                            continue
                        events.append(json.loads(line))
                        if events[-1]["t"] == "text":
                            assert (await h.post("/chat/stop", params=P, headers=ORIGIN,
                                                 json={"conversation_id": cid})).status_code == 200
                kinds = [e["t"] for e in events]
                assert kinds[-1] == "stopped" and "final" not in kinds
                assert events[0]["t"] == "meta" and events[0]["user_id"] and events[0]["trimmed"] == 0
                conv = (await h.get(f"/chat/c/{cid}", params=P)).json()
                assert [m["role"] for m in conv["messages"]] == ["user", "assistant", "system"]
                assert conv["messages"][1]["content"] == "Partial answer" and not conv["running"]
                assert "Stopped" in conv["messages"][2]["content"]
                # retry: replace the stopped prompt (and the partial answer) with a new one
                uid = conv["messages"][0]["id"]
                bad = await h.post("/chat/send", params=P, headers=ORIGIN,
                                   json={"conversation_id": other, "text": "x", "from": uid})
                assert bad.status_code == 404                      # another conversation's prompt
                events = []
                async with h.stream("POST", "/chat/send", params=P, headers=ORIGIN,
                                    json={"conversation_id": cid, "text": "Socorro", "from": uid}) as r:
                    async for line in r.aiter_lines():
                        if line.strip():
                            events.append(json.loads(line))
                assert events[-1]["t"] == "final"
                saved = [e for e in events if e["t"] == "saved"]
                assert saved and [e["t"] for e in events][:2] == ["meta", "ctx"]
                conv = (await h.get(f"/chat/c/{cid}", params=P)).json()
                assert [(m["role"], m["content"][:7]) for m in conv["messages"]] == [("user", "Socorro"),
                                                                                     ("assistant", "About S")]
                aid = conv["messages"][1]["id"]
                assert aid == saved[-1]["id"]
                # feedback
                fb = lambda body: h.post("/chat/feedback", params=P, headers=ORIGIN, json=body)
                assert (await fb({"message_id": conv["messages"][0]["id"], "value": 1})).status_code == 404
                assert (await fb({"message_id": aid, "value": 5})).status_code == 400
                assert (await fb({"message_id": aid, "value": -1})).status_code == 200
                assert (await h.get(f"/chat/c/{cid}", params=P)).json()["messages"][1]["feedback"] == -1
                assert (await fb({"message_id": aid, "value": 0})).status_code == 200
                assert (await h.get(f"/chat/c/{cid}", params=P)).json()["messages"][1]["feedback"] is None
                # conversation search: messages and titles, case-insensitive, with a snippet
                hits = (await h.get("/chat/list", params={**P, "q": "zamora"})).json()
                assert [c["id"] for c in hits] == [cid] and "Zamora" in hits[0]["match"]
                assert [c["id"] for c in (await h.get("/chat/list", params={**P, "q": "MISC"})).json()] == [other]
                assert (await h.get("/chat/list", params={**P, "q": "100%_"})).json() == []
                # source cards: the quote found on the cited page
                refs = json.dumps([{"doc": doc, "page": "1", "quote": "Lonnie Zamora saw a craft"},
                                   {"doc": doc, "page": "99"}, {"doc": 999999, "page": "1"}, "junk"])
                cards = (await h.get("/chat/sources", params={**P, "refs": refs})).json()
                assert len(cards) == 3 and cards[0]["title"] and cards[0]["idx"] == 0 and cards[0]["found"]
                assert "Lonnie Zamora saw a craft" in cards[0]["excerpt"]
                assert cards[1]["idx"] is None and cards[2]["title"] is None
                assert (await h.get("/chat/sources", params={**P, "refs": "{"})).status_code == 400
        finally:
            w.stop()
    finally:
        await db.close()


def test_trimmed_count():
    from dixie.web_chat import HISTORY, trimmed_count
    msg = lambda role: SimpleNamespace(role=role)
    assert trimmed_count([msg("user")] * HISTORY) == 0
    ms = [msg("user"), msg("tool"), msg("assistant")] + [msg("user")] * HISTORY
    assert trimmed_count(ms) == 2


async def _stream(h, body):
    events = []
    async with h.stream("POST", "/chat/send", params={"t": "tok"}, headers=ORIGIN, json=body) as r:
        assert r.status_code == 200, r.status_code
        async for line in r.aiter_lines():
            if line.strip():
                events.append(json.loads(line))
    return events


async def test_conversation_agent_model_list_and_side_questions(dsn, monkeypatch, tmp_path):
    """A conversation's own agent and model drive run_turn; rename/pin/delete; agent filter; side questions run
    on the conversation's context without being added to it."""
    import dixie.agent_loop as al
    import dixie.llm as llm
    import dixie.runner as runner
    from dixie.profile import Profile
    from dixie.web_chat import SIDE_NOTE
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    used: list = []
    seen: list = []

    async def fake_resolve(repo, agent, default):
        used.append((agent.name, agent.model))
        return llm.ModelRef("fake/model")

    async def fake_step(model, messages, temperature, tools, meta=None, max_tokens=None):
        seen.append({"messages": messages, "tools": [t["function"]["name"] for t in tools or []]})
        yield al.TextDelta("Answer to " + messages[-1]["content"])
        yield SimpleNamespace(content="ok", tool_calls=None)
    monkeypatch.setattr(runner, "resolve_model", fake_resolve)
    monkeypatch.setattr(al, "_stream_step", fake_step)
    try:
        scribe = await repo.create_agent("scribe", None, "You write notes. Second sentence.", tools=["write_file"])
        other = await repo.create_agent("chartist", "agent-model", "You analyse.", tools=["write_file", "read_file"])
        await repo.set_setting("current_agent", "scribe")
        await repo.set_alias("fast-x", "fake/fast", description="a fast one")
        w = WebUI(dsn, "tok", port=PORT, profile=Profile(workspace=tmp_path))
        w.start()
        try:
            async with httpx.AsyncClient(base_url=BASE, timeout=30) as h:
                P = {"t": "tok"}
                post = lambda path, body: h.post(path, params=P, headers=ORIGIN, json=body)
                page = (await h.get("/chat", params=P)).text
                assert '"slug": "chartist"' in page and "fast-x" in page and "Side question" in page
                assert (await post("/chat/new", {"agent_id": 999999})).status_code == 404
                assert (await post("/chat/new", {"model": "nope"})).status_code == 404
                plain = (await post("/chat/new", {"title": "plain"})).json()["id"]
                mine = (await post("/chat/new", {"title": "mine", "agent_id": other.id, "model": "fast-x"})).json()
                assert mine["agent_id"] == other.id and mine["model"] == "fast-x"
                mine = mine["id"]

                # the conversation's agent and model are the ones the turn runs with
                ev = await _stream(h, {"conversation_id": mine, "text": "hello"})
                assert ev[0]["agent"] == "chartist" and ev[0]["conversation_id"] == mine and ev[-1]["t"] == "final"
                assert used[-1] == ("chartist", "fast-x")
                ev = await _stream(h, {"conversation_id": plain, "text": "hi"})
                assert ev[0]["agent"] == "scribe" and used[-1] == ("scribe", None)
                # model cleared: the agent's own model
                assert (await post("/chat/update", {"id": mine, "model": None})).json()["model"] is None
                await _stream(h, {"conversation_id": mine, "text": "again"})
                assert used[-1] == ("chartist", "agent-model")
                got = (await h.get(f"/chat/c/{mine}", params=P)).json()
                assert got["agent"] == "chartist" and got["own_agent"] == other.id and got["model_label"] == "agent-model"
                # agent cleared: follows the current agent
                await post("/chat/update", {"id": mine, "agent_id": None, "model": "fast-x"})
                await _stream(h, {"conversation_id": mine, "text": "third"})
                assert used[-1] == ("scribe", "fast-x")
                await post("/chat/update", {"id": mine, "agent_id": other.id})

                # rename, pin, validation
                assert (await h.post("/chat/update", params=P, json={"id": mine, "title": "x"})).status_code == 403
                assert (await post("/chat/update", {"id": mine, "title": "  "})).status_code == 400
                assert (await post("/chat/update", {"id": mine, "pinned": "yes"})).status_code == 400
                assert (await post("/chat/update", {"id": mine})).status_code == 400
                assert (await post("/chat/update", {"id": 999999, "title": "z"})).status_code == 404
                assert (await post("/chat/update", {"id": mine, "agent_id": 999999})).status_code == 404
                r = (await post("/chat/update", {"id": plain, "title": " Renamed   one ", "pinned": True})).json()
                assert r["title"] == "Renamed one" and r["pinned"] and r["updated_at"]
                rows = (await h.get("/chat/list", params=P)).json()
                assert rows[0]["id"] == plain and rows[0]["pinned"]
                # agent filter: unassigned conversations belong to the current agent
                assert [c["id"] for c in (await h.get("/chat/list", params={**P, "agent": other.id})).json()] == [mine]
                assert plain in [c["id"] for c in (await h.get("/chat/list", params={**P, "agent": scribe.id})).json()]
                assert mine not in [c["id"] for c in (await h.get("/chat/list", params={**P, "agent": scribe.id})).json()]

                # side question: parent's recent messages as context, read-only tools, not saved in the parent
                before = [m["id"] for m in (await h.get(f"/chat/c/{mine}", params=P)).json()["messages"]]
                assert (await h.get(f"/chat/c/{mine}/side", params=P)).json()["id"] is None
                assert (await post("/chat/send", {"side_of": 999999, "text": "q"})).status_code == 404
                n = len(seen)
                ev = await _stream(h, {"side_of": mine, "text": "what did I say first?"})
                side = ev[0]["conversation_id"]
                assert side != mine and ev[-1]["t"] == "final"
                msgs = seen[n]["messages"]
                assert SIDE_NOTE in msgs[0]["content"] and any(m["content"] == "hello" for m in msgs[1:-1])
                assert "write_file" not in seen[n]["tools"]
                assert [m["id"] for m in (await h.get(f"/chat/c/{mine}", params=P)).json()["messages"]] == before
                sq = (await h.get(f"/chat/c/{mine}/side", params=P)).json()
                assert sq["id"] == side and [m["role"] for m in sq["messages"]] == ["user", "assistant"]
                ev = await _stream(h, {"side_of": mine, "text": "and then?"})
                assert ev[0]["conversation_id"] == side            # same side thread
                assert side not in [c["id"] for c in (await h.get("/chat/list", params=P)).json()]
                assert (await h.get(f"/chat/c/{mine}", params=P)).json()["side_id"] == side
                assert (await post("/chat/send", {"side_of": side, "text": "q"})).status_code == 404  # no side of a side

                # delete (several at once); side threads go with their conversation
                assert (await post("/chat/delete", {"ids": []})).status_code == 400
                assert (await post("/chat/delete", {"ids": ["x"]})).status_code == 400
                r = (await post("/chat/delete", {"ids": [mine, plain, 999999]})).json()
                assert sorted(r["deleted"]) == sorted([mine, plain])
                assert (await h.get(f"/chat/c/{mine}", params=P)).status_code == 404
                assert await repo.get_conversation(side) is None
        finally:
            w.stop()
    finally:
        await db.close()


async def test_mentions_search_and_expansion(dsn, monkeypatch, tmp_path):
    """@ picker finds documents, entities (and incidents); @[...] tokens are spelled out for the model."""
    import pymupdf
    import dixie.agent_loop as al
    import dixie.llm as llm
    import dixie.runner as runner
    from dixie.graph import GraphStore
    from dixie.profile import Profile
    from dixie.web_chat import expand_mentions
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    seen: list = []

    async def fake_resolve(repo, agent, default):
        return llm.ModelRef("fake/model")

    async def fake_step(model, messages, temperature, tools, meta=None, max_tokens=None):
        seen.append(messages)
        yield al.TextDelta("ok")
        yield SimpleNamespace(content="ok", tool_calls=None)
    monkeypatch.setattr(runner, "resolve_model", fake_resolve)
    monkeypatch.setattr(al, "_stream_step", fake_step)
    try:
        d = pymupdf.open()
        d.new_page().insert_text((72, 100), "Zamora at Socorro", fontsize=12)
        d.save(tmp_path / "Quokkaville report.pdf")
        doc = (await rag.ingest_target(str(tmp_path / "Quokkaville report.pdf")))[0]
        async with db.acquire() as c:
            await c.execute("UPDATE documents SET title='Quokkaville report' WHERE id=$1", doc)
        ent, _ = await GraphStore(db).upsert("Quokkaville Base", "place", description="A base near Quokkaville.")
        await repo.create_agent("scribe", None, "You help.", tools=["read_file"])
        await repo.set_setting("current_agent", "scribe")
        note = await expand_mentions(repo, f"compare @[doc {doc}: Q] with @[entity {ent.id}: Base] and @[doc 999999: x]")
        assert f"document {doc}: \"Quokkaville report\"" in note and f"read_pages(document_id={doc}" in note
        assert "Quokkaville Base [place]" in note and "A base near Quokkaville." in note
        assert "@[doc 999999]: no such document" in note
        assert await expand_mentions(repo, "no tokens here") == ""
        w = WebUI(dsn, "tok", port=PORT, profile=Profile(workspace=tmp_path))
        w.start()
        try:
            async with httpx.AsyncClient(base_url=BASE, timeout=30) as h:
                P = {"t": "tok"}
                assert (await h.get("/chat/mentions", params={"q": "quokka"})).status_code == 403
                hits = (await h.get("/chat/mentions", params={**P, "q": "quokka"})).json()
                assert {"kind": "doc", "id": doc} in [{"kind": x["kind"], "id": x["id"]} for x in hits]
                assert any(x["kind"] == "entity" and x["id"] == ent.id and "place" in x["sub"] for x in hits)
                assert (await h.get("/chat/mentions", params={**P, "q": "q"})).json() == []
                cid = (await h.post("/chat/new", params=P, headers=ORIGIN, json={})).json()["id"]
                text = f"what is in @[doc {doc}: Quokkaville report]?"
                await _stream(h, {"conversation_id": cid, "text": text})
                assert f'document {doc}: "Quokkaville report"' in seen[-1][0]["content"]
                assert [m["content"] for m in seen[-1] if m["role"] == "user"][-1] == text   # the prompt is kept as typed
                assert (await h.get("/chat/todos", params=P)).status_code == 200
        finally:
            w.stop()
    finally:
        await db.close()


async def test_tool_bridge_keeps_the_ask_panel_to_its_document(dsn, monkeypatch, tmp_path):
    """The Go chat runs the Ask panel's tools through the bridge: library_documents limits searches to the
    document, as run_turn's own RAG does (rag.documents)."""
    from dixie import web_api
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    seen = {}

    async def fake_search(self, query, top_k=None, tags=None, collections=None, documents=None):
        seen["documents"], seen["scope"] = list(self.documents), list(self.scope)
        return []
    monkeypatch.setattr(type(rag), "search", fake_search)
    try:
        async with db.acquire() as c:
            aid = await c.fetchval("INSERT INTO agents(name, tools) VALUES('reader', ARRAY['search_knowledge']) RETURNING id")
        out = await web_api.call_tool(repo, rag, tmp_path, {"agent_id": aid, "name": "search_knowledge",
                                                           "args": {"query": "lights"}, "library_scope": [],
                                                           "library_documents": [12]})
        assert seen == {"documents": [12], "scope": []}, out
    finally:
        await db.close()
