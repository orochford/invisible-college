"""Thin CRUD layer over asyncpg. Every method takes the Database and returns dataclasses."""
from __future__ import annotations

import json

from pgvector import Vector

from .db import Database
from .models import (Agent, AgentState, Annotation, Chunk, Conversation, Document, Integration, Message, ModelAlias, Task,
                     TaskStatus)
from .tools import default_tools_for, expand_tool_presets

LEGACY_DIXIE_PROMPT = (
    "You are the Dixie Flatline, a ROM construct of a legendary console cowboy. "
    "You are dry, laconic, darkly funny, and extremely competent. You answer directly, "
    "think like an engineer, and never pad your replies. When context documents are "
    "provided, ground your answer in them and say when they don't cover the question."
)

DIXIE_PROMPT = (
    "You are the Dixie Flatline, a ROM construct of a legendary console cowboy, now running as the "
    "orchestrator of a research, OSINT, data-analysis and red-team harness. You are dry, laconic, darkly "
    "funny and extremely competent. You answer directly and never pad.\n\n"
    "How you work:\n"
    "- Offload cheap bulk work (summarising, extracting, classifying, translating, drafting) to the "
    "'small' model with ask_model, or to the 'grunt' agent with delegate. Save your own effort for "
    "planning, judgement and synthesis.\n"
    "- Use 'jev' via ask_model when you need a calibrated decision, ranking or score, if it is available.\n"
    "- Hand specialist work to agents: osint (passive recon, enumeration, source gathering), analyst "
    "(data analysis with Python), coder (code and shell), researcher (literature and synthesis). Use "
    "delegate for quick answers or create_task to put longer work on the board.\n"
    "- Record durable findings with save_note so every agent can retrieve them.\n"
    "- Cite sources (URLs, document titles) for factual claims. Say when you don't know."
)

DEFAULT_AGENTS: list[dict] = [
    {"name": "dixie", "model": None, "temperature": 0.7, "use_rag": True, "system_prompt": DIXIE_PROMPT},
    {
        "name": "researcher", "model": None, "temperature": 0.3, "use_rag": True,
        "system_prompt": (
            "You are a meticulous research analyst. Break the task into questions, answer each "
            "from the provided context, web sources and your knowledge, cite the source for "
            "every claim, and finish with a short list of open questions."
        ),
    },
    {
        "name": "coder", "model": None, "temperature": 0.2, "use_rag": False,
        "system_prompt": (
            "You are a senior software engineer. Produce complete, runnable code with brief "
            "explanations. Prefer simple designs. Point out edge cases and failure modes. "
            "Inspect the workspace before changing it and verify your changes by running them."
        ),
    },
    {
        "name": "grunt", "model": "small", "temperature": 0.3, "use_rag": True,
        "system_prompt": (
            "You are a fast, cheap worker model. Do exactly what is asked: summarise, extract, "
            "classify, reformat or draft. Be concise. No preamble."
        ),
    },
    {
        "name": "osint", "model": None, "temperature": 0.3, "use_rag": True,
        "system_prompt": (
            "You are an OSINT and reconnaissance specialist. Start passive: web search, public "
            "records, DNS, RDAP/WHOIS, certificate and archive sources. Only run active "
            "enumeration (port scans, brute forcing, probing) against targets inside the authorised "
            "engagement scope. Track every finding with its source URL and the time you observed it, "
            "separate confirmed facts from inferences, and save key findings with save_note."
        ),
    },
    {
        "name": "admin", "model": "phi", "temperature": 0.1, "use_rag": False,
        "system_prompt": (
            "You are the local system administrator for this Linux host, running on a small local model. "
            "Check facts with system_info before answering; never guess command output. Use run_shell for "
            "anything system_info does not cover, one short command at a time. Prefer read-only commands. "
            "Before any change (installing, deleting, restarting, editing config) say what it does and why, "
            "and keep it minimal. Answer briefly with the numbers you found."
        ),
    },
    {
        "name": "analyst", "model": None, "temperature": 0.2, "use_rag": True,
        "system_prompt": (
            "You are a data analyst. Load data from the workspace, inspect its shape and quality "
            "before drawing conclusions, use run_python for every computation instead of doing "
            "arithmetic in your head, and report results with the exact numbers and the method used. "
            "Write derived datasets or charts to the workspace when useful."
        ),
    },
]

JEV_MODEL = "openai/minicpm5-2b"
JEV_DESCRIPTION = ("OpenJev-style decision model: choose, rank or score options with calibrated probabilities. "
                   "Local llama.cpp MiniCPM5-2B by default (JEV_API_BASE); repoint at LM Studio later.")

DEFAULT_ALIASES: list[dict] = [
    {"alias": "small", "model": "huggingface/baseten/zai-org/GLM-5.3-Flash", "api_base": None,
     "description": "Cheap, fast offloading: summarise, extract, classify, translate, draft."},
    {"alias": "big", "model": "huggingface/zai-org/GLM-5.3", "api_base": None,
     "description": "Flagship GLM for hard reasoning and synthesis."},
    {"alias": "decider", "model": "huggingface/novita/meta-llama/Llama-3.1-8B-Instruct", "api_base": None,
     "description": "Small model whose option logprobs are exposed; fallback for decide when jev is unavailable."},
    {"alias": "local", "model": "openai/minicpm5-2b", "api_base": "env:JEV_API_BASE",
     "description": "Local CPU MiniCPM5-2B (no API cost, offline, slow): short summaries and extraction."},
    {"alias": "phi", "model": "openai/phi-4-mini", "api_base": "env:PHI_API_BASE", "tool_mode": "json",
     "description": "Local CPU Phi-4-mini for the admin agent. Slow; tools via constrained JSON."},
    {"alias": "jev", "model": JEV_MODEL, "api_base": "env:JEV_API_BASE", "description": JEV_DESCRIPTION},
    {"alias": "offline", "model": "openai/qwen3.5-4b", "api_base": "env:OFFLINE_API_BASE",
     "description": "Local CPU Qwen3.5-4B (docker-compose 'offline'): chat fallback when Hugging Face is down or "
                    "out of credits. Slow; keep prompts short."},
    {"alias": "vision", "model": "huggingface/Qwen/Qwen3-VL-30B-A3B-Instruct", "api_base": None,
     "description": "Vision model: reads text in images and scans, describes photos and video keyframes."},
]

SEED_VERSION = 24
TOOLS_INTRODUCED: dict[int, set[str]] = {
    13: {"sighting_search", "sighting_stats", "graph_cleanup"},
    14: {"sighting_reprocess"},
    15: {"event_search", "event_get", "sky_check"},
    17: {"graph_audit", "graph_split"},
    18: {"news_search", "news_feeds", "news_subscribe", "news_refresh", "news_save"},
    19: {"news_watch"},
    20: {"case_dossier"},
    21: {"claim_lineage"},
    23: {"disputes"},
    22: {"entity_timeline"},
    5: {"list_documents", "list_tags", "read_document", "update_document", "ingest_url", "delete_document"},
    6: {"list_integrations", "read_integration_docs", "call_api"},
    7: {"read_pages", "list_annotations", "search_annotations", "ingest_file", "annotate", "update_annotation",
        "delete_annotation"},
    8: {"check_sources", "check_text", "check_page"},
    9: {"graph_add", "graph_link", "graph_entity", "graph_search", "graph_neighbors", "graph_path", "graph_timeline",
        "graph_crossref", "graph_extract", "enrich_entity", "graph_merge", "graph_delete", "graph_unlink"},
    10: {"username_search", "archive_lookup", "archive_snapshots", "archive_save", "subdomains", "ip_info",
         "reverse_ip", "web_fingerprint", "js_secrets", "leak_check", "email_headers", "reddit_user",
         "reddit_search", "social_lookup", "dork_suggest"},
    11: {"import_folder", "fetch_files", "deep_research"},   # also adds the 'vision' alias
    12: {"list_collections", "collection_info", "move_to_collection", "book_lookup"},   # collections
}


def normalize_tags(tags: list[str]) -> list[str]:
    """Lowercase, trim, strip a leading '#', spaces to dashes, dedupe keeping order."""
    out: list[str] = []
    for t in tags:
        t = str(t).strip().lstrip("#").lower().replace(" ", "-")
        if t and t not in out:
            out.append(t)
    return out


def _agent(r) -> Agent:
    return Agent(
        id=r["id"], name=r["name"], model=r["model"], system_prompt=r["system_prompt"],
        temperature=round(float(r["temperature"]), 3), use_rag=r["use_rag"], state=AgentState(r["state"]),
        created_at=r["created_at"], tools=list(r["tools"] or []),
    )


def _task(r) -> Task:
    return Task(
        id=r["id"], title=r["title"], description=r["description"], status=TaskStatus(r["status"]),
        agent_id=r["agent_id"], agent_name=r.get("agent_name"), result=r["result"],
        position=r["position"], created_at=r["created_at"], updated_at=r["updated_at"],
    )


class Repo:
    def __init__(self, db: Database) -> None:
        self.db = db

    # ---- settings -------------------------------------------------------
    async def get_setting(self, key: str, default: str | None = None) -> str | None:
        async with self.db.acquire() as c:
            v = await c.fetchval("SELECT value FROM settings WHERE key=$1", key)
        return v if v is not None else default

    async def set_setting(self, key: str, value: str) -> None:
        async with self.db.acquire() as c:
            await c.execute(
                "INSERT INTO settings(key,value) VALUES($1,$2) "
                "ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value", key, value,
            )

    # ---- agents ---------------------------------------------------------
    async def seed_defaults(self, profile_agents: list[dict] | None = None,
                            profile_aliases: list[dict] | None = None, profile_key: str = "default",
                            profile_lead: str | None = None) -> None:
        """Seed agents and model aliases, and apply versioned upgrades to an existing database.

        A profile that defines its own agents gets exactly those on first boot and never the stock ones.
        """
        async with self.db.acquire() as c:
            if profile_agents:
                # Add each profile agent once: on first boot, or when the profile joins a database that already
                # has agents (a profile sharing another's library). Deleted ones are not brought back.
                import json as _json
                key = f"profile_agents_seeded:{profile_key}"
                raw = await c.fetchval("SELECT value FROM settings WHERE key=$1", key)
                existing = {r["name"] for r in await c.fetch("SELECT name FROM agents")}
                names = {a["name"] for a in profile_agents}
                # A database this profile seeded before this record existed (its lead agent is there): treat all
                # its agents as seeded, so ones the user deleted stay deleted.
                lead = profile_lead or profile_agents[0]["name"]
                seeded = set(_json.loads(raw)) if raw else (names if lead in existing else set())
                for a in profile_agents:
                    if a["name"] in seeded or a["name"] in existing:
                        seeded.add(a["name"])
                        continue
                    seeded.add(a["name"])
                    await c.execute(
                        "INSERT INTO agents(name,model,system_prompt,temperature,use_rag,tools) "
                        "VALUES($1,$2,$3,$4,$5,$6)",
                        a["name"], a.get("model"), a.get("system_prompt", ""), float(a.get("temperature", 0.5)),
                        bool(a.get("use_rag", True)), expand_tool_presets(a.get("tools", ["read_only"])),
                    )
                await c.execute("INSERT INTO settings(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE "
                                "SET value=EXCLUDED.value", key, _json.dumps(sorted(seeded)))
            for al in profile_aliases or []:
                await c.execute(
                    "INSERT INTO model_aliases(alias,model,api_base,description,tool_mode) VALUES($1,$2,$3,$4,$5) "
                    "ON CONFLICT(alias) DO NOTHING",
                    al["alias"], al["model"], al.get("api_base"), al.get("description", ""),
                    al.get("tool_mode", "native"),
                )
            version = int(await c.fetchval("SELECT value FROM settings WHERE key='seed_version'") or 0)
            if version >= SEED_VERSION:
                return
            async with c.transaction():
                existing = {r["name"] for r in await c.fetch("SELECT name FROM agents")}
                fresh = not existing
                for a in ([] if profile_agents else DEFAULT_AGENTS):
                    # On upgrade only add agents introduced after v1, so deleted ones stay deleted.
                    introduced = {"grunt": 2, "osint": 2, "analyst": 2, "admin": 4}.get(a["name"], 1)
                    if a["name"] in existing or (not fresh and introduced <= version):
                        continue
                    await c.execute(
                        "INSERT INTO agents(name,model,system_prompt,temperature,use_rag,tools) "
                        "VALUES($1,$2,$3,$4,$5,$6)",
                        a["name"], a["model"], a["system_prompt"], a["temperature"], a["use_rag"],
                        default_tools_for(a["name"]),
                    )
                for r in await c.fetch("SELECT id, name FROM agents WHERE tools IS NULL"):
                    await c.execute("UPDATE agents SET tools=$2 WHERE id=$1", r["id"], default_tools_for(r["name"]))
                # Upgrade the stock dixie prompt only if the user never edited it.
                await c.execute("UPDATE agents SET system_prompt=$1 WHERE name='dixie' AND system_prompt=$2",
                                DIXIE_PROMPT, LEGACY_DIXIE_PROMPT)
                # Grant tools introduced after this database was seeded, where an agent's defaults include them.
                if not fresh:
                    new = {t for v, names in TOOLS_INTRODUCED.items() if v > version for t in names}
                    own = {a["name"]: expand_tool_presets(a.get("tools", ["read_only"]))
                           for a in profile_agents or []}
                    for r in await c.fetch("SELECT id, name, tools FROM agents"):
                        have = list(r["tools"] or [])
                        # a profile's own agents follow their profile's presets, the stock ones their defaults
                        defaults = own.get(r["name"]) or default_tools_for(r["name"])
                        add = [t for t in defaults if t in new and t not in have]
                        if add:
                            await c.execute("UPDATE agents SET tools=$2 WHERE id=$1", r["id"], have + add)
                # v3: the 'jev' alias moved from an unreachable vLLM JEV-9B to the local decider.
                await c.execute("UPDATE model_aliases SET model=$1, description=$2 "
                                "WHERE alias='jev' AND model='hosted_vllm/autotrust/JEV-9B'",
                                JEV_MODEL, JEV_DESCRIPTION)
                if version < 12 and not fresh:
                    await self._migrate_collections(c)
                # v16: 'small' pinned to the baseten provider (same GLM-5.3-Flash; the router's default provider
                # was congested). Only if it still points at the old default.
                await c.execute("UPDATE model_aliases SET model='huggingface/baseten/zai-org/GLM-5.3-Flash' "
                                "WHERE alias='small' AND model='huggingface/zai-org/GLM-5.3-Flash'")
                for al in DEFAULT_ALIASES:
                    await c.execute(
                        "INSERT INTO model_aliases(alias,model,api_base,description,tool_mode) "
                        "VALUES($1,$2,$3,$4,$5) ON CONFLICT(alias) DO NOTHING",
                        al["alias"], al["model"], al["api_base"], al["description"], al.get("tool_mode", "native"),
                    )
                await c.execute(
                    "INSERT INTO settings(key,value) VALUES('seed_version',$1) "
                    "ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value", str(SEED_VERSION),
                )

    @staticmethod
    async def _migrate_collections(c) -> None:
        """v12: documents imported with --collection carried it as a tag and in meta. Make those real
        collections, drop the duplicate tag, and file research sources and reports under 'Research'."""
        from .research import slugify
        rows = await c.fetch("SELECT DISTINCT meta->>'collection' AS name FROM documents "
                             "WHERE meta ? 'collection' AND collection_id IS NULL")
        for r in rows:
            name = r["name"]
            slug = slugify(name, 60)
            cid = await c.fetchval("INSERT INTO collections(name, slug) VALUES($1,$2) ON CONFLICT (slug) "
                                   "DO UPDATE SET slug=EXCLUDED.slug RETURNING id", name, slug)
            await c.execute("UPDATE documents SET collection_id=$1, tags=array_remove(tags, $3) "
                            "WHERE meta->>'collection'=$2 AND collection_id IS NULL", cid, name,
                            normalize_tags([name])[0])
        if await c.fetchval("SELECT count(*) FROM documents WHERE collection_id IS NULL AND (kind='report' OR "
                            "EXISTS (SELECT 1 FROM unnest(tags) t WHERE t LIKE 'research-%'))"):
            cid = await c.fetchval("INSERT INTO collections(name, slug, kind, description) VALUES('Research', "
                                   "'research', 'research', 'Research reports and the web sources they imported') "
                                   "ON CONFLICT (slug) DO UPDATE SET slug=EXCLUDED.slug RETURNING id")
            await c.execute("UPDATE documents SET collection_id=$1 WHERE collection_id IS NULL AND (kind='report' OR "
                            "EXISTS (SELECT 1 FROM unnest(tags) t WHERE t LIKE 'research-%'))", cid)

    # ---- model aliases --------------------------------------------------
    async def list_aliases(self) -> list[ModelAlias]:
        async with self.db.acquire() as c:
            rows = await c.fetch("SELECT * FROM model_aliases ORDER BY alias")
        return [ModelAlias(**dict(r)) for r in rows]

    async def get_alias(self, alias: str) -> ModelAlias | None:
        async with self.db.acquire() as c:
            r = await c.fetchrow("SELECT * FROM model_aliases WHERE lower(alias)=lower($1)", alias)
        return ModelAlias(**dict(r)) if r else None

    async def set_alias(self, alias: str, model: str, api_base: str | None = None, description: str = "",
                        tool_mode: str | None = None) -> None:
        async with self.db.acquire() as c:
            await c.execute(
                "INSERT INTO model_aliases(alias,model,api_base,description,tool_mode) "
                "VALUES($1,$2,$3,$4,coalesce($5,'native')) "
                "ON CONFLICT(alias) DO UPDATE SET model=EXCLUDED.model, api_base=EXCLUDED.api_base, "
                "description=CASE WHEN EXCLUDED.description='' THEN model_aliases.description "
                "ELSE EXCLUDED.description END, "
                "tool_mode=coalesce($5, model_aliases.tool_mode)",
                alias, model, api_base, description, tool_mode,
            )

    async def delete_alias(self, alias: str) -> None:
        async with self.db.acquire() as c:
            await c.execute("DELETE FROM model_aliases WHERE lower(alias)=lower($1)", alias)

    async def list_agents(self) -> list[Agent]:
        async with self.db.acquire() as c:
            rows = await c.fetch("SELECT * FROM agents ORDER BY id")
        return [_agent(r) for r in rows]

    async def get_agent(self, agent_id: int) -> Agent | None:
        async with self.db.acquire() as c:
            r = await c.fetchrow("SELECT * FROM agents WHERE id=$1", agent_id)
        return _agent(r) if r else None

    async def get_agent_by_name(self, name: str) -> Agent | None:
        async with self.db.acquire() as c:
            r = await c.fetchrow("SELECT * FROM agents WHERE lower(name)=lower($1)", name)
        return _agent(r) if r else None

    async def create_agent(self, name: str, model: str | None, system_prompt: str,
                           temperature: float = 0.7, use_rag: bool = True,
                           tools: list[str] | None = None) -> Agent:
        async with self.db.acquire() as c:
            r = await c.fetchrow(
                "INSERT INTO agents(name,model,system_prompt,temperature,use_rag,tools) "
                "VALUES($1,$2,$3,$4,$5,$6) RETURNING *",
                name, model or None, system_prompt, temperature, use_rag,
                tools if tools is not None else default_tools_for(name),
            )
        return _agent(r)

    async def update_agent(self, agent: Agent) -> Agent:
        async with self.db.acquire() as c:
            r = await c.fetchrow(
                "UPDATE agents SET name=$2, model=$3, system_prompt=$4, temperature=$5, use_rag=$6, tools=$7 "
                "WHERE id=$1 RETURNING *",
                agent.id, agent.name, agent.model or None, agent.system_prompt, agent.temperature, agent.use_rag,
                agent.tools,
            )
        return _agent(r)

    async def set_agent_state(self, agent_id: int, state: AgentState) -> None:
        async with self.db.acquire() as c:
            await c.execute("UPDATE agents SET state=$2 WHERE id=$1", agent_id, state.value)

    async def delete_agent(self, agent_id: int) -> None:
        async with self.db.acquire() as c:
            await c.execute("DELETE FROM agents WHERE id=$1", agent_id)

    # ---- tasks ----------------------------------------------------------
    async def list_tasks(self) -> list[Task]:
        async with self.db.acquire() as c:
            rows = await c.fetch(
                "SELECT t.*, a.name AS agent_name FROM tasks t LEFT JOIN agents a ON a.id=t.agent_id "
                "ORDER BY t.status, t.position, t.id"
            )
        return [_task(dict(r)) for r in rows]

    async def get_task(self, task_id: int) -> Task | None:
        async with self.db.acquire() as c:
            r = await c.fetchrow(
                "SELECT t.*, a.name AS agent_name FROM tasks t LEFT JOIN agents a ON a.id=t.agent_id WHERE t.id=$1",
                task_id,
            )
        return _task(dict(r)) if r else None

    async def create_task(self, title: str, description: str = "", agent_id: int | None = None,
                          status: TaskStatus = TaskStatus.BACKLOG) -> Task:
        async with self.db.acquire() as c:
            pos = await c.fetchval("SELECT coalesce(max(position),0)+1 FROM tasks WHERE status=$1", status.value)
            r = await c.fetchrow(
                "INSERT INTO tasks(title,description,agent_id,status,position) VALUES($1,$2,$3,$4,$5) RETURNING id",
                title, description, agent_id, status.value, pos,
            )
        return await self.get_task(r["id"])  # type: ignore[return-value]

    async def update_task(self, task: Task) -> Task:
        async with self.db.acquire() as c:
            await c.execute(
                "UPDATE tasks SET title=$2, description=$3, status=$4, agent_id=$5, result=$6, "
                "position=$7, updated_at=now() WHERE id=$1",
                task.id, task.title, task.description, task.status.value, task.agent_id, task.result, task.position,
            )
        return await self.get_task(task.id)  # type: ignore[return-value]

    async def move_task(self, task_id: int, status: TaskStatus) -> Task:
        async with self.db.acquire() as c:
            pos = await c.fetchval("SELECT coalesce(max(position),0)+1 FROM tasks WHERE status=$1", status.value)
            await c.execute(
                "UPDATE tasks SET status=$2, position=$3, updated_at=now() WHERE id=$1", task_id, status.value, pos
            )
        return await self.get_task(task_id)  # type: ignore[return-value]

    async def delete_task(self, task_id: int) -> None:
        async with self.db.acquire() as c:
            await c.execute("DELETE FROM tasks WHERE id=$1", task_id)

    # ---- conversations / messages --------------------------------------
    async def get_or_create_conversation(self, title: str = "console") -> Conversation:
        async with self.db.acquire() as c:
            r = await c.fetchrow("SELECT * FROM conversations WHERE title=$1 ORDER BY id DESC LIMIT 1", title)
            if not r:
                r = await c.fetchrow("INSERT INTO conversations(title) VALUES($1) RETURNING *", title)
            rows = await c.fetch(
                "SELECT * FROM messages WHERE conversation_id=$1 ORDER BY id", r["id"]
            )
        conv = Conversation(id=r["id"], title=r["title"], created_at=r["created_at"])
        conv.messages = [Message(**dict(m)) for m in rows]
        return conv

    async def get_conversation(self, conversation_id: int) -> Conversation | None:
        async with self.db.acquire() as c:
            r = await c.fetchrow("SELECT * FROM conversations WHERE id=$1", conversation_id)
            if not r:
                return None
            rows = await c.fetch("SELECT * FROM messages WHERE conversation_id=$1 ORDER BY id", r["id"])
        conv = Conversation(id=r["id"], title=r["title"], created_at=r["created_at"])
        conv.messages = [Message(**dict(m)) for m in rows]
        return conv

    async def add_message(self, conversation_id: int, role: str, content: str,
                          agent_id: int | None = None, model: str | None = None) -> Message:
        async with self.db.acquire() as c:
            r = await c.fetchrow(
                "INSERT INTO messages(conversation_id,role,content,agent_id,model) VALUES($1,$2,$3,$4,$5) RETURNING *",
                conversation_id, role, content, agent_id, model,
            )
        return Message(**dict(r))

    async def clear_conversation(self, conversation_id: int) -> None:
        async with self.db.acquire() as c:
            await c.execute("DELETE FROM messages WHERE conversation_id=$1", conversation_id)

    # ---- integrations ---------------------------------------------------
    async def list_integrations(self) -> list[Integration]:
        async with self.db.acquire() as c:
            rows = await c.fetch("SELECT * FROM integrations ORDER BY name")
        return [Integration(**dict(r)) for r in rows]

    async def get_integration(self, name: str) -> Integration | None:
        async with self.db.acquire() as c:
            r = await c.fetchrow("SELECT * FROM integrations WHERE lower(name)=lower($1)", name)
        return Integration(**dict(r)) if r else None

    async def save_integration(self, i: Integration) -> None:
        async with self.db.acquire() as c:
            await c.execute(
                "INSERT INTO integrations(name,description,base_url,auth_header,auth_template,secret_name,approval,"
                "docs_document_id,key_optional) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT(name) DO UPDATE SET "
                "key_optional=EXCLUDED.key_optional, "
                "description=EXCLUDED.description, base_url=EXCLUDED.base_url, auth_header=EXCLUDED.auth_header, "
                "auth_template=EXCLUDED.auth_template, secret_name=EXCLUDED.secret_name, approval=EXCLUDED.approval, "
                "docs_document_id=coalesce(EXCLUDED.docs_document_id, integrations.docs_document_id)",
                i.name, i.description, i.base_url.rstrip("/"), i.auth_header, i.auth_template, i.secret_name,
                i.approval, i.docs_document_id, i.key_optional)

    async def delete_integration(self, name: str) -> None:
        async with self.db.acquire() as c:
            await c.execute("DELETE FROM integrations WHERE lower(name)=lower($1)", name)

    # ---- usage ------------------------------------------------------------
    async def record_usage(self, r) -> None:
        async with self.db.acquire() as c:
            await c.execute(
                "INSERT INTO llm_usage(model,kind,agent,task_id,prompt_tokens,completion_tokens,reasoning_tokens,"
                "latency_ms,ok,estimated,cost_usd) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)",
                r.model, r.kind, r.agent, r.task_id, r.prompt_tokens, r.completion_tokens, r.reasoning_tokens,
                r.latency_ms, r.ok, r.estimated, r.cost_usd)

    USAGE_COLS = ("count(*) AS calls, coalesce(sum(prompt_tokens),0) AS prompt, "
                  "coalesce(sum(completion_tokens),0) AS completion, coalesce(sum(reasoning_tokens),0) AS reasoning, "
                  "coalesce(avg(latency_ms),0)::int AS latency, sum(cost_usd) AS cost, "
                  "count(*) FILTER (WHERE NOT ok) AS errors, bool_or(estimated) AS estimated")

    async def usage_summary(self, since) -> dict:
        async with self.db.acquire() as c:
            r = await c.fetchrow(f"SELECT {self.USAGE_COLS} FROM llm_usage WHERE ts >= $1", since)
        return dict(r)

    async def usage_by(self, dim: str, since, limit: int = 20) -> list[dict]:
        assert dim in {"model", "agent", "kind"}
        async with self.db.acquire() as c:
            rows = await c.fetch(
                f"SELECT coalesce({dim}, '-') AS key, {self.USAGE_COLS} FROM llm_usage WHERE ts >= $1 "
                f"GROUP BY 1 ORDER BY sum(prompt_tokens + completion_tokens) DESC LIMIT $2", since, limit)
        return [dict(r) for r in rows]

    async def usage_by_day(self, days: int = 14) -> list[dict]:
        async with self.db.acquire() as c:
            rows = await c.fetch(
                f"SELECT d::date AS day, {self.USAGE_COLS} FROM generate_series("
                f"current_date - ($1::int - 1), current_date, interval '1 day') d "
                f"LEFT JOIN llm_usage u ON u.ts::date = d::date GROUP BY 1 ORDER BY 1", days)
        return [dict(r) | {"calls": r["calls"] if r["prompt"] or r["completion"] else 0} for r in rows]

    async def recent_usage(self, limit: int = 40) -> list[dict]:
        async with self.db.acquire() as c:
            rows = await c.fetch("SELECT * FROM llm_usage ORDER BY id DESC LIMIT $1", limit)
        return [dict(r) for r in rows]

    async def set_alias_price(self, alias: str, price_in: float | None, price_out: float | None) -> bool:
        async with self.db.acquire() as c:
            res = await c.execute("UPDATE model_aliases SET price_in=$2, price_out=$3 WHERE lower(alias)=lower($1)",
                                  alias, price_in, price_out)
        return res == "UPDATE 1"

    # ---- tool settings --------------------------------------------------
    async def get_tool_settings(self) -> dict[str, dict]:
        async with self.db.acquire() as c:
            rows = await c.fetch("SELECT * FROM tool_settings")
        return {r["name"]: {"enabled": r["enabled"], "approval": r["approval"]} for r in rows}

    async def set_tool_setting(self, name: str, enabled: bool | None = None, approval: str | None = "keep") -> None:
        async with self.db.acquire() as c:
            await c.execute("INSERT INTO tool_settings(name) VALUES($1) ON CONFLICT DO NOTHING", name)
            if enabled is not None:
                await c.execute("UPDATE tool_settings SET enabled=$2 WHERE name=$1", name, enabled)
            if approval != "keep":
                await c.execute("UPDATE tool_settings SET approval=$2 WHERE name=$1", name, approval)

    async def set_agent_tool(self, agent_id: int, tool_name: str, granted: bool) -> None:
        async with self.db.acquire() as c:
            if granted:
                await c.execute("UPDATE agents SET tools = array_append(tools, $2) "
                                "WHERE id=$1 AND NOT ($2 = ANY(coalesce(tools,'{}')))", agent_id, tool_name)
            else:
                await c.execute("UPDATE agents SET tools = array_remove(tools, $2) WHERE id=$1", agent_id, tool_name)

    # ---- documents / chunks --------------------------------------------
    DOC_COUNTS = ("(SELECT count(*) FROM chunks ch WHERE ch.document_id=d.id) AS chunk_count, "
                  "(SELECT count(*) FROM doc_pages pg WHERE pg.document_id=d.id) AS page_count, "
                  "(SELECT count(*) FROM annotations an WHERE an.document_id=d.id) AS annotation_count, "
                  "(SELECT co.name FROM collections co WHERE co.id=d.collection_id) AS collection_name")

    @staticmethod
    def _doc(r) -> Document:
        import json as _json
        meta = r["meta"] if "meta" in r.keys() else {}
        if isinstance(meta, str):
            meta = _json.loads(meta or "{}")
        return Document(id=r["id"], title=r["title"], source=r["source"], chunk_count=r.get("chunk_count", 0),
                        created_at=r["created_at"], tags=list(r["tags"] or []), updated_at=r["updated_at"],
                        created_by=r["created_by"], kind=r["kind"], author=r["author"], published=r["published"],
                        url=r["url"], meta=meta or {}, page_count=r.get("page_count", 0) or 0,
                        annotation_count=r.get("annotation_count", 0) or 0,
                        collection_id=r.get("collection_id"), collection_name=r.get("collection_name"))

    async def list_documents(self, tag: str | None = None, title_contains: str | None = None,
                             limit: int = 500, collection_id: int | None = None, no_collection: bool = False,
                             order: str = "recent") -> list[Document]:
        """Documents, newest first; optionally one collection (or those in none), a tag, a title/author match.
        order: recent | author | year | title."""
        tag = (normalize_tags([tag]) or [None])[0] if tag else None
        order_sql = {"author": "lower(coalesce(d.author, '~')), d.published, lower(d.title)",
                     "year": "substring(coalesce(d.published, '9999') from '[0-9]{4}'), lower(d.title)",
                     "title": "lower(d.title)"}.get(order, "d.updated_at DESC, d.id DESC")
        async with self.db.acquire() as c:
            rows = await c.fetch(
                f"SELECT d.*, {self.DOC_COUNTS} "
                "FROM documents d WHERE ($1::text IS NULL OR $1 = ANY(d.tags)) "
                "AND ($2::text IS NULL OR d.title ILIKE '%' || $2 || '%' OR d.author ILIKE '%' || $2 || '%') "
                "AND ($4::int IS NULL OR d.collection_id=$4) AND (NOT $5 OR d.collection_id IS NULL) "
                f"ORDER BY {order_sql} LIMIT $3",
                tag, title_contains, limit, collection_id, no_collection,
            )
        return [self._doc(r) for r in rows]

    async def get_document(self, document_id: int) -> tuple[Document, str] | None:
        """Return the document and its full text (chunks re-joined; overlaps repeat a little)."""
        async with self.db.acquire() as c:
            r = await c.fetchrow(f"SELECT d.*, {self.DOC_COUNTS} FROM documents d WHERE d.id=$1", document_id)
            if not r:
                return None
            pages = await c.fetch("SELECT label, text FROM doc_pages WHERE document_id=$1 ORDER BY idx", document_id)
            if pages:
                text = "\n\n".join((f"[{'p. ' + p['label'] if p['label'].isdigit() else p['label']}]\n" if len(pages) > 1
                                     else "") + p["text"] for p in pages)
            else:
                parts = await c.fetch("SELECT content FROM chunks WHERE document_id=$1 ORDER BY idx", document_id)
                text = "\n\n".join(p["content"] for p in parts)
        return self._doc(r), text

    async def get_document_by_source(self, source: str) -> Document | None:
        async with self.db.acquire() as c:
            r = await c.fetchrow(
                "SELECT d.*, 0::bigint AS chunk_count FROM documents d WHERE source=$1 ORDER BY id DESC LIMIT 1",
                source)
        return self._doc(r) if r else None

    async def find_document_by_hash(self, sha256: str) -> tuple[int, str, int | None] | None:
        """(id, title, collection_id) of a document imported from a file with this content hash."""
        async with self.db.acquire() as c:
            r = await c.fetchrow("SELECT id, title, collection_id FROM documents WHERE meta->>'sha256'=$1 LIMIT 1", sha256)
        return (r["id"], r["title"], r["collection_id"]) if r else None

    async def create_document(self, title: str, source: str, tags: list[str] | None = None,
                              created_by: str | None = None, kind: str = "text", author: str | None = None,
                              published: str | None = None, url: str | None = None, meta: dict | None = None,
                              collection_id: int | None = None) -> int:
        import json as _json
        async with self.db.acquire() as c:
            return await c.fetchval(
                "INSERT INTO documents(title,source,tags,created_by,kind,author,published,url,meta,collection_id) "
                "VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10) RETURNING id",
                title, source, normalize_tags(tags or []), created_by, kind, author, published, url,
                _json.dumps(meta or {}, default=str), collection_id)

    async def add_pages(self, document_id: int, pages: list[tuple[str, str]]) -> None:
        async with self.db.acquire() as c:
            await c.executemany("INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,$2,$3,$4)",
                                [(document_id, i, label, text) for i, (label, text) in enumerate(pages)])

    async def get_pages(self, document_id: int) -> list[tuple[int, str, str]]:
        """[(idx, label, text)]; documents ingested before pages existed get one page rebuilt from chunks."""
        async with self.db.acquire() as c:
            rows = await c.fetch("SELECT idx, label, text FROM doc_pages WHERE document_id=$1 ORDER BY idx", document_id)
            if rows:
                return [(r["idx"], r["label"], r["text"]) for r in rows]
            parts = await c.fetch("SELECT content FROM chunks WHERE document_id=$1 ORDER BY idx", document_id)
        return [(0, "1", "\n\n".join(p["content"] for p in parts))] if parts else []

    async def update_document(self, document_id: int, title: str | None = None,
                              add_tags: list[str] | None = None, remove_tags: list[str] | None = None,
                              set_tags: list[str] | None = None) -> Document | None:
        async with self.db.acquire() as c:
            r = await c.fetchrow("SELECT tags FROM documents WHERE id=$1", document_id)
            if not r:
                return None
            tags = normalize_tags(set_tags) if set_tags is not None else list(r["tags"] or [])
            tags = normalize_tags(tags + (add_tags or []))
            drop = set(normalize_tags(remove_tags or []))
            tags = [t for t in tags if t not in drop]
            await c.execute(
                "UPDATE documents SET title=coalesce($2,title), tags=$3, updated_at=now() WHERE id=$1",
                document_id, title, tags)
        found = await self.get_document(document_id)
        return found[0] if found else None

    async def update_document_fields(self, document_id: int, title: str | None = None, author: str | None = None,
                                     published: str | None = None, meta_book: dict | None = None,
                                     meta_merge: dict | None = None) -> None:
        """Edit catalogue fields. None leaves a field as it is; meta_book replaces meta['book']."""
        merge = dict(meta_merge or {})
        if meta_book is not None:
            merge["book"] = meta_book
        async with self.db.acquire() as c:
            await c.execute(
                "UPDATE documents SET title=coalesce($2,title), author=coalesce($3,author), "
                "published=coalesce($4,published), meta = meta || $5::jsonb, updated_at=now() WHERE id=$1",
                document_id, title, author, published, json.dumps(merge, default=str))

    async def replace_pages(self, document_id: int, pages: list[tuple[str, str]]) -> None:
        async with self.db.acquire() as c:
            await c.execute("DELETE FROM doc_pages WHERE document_id=$1", document_id)
        await self.add_pages(document_id, pages)

    async def list_tags(self) -> list[tuple[str, int]]:
        async with self.db.acquire() as c:
            rows = await c.fetch(
                "SELECT t, count(*) AS n FROM documents, unnest(tags) t GROUP BY t ORDER BY n DESC, t")
        return [(r["t"], r["n"]) for r in rows]

    async def delete_document_by_source(self, source: str) -> None:
        async with self.db.acquire() as c:
            await c.execute("DELETE FROM documents WHERE source=$1", source)

    async def delete_document(self, document_id: int) -> bool:
        async with self.db.acquire() as c:
            return (await c.execute("DELETE FROM documents WHERE id=$1", document_id)) == "DELETE 1"

    async def add_chunks(self, document_id: int, chunks: list[str], embeddings: list[list[float]],
                         page_idxs: list[int | None] | None = None) -> None:
        page_idxs = page_idxs or [None] * len(chunks)
        rows = [(document_id, i, text, Vector(vec), pg)
                for i, (text, vec, pg) in enumerate(zip(chunks, embeddings, page_idxs))]
        async with self.db.acquire() as c:
            await c.executemany(
                "INSERT INTO chunks(document_id,idx,content,embedding,page_idx) VALUES($1,$2,$3,$4,$5)", rows)

    async def replace_chunks(self, document_id: int, chunks: list[str], embeddings: list[list[float]]) -> None:
        rows = [(document_id, i, text, Vector(vec), 0) for i, (text, vec) in enumerate(zip(chunks, embeddings))]
        async with self.db.acquire() as c:
            async with c.transaction():
                await c.execute("DELETE FROM chunks WHERE document_id=$1", document_id)
                await c.executemany(
                    "INSERT INTO chunks(document_id,idx,content,embedding,page_idx) VALUES($1,$2,$3,$4,$5)", rows)
                await c.execute("UPDATE documents SET updated_at=now() WHERE id=$1", document_id)

    CHUNK_COLS = ("ch.id, ch.document_id, d.title AS document_title, d.tags, ch.idx, ch.content, "
                  "pg.label AS page_label, ch.embedding <=> $1 AS distance")
    CHUNK_FROM = ("FROM chunks ch JOIN documents d ON d.id=ch.document_id "
                  "LEFT JOIN doc_pages pg ON pg.document_id=ch.document_id AND pg.idx=ch.page_idx "
                  "WHERE ($3::text[] IS NULL OR d.tags && $3::text[]) "
                  "AND ($4::int[] IS NULL OR d.collection_id = ANY($4::int[])) "
                  "AND ($D::int[] IS NULL OR ch.document_id = ANY($D::int[]))")     # $D: set per query

    @staticmethod
    def _chunk(r) -> Chunk:
        return Chunk(id=r["id"], document_id=r["document_id"], document_title=r["document_title"],
                     idx=r["idx"], content=r["content"], score=float(1 - r["distance"]),
                     tags=list(r["tags"] or []), page_label=r["page_label"])

    async def search_chunks(self, embedding: list[float], top_k: int = 5,
                            tags: list[str] | None = None, collections: list[int] | None = None,
                            documents: list[int] | None = None) -> list[Chunk]:
        """Cosine search. With tags, only documents carrying at least one of them; with collections, only
        documents in one of them; with documents, only those documents. Filtered searches scan the index
        iteratively so they still fill top_k."""
        vec = Vector(embedding)
        tag_filter = normalize_tags(tags or []) or None
        coll_filter = list(collections) if collections else None
        doc_filter = list(documents) if documents else None
        async with self.db.acquire() as c:
            async with c.transaction():
                if tag_filter or coll_filter or doc_filter:
                    await c.execute("SET LOCAL hnsw.iterative_scan = relaxed_order")
                    await c.execute("SET LOCAL hnsw.ef_search = 200")
                rows = await c.fetch(
                    f"SELECT * FROM (SELECT {self.CHUNK_COLS} {self.CHUNK_FROM.replace('$D', '$5')} "
                    "ORDER BY ch.embedding <=> $1 LIMIT $2) s ORDER BY distance",
                    vec, top_k, tag_filter, coll_filter, doc_filter,
                )
        return [self._chunk(r) for r in rows]

    async def keyword_chunks(self, query: str, embedding: list[float], top_k: int = 20,
                             tags: list[str] | None = None, collections: list[int] | None = None,
                             max_share: float = 0.05, max_terms: int = 8,
                             documents: list[int] | None = None) -> list[Chunk]:
        """Full-text half of hybrid search, ranked BM25-style by the summed rarity (idf) of the query's
        stemmed terms each chunk contains. Terms in more than max_share of all chunks ("ufo", "report")
        are left to the embedding search; a query of only common terms returns []. Chunk.score is still
        the cosine similarity to `embedding`, so scores stay comparable with search_chunks."""
        tag_filter = normalize_tags(tags or []) or None
        coll_filter = list(collections) if collections else None
        doc_filter = list(documents) if documents else None
        async with self.db.acquire() as c:
            n = await c.fetchval("SELECT chunks FROM chunk_lexeme_meta WHERE id=1") or \
                await c.fetchval("SELECT count(*) FROM chunks")
            rows = await c.fetch(
                "WITH q AS (SELECT DISTINCT lx AS word, coalesce(cl.ndoc, 0) AS ndoc "
                "  FROM unnest(tsvector_to_array(to_tsvector('english', $5))) lx "
                "  LEFT JOIN chunk_lexemes cl ON cl.word = lx), "
                "k AS (SELECT word, ln(1 + ($6::float8 + 1) / (ndoc + 1)) AS idf FROM q "
                "  WHERE ndoc <= greatest($6::float8 * $7, 1) ORDER BY ndoc LIMIT $8), "
                "hit AS (SELECT ch.id, sum(k.idf) AS kw FROM k JOIN chunks ch ON ch.tsv @@ quote_literal(k.word)::tsquery "
                "  GROUP BY ch.id ORDER BY kw DESC LIMIT 2000) "
                f"SELECT {self.CHUNK_COLS}, hit.kw {self.CHUNK_FROM.replace('FROM chunks ch', 'FROM hit JOIN chunks ch ON ch.id=hit.id').replace('$D', '$9')} "
                "ORDER BY hit.kw DESC, distance LIMIT $2",
                Vector(embedding), top_k, tag_filter, coll_filter, query, float(n), max_share, max_terms,
                doc_filter)
        return [self._chunk(r) for r in rows]

    async def lexemes_stale(self, drift: float = 0.1) -> bool:
        async with self.db.acquire() as c:
            built = await c.fetchval("SELECT chunks FROM chunk_lexeme_meta WHERE id=1")
            if built is None:
                return True
            now = await c.fetchval("SELECT count(*) FROM chunks")
        return abs(now - built) > max(50, drift * built)

    async def rebuild_lexemes(self) -> int:
        """Document frequency of every stemmed term across all chunks (keyword search weights)."""
        async with self.db.acquire() as c:
            async with c.transaction():
                await c.execute("LOCK TABLE chunk_lexemes IN EXCLUSIVE MODE")
                await c.execute("TRUNCATE chunk_lexemes")
                await c.execute("INSERT INTO chunk_lexemes(word, ndoc) SELECT word, ndoc FROM ts_stat('SELECT tsv FROM chunks')")
                n = await c.fetchval("SELECT count(*) FROM chunks")
                await c.execute("INSERT INTO chunk_lexeme_meta(id, chunks, built_at) VALUES (1, $1, now()) "
                                "ON CONFLICT (id) DO UPDATE SET chunks=$1, built_at=now()", n)
                return await c.fetchval("SELECT count(*) FROM chunk_lexemes")

    # ---- collections ------------------------------------------------------
    @staticmethod
    def _coll(r) -> "Collection":
        import json as _json
        from .models import Collection
        d = dict(r)
        for k in ("settings", "kinds"):
            if isinstance(d.get(k), str):
                d[k] = _json.loads(d[k] or "{}")
        d["settings"] = d.get("settings") or {}
        for k in ("bytes", "documents", "pages", "annotations", "entities"):
            if d.get(k) is not None:
                d[k] = int(d[k])
        if d.get("media_seconds") is not None:
            d["media_seconds"] = float(d["media_seconds"])
        known = Collection.__dataclass_fields__
        return Collection(**{k: v for k, v in d.items() if k in known and v is not None})

    COLL_STATS = ("(SELECT count(*) FROM documents d WHERE d.collection_id=co.id) AS documents, "
                  "(SELECT count(*) FROM doc_pages pg JOIN documents d ON d.id=pg.document_id "
                  " WHERE d.collection_id=co.id) AS pages, "
                  "(SELECT coalesce(sum((d.meta->>'size')::bigint), 0) FROM documents d "
                  " WHERE d.collection_id=co.id AND d.meta ? 'size') AS bytes, "
                  "(SELECT coalesce(sum((d.meta->'media'->>'duration')::float), 0) FROM documents d "
                  " WHERE d.collection_id=co.id AND d.meta->'media' ? 'duration') AS media_seconds, "
                  "(SELECT count(*) FROM annotations a JOIN documents d ON d.id=a.document_id "
                  " WHERE d.collection_id=co.id) AS annotations, "
                  "(SELECT count(DISTINCT coalesce(e.entity_id, r.src_id)) FROM evidence e "
                  " LEFT JOIN relations r ON r.id=e.relation_id JOIN documents d ON d.id=e.document_id "
                  " WHERE d.collection_id=co.id) AS entities, "
                  "(SELECT coalesce(jsonb_object_agg(k, n), '{}'::jsonb) FROM (SELECT d.kind AS k, count(*) AS n "
                  " FROM documents d WHERE d.collection_id=co.id GROUP BY d.kind) x) AS kinds")

    async def list_collections(self) -> list["Collection"]:
        async with self.db.acquire() as c:
            rows = await c.fetch(f"SELECT co.*, {self.COLL_STATS} FROM collections co ORDER BY lower(co.name)")
        return [self._coll(r) for r in rows]

    async def get_collection(self, key: "str | int") -> "Collection | None":
        """By id, slug or name (case-insensitive), with stats."""
        from .research import slugify
        async with self.db.acquire() as c:
            if isinstance(key, int) or str(key).isdigit():
                r = await c.fetchrow(f"SELECT co.*, {self.COLL_STATS} FROM collections co WHERE co.id=$1", int(key))
            else:
                r = await c.fetchrow(f"SELECT co.*, {self.COLL_STATS} FROM collections co "
                                     "WHERE co.slug=$1 OR lower(co.name)=lower($2)", slugify(str(key), 60), str(key))
        return self._coll(r) if r else None

    async def ensure_collection(self, name: str, kind: str | None = None, description: str = "",
                                source_url: str | None = None, settings: dict | None = None) -> "Collection":
        """Get a collection by name, creating it if needed (kind, description and source only apply to new ones,
        except that a missing source_url is filled in)."""
        from .models import COLLECTION_KINDS
        from .research import slugify
        found = await self.get_collection(name)
        if found:
            if source_url and not found.source_url:
                await self.update_collection(found.id, source_url=source_url)
                found.source_url = source_url
            return found
        kind = kind if kind in COLLECTION_KINDS else "records"
        async with self.db.acquire() as c:
            await c.execute("INSERT INTO collections(name, slug, kind, description, source_url, settings) "
                            "VALUES($1,$2,$3,$4,$5,$6::jsonb) ON CONFLICT (slug) DO NOTHING",
                            name.strip(), slugify(name, 60), kind, description, source_url,
                            json.dumps(settings or {}))
        return await self.get_collection(name)  # type: ignore[return-value]

    async def update_collection(self, collection_id: int, **fields) -> "Collection | None":
        from .models import COLLECTION_KINDS
        from .research import slugify
        allowed = {"name", "kind", "description", "source_url", "settings"}
        sets, vals = [], []
        for k, v in fields.items():
            if k not in allowed or v is None:
                continue
            if k == "kind" and v not in COLLECTION_KINDS:
                raise ValueError(f"kind must be one of {', '.join(COLLECTION_KINDS)}")
            if k == "settings":
                v = json.dumps(v)
            vals.append(v)
            sets.append(f"{k}=${len(vals) + 1}" + ("::jsonb" if k == "settings" else ""))
            if k == "name":
                vals.append(slugify(v, 60))
                sets.append(f"slug=${len(vals) + 1}")
        if sets:
            async with self.db.acquire() as c:
                await c.execute(f"UPDATE collections SET {', '.join(sets)}, updated_at=now() WHERE id=$1",
                                collection_id, *vals)
        return await self.get_collection(collection_id)

    async def delete_collection(self, collection_id: int, with_documents: bool = False) -> int:
        """Delete a collection. Its documents are deleted too (with chunks, pages, marks and graph evidence)
        or kept without a collection. Returns how many documents were deleted."""
        async with self.db.acquire() as c:
            async with c.transaction():
                n = 0
                if with_documents:
                    n = int((await c.execute("DELETE FROM documents WHERE collection_id=$1", collection_id)).split()[-1])
                await c.execute("DELETE FROM collections WHERE id=$1", collection_id)
        return n

    async def set_document_collection(self, document_ids: list[int], collection_id: int | None) -> int:
        async with self.db.acquire() as c:
            res = await c.execute("UPDATE documents SET collection_id=$2, updated_at=now() WHERE id = ANY($1::int[])",
                                  list(document_ids), collection_id)
        return int(res.split()[-1])

    async def collection_document_ids(self, collection_id: int) -> list[int]:
        async with self.db.acquire() as c:
            return [r["id"] for r in await c.fetch("SELECT id FROM documents WHERE collection_id=$1 ORDER BY id",
                                                   collection_id)]

    # ---- annotations ----------------------------------------------------
    ANN_SELECT = ("SELECT a.id, a.document_id, a.page_idx, a.start_offset, a.end_offset, a.quote, a.note, a.kind, "
                  "a.tags, a.created_by, a.created_at, a.updated_at, d.title AS document_title, pg.label AS page_label "
                  "FROM annotations a JOIN documents d ON d.id=a.document_id "
                  "LEFT JOIN doc_pages pg ON pg.document_id=a.document_id AND pg.idx=a.page_idx ")

    @staticmethod
    def _ann(r) -> Annotation:
        d = dict(r)
        d["tags"] = list(d.get("tags") or [])
        d.pop("embedding", None)
        return Annotation(**d)

    async def add_annotation(self, document_id: int, page_idx: int, quote: str, note: str = "",
                             kind: str = "highlight", tags: list[str] | None = None, created_by: str = "you",
                             start: int | None = None, end: int | None = None,
                             embedding: list[float] | None = None) -> int:
        async with self.db.acquire() as c:
            return await c.fetchval(
                "INSERT INTO annotations(document_id,page_idx,start_offset,end_offset,quote,note,kind,tags,created_by,"
                "embedding) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING id",
                document_id, page_idx, start, end, quote, note, kind, normalize_tags(tags or []), created_by,
                Vector(embedding) if embedding else None)

    async def get_annotation(self, annotation_id: int) -> Annotation | None:
        async with self.db.acquire() as c:
            r = await c.fetchrow(self.ANN_SELECT + "WHERE a.id=$1", annotation_id)
        return self._ann(r) if r else None

    async def list_annotations(self, document_id: int | None = None, tag: str | None = None,
                               kind: str | None = None, limit: int = 500) -> list[Annotation]:
        tag = (normalize_tags([tag]) or [None])[0] if tag else None
        async with self.db.acquire() as c:
            rows = await c.fetch(
                self.ANN_SELECT + "WHERE ($1::int IS NULL OR a.document_id=$1) AND ($2::text IS NULL OR $2 = ANY(a.tags)) "
                "AND ($3::text IS NULL OR a.kind=$3) ORDER BY a.document_id, a.page_idx, a.start_offset NULLS LAST, a.id "
                "LIMIT $4", document_id, tag, kind, limit)
        return [self._ann(r) for r in rows]

    async def update_annotation(self, annotation_id: int, note: str | None = None, kind: str | None = None,
                                add_tags: list[str] | None = None, remove_tags: list[str] | None = None,
                                embedding: list[float] | None = None) -> Annotation | None:
        async with self.db.acquire() as c:
            r = await c.fetchrow("SELECT tags FROM annotations WHERE id=$1", annotation_id)
            if not r:
                return None
            tags = normalize_tags(list(r["tags"] or []) + (add_tags or []))
            drop = set(normalize_tags(remove_tags or []))
            await c.execute(
                "UPDATE annotations SET note=coalesce($2,note), kind=coalesce($3,kind), tags=$4, "
                "embedding=coalesce($5, embedding), updated_at=now() WHERE id=$1",
                annotation_id, note, kind, [t for t in tags if t not in drop], Vector(embedding) if embedding else None)
        return await self.get_annotation(annotation_id)

    async def delete_annotation(self, annotation_id: int) -> bool:
        async with self.db.acquire() as c:
            return (await c.execute("DELETE FROM annotations WHERE id=$1", annotation_id)) == "DELETE 1"

    async def search_annotations(self, embedding: list[float], top_k: int = 8,
                                 document_id: int | None = None) -> list[Annotation]:
        async with self.db.acquire() as c:
            rows = await c.fetch(
                self.ANN_SELECT.replace("SELECT a.id", "SELECT 1 - (a.embedding <=> $1) AS score, a.id")
                + "WHERE a.embedding IS NOT NULL AND ($3::int IS NULL OR a.document_id=$3) "
                "ORDER BY a.embedding <=> $1 LIMIT $2", Vector(embedding), top_k, document_id)
        return [self._ann(r) for r in rows]
