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

    return [Route("/api/tools", tools), Route("/api/agent-defaults", defaults), Route("/api/mcp-servers", servers)]
