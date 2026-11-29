"""Write what Repo.seed_defaults and tool_bridge.agent_defaults seed, as JSON, for the Go port
(internal/agent/seed_defaults.json, //go:embed).

    .venv/bin/python scripts/gen_seed_defaults.py OUT.json

The stock agents (with their default tools), the model aliases, the stock prompts, the seed version and the
tools each seed version introduced. Reads no database: the checkout's .env is not loaded.
"""
import json
import os
import sys

import dotenv

dotenv.load_dotenv = lambda *a, **k: False
os.environ.setdefault("DATABASE_URL", "postgresql://nobody@127.0.0.1:1/dixie_gotest_none")


def main(argv: list[str]) -> None:
    from dixie import repo
    from dixie.tools import default_tools_for
    out = {
        "seed_version": repo.SEED_VERSION,
        "dixie_prompt": repo.DIXIE_PROMPT,
        "legacy_dixie_prompt": repo.LEGACY_DIXIE_PROMPT,
        "jev_model": repo.JEV_MODEL,
        "jev_description": repo.JEV_DESCRIPTION,
        "agents": [{**a, "tools": default_tools_for(a["name"])} for a in repo.DEFAULT_AGENTS],
        "aliases": [{"alias": a["alias"], "model": a["model"], "api_base": a["api_base"], "description": a["description"],
                     "tool_mode": a.get("tool_mode", "native")} for a in repo.DEFAULT_ALIASES],
        "tools_introduced": [[v, sorted(names)] for v, names in repo.TOOLS_INTRODUCED.items()],
        "read_only": default_tools_for("nobody"),
    }
    with open(argv[0], "w", encoding="utf-8") as f:
        json.dump(out, f, ensure_ascii=False, indent=1)
        f.write("\n")
    print(f"{len(out['agents'])} agents, {len(out['aliases'])} aliases -> {argv[0]}")


if __name__ == "__main__":
    main(sys.argv[1:])
