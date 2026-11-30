"""Profiles: reskinned, isolated instances of the same harness.

A profile is a directory containing `profile.toml` and, optionally, `plugins/*.py` and `theme.tcss`.
Each profile gets its own Postgres database (agents, board, chat, knowledge base) and workspace.

Lookup order for `--profile NAME`:
  1. ~/.config/dixie/profiles/NAME/
  2. <repo>/profiles/NAME/        (shipped templates)
"""
from __future__ import annotations

import importlib.util
import os
import sys
import tomllib
from dataclasses import dataclass, field
from pathlib import Path

from .config import settings

USER_PROFILES = Path.home() / ".config" / "dixie" / "profiles"
SHIPPED_PROFILES = Path(__file__).resolve().parent.parent / "profiles"
USER_PLUGINS = Path.home() / ".config" / "dixie" / "plugins"


@dataclass
class Profile:
    name: str = "flatline"
    path: Path | None = None
    title: str = "DIXIE FLATLINE"
    subtitle: str = "ROM construct"
    console_title: str = "console"
    welcome: str = "Dixie here. Jacked in and listening. What's the run?"
    placeholder: str = "Talk to the construct. /help for commands."
    theme: str | None = None
    css: Path | None = None
    database: str | None = None          # None = the database in DATABASE_URL
    workspace: Path | None = None
    default_model: str | None = None
    default_agent: str | None = None
    agents: list[dict] = field(default_factory=list)   # empty = the stock Dixie agents
    aliases: list[dict] = field(default_factory=list)
    plugin_dirs: list[Path] = field(default_factory=list)
    tabs: list[str] = field(default_factory=list)          # tab order (ids); empty = the stock order
    hidden_tabs: list[str] = field(default_factory=list)   # composed but hidden; still reachable by F-key
    conversation: str = "console"     # chat history name; lets two profiles share one database
    suggestions: bool = True          # ranked reply suggestions under the chat input
    features: frozenset = frozenset({"core"})   # feature modules (dixie/modules.py); core is always on

    @property
    def dsn(self) -> str:
        if not self.database:
            return settings.database_url
        base, _, _ = settings.database_url.rpartition("/")
        return f"{base}/{self.database}"

    def setting_key(self, key: str) -> str:
        """Per-profile settings key, for profiles that share a database with another profile."""
        return key if self.conversation == "console" else f"{key}:{self.conversation}"

    @property
    def workspace_path(self) -> Path:
        p = (self.workspace or settings.workspace_path).expanduser().resolve()
        p.mkdir(parents=True, exist_ok=True)
        return p


def find_profile_dir(name: str) -> Path | None:
    for root in (USER_PROFILES, SHIPPED_PROFILES):
        d = root / name
        if (d / "profile.toml").is_file():
            return d
    return None


def list_profiles() -> list[tuple[str, Path]]:
    seen: dict[str, Path] = {}
    for root in (USER_PROFILES, SHIPPED_PROFILES):
        if root.is_dir():
            for d in sorted(root.iterdir()):
                if (d / "profile.toml").is_file() and d.name not in seen:
                    seen[d.name] = d
    return list(seen.items())


def load_profile(name: str | None) -> Profile:
    if not name or name == "flatline" and not find_profile_dir("flatline"):
        # the stock profile has core alone, unless DIXIE_FEATURES lists more (e.g. "sightings,sky")
        return Profile(plugin_dirs=[USER_PLUGINS],
                       features=_features("flatline", os.environ.get("DIXIE_FEATURES", "").split(",")
                                          if os.environ.get("DIXIE_FEATURES") else None))
    d = find_profile_dir(name)
    if d is None:
        raise SystemExit(f"profile '{name}' not found in {USER_PROFILES} or {SHIPPED_PROFILES}")
    data = tomllib.loads((d / "profile.toml").read_text())
    app = data.get("app", {})
    storage = data.get("storage", {})
    models = data.get("models", {})
    p = Profile(
        name=name, path=d,
        title=app.get("title", name.upper()),
        subtitle=app.get("subtitle", ""),
        console_title=app.get("console_title", "console"),
        welcome=app.get("welcome", "Ready."),
        placeholder=app.get("placeholder", "Ask anything. /help for commands."),
        theme=app.get("theme"),
        css=(d / app["css"]) if app.get("css") else ((d / "theme.tcss") if (d / "theme.tcss").is_file() else None),
        database=storage.get("database", f"dixie_{name}"),
        workspace=Path(storage["workspace"]).expanduser() if storage.get("workspace")
        else Path(settings.dixie_workspace).expanduser() / name,
        default_model=models.get("default"),
        default_agent=data.get("default_agent"),
        agents=data.get("agents", []),
        aliases=data.get("aliases", []),
        plugin_dirs=[USER_PLUGINS] + [(d / x) for x in data.get("plugins", ["plugins"])],
        tabs=list(app.get("tabs", [])),
        hidden_tabs=list(app.get("hide_tabs", [])),
        conversation=app.get("conversation", "console"),
        suggestions=bool(app.get("suggestions", True)),
        features=_features(name, data.get("features")),
    )
    return p


AREAS_FILE = Path.home() / ".config" / "dixie" / "areas.json"


def _area_override(name: str):
    """The install's module choice for the area (System -> Research areas, internal/profile/overrides.go): it wins
    over the profile's `features`; None when the file says nothing (or can't be read)."""
    try:
        import json
        return json.loads(AREAS_FILE.read_text())["areas"][name]["features"]
    except (OSError, ValueError, KeyError, TypeError):
        return None


def _features(name: str, values) -> frozenset:
    from .modules import parse_features
    over = _area_override(name)
    if over is not None:
        values = over
    try:
        return parse_features(values)
    except ValueError as exc:
        raise SystemExit(f"profile '{name}': {exc}") from None


def load_plugins(dirs: list[Path]) -> list[str]:
    """Import every plugins/*.py so its @tool definitions register. Returns loaded module names."""
    loaded = []
    for d in dirs:
        if not d.is_dir():
            continue
        for f in sorted(d.glob("*.py")):
            if f.name.startswith("_"):
                continue
            mod_name = f"dixie_plugin_{d.parent.name}_{f.stem}"
            if mod_name in sys.modules:
                continue
            spec = importlib.util.spec_from_file_location(mod_name, f)
            module = importlib.util.module_from_spec(spec)
            sys.modules[mod_name] = module
            spec.loader.exec_module(module)
            loaded.append(f"{d.parent.name}/{f.name}")
    return loaded


async def ensure_database(profile: Profile) -> None:
    """Create the profile's database on the configured server if it does not exist yet."""
    if not profile.database:
        return
    import asyncpg

    admin = await asyncpg.connect(settings.database_url)
    try:
        exists = await admin.fetchval("SELECT 1 FROM pg_database WHERE datname=$1", profile.database)
        if not exists:
            await admin.execute(f'CREATE DATABASE "{profile.database}"')
    finally:
        await admin.close()
