"""API keys live in ~/.config/dixie/secrets.env (mode 600), never in Postgres or chat history.

Values are exported to os.environ at startup so tools and LiteLLM can read them. Agents only ever
see key *names*; integrations inject the values server-side.
"""
from __future__ import annotations

import os
import re
from pathlib import Path

SECRETS_FILE = Path.home() / ".config" / "dixie" / "secrets.env"
NAME_RE = re.compile(r"^[A-Z][A-Z0-9_]{1,63}$")


def _read() -> dict[str, str]:
    out: dict[str, str] = {}
    if SECRETS_FILE.is_file():
        for line in SECRETS_FILE.read_text().splitlines():
            if "=" in line and not line.lstrip().startswith("#"):
                k, v = line.split("=", 1)
                out[k.strip()] = v.strip()
    return out


def _write(data: dict[str, str]) -> None:
    SECRETS_FILE.parent.mkdir(parents=True, exist_ok=True)
    tmp = SECRETS_FILE.with_suffix(".tmp")
    tmp.touch(mode=0o600, exist_ok=True)
    os.chmod(tmp, 0o600)
    tmp.write_text("# Dixie API keys. Managed by /key and the Tools tab.\n"
                   + "".join(f"{k}={v}\n" for k, v in sorted(data.items())))
    os.replace(tmp, SECRETS_FILE)
    os.chmod(SECRETS_FILE, 0o600)


def load_into_env() -> None:
    for k, v in _read().items():
        os.environ.setdefault(k, v)


def set_secret(name: str, value: str) -> None:
    if not NAME_RE.match(name):
        raise ValueError("key names are UPPER_SNAKE_CASE, e.g. BRIGHTDATA_API_KEY")
    data = _read()
    data[name] = value.strip()
    _write(data)
    os.environ[name] = value.strip()


def delete_secret(name: str) -> None:
    data = _read()
    data.pop(name, None)
    _write(data)
    os.environ.pop(name, None)


def mask(value: str) -> str:
    return "••••" if len(value) < 10 else f"{value[:3]}…{value[-3:]}"


def list_secrets() -> list[tuple[str, str]]:
    """(name, masked value) for keys in the secrets file."""
    return [(k, mask(v)) for k, v in sorted(_read().items())]


def get(name: str | None) -> str | None:
    return os.environ.get(name) if name else None
