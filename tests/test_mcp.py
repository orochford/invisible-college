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
