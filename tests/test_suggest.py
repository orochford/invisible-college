"""Reply suggestions (offers + generated follow-ups ranked by jev) and the Invisible College profile."""
import json

from dixie import suggest
from dixie.agent_loop import Final, TextDelta
from dixie.app import DixieApp
from dixie.profile import load_profile

ANSWER = ("Vallee gives five arguments against the ETH. If you want, I can pull the full text of the five ETH "
          "arguments from Confrontations pp. 135+ (they're more developed there than in Dimensions), or trace the "
          "Capella six-layer model to show exactly how his framework got laundered into the DIA's 2008 study.")


def test_extract_offers():
    assert suggest.extract_offers(ANSWER) == [
        "Pull the full text of the five ETH arguments from Confrontations pp. 135+",
        "Trace the Capella six-layer model to show exactly how his framework got laundered into the DIA's 2008 study"]
    assert suggest.extract_offers("Done. Want me to cross-check the logs against the FAA tapes? I can also build a "
                                  "timeline of your sources.") == [
        "Cross-check the logs against the FAA tapes", "Build a timeline of my sources"]
    assert suggest.extract_offers("No offers here, just an answer.") == []


async def test_suggest_ranks_offers_and_followups(monkeypatch):
    import dixie.llm as llm
    import dixie.tools as T

    async def fake_complete(ref, messages, temperature=0.7, usage_meta=None, **kw):
        return "<think>hm</think>" + json.dumps({"replies": ["Which page has the landings argument?"]})

    async def fake_direct(ref, messages, n, meta=None):
        assert "Allowed options" in messages[1]["content"]
        return [0.1, 0.2, 0.7][:n]

    monkeypatch.setattr(llm, "complete", fake_complete)
    monkeypatch.setattr(T, "_decide_direct", fake_direct)
    ranked = await suggest.suggest(None, "What is Vallee's argument?", ANSWER, generator="x/y", ranker="x/z")
    assert [s for s, _ in ranked][0] == "Which page has the landings argument?"
    assert len(ranked) == 3 and ranked[0][1] == 0.7

    async def broken(*a, **kw):
        raise RuntimeError("down")
    monkeypatch.setattr(llm, "complete", broken)
    monkeypatch.setattr(T, "_decide_direct", broken)
    ranked = await suggest.suggest(None, "q", ANSWER, generator="x/y", ranker="x/z")
    assert len(ranked) == 2                      # offers still come through, unranked, when the models fail


async def test_chat_shows_suggestions_and_keys(dsn, monkeypatch):
    import dixie.widgets.chat as chat_mod

    async def fake_agent(ref, messages, ctx, temperature):
        yield TextDelta(ANSWER)
        yield Final(ANSWER, ANSWER, 1)

    async def fake_suggest(repo, question, answer, generator="", ranker="jev", shown=3):
        return [("Trace the Capella model", 0.6), ("Pull the ETH arguments", 0.4)]

    monkeypatch.setattr(chat_mod, "run_agent", fake_agent)
    monkeypatch.setattr(suggest, "suggest", fake_suggest)
    app = DixieApp(dsn=dsn)
    async with app.run_test(size=(160, 50)) as pilot:
        await pilot.pause()
        app.rag_enabled = False
        app.autocheck = False
        pane = app.query_one(chat_mod.ChatPane)
        inp = app.query_one("#chat-input")
        inp.focus()
        await pilot.press(*"what does Vallee argue")
        await pilot.press("enter")
        for _ in range(20):
            await pilot.pause(0.05)
            if pane.suggestions:
                break
        assert pane.suggestions == ["Trace the Capella model", "Pull the ETH arguments"]
        assert "1–3 + enter" in str(app.query_one("#chat-suggest").render())
        await pilot.press("tab")
        assert inp.value == "Trace the Capella model"
        await pilot.press("tab")
        assert inp.value == "Pull the ETH arguments"
        inp.value = ""
        await pilot.press("alt+2")
        for _ in range(20):
            await pilot.pause(0.05)
            if any(m.content == "Pull the ETH arguments" for m in app.conversation.messages):
                break
        assert any(m.role == "user" and m.content == "Pull the ETH arguments" for m in app.conversation.messages)
        n_user = sum(1 for m in app.conversation.messages if m.role == "user")
        await pilot.press("1", "enter")                    # typed number sends suggestion 1
        for _ in range(20):
            await pilot.pause(0.05)
            if sum(1 for m in app.conversation.messages if m.role == "user") > n_user:
                break
        assert any(m.role == "user" and m.content == "Trace the Capella model" for m in app.conversation.messages)
        await pilot.press(*"/suggest off")
        await pilot.press("enter")
        await pilot.pause()
        assert await app.repo.get_setting("suggestions") == "off" and not pane.suggestions


async def test_profile_joins_a_database_with_other_agents(dsn):
    """Invisible College shares Dixie's library: its agents are added next to the stock ones."""
    app = DixieApp(dsn=dsn)
    async with app.run_test(size=(120, 40)) as pilot:
        await pilot.pause()
    app = DixieApp.for_profile(load_profile("invisible-college"), dsn=dsn)
    async with app.run_test(size=(120, 40)) as pilot:
        await pilot.pause()
        names = {a.name for a in await app.repo.list_agents()}
        assert {"dixie", "osint", "curator", "statistician"} <= names and app.current_agent.name == "curator"
        keys = [k for k in type(app)._merged_bindings.key_to_bindings if k.startswith("f") and k[1:].isdigit()]
        assert keys == [f"f{i}" for i in range(1, 11)]


async def test_invisible_college_profile(dsn):
    p = load_profile("invisible-college")
    assert p.default_agent == "curator" and p.conversation == "college" and p.database == "dixie"
    app = DixieApp.for_profile(p, dsn=dsn)
    async with app.run_test(size=(160, 50)) as pilot:
        await pilot.pause()
        names = {a.name for a in await app.repo.list_agents()}
        assert {"curator", "archivist", "statistician", "skeptic", "copyist"} <= names
        assert app.current_agent.name == "curator" and app.conversation.title == "college"
        await pilot.press("f3")                 # second tab in this profile's order
        await pilot.pause()
        from textual.widgets import TabbedContent
        assert app.query_one(TabbedContent).active == "sightings"
        await pilot.press("f2")
        await pilot.pause()
        assert app.query_one(TabbedContent).active == "knowledge"
        await pilot.press("f1")
        app.query_one("#chat-input").focus()
        await pilot.press(*"/sightings")
        await pilot.press("enter")
        await pilot.pause(0.3)
        from dixie.widgets.chat import ChatBubble
        last = list(app.query(ChatBubble))[-1]._text
        assert "No sightings yet" in last                     # bare /sightings explains, no error
    # A second boot does not re-add an agent the user deleted.
    app2 = DixieApp.for_profile(p, dsn=dsn)
    async with app2.run_test(size=(160, 50)) as pilot:
        await pilot.pause()
        skeptic = next(a for a in await app2.repo.list_agents() if a.name == "skeptic")
        await app2.repo.delete_agent(skeptic.id)
    app3 = DixieApp.for_profile(p, dsn=dsn)
    async with app3.run_test(size=(160, 50)) as pilot:
        await pilot.pause()
        assert "skeptic" not in {a.name for a in await app3.repo.list_agents()}


async def test_embed_retries_gateway_timeouts(monkeypatch):
    import httpx
    from dixie import llm
    calls = []

    async def flaky():
        calls.append(1)
        if len(calls) < 3:
            req = httpx.Request("POST", "https://router.huggingface.co/x")
            raise httpx.HTTPStatusError("504", request=req, response=httpx.Response(504, request=req))
        return "ok"

    async def bad():
        req = httpx.Request("POST", "https://x")
        raise httpx.HTTPStatusError("400", request=req, response=httpx.Response(400, request=req))

    assert await llm._retry(flaky, base=0) == "ok" and len(calls) == 3
    import pytest
    with pytest.raises(httpx.HTTPStatusError):
        await llm._retry(bad, base=0)


def test_list_style_offers():
    t = ("Filed as note doc 475.\n\nNext steps I could take, if useful:\n\n"
         " 1. Trace the Minot primary. The August 24, 1966 Minot AFB incident rests on a chain of retellings. "
         "I could search the web for the original document and ingest it.\n"
         " 2. Map the Dulce lore's transmission. The graph has no entities for Bennewitz. I could build that chain.\n"
         "\nSay the word on either.")
    assert suggest.extract_offers(t) == ["Trace the Minot primary", "Map the Dulce lore's transmission"]


async def test_chat_activity_blocks(dsn, monkeypatch):
    """Reasoning and tool steps go into folded activity blocks between the agent's own text, and come back
    the same way when the chat is reopened."""
    import dixie.widgets.chat as chat_mod
    from dixie.agent_loop import ReasoningDelta, ToolCall, ToolResult

    async def fake_agent(ref, messages, ctx, temperature):
        yield ReasoningDelta("The user asks about the Elohim. ")
        yield ReasoningDelta("Search the books first.")
        yield ToolCall("1", "search_knowledge", {"query": "Elohim"}, "search_knowledge(query=Elohim)")
        yield ToolResult("1", "search_knowledge", True, "[doc 228: Handbook, p. 163] score=0.56\nmore")
        yield ToolCall("2", "graph_search", {"query": "Watchers"}, "graph_search(query=Watchers)")
        yield ToolResult("2", "graph_search", False, "No entities match.")
        yield TextDelta("Let me pull the passages.")
        yield ToolCall("3", "read_pages", {"document_id": 228}, "read_pages(document_id=228)")
        yield ToolResult("3", "read_pages", True, "doc 228: pages 92-94")
        yield TextDelta("Here is the record.")
        yield Final("Here is the record.", "Let me pull the passages.\n\nHere is the record.", 3)

    monkeypatch.setattr(chat_mod, "run_agent", fake_agent)
    app = DixieApp(dsn=dsn)
    async with app.run_test(size=(160, 50)) as pilot:
        await pilot.pause()
        app.rag_enabled = False
        app.autocheck = False
        await app.repo.set_setting("suggestions", "off")
        app.query_one("#chat-input").focus()
        await pilot.press(*"elohim")
        await pilot.press("enter")
        for _ in range(40):
            await pilot.pause(0.05)
            if any(b._text == "Here is the record." for b in app.query(chat_mod.ChatBubble)):
                break
        side = app.query_one(chat_mod.ActivityPanel)
        log = app.query_one("#chat-log")
        blocks = list(side.query(chat_mod.ActivityBlock))
        assert len(blocks) == 2 and not any(b.live for b in blocks)
        assert all(b.expanded and b.sticky for b in blocks)              # in the panel: shown in full, kept
        assert not list(log.query(chat_mod.ActivityBlock))               # the chat holds only chat text
        assert len(blocks[0].steps) == 2 and blocks[0].steps[1]["ok"] is False
        assert "".join(blocks[0].reasoning).startswith("The user asks") and len(blocks[1].steps) == 1
        assert len(list(side.query(".ap-turn"))) == 1                     # one section for the question
        texts = [b._text for b in app.query(chat_mod.ChatBubble)]
        assert "Let me pull the passages." in texts and "Here is the record." in texts
        assert not any("search_knowledge" in t for t in texts)
        remark = next(b for b in app.query(chat_mod.ChatBubble) if b._text == "Let me pull the passages.")
        answer = next(b for b in app.query(chat_mod.ChatBubble) if b._text == "Here is the record.")
        assert remark.has_class("msg-step") and not remark._meta          # remarks: no header
        assert not answer.has_class("msg-step") and answer._meta           # the answer: one header
        roles = [m.role for m in app.conversation.messages]
        assert roles.count("reasoning") == 1 and roles.count("tool") == 3
        await pilot.press("ctrl+t")                                       # panel off: folded lines in the chat
        await pilot.pause(0.3)
        inline = list(log.query(chat_mod.ActivityBlock))
        assert not side.display and len(inline) == 2 and not any(b.expanded for b in inline)
        inline[0].focus()
        await pilot.press("enter")
        assert inline[0].expanded
        await pilot.press("ctrl+t")
        await pilot.pause(0.3)
        assert side.display and len(list(side.query(chat_mod.ActivityBlock))) == 2
    app2 = DixieApp(dsn=dsn)
    async with app2.run_test(size=(160, 50)) as pilot:
        await pilot.pause()
        again = list(app2.query_one(chat_mod.ActivityPanel).query(chat_mod.ActivityBlock))
        assert len(again) == 2 and len(again[0].steps) == 2 and again[0].reasoning
        metas = [b for b in app2.query(chat_mod.ChatBubble) if b._meta and not b.has_class("msg-user")]
        assert all(b._meta.startswith("[b]You[/b]") for b in app2.query(".msg-user"))
        assert [b._text for b in metas] == ["Here is the record."]         # reloaded: one header per turn


def test_bold_lead_in_offers():
    t = ("What the record doesn't show: the Condon Report itself.\n\n**Next steps I can take:**\n"
         "1. **Fetch the Condon Report itself** — the archive.org item behind those quarantined images — so "
         "Hynek's claims can be checked.\n"
         "2. **Graph cleanup pass** on the Condon cluster (merge the three Edward Condon persons), then link the "
         "Armstrong letter's cast.")
    assert suggest.extract_offers(t) == ["Fetch the Condon Report itself", "Graph cleanup pass"]
