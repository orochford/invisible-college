"""The tool bridge the Go server uses (dixie/tool_bridge.py), served by the worker (GET /tools, POST /tools/call,
GET /agent-defaults, GET /mcp-servers)."""
from types import SimpleNamespace

from starlette.testclient import TestClient

from dixie import tool_bridge, worker_api
from dixie.profile import load_profile
from dixie.repo import DEFAULT_AGENTS
from dixie.tools import PRESETS, default_tools_for
from tests.test_analysis import _setup

SECRET_CONFIG = {
    "intel": {"url": "https://intel.example/mcp", "headers": {"Authorization": "Bearer sekrit-header"},
              "approval": "ask"},
    "files": {"command": "npx", "args": ["-y", "server-fs", "/data"], "env": {"API_KEY": "sekrit-env"},
              "enabled": False},
    "feed": {"url": "https://feed.example/sse", "transport": "sse", "auth": "oauth", "approval": "bogus"},
}


def test_agent_defaults_profile_then_stock():
    prof = load_profile("invisible-college")
    out = {a["name"]: a for a in tool_bridge.agent_defaults(prof)}
    for n in ("curator", "archivist", "statistician", "skeptic", "copyist"):
        assert out[n]["source"] == "profile" and out[n]["prompt"]
    assert out["copyist"]["model"] == "small" and out["copyist"]["temperature"] == 0.2
    assert set(PRESETS["read_only"]) <= set(out["curator"]["tools"])        # presets expanded
    assert "read_only" not in out["curator"]["tools"]
    for a in DEFAULT_AGENTS:                                                  # stock seeds still listed
        assert out[a["name"]]["source"] == "stock" and out[a["name"]]["tools"] == default_tools_for(a["name"])
    stock = tool_bridge.agent_defaults(SimpleNamespace(agents=[]))
    assert {a["name"] for a in stock} == {a["name"] for a in DEFAULT_AGENTS}
    clash = tool_bridge.agent_defaults(SimpleNamespace(agents=[{"name": "dixie", "system_prompt": "mine"}]))
    assert [a for a in clash if a["name"] == "dixie"] == [{"name": "dixie", "prompt": "mine", "tools": PRESETS["read_only"],
                                                           "model": None, "temperature": 0.5, "use_rag": True,
                                                           "source": "profile"}]


def test_mcp_servers_never_leak_secrets():
    out = tool_bridge.mcp_servers(SECRET_CONFIG)
    assert out == [{"name": "feed", "transport": "sse", "approval": "auto", "enabled": True},
                   {"name": "files", "transport": "stdio", "approval": "auto", "enabled": False},
                   {"name": "intel", "transport": "http", "approval": "ask", "enabled": True}]
    assert "sekrit" not in repr(out) and "example" not in repr(out) and "npx" not in repr(out)
    assert tool_bridge.mcp_servers({}) == []


def test_catalog_lists_every_tool_module():
    cat = tool_bridge.tool_catalog({"list_tags": {"enabled": False, "approval": "always"}})
    names = {t["name"] for t in cat["tools"]}
    assert len(names) >= 90 and {"search_knowledge", "list_collections", "run_shell", "delegate"} <= names
    lc = next(t for t in cat["tools"] if t["name"] == "list_collections")
    assert lc["parameters"]["type"] == "object" and "self_approves" in lc and lc["source"] == "built-in"
    lt = next(t for t in cat["tools"] if t["name"] == "list_tags")
    assert lt["enabled"] is False and lt["approval"] == "always"
    assert cat["presets"]["read_only"] == list(PRESETS["read_only"])


async def test_tool_bridge_runs_a_registered_tool(dsn, monkeypatch, tmp_path):
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async with db.acquire() as c:
            aid = await c.fetchval("INSERT INTO agents(name, tools) VALUES('t1', ARRAY['list_collections', 'run_shell']) "
                                   "RETURNING id")
            await c.execute("INSERT INTO collections(name, slug) VALUES('UFO books', 'ufo-books')")
        out = await tool_bridge.call_tool(repo, rag, tmp_path, {"agent_id": aid, "name": "list_collections", "args": {}})
        assert out["ok"] and "UFO books" in out["output"]
        # not granted: refused
        out = await tool_bridge.call_tool(repo, rag, tmp_path, {"agent_id": aid, "name": "list_documents", "args": {}})
        assert not out["ok"] and "not available" in out["output"]
        # needs approval and not approved: denied without running
        out = await tool_bridge.call_tool(repo, rag, tmp_path, {"agent_id": aid, "name": "run_shell",
                                                               "args": {"command": "echo hi"}, "approved": False})
        assert not out["ok"] and "denied" in out["output"]
        # no such agent
        out = await tool_bridge.call_tool(repo, rag, tmp_path, {"agent_id": 9999, "name": "list_collections"})
        assert not out["ok"] and "no agent" in out["output"]
    finally:
        await db.close()


async def test_tool_bridge_keeps_the_ask_panel_to_its_document(dsn, monkeypatch, tmp_path):
    """The Go chat runs the Ask panel's tools through the bridge: library_documents limits searches to the
    document, as the Python chat's own RAG did (rag.documents)."""
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    seen = {}

    async def fake_search(self, query, top_k=None, tags=None, collections=None, documents=None):
        seen["documents"], seen["scope"] = list(self.documents), list(self.scope)
        return []
    monkeypatch.setattr(type(rag), "search", fake_search)
    try:
        async with db.acquire() as c:
            aid = await c.fetchval("INSERT INTO agents(name, tools) VALUES('reader', ARRAY['search_knowledge']) RETURNING id")
        out = await tool_bridge.call_tool(repo, rag, tmp_path, {"agent_id": aid, "name": "search_knowledge",
                                                               "args": {"query": "lights"}, "library_scope": [],
                                                               "library_documents": [12]})
        assert seen == {"documents": [12], "scope": []}, out
    finally:
        await db.close()


async def _seed(dsn, monkeypatch, tmp_path):
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    async with db.acquire() as c:
        aid = await c.fetchval("INSERT INTO agents(name, tools) VALUES('t1', ARRAY['list_collections']) RETURNING id")
        await c.execute("INSERT INTO collections(name, slug) VALUES('UFO books', 'ufo-books')")
        await c.execute("INSERT INTO settings(key, value) VALUES('web_token', 'webtok') "
                        "ON CONFLICT (key) DO UPDATE SET value=excluded.value")
        await c.execute("INSERT INTO tool_settings(name, enabled, approval) VALUES('list_tags', false, NULL)")
    await db.close()
    return aid


async def test_worker_serves_the_bridge_with_its_token(dsn, monkeypatch, tmp_path):
    aid = await _seed(dsn, monkeypatch, tmp_path)
    monkeypatch.setattr("dixie.mcp_client.load_config", lambda: SECRET_CONFIG)
    env = worker_api.ToolEnv("invisible-college", dsn=dsn, workspace=tmp_path)
    with TestClient(worker_api.build_app("sekret", env)) as c:
        h = {"x-dixie-worker-token": "sekret"}
        for path in ("/tools", "/agent-defaults", "/mcp-servers"):
            assert c.get(path).status_code == 403
            assert c.get(path, headers={"x-dixie-worker-token": "nope"}).status_code == 403
            assert c.get(path, headers={"x-dixie-web-token": "webtok"}).status_code == 403   # the worker token wins
        assert c.post("/tools/call", json={"agent_id": aid, "name": "list_collections"}).status_code == 403
        cat = c.get("/tools", headers=h).json()
        assert next(t for t in cat["tools"] if t["name"] == "list_tags")["enabled"] is False   # the database's overrides
        r = c.post("/tools/call", headers=h, json={"agent_id": aid, "name": "list_collections", "args": {}}).json()
        assert r["ok"] and "UFO books" in r["output"]
        assert c.post("/tools/call", headers=h, json={"args": {}}).status_code == 400
        assert c.post("/tools/call", headers=h, content=b"nope").status_code == 400
        agents = c.get("/agent-defaults", headers=h).json()["agents"]
        assert agents[0]["name"] == "curator" and agents[0]["source"] == "profile"
        r = c.get("/mcp-servers", headers=h)
        assert [s["name"] for s in r.json()["servers"]] == ["feed", "files", "intel"] and "sekrit" not in r.text


async def test_worker_without_a_token_wants_the_web_token_for_tools(dsn, monkeypatch, tmp_path):
    aid = await _seed(dsn, monkeypatch, tmp_path)
    env = worker_api.ToolEnv(None, dsn=dsn, workspace=tmp_path)
    with TestClient(worker_api.build_app(None, env)) as c:
        assert c.get("/tools").status_code == 403
        assert c.get("/tools", headers={"x-dixie-web-token": "wrong"}).status_code == 403
        call = {"agent_id": aid, "name": "list_collections", "args": {}}
        assert c.post("/tools/call", json=call).status_code == 403
        w = {"x-dixie-web-token": "webtok"}
        tools = {t["name"] for t in c.get("/tools", headers=w).json()["tools"]}
        assert len(tools) >= 70 and "sighting_search" not in tools   # the stock profile: the core module only
        assert "subdomains" not in tools                            # OSINT tools: an optional module, off by default
        assert c.post("/tools/call", headers=w, json=call).json()["ok"]
