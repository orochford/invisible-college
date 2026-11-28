"""Page pieces shared with the Go server (<repo>/webassets): read once, byte for byte."""
from __future__ import annotations

from functools import cache
from pathlib import Path

ASSETS = Path(__file__).resolve().parent.parent / "webassets"


@cache
def asset(name: str) -> str:
    return (ASSETS / name).read_bytes().decode()
