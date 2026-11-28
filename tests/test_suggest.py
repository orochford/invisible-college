"""Reply suggestions (offers + generated follow-ups ranked by jev) and the Invisible College profile."""
import json

from dixie import suggest
from dixie.agent_loop import Final, TextDelta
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


def test_bold_lead_in_offers():
    t = ("What the record doesn't show: the Condon Report itself.\n\n**Next steps I can take:**\n"
         "1. **Fetch the Condon Report itself** — the archive.org item behind those quarantined images — so "
         "Hynek's claims can be checked.\n"
         "2. **Graph cleanup pass** on the Condon cluster (merge the three Edward Condon persons), then link the "
         "Armstrong letter's cast.")
    assert suggest.extract_offers(t) == ["Fetch the Condon Report itself", "Graph cleanup pass"]
