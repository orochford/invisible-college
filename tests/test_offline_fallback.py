"""Chat falls back to the local 'offline' model when the hosted one is down, and says so; other errors still raise."""
from types import SimpleNamespace

import pytest

from dixie import agent_loop, tools as T
from dixie.agent_loop import Final, TextDelta, provider_down, run_agent
from dixie.db import Database
from dixie.llm import ModelRef
from dixie.models import Agent
from dixie.rag import RAG
from dixie.repo import Repo

from test_collections import fake_embedder


class Http(Exception):
    def __init__(self, status, msg="boom"):
        super().__init__(msg)
        self.status_code = status


class APIConnectionError(Exception):
    pass


@pytest.fixture(autouse=True)
def fallback_on(monkeypatch):
    from dixie.config import settings
    monkeypatch.setattr(settings, "dixie_fallback_model", "offline")
    agent_loop._down.clear()
    yield
    agent_loop._down.clear()


def test_provider_down_classification():
    hf = ModelRef("huggingface/zai-org/GLM-5.3", alias="big")
    assert "402" in provider_down(hf, Http(402))
    assert provider_down(hf, Http(503))
    assert provider_down(hf, APIConnectionError("no route"))
    assert provider_down(hf, Exception("Purchase pre-paid credits to continue")) and True
    assert provider_down(hf, Http(400, "bad request")) is None          # our bug, not an outage: raise
    assert provider_down(hf, ValueError("x")) is None
    local = ModelRef("openai/qwen3.5-4b", api_base="http://127.0.0.1:8083/v1", alias="offline")
    assert provider_down(local, Http(503)) is None                      # already local: nothing to fall back to


@pytest.fixture
async def env(dsn, monkeypatch, tmp_path):
    fake_embedder(monkeypatch)
    monkeypatch.setenv("OFFLINE_API_BASE", "http://127.0.0.1:8083/v1")
    db = Database(dsn)
    await db.connect()
    repo = Repo(db)
    await repo.seed_defaults()
    rag = RAG(repo, tmp_path / "ws")
    await rag.ingest_text("halt", "mem://halt", "Lieutenant Colonel Halt wrote the Rendlesham memorandum in 1981")

    async def yes(*a):
        return True
    agent = Agent(id=1, name="curator", model=None, system_prompt="", tools=["search_knowledge"])
    ctx = T.ToolContext(repo=repo, rag=rag, workspace=tmp_path, agent=agent, default_model=None, approve=yes)
    yield ctx
    await db.close()


async def test_hosted_outage_answers_offline_with_notice_and_passages(env, monkeypatch):
    seen = {}

    async def fake_step(model, messages, temperature, tools, meta=("chat", None, None), max_tokens=None):
        if not model.api_base:
            raise Http(402, "Payment Required")
        seen.update(model=model, messages=messages, tools=tools, max_tokens=max_tokens)
        yield TextDelta("Halt wrote it [1].")
        yield SimpleNamespace(content="Halt wrote it [1].", tool_calls=None)
    monkeypatch.setattr(agent_loop, "_stream_step", fake_step)
    msgs = [{"role": "system", "content": "big prompt"}, {"role": "user", "content": "Who wrote the Rendlesham memo?"}]
    events = [e async for e in run_agent(ModelRef("huggingface/zai-org/GLM-5.3", alias="big"), msgs, env)]
    final = events[-1]
    assert isinstance(final, Final)
    assert final.text.startswith("_Hosted model unavailable (HTTP 402") and "**offline**" in final.text
    assert "Halt wrote it [1]." in final.text and "Passages used" in final.text and "halt" in final.text
    assert seen["model"].alias == "offline" and seen["tools"] is None and seen["max_tokens"]
    assert "Rendlesham memorandum" in seen["messages"][1]["content"]                # passages in the prompt
    assert "big prompt" not in str(seen["messages"])                              # not the full system prompt
    assert msgs[-1]["role"] == "assistant" and msgs[-1]["content"] == final.text


async def test_other_errors_still_raise(env, monkeypatch):
    async def fake_step(model, messages, temperature, tools, meta=("chat", None, None), max_tokens=None):
        raise Http(400, "bad tool schema")
        yield  # pragma: no cover
    monkeypatch.setattr(agent_loop, "_stream_step", fake_step)
    with pytest.raises(Http):
        [e async for e in run_agent(ModelRef("huggingface/x/y"), [{"role": "user", "content": "q"}], env)]


async def test_fallback_disabled(env, monkeypatch):
    from dixie.config import settings
    monkeypatch.setattr(settings, "dixie_fallback_model", "")

    async def fake_step(model, messages, temperature, tools, meta=("chat", None, None), max_tokens=None):
        raise Http(402)
        yield  # pragma: no cover
    monkeypatch.setattr(agent_loop, "_stream_step", fake_step)
    with pytest.raises(Http):
        [e async for e in run_agent(ModelRef("huggingface/x/y"), [{"role": "user", "content": "q"}], env)]


async def test_after_an_outage_next_turns_skip_the_hosted_model(env, monkeypatch):
    calls = []

    async def fake_step(model, messages, temperature, tools, meta=("chat", None, None), max_tokens=None):
        calls.append(model.alias)
        if not model.api_base:
            raise Http(402, "Payment Required")
        yield TextDelta("ok")
        yield SimpleNamespace(content="ok", tool_calls=None)
    monkeypatch.setattr(agent_loop, "_stream_step", fake_step)
    big = ModelRef("huggingface/zai-org/GLM-5.3", alias="big")
    [e async for e in run_agent(big, [{"role": "user", "content": "q1"}], env)]
    assert calls == ["big", "offline"]
    events = [e async for e in run_agent(big, [{"role": "user", "content": "q2"}], env)]
    assert calls == ["big", "offline", "offline"]                 # hosted not retried within the window
    assert "since" in events[-1].text and "retrying in" in events[-1].text


async def test_choosing_offline_uses_the_compact_path(env, monkeypatch):
    seen = {}

    async def fake_step(model, messages, temperature, tools, meta=("chat", None, None), max_tokens=None):
        seen.update(alias=model.alias, tools=tools)
        yield TextDelta("answer")
        yield SimpleNamespace(content="answer", tool_calls=None)
    monkeypatch.setattr(agent_loop, "_stream_step", fake_step)
    off = ModelRef("openai/qwen3.5-4b", api_base="http://127.0.0.1:8083/v1", alias="offline")
    events = [e async for e in run_agent(off, [{"role": "user", "content": "Rendlesham?"}], env)]
    assert events[-1].text.startswith("_Offline model selected") and seen == {"alias": "offline", "tools": None}


async def test_web_model_command_lists_and_sets(env):
    from dixie.web_chat import model_command
    repo = env.repo
    listing = await model_command(repo, {"default_model": "big"}, "")
    assert "**offline** (local" in listing and "**big** (hosted" in listing
    assert "set to **offline**" in await model_command(repo, {"default_model": "big"}, "offline")
    assert await repo.get_setting("default_model") == "offline"
