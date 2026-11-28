"""JSON endpoints the Go System pages read: built-in agent defaults and the configured MCP servers."""
from types import SimpleNamespace

from starlette.applications import Starlette
from starlette.responses import PlainTextResponse
from starlette.testclient import TestClient

from dixie import web_api
from dixie.profile import load_profile
from dixie.repo import DEFAULT_AGENTS
from dixie.tools import PRESETS, default_tools_for

SECRET_CONFIG = {
    "intel": {"url": "https://intel.example/mcp", "headers": {"Authorization": "Bearer sekrit-header"},
              "approval": "ask"},
    "files": {"command": "npx", "args": ["-y", "server-fs", "/data"], "env": {"API_KEY": "sekrit-env"},
              "enabled": False},
    "feed": {"url": "https://feed.example/sse", "transport": "sse", "auth": "oauth", "approval": "bogus"},
}


def test_agent_defaults_profile_then_stock():
    prof = load_profile("invisible-college")
    out = {a["name"]: a for a in web_api.agent_defaults(prof)}
    for n in ("curator", "archivist", "statistician", "skeptic", "copyist"):
        assert out[n]["source"] == "profile" and out[n]["prompt"]
    assert out["copyist"]["model"] == "small" and out["copyist"]["temperature"] == 0.2
    assert set(PRESETS["read_only"]) <= set(out["curator"]["tools"])        # presets expanded
    assert "read_only" not in out["curator"]["tools"]
    for a in DEFAULT_AGENTS:                                                  # stock seeds still listed
        assert out[a["name"]]["source"] == "stock" and out[a["name"]]["tools"] == default_tools_for(a["name"])
    stock = web_api.agent_defaults(SimpleNamespace(agents=[]))
    assert {a["name"] for a in stock} == {a["name"] for a in DEFAULT_AGENTS}
    clash = web_api.agent_defaults(SimpleNamespace(agents=[{"name": "dixie", "system_prompt": "mine"}]))
    assert [a for a in clash if a["name"] == "dixie"] == [{"name": "dixie", "prompt": "mine", "tools": PRESETS["read_only"],
                                                           "model": None, "temperature": 0.5, "use_rag": True,
                                                           "source": "profile"}]


def test_mcp_servers_never_leak_secrets():
    out = web_api.mcp_servers(SECRET_CONFIG)
    assert out == [{"name": "feed", "transport": "sse", "approval": "auto", "enabled": True},
                   {"name": "files", "transport": "stdio", "approval": "auto", "enabled": False},
                   {"name": "intel", "transport": "http", "approval": "ask", "enabled": True}]
    assert "sekrit" not in repr(out) and "example" not in repr(out) and "npx" not in repr(out)
    assert web_api.mcp_servers({}) == []


def test_routes_need_the_token(monkeypatch):
    monkeypatch.setattr("dixie.mcp_client.load_config", lambda: SECRET_CONFIG)
    env = SimpleNamespace(authorized=lambda r: r.query_params.get("t") == "tok",
                          denied=lambda: PlainTextResponse("no", 403), profile=load_profile("invisible-college"),
                          repo=None)
    app = Starlette(routes=[r for r in web_api.routes(env) if r.path != "/api/tools"])
    with TestClient(app) as c:
        for path in ("/api/agent-defaults", "/api/mcp-servers"):
            assert c.get(path).status_code == 403
            assert c.get(path, params={"t": "nope"}).status_code == 403
        agents = c.get("/api/agent-defaults", params={"t": "tok"}).json()["agents"]
        assert agents[0]["name"] == "curator" and agents[0]["source"] == "profile"
        r = c.get("/api/mcp-servers", params={"t": "tok"})
        assert [s["name"] for s in r.json()["servers"]] == ["feed", "files", "intel"] and "sekrit" not in r.text


async def test_tool_bridge_runs_a_registered_tool(dsn, monkeypatch, tmp_path):
    from dixie import web_api
    from tests.test_analysis import _setup
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async with db.acquire() as c:
            aid = await c.fetchval("INSERT INTO agents(name, tools) VALUES('t1', ARRAY['list_collections', 'run_shell']) "
                                   "RETURNING id")
            await c.execute("INSERT INTO collections(name, slug) VALUES('UFO books', 'ufo-books')")
        out = await web_api.call_tool(repo, rag, tmp_path, {"agent_id": aid, "name": "list_collections", "args": {}})
        assert out["ok"] and "UFO books" in out["output"]
        # not granted: refused
        out = await web_api.call_tool(repo, rag, tmp_path, {"agent_id": aid, "name": "list_documents", "args": {}})
        assert not out["ok"] and "not available" in out["output"]
        # needs approval and not approved: denied without running
        out = await web_api.call_tool(repo, rag, tmp_path, {"agent_id": aid, "name": "run_shell",
                                                           "args": {"command": "echo hi"}, "approved": False})
        assert not out["ok"] and "denied" in out["output"]
        cat = web_api.tool_catalog({})
        lc = next(t for t in cat["tools"] if t["name"] == "list_collections")
        assert lc["parameters"]["type"] == "object" and "self_approves" in lc
    finally:
        await db.close()
