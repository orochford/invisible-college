import os
import uuid

import asyncpg
import pytest

ADMIN_DSN = os.environ.get("DIXIE_TEST_ADMIN_DSN", "postgresql://dixie:dixie@127.0.0.1:5433/dixie")


@pytest.fixture
async def dsn():
    """Fresh throwaway database per test so the smoke test never touches real data."""
    name = f"dixie_test_{uuid.uuid4().hex[:8]}"
    conn = await asyncpg.connect(ADMIN_DSN)
    try:
        await conn.execute(f'CREATE DATABASE "{name}"')
    finally:
        await conn.close()
    yield ADMIN_DSN.rsplit("/", 1)[0] + f"/{name}"
    conn = await asyncpg.connect(ADMIN_DSN)
    try:
        await conn.execute(f'DROP DATABASE "{name}" WITH (FORCE)')
    finally:
        await conn.close()


@pytest.fixture(autouse=True)
def isolated_mcp_config(tmp_path, monkeypatch):
    """Never read or write the operator's real MCP config or OAuth tokens from tests."""
    import dixie.mcp_client as mc
    monkeypatch.setattr(mc, "CONFIG_FILE", tmp_path / "mcp.json")
    monkeypatch.setattr(mc, "AUTH_DIR", tmp_path / "mcp_auth")
    yield
