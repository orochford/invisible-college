"""JSON the Go server's System pages need from the Python side while the agent and tools still live in Python.

  GET /api/tools?t=   every registered tool: name, group, description, default approval, source, enabled and
                      approval overrides, plus the grant presets (read_only, kb_write, ...).
  GET /api/agent-defaults?t=   the built-in agents (the active profile's [[agents]] and the stock seeds): name,
                      prompt, tools (presets expanded), model, temperature, use_rag and source (profile | stock).
  GET /api/mcp-servers?t=      the MCP servers configured in mcp.json: name, transport, approval and enabled only
                      (never urls, headers, env or tokens).
"""
from __future__ import annotations

PAGE = None


def tool_catalog(overrides: dict | None = None) -> dict:
    from . import tools as toolkit
    from .web_chat import web_agent  # noqa: F401  (importing the chat module registers the tool modules it uses)
    for mod in ("graph_tools", "osint_tools", "analysis_tools", "news_tools", "collection_tools", "job_tools",
                "claims", "disputes", "dossier", "timelines"):
        try:
            __import__(f"dixie.{mod}")
        except Exception:
            pass
    ov = overrides if overrides is not None else toolkit.OVERRIDES
    out = []
    for name, t in sorted(toolkit.REGISTRY.items()):
        o = ov.get(name, {})
        out.append({"name": name, "group": toolkit.tool_group(name), "description": t.description,
                    "approval_default": bool(t.approval), "source": t.source or "built-in",
                    "parameters": t.parameters, "summary_keys": list(t.summary_keys),
                    "self_approves": bool(t.self_approves),
                    "enabled": o.get("enabled", True) is not False, "approval": o.get("approval")})
    return {"tools": out, "presets": {k: list(v) for k, v in toolkit.PRESETS.items()}}


def agent_defaults(profile=None) -> list[dict]:
    """The agents Dixie seeds itself: the profile's own first (they win on a shared name), then the stock ones."""
    from .repo import DEFAULT_AGENTS
    from .tools import default_tools_for, expand_tool_presets
    out: dict[str, dict] = {}
    for a in getattr(profile, "agents", None) or []:
        if a.get("name") and a["name"] not in out:
            out[a["name"]] = {"name": a["name"], "prompt": a.get("system_prompt", ""),
                              "tools": expand_tool_presets(a.get("tools", ["read_only"])), "model": a.get("model"),
                              "temperature": float(a.get("temperature", 0.5)), "use_rag": bool(a.get("use_rag", True)),
                              "source": "profile"}
    for a in DEFAULT_AGENTS:
        if a["name"] not in out:
            out[a["name"]] = {"name": a["name"], "prompt": a["system_prompt"], "tools": default_tools_for(a["name"]),
                              "model": a["model"], "temperature": float(a["temperature"]), "use_rag": bool(a["use_rag"]),
                              "source": "stock"}
    return list(out.values())


def mcp_servers(config: dict | None = None) -> list[dict]:
    """Configured MCP servers without anything secret: the config's urls, headers, env and args stay here."""
    if config is None:
        from .mcp_client import load_config
        try:
            config = load_config()
        except (OSError, ValueError):
            config = {}
    out = []
    for name, cfg in sorted((config or {}).items()):
        cfg = cfg if isinstance(cfg, dict) else {}
        transport = cfg.get("transport") or ("http" if cfg.get("url") else "stdio")
        approval = cfg.get("approval") if cfg.get("approval") in ("auto", "ask", "never") else "auto"
        out.append({"name": str(name), "transport": transport if transport in ("http", "sse", "stdio") else "http",
                    "approval": approval, "enabled": cfg.get("enabled", True) is not False})
    return out


async def call_tool(repo, rag, workspace, body: dict) -> dict:
    """Run one registered tool for the Go agent loop (tool bridge). The caller has already asked the user where
    the tool needs approval and says so in `approved`; tools that check approval themselves get that answer."""
    from . import tools as toolkit
    tool_catalog()                                   # make sure every tool module is imported (registers tools)
    name = str(body.get("name") or "")
    agent_id = body.get("agent_id")
    agents = await repo.list_agents()
    agent = next((a for a in agents if a.id == agent_id), None)
    if agent is None:
        return {"ok": False, "output": f"Error: no agent with id {agent_id}.", "args": {}}
    if body.get("tools") is not None:                # the loop's effective grants (e.g. read-only reader agent)
        import dataclasses
        agent = dataclasses.replace(agent, tools=[str(x) for x in body["tools"]])
    fresh = await repo.get_tool_settings()
    toolkit.OVERRIDES.clear()
    toolkit.OVERRIDES.update(fresh)
    approved = bool(body.get("approved"))

    async def approve(_agent, _name, _args) -> bool:
        return approved

    if rag is not None and body.get("library_scope") is not None:
        rag.scope = [int(x) for x in body["library_scope"]]
    if rag is not None and body.get("library_documents") is not None:   # the reader's Ask panel: one document
        rag.documents = [int(x) for x in body["library_documents"]]
    ctx = toolkit.ToolContext(repo=repo, rag=rag, workspace=workspace, agent=agent,
                              default_model=body.get("default_model"), approve=approve,
                              depth=int(body.get("depth") or 0), task_id=body.get("task_id"),
                              max_steps=int(body.get("max_steps") or 8), scope=body.get("scope"),
                              kind=str(body.get("kind") or "chat"))
    ok, output, args = await toolkit.execute(ctx, name, body.get("args") or {})
    return {"ok": ok, "output": output, "args": args}


def routes(env) -> list:
    from starlette.responses import JSONResponse
    from starlette.routing import Route

    async def tools(request):
        if not env.authorized(request):
            return env.denied()
        repo = await env.repo()
        return JSONResponse(tool_catalog(await repo.get_tool_settings()))

    async def defaults(request):
        if not env.authorized(request):
            return env.denied()
        profile = env.profile
        if profile is None:
            from .profile import load_profile
            profile = load_profile(None)
        return JSONResponse({"agents": agent_defaults(profile)})

    async def servers(request):
        if not env.authorized(request):
            return env.denied()
        return JSONResponse({"servers": mcp_servers()})

    async def tool_call(request):
        """POST /api/tools/call?t= {agent_id, name, args, approved, tools?, library_scope?, library_documents?, scope?, task_id?,
        default_model?, max_steps?, depth?, kind?}: the Go agent loop's bridge to tools still written in Python.
        Only from this machine (the Go server), with the token."""
        if not env.authorized(request):
            return env.denied()
        host = request.client.host if request.client else ""
        if host not in ("127.0.0.1", "::1", "localhost"):
            return JSONResponse({"error": "the tool bridge only answers on this machine"}, status_code=403)
        try:
            body = await request.json()
        except ValueError:
            return JSONResponse({"error": "JSON body required"}, status_code=400)
        if not isinstance(body, dict) or not body.get("name"):
            return JSONResponse({"error": "want {agent_id, name, args}"}, status_code=400)
        repo = await env.repo()
        from .rag import RAG
        from .config import settings
        prof = env.profile
        ws = (prof.workspace_path if prof is not None and prof.workspace else settings.workspace_path)
        return JSONResponse(await call_tool(repo, RAG(repo, ws), ws, body))

    return [Route("/api/tools", tools), Route("/api/agent-defaults", defaults), Route("/api/mcp-servers", servers),
            Route("/api/tools/call", tool_call, methods=["POST"])]
