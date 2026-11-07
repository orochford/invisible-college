"""MCP servers as tool providers: stdio, streamable HTTP and SSE, with OAuth 2.1 for remote servers.

Configuration lives in ~/.config/dixie/mcp.json in the common ``mcpServers`` shape, shared by every
profile, so configs from other MCP clients can be pasted in::

    {"mcpServers": {
        "files":  {"command": "npx", "args": ["-y", "@modelcontextprotocol/server-filesystem", "/data"]},
        "notion": {"url": "https://mcp.notion.com/mcp", "auth": "oauth"},
        "intel":  {"url": "https://intel.example/mcp", "headers": {"Authorization": "Bearer ${INTEL_KEY}"}}
    }}

Optional per-server keys: ``transport`` (http | sse, default http for urls), ``env``, ``cwd``, ``scope``
(OAuth scopes), ``approval`` (auto | ask | never; auto asks unless the tool says it is read-only),
``enabled`` (default true), ``description``, ``callback_port`` (OAuth, default 33418).
``${NAME}`` in headers and env is filled from the environment and the secrets store.

Each server runs in its own task holding the session open. Its tools are registered as
``mcp__<server>__<tool>``. Agents are granted single tools, or a whole server with ``mcp:<server>``.

OAuth: the SDK discovers the authorization server, registers Dixie as a client, and runs the code
flow with PKCE. Dixie shows the authorization URL; the redirect lands on http://localhost:<port>/callback,
which is caught automatically when that port reaches this machine (locally, or with ssh -L), and can
otherwise be pasted back from the browser's address bar. Tokens and client registrations are kept in
~/.config/dixie/mcp_auth/<server>.json (mode 600) and refreshed by the SDK.
"""
from __future__ import annotations

import asyncio
import json
import os
import re
import shlex
from collections.abc import Awaitable, Callable
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any
from urllib.parse import parse_qs, urlparse

from . import tools as toolkit

CONFIG_FILE = Path.home() / ".config" / "dixie" / "mcp.json"
AUTH_DIR = Path.home() / ".config" / "dixie" / "mcp_auth"
NAME_RE = re.compile(r"^[a-z][a-z0-9_]{0,30}$")


# ── configuration ─────────────────────────────────────────────────────────────

def load_config() -> dict[str, dict]:
    if not CONFIG_FILE.is_file():
        return {}
    data = json.loads(CONFIG_FILE.read_text() or "{}")
    return dict(data.get("mcpServers") or {})


def save_config(servers: dict[str, dict]) -> None:
    CONFIG_FILE.parent.mkdir(parents=True, exist_ok=True)
    tmp = CONFIG_FILE.with_suffix(".tmp")
    tmp.write_text(json.dumps({"mcpServers": servers}, indent=2) + "\n")
    os.chmod(tmp, 0o600)
    os.replace(tmp, CONFIG_FILE)


def expand(value: str) -> str:
    """${NAME} from the environment (which includes keys from the secrets store)."""
    return re.sub(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}", lambda m: os.environ.get(m.group(1), ""), value)


def describe_config(cfg: dict) -> str:
    if cfg.get("url"):
        return f"{cfg.get('transport', 'http')} {cfg['url']}" + (" (oauth)" if cfg.get("auth") == "oauth" else "")
    return "stdio " + " ".join([cfg.get("command", "?"), *map(str, cfg.get("args", []))])


# ── OAuth token storage ───────────────────────────────────────────────────────

class FileTokenStorage:
    """mcp.client.auth.TokenStorage backed by a 0600 JSON file per server."""

    def __init__(self, server: str) -> None:
        self.path = AUTH_DIR / f"{server}.json"

    def _read(self) -> dict:
        return json.loads(self.path.read_text()) if self.path.is_file() else {}

    def _write(self, data: dict) -> None:
        AUTH_DIR.mkdir(parents=True, exist_ok=True)
        os.chmod(AUTH_DIR, 0o700)
        tmp = self.path.with_suffix(".tmp")
        tmp.touch(mode=0o600, exist_ok=True)
        tmp.write_text(json.dumps(data))
        os.chmod(tmp, 0o600)
        os.replace(tmp, self.path)

    async def get_tokens(self):
        from mcp.shared.auth import OAuthToken
        raw = self._read().get("tokens")
        return OAuthToken.model_validate(raw) if raw else None

    async def set_tokens(self, tokens) -> None:
        data = self._read()
        data["tokens"] = tokens.model_dump(mode="json", exclude_none=True)
        self._write(data)

    async def get_client_info(self):
        from mcp.shared.auth import OAuthClientInformationFull
        raw = self._read().get("client_info")
        return OAuthClientInformationFull.model_validate(raw) if raw else None

    async def set_client_info(self, client_info) -> None:
        data = self._read()
        data["client_info"] = client_info.model_dump(mode="json", exclude_none=True)
        self._write(data)

    def clear(self) -> None:
        if self.path.exists():
            self.path.unlink()

    @property
    def has_tokens(self) -> bool:
        return bool(self._read().get("tokens"))


def parse_callback(url_or_query: str) -> tuple[str, str | None, str | None]:
    """The code, state and iss from a pasted redirect URL (or just its query string)."""
    text = url_or_query.strip()
    query = urlparse(text).query if "://" in text else text.lstrip("?")
    params = parse_qs(query)
    if "error" in params:
        raise ValueError(f"authorization failed: {params['error'][0]} {params.get('error_description', [''])[0]}")
    if "code" not in params:
        raise ValueError("no ?code= in that URL; paste the full address the browser was redirected to")
    return params["code"][0], params.get("state", [None])[0], params.get("iss", [None])[0]


# ── one server ────────────────────────────────────────────────────────────────

@dataclass
class ServerState:
    name: str
    config: dict
    status: str = "disconnected"       # disconnected | connecting | connected | login | error | disabled
    error: str = ""
    tools: list[Any] = field(default_factory=list)
    session: Any = None
    task: asyncio.Task | None = None
    stop: asyncio.Event = field(default_factory=asyncio.Event)
    auth_url: str | None = None
    callback: asyncio.Future | None = None
    server_info: str = ""

    @property
    def tool_names(self) -> list[str]:
        return [tool_name(self.name, t.name) for t in self.tools]


def tool_name(server: str, tool: str) -> str:
    return f"mcp__{server}__{re.sub(r'[^A-Za-z0-9_]', '_', tool)}"[:64]


def format_result(result) -> str:
    parts: list[str] = []
    for c in result.content or []:
        kind = getattr(c, "type", "")
        if kind == "text":
            parts.append(c.text)
        elif kind == "resource":
            res = c.resource
            parts.append(getattr(res, "text", None) or f"[resource {getattr(res, 'uri', '')}]")
        elif kind == "resource_link":
            parts.append(f"[link {getattr(c, 'name', '')}: {getattr(c, 'uri', '')}]")
        else:
            parts.append(f"[{kind} content omitted]")
    if result.structured_content and not parts:
        parts.append(json.dumps(result.structured_content, ensure_ascii=False, indent=1, default=str))
    text = "\n".join(parts) or "(empty result)"
    return ("Error from the MCP server: " if result.is_error else "") + text


class MCPManager:
    """Runs the configured MCP servers and exposes their tools to agents."""

    def __init__(self, on_change: Callable[[], Awaitable[None]] | None = None,
                 on_oauth: Callable[[ServerState], Awaitable[None]] | None = None) -> None:
        self.servers: dict[str, ServerState] = {}
        self.on_change = on_change
        self.on_oauth = on_oauth

    async def _changed(self) -> None:
        if self.on_change:
            try:
                await self.on_change()
            except Exception:
                pass

    # lifecycle
    async def start_all(self) -> None:
        for name, cfg in load_config().items():
            if name not in self.servers:
                self.servers[name] = ServerState(name, cfg)
            if cfg.get("enabled", True):
                self.connect(name)
            else:
                self.servers[name].status = "disabled"
        await self._changed()

    def connect(self, name: str) -> None:
        cfg = load_config().get(name)
        if cfg is None:
            raise KeyError(f"no MCP server '{name}' in {CONFIG_FILE}")
        state = self.servers.get(name)
        if state and state.task and not state.task.done():
            return
        state = ServerState(name, cfg)
        self.servers[name] = state
        state.task = asyncio.create_task(self._run(state), name=f"mcp:{name}")

    async def disconnect(self, name: str) -> None:
        state = self.servers.get(name)
        if not state:
            return
        state.stop.set()
        if state.task:
            try:
                await asyncio.wait_for(state.task, 10)
            except (asyncio.TimeoutError, Exception):
                state.task.cancel()
        self._unregister(state)
        state.status, state.session = "disconnected", None
        await self._changed()

    async def stop_all(self) -> None:
        for name in list(self.servers):
            await self.disconnect(name)

    async def reconnect(self, name: str) -> None:
        await self.disconnect(name)
        self.connect(name)

    def logout(self, name: str) -> None:
        FileTokenStorage(name).clear()

    # the session task
    async def _run(self, state: ServerState) -> None:
        from mcp import ClientSession

        state.status, state.error = "connecting", ""
        await self._changed()
        try:
            async with self._transport(state) as streams:
                read, write = streams[0], streams[1]
                async with ClientSession(read, write) as session:
                    init = await session.initialize()
                    info = getattr(init, "server_info", None) or getattr(init, "serverInfo", None)
                    state.server_info = f"{getattr(info, 'name', '')} {getattr(info, 'version', '')}".strip()
                    state.session = session
                    await self.refresh_tools(state)
                    state.status, state.auth_url = "connected", None
                    await self._changed()
                    await state.stop.wait()
        except asyncio.CancelledError:
            raise
        except BaseException as exc:  # noqa: BLE001 - anyio wraps failures in exception groups
            inner = exc
            while isinstance(inner, BaseExceptionGroup) and inner.exceptions:
                inner = inner.exceptions[0]
            state.status, state.error = "error", f"{type(inner).__name__}: {inner}"[:300]
        finally:
            self._unregister(state)
            state.session = None
            if state.status not in ("error",):
                state.status = "disconnected"
            await self._changed()

    def _transport(self, state: ServerState):
        cfg = state.config
        if cfg.get("url"):
            from mcp.client.streamable_http import create_mcp_http_client
            headers = {k: expand(str(v)) for k, v in (cfg.get("headers") or {}).items()}
            auth = self._oauth(state) if cfg.get("auth") == "oauth" else None
            if cfg.get("transport") == "sse":
                from mcp.client.sse import sse_client
                return sse_client(cfg["url"], headers=headers, auth=auth)
            from mcp.client.streamable_http import streamable_http_client
            client = create_mcp_http_client(headers=headers, auth=auth)
            return _owned_http(streamable_http_client(cfg["url"], http_client=client), client)
        from mcp.client.stdio import StdioServerParameters, stdio_client
        env = {**os.environ, **{k: expand(str(v)) for k, v in (cfg.get("env") or {}).items()}}
        params = StdioServerParameters(command=cfg["command"], args=[str(a) for a in cfg.get("args", [])], env=env,
                                       cwd=cfg.get("cwd"))
        AUTH_DIR.parent.mkdir(parents=True, exist_ok=True)
        errlog = open(AUTH_DIR.parent / f"mcp-{state.name}.log", "a")
        return stdio_client(params, errlog=errlog)

    def _oauth(self, state: ServerState):
        from mcp.client.auth import OAuthClientProvider
        from mcp.shared.auth import AuthorizationCodeResult, OAuthClientMetadata

        cfg = state.config
        port = int(cfg.get("callback_port", 33418))
        redirect = f"http://localhost:{port}/callback"

        async def redirect_handler(url: str) -> None:
            state.auth_url = url
            state.status = "login"
            state.callback = asyncio.get_running_loop().create_future()
            await self._changed()
            if self.on_oauth:
                await self.on_oauth(state)

        async def callback_handler() -> AuthorizationCodeResult:
            if state.callback is None:
                state.callback = asyncio.get_running_loop().create_future()
            server = await _start_callback_listener(port, state)
            try:
                code, st, iss = await state.callback
            finally:
                if server:
                    server.close()
            state.status = "connecting"
            await self._changed()
            return AuthorizationCodeResult(code=code, state=st, iss=iss)

        meta = OAuthClientMetadata(client_name="Dixie", redirect_uris=[redirect],
                                   grant_types=["authorization_code", "refresh_token"], response_types=["code"],
                                   token_endpoint_auth_method="none", scope=cfg.get("scope"))
        return OAuthClientProvider(server_url=cfg["url"], client_metadata=meta, storage=FileTokenStorage(state.name),
                                   redirect_handler=redirect_handler, callback_handler=callback_handler)

    def complete_login(self, name: str, pasted: str) -> None:
        """Finish an OAuth login with the URL the browser was redirected to."""
        state = self.servers.get(name)
        if not state or not state.callback or state.callback.done():
            raise ValueError(f"{name} is not waiting for a login")
        state.callback.set_result(parse_callback(pasted))

    # tools
    async def refresh_tools(self, state: ServerState) -> None:
        listed = await state.session.list_tools()
        state.tools = list(listed.tools)
        self._unregister(state)
        approval_mode = state.config.get("approval", "auto")
        for t in state.tools:
            name = tool_name(state.name, t.name)
            read_only = bool(getattr(t.annotations, "read_only_hint", False)) if t.annotations else False
            needs = {"ask": True, "never": False}.get(approval_mode, not read_only)
            toolkit.REGISTRY[name] = toolkit.Tool(
                name=name, description=f"[MCP {state.name}] {t.description or t.title or t.name}"[:1000],
                parameters=t.input_schema or {"type": "object", "properties": {}},
                handler=self._handler(state.name, t.name), approval=needs, source=f"mcp:{state.name}")

    def _handler(self, server: str, tool: str):
        async def call(ctx, **args) -> str:
            state = self.servers.get(server)
            if not state or state.session is None:
                raise toolkit.ToolError(f"MCP server '{server}' is not connected")
            result = await state.session.call_tool(tool, args)
            return toolkit.truncate(format_result(result))
        return call

    @staticmethod
    def _unregister(state: ServerState) -> None:
        for name in [n for n, t in toolkit.REGISTRY.items() if t.source == f"mcp:{state.name}"]:
            toolkit.REGISTRY.pop(name, None)


class _owned_http:
    """Async context manager that also closes the HTTP client the transport borrowed."""

    def __init__(self, cm, client) -> None:
        self.cm, self.client = cm, client

    async def __aenter__(self):
        return await self.cm.__aenter__()

    async def __aexit__(self, *exc):
        try:
            return await self.cm.__aexit__(*exc)
        finally:
            await self.client.aclose()


async def _start_callback_listener(port: int, state: ServerState):
    """Catch the OAuth redirect on localhost:<port>/callback; None if the port is busy (paste instead)."""

    async def handle(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        try:
            line = (await reader.readline()).decode("latin-1")
            target = line.split(" ")[1] if " " in line else ""
            ok = False
            if target.startswith("/callback") and state.callback and not state.callback.done():
                try:
                    state.callback.set_result(parse_callback(target.split("?", 1)[1] if "?" in target else ""))
                    ok = True
                except ValueError as exc:
                    state.callback.set_exception(exc)
            body = ("Dixie: login complete, you can close this tab." if ok else "Dixie: no authorization code.").encode()
            writer.write(b"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: "
                         + str(len(body)).encode() + b"\r\nConnection: close\r\n\r\n" + body)
            await writer.drain()
        finally:
            writer.close()

    try:
        return await asyncio.start_server(handle, "127.0.0.1", port)
    except OSError:
        return None


def add_server(name: str, spec: str, *, oauth: bool = False, headers: dict | None = None,
               transport: str | None = None) -> dict:
    """Add a server from a URL or a command line and save the config. Returns its config."""
    if not NAME_RE.match(name):
        raise ValueError("server names are lowercase letters, digits and _ (start with a letter)")
    servers = load_config()
    if spec.startswith(("http://", "https://")):
        cfg: dict[str, Any] = {"url": spec}
        if oauth:
            cfg["auth"] = "oauth"
        if headers:
            cfg["headers"] = headers
        if transport:
            cfg["transport"] = transport
    else:
        parts = shlex.split(spec)
        if not parts:
            raise ValueError("give a URL or a command")
        cfg = {"command": parts[0], "args": parts[1:]}
    servers[name] = cfg
    save_config(servers)
    return cfg


def remove_server(name: str) -> None:
    servers = load_config()
    servers.pop(name, None)
    save_config(servers)
    FileTokenStorage(name).clear()
