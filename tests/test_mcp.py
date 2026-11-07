"""MCP servers as tool providers: stdio through the app, and OAuth end to end through the login dialog."""
import asyncio
import socket
import subprocess
import sys
import time
from pathlib import Path

import httpx
import pytest

import dixie.mcp_client as mc
from dixie import tools as T
from dixie.app import DixieApp
from dixie.widgets.chat import ChatPane
from dixie.widgets.forms import OAuthScreen
from dixie.widgets.toolspane import ToolsPane

FIX = Path(__file__).parent / "fixtures"


def free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


async def until(pred, timeout=20.0):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        if pred():
            return True
        await asyncio.sleep(0.2)
    return False


@pytest.fixture
def oauth_server():
    port = free_port()
    proc = subprocess.Popen([sys.executable, str(FIX / "mcp_oauth_server.py"), str(port)],
                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    for _ in range(60):
        try:
            httpx.get(f"http://127.0.0.1:{port}/.well-known/oauth-protected-resource/mcp", timeout=1)
            break
        except httpx.HTTPError:
            time.sleep(0.2)
    yield port
    proc.terminate()
    proc.wait(10)


async def test_stdio_server_in_app_with_grant(dsn):
    mc.save_config({"local": {"command": sys.executable, "args": [str(FIX / "mcp_test_server.py")]}})
    app = DixieApp(dsn=dsn)
    async with app.run_test(size=(170, 50)) as pilot:
        await pilot.pause()
        assert await until(lambda: app.mcp.servers.get("local") and app.mcp.servers["local"].status == "connected")
        assert {"mcp__local__lookup", "mcp__local__add_note"} <= set(T.REGISTRY)
        assert T.REGISTRY["mcp__local__lookup"].approval is False and T.REGISTRY["mcp__local__add_note"].approval

        chat = app.query_one(ChatPane)
        await chat.handle_command("/mcp grant local")
        assert "mcp:local" in app.current_agent.tools
        ctx = T.ToolContext(repo=app.repo, rag=app.rag, workspace=app.workspace, agent=app.current_agent,
                            default_model=None, approve=app.approve)
        ok, out, _ = await T.execute(ctx, "mcp__local__lookup", {"term": "uap"})
        assert ok and out == "unidentified anomalous phenomena"

        await pilot.press("f6")
        await pilot.pause(0.3)
        table = app.query_one(ToolsPane).query_one("#mcp-table")
        assert table.row_count == 1 and "connected" in str(table.get_row_at(0)[1])
    assert "mcp__local__lookup" not in T.REGISTRY   # unregistered on shutdown


async def test_oauth_login_through_dialog_paste_then_reuse(dsn, oauth_server):
    cb_port = free_port()
    blocker = await asyncio.start_server(lambda r, w: w.close(), "127.0.0.1", cb_port)   # force the paste path
    mc.save_config({"secure": {"url": f"http://127.0.0.1:{oauth_server}/mcp", "auth": "oauth",
                               "callback_port": cb_port}})
    try:
        app = DixieApp(dsn=dsn)
        async with app.run_test(size=(170, 50)) as pilot:
            assert await until(lambda: isinstance(app.screen, OAuthScreen))
            state = app.mcp.servers["secure"]
            assert state.status == "login" and state.auth_url.startswith(f"http://127.0.0.1:{oauth_server}/authorize")
            async with httpx.AsyncClient() as c:      # the user's browser signs in and is redirected
                redirected = (await c.get(state.auth_url, follow_redirects=False)).headers["location"]
            app.screen.query_one("#pasted").value = redirected
            await pilot.press("enter")
            assert await until(lambda: state.status == "connected")
            assert "mcp__secure__whoami" in T.REGISTRY
            out = await app.mcp.servers["secure"].session.call_tool("whoami", {})
            assert out.content[0].text == "authenticated via OAuth"
        assert mc.FileTokenStorage("secure").has_tokens

        app2 = DixieApp(dsn=dsn)          # a restart reuses the stored token: no dialog
        async with app2.run_test(size=(170, 50)) as pilot:
            assert await until(lambda: app2.mcp.servers.get("secure") and app2.mcp.servers["secure"].status == "connected")
            assert not isinstance(app2.screen, OAuthScreen)
    finally:
        blocker.close()


def test_parse_callback_and_add_server():
    assert mc.parse_callback("http://localhost:1/callback?code=abc&state=xyz") == ("abc", "xyz", None)
    assert mc.parse_callback("code=abc") == ("abc", None, None)
    with pytest.raises(ValueError):
        mc.parse_callback("http://localhost:1/callback?error=access_denied")
    cfg = mc.add_server("remote", "https://mcp.example.com/mcp", oauth=True)
    assert cfg == {"url": "https://mcp.example.com/mcp", "auth": "oauth"}
    cfg = mc.add_server("files", "npx -y @modelcontextprotocol/server-filesystem '/data dir'")
    assert cfg == {"command": "npx", "args": ["-y", "@modelcontextprotocol/server-filesystem", "/data dir"]}
    with pytest.raises(ValueError):
        mc.add_server("Bad Name", "https://x")
