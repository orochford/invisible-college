"""Write the Python tools' catalog entries as JSON, for a Go package that ports them (//go:embed).

    .venv/bin/python scripts/gen_tool_specs.py OUT.json NAME [NAME ...]

Each entry is tool_bridge.tool_catalog's (name, group, description, approval_default, source, parameters,
summary_keys, self_approves) without the per-database overrides. A NAME may be a preset (recon, verify, ...).
Profile plugins are loaded with --plugins DIR. Reads no database: the checkout's .env is not loaded.
"""
import json
import os
import sys

import dotenv

dotenv.load_dotenv = lambda *a, **k: False
os.environ.setdefault("DATABASE_URL", "postgresql://nobody@127.0.0.1:1/dixie_gotest_none")


def main(argv: list[str]) -> None:
    plugins = []
    while "--plugins" in argv:
        i = argv.index("--plugins")
        plugins.append(argv[i + 1])
        del argv[i:i + 2]
    out_path, names = argv[0], argv[1:]
    from dixie import tool_bridge, tools
    if plugins:
        from dixie.profile import load_plugins
        from pathlib import Path
        load_plugins([Path(p) for p in plugins])
    cat = tool_bridge.tool_catalog(overrides={})
    want = []
    for n in names:
        for t in tools.PRESETS.get(n, [n]):
            if t not in want:
                want.append(t)
    by = {t["name"]: t for t in cat["tools"]}
    missing = [n for n in want if n not in by]
    if missing:
        sys.exit("unknown tools: " + ", ".join(missing))
    keep = ("name", "group", "description", "approval_default", "source", "parameters", "summary_keys",
            "self_approves")
    rows = [{k: by[n][k] for k in keep} for n in sorted(want)]
    with open(out_path, "w", encoding="utf-8") as f:
        json.dump(rows, f, ensure_ascii=False, indent=1)
        f.write("\n")
    print(f"{len(rows)} tools -> {out_path}")


if __name__ == "__main__":
    main(sys.argv[1:])
