"""Feature modules: which parts of the workbench a research area (profile) has.

A profile lists them in profile.toml (`features = ["core", "sightings", "sky"]`); core is always on. The map of
which module each route, command, job kind, tool and preset belongs to is internal/profile/modules.go in the Go
server; this reads the copy in dixie/modules.json (kept equal by a Go test).
"""
from __future__ import annotations

import json
from functools import lru_cache
from pathlib import Path

CORE = "core"


@lru_cache(maxsize=1)
def _map() -> dict:
    return json.loads((Path(__file__).with_name("modules.json")).read_text())


def names() -> list[str]:
    return [m["name"] for m in _map()["modules"]]


def label(module: str) -> str:
    return next((m["label"] for m in _map()["modules"] if m["name"] == module), module)


def parse_features(values) -> frozenset[str]:
    """The profile's `features` with core added; an unknown name is an error (as in Go)."""
    out = {CORE}
    for v in values or []:
        v = str(v).strip()
        if v not in names():
            raise ValueError(f"unknown feature module {v!r} (known: {', '.join(names())})")
        out.add(v)
    return frozenset(out)


def _of(table: str, key: str) -> str:
    return _map()[table].get(key, CORE)


def command_module(cmd: str) -> str:
    return _of("commands", cmd)


def kind_module(kind: str) -> str:
    return _of("job_kinds", kind)


def tool_module(name: str) -> str:
    return _of("tools", name)


def preset_module(name: str) -> str:
    return _of("presets", name)


def agent_module(name: str) -> str:
    """The module a stock agent belongs to (hidden where it is off), core for the others."""
    return _map().get("agents", {}).get(name, CORE)


def has(profile, module: str) -> bool:
    feats = getattr(profile, "features", None)
    return module == CORE or feats is None or module in feats


def refuse_command(profile, cmd: str) -> str | None:
    """Why `cmd` can't run in this research area (its module is off), or None."""
    m = command_module(cmd)
    if has(profile, m):
        return None
    feats = ", ".join(n for n in names() if has(profile, n))
    return (f"{cmd} is part of the {label(m)} module, which is not enabled for the research area "
            f"{getattr(profile, 'name', '?')!r} (features: {feats})")
