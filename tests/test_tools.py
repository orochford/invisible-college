"""Offline tests for the tool registry and agent loop (no network, no DB)."""
from pathlib import Path
from types import SimpleNamespace

import pytest

from dixie import agent_loop, tools as T
from dixie.agent_loop import Final, TextDelta, ToolCall, ToolResult, run_agent
from dixie.models import Agent


def make_ctx(tmp_path: Path, tools: list[str], approve=None):
    agent = Agent(id=1, name="t", model=None, system_prompt="", tools=tools)

    async def yes(*a):
        return True

    return T.ToolContext(repo=None, rag=None, workspace=tmp_path, agent=agent, default_model=None,
                         approve=approve or yes, max_steps=4)


async def test_workspace_escape_and_secrets_blocked(tmp_path):
    (tmp_path / ".env").write_text("HF_TOKEN=hf_x")
    (tmp_path / "notes.txt").write_text("hello\nworld")
    ctx = make_ctx(tmp_path, ["read_file", "list_dir"])
    ok, out, _ = await T.execute(ctx, "read_file", {"path": "../outside.txt"})
    assert not ok and "outside the workspace" in out
    ok, out, _ = await T.execute(ctx, "read_file", {"path": ".env"})
    assert not ok and "secrets" in out
    ok, out, _ = await T.execute(ctx, "list_dir", {})
    assert ok and "notes.txt" in out and ".env" not in out
    ok, out, _ = await T.execute(ctx, "read_file", {"path": "notes.txt"})
    assert ok and "    2  world" in out


async def test_tool_not_granted_and_bad_json(tmp_path):
    ctx = make_ctx(tmp_path, ["list_dir"])
    ok, out, _ = await T.execute(ctx, "run_shell", {"command": "id"})
    assert not ok and "not available" in out
    ok, out, _ = await T.execute(ctx, "list_dir", "{not json")
    assert not ok and "not valid JSON" in out


async def test_approval_denied_blocks_write(tmp_path):
    async def no(*a):
        return False

    ctx = make_ctx(tmp_path, ["write_file"], approve=no)
    ok, out, _ = await T.execute(ctx, "write_file", {"path": "x.txt", "content": "boom"})
    assert not ok and "denied" in out
    assert not (tmp_path / "x.txt").exists()


async def test_run_python_in_workspace(tmp_path):
    ctx = make_ctx(tmp_path, ["run_python"])
    ok, out, _ = await T.execute(ctx, "run_python", {"code": "import os; print(os.getcwd())"})
    assert ok and str(tmp_path) in out


def test_decision_prompt_matches_openjev():
    msgs = T.decision_messages("s", "q?", ["Yes", "No"], "direct")
    assert msgs[0]["content"] == T.DECIDE_SYSTEM
    assert msgs[1]["content"].endswith("A. Yes\nB. No\n\nReply with exactly one option letter from: A, B.")


def _msg(content="", calls=None):
    tcs = None
    if calls:
        tcs = [SimpleNamespace(id=f"c{i}", function=SimpleNamespace(name=n, arguments=a))
               for i, (n, a) in enumerate(calls)]
    return SimpleNamespace(content=content, tool_calls=tcs)


async def test_agent_loop_executes_tools_and_finishes(tmp_path, monkeypatch):
    (tmp_path / "data.csv").write_text("a,b\n1,2\n")
    script = [_msg("Looking.", [("list_dir", "{}")]), _msg("", [("read_file", '{"path": "data.csv"}')]),
              _msg("The file has one row.")]
    seen_tools = []

    async def fake_step(model, messages, temperature, tools, meta=None):
        seen_tools.append(bool(tools))
        m = script.pop(0)
        if m.content:
            yield TextDelta(m.content)
        yield m

    monkeypatch.setattr(agent_loop, "_stream_step", fake_step)
    ctx = make_ctx(tmp_path, ["list_dir", "read_file"])
    messages = [{"role": "user", "content": "inspect"}]
    events = [ev async for ev in run_agent("fake", messages, ctx)]
    calls = [e for e in events if isinstance(e, ToolCall)]
    results = [e for e in events if isinstance(e, ToolResult)]
    final = events[-1]
    assert [c.name for c in calls] == ["list_dir", "read_file"]
    assert all(r.ok for r in results) and "a,b" in results[1].output
    assert isinstance(final, Final) and final.text == "The file has one row." and final.steps == 3
    assert final.full_text == "Looking.\n\nThe file has one row."
    roles = [m["role"] for m in messages]
    assert roles == ["user", "assistant", "tool", "assistant", "tool", "assistant"]
    assert all(seen_tools)


async def test_agent_loop_step_budget(tmp_path, monkeypatch):
    calls = {"n": 0}

    async def fake_step(model, messages, temperature, tools, meta=None):
        calls["n"] += 1
        if tools:
            yield _msg("", [("list_dir", "{}")])
        else:
            yield TextDelta("done anyway")
            yield _msg("done anyway")

    monkeypatch.setattr(agent_loop, "_stream_step", fake_step)
    ctx = make_ctx(tmp_path, ["list_dir"])
    events = [ev async for ev in run_agent("fake", [{"role": "user", "content": "loop"}], ctx)]
    assert isinstance(events[-1], Final) and events[-1].text == "done anyway"
    assert calls["n"] == ctx.max_steps + 1
