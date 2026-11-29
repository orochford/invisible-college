"""The Python tools as the Go server sees them: the worker (dixie/worker_api.py) serves these as JSON.

  tool_catalog()     every registered tool: name, group, description, default approval, source, parameters,
                     enabled and approval overrides, plus the grant presets (read_only, kb_write, ...)
  call_tool(...)     run one tool for the Go agent loop (internal/agent Bridge)
  agent_defaults()   the built-in agents (the profile's [[agents]] and the stock seeds) for the System pages
  mcp_servers()      the MCP servers in mcp.json: name, transport, approval and enabled only (never secrets)
"""
from __future__ import annotations

import logging
import sys
from pathlib import Path

log = logging.getLogger("dixie.tools")

TOOL_MODULES = ("graph_tools", "osint_tools", "analysis_tools", "news_tools", "collection_tools", "job_tools",
                "claims", "disputes", "dossier", "timelines")


def load_tool_modules() -> None:
    """Import every module that registers tools (tools.REGISTRY)."""
    for mod in TOOL_MODULES:
        try:
            __import__(f"dixie.{mod}")
        except Exception:
            log.exception("tool module %s failed to import; its tools are missing", mod)


def tool_visible(profile, name: str, t) -> bool:
    """Whether a research area has this tool: its feature module is on, and a plugin tool comes from one of the
    area's own plugin folders (another profile's plugins, loaded in the same worker, stay hidden)."""
    from .modules import has, tool_module
    if profile is None:
        return True
    if not has(profile, tool_module(name)):
        return False
    if (t.source or "").startswith("plugin:"):
        mod = sys.modules.get(getattr(t.handler, "__module__", ""))
        where = Path(getattr(mod, "__file__", "") or "").resolve().parent
        return any(where == Path(d).resolve() for d in getattr(profile, "plugin_dirs", None) or [])
    return True


def tool_catalog(overrides: dict | None = None, profile=None) -> dict:
    """The catalog; with a profile, only the tools and presets that research area has."""
    from . import tools as toolkit
    from .modules import has, preset_module
    load_tool_modules()
    ov = overrides if overrides is not None else toolkit.overrides()
    out = []
    for name, t in sorted(toolkit.REGISTRY.items()):
        if not tool_visible(profile, name, t):
            continue
        o = ov.get(name, {})
        out.append({"name": name, "group": toolkit.tool_group(name), "description": t.description,
                    "approval_default": bool(t.approval), "source": t.source or "built-in",
                    "parameters": t.parameters, "summary_keys": list(t.summary_keys),
                    "self_approves": bool(t.self_approves),
                    "enabled": o.get("enabled", True) is not False, "approval": o.get("approval")})
    names = {x["name"] for x in out}
    presets = {k: [n for n in v if profile is None or n in names] for k, v in toolkit.PRESETS.items()
               if profile is None or has(profile, preset_module(k))}
    res = {"tools": out, "presets": presets}
    if profile is not None:
        res["profile"] = profile.name           # the Go server checks it answered for the area it asked about
    return res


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


async def call_tool(repo, rag, workspace, body: dict, profile=None) -> dict:
    """Run one registered tool for the Go agent loop (tool bridge). The caller has already asked the user where
    the tool needs approval and says so in `approved`; tools that check approval themselves get that answer.

    body: {agent_id, name, args, approved, tools?, library_scope?, library_documents?, scope?, task_id?,
    default_model?, max_steps?, depth?, kind?, profile?}; `profile` (the research area) is resolved by the worker,
    which passes its Profile here: a tool the area doesn't have is refused."""
    from . import tools as toolkit
    load_tool_modules()
    name = str(body.get("name") or "")
    if name in toolkit.REGISTRY and not tool_visible(profile, name, toolkit.REGISTRY[name]):
        return {"ok": False, "output": f"Error: tool '{name}' is not available in this research area.", "args": {}}
    agent_id = body.get("agent_id")
    agents = await repo.list_agents()
    agent = next((a for a in agents if a.id == agent_id), None)
    if agent is None:
        return {"ok": False, "output": f"Error: no agent with id {agent_id}.", "args": {}}
    if body.get("tools") is not None:                # the loop's effective grants (e.g. read-only reader agent)
        import dataclasses
        agent = dataclasses.replace(agent, tools=[str(x) for x in body["tools"]])
    toolkit.use_overrides(await repo.get_tool_settings())    # this research area's, for this request only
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
