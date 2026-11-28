"""Schema migrations: applied once in order, edits refused, and no DDL left in the Python modules."""
import re
from pathlib import Path

import asyncpg
import pytest

from dixie import migrate
from dixie.config import settings

ROOT = Path(__file__).resolve().parent.parent


async def test_apply_once_and_refuse_edits(dsn, tmp_path):
    conn = await asyncpg.connect(dsn)
    try:
        await conn.execute("DROP TABLE IF EXISTS schema_migrations")
        d = tmp_path / "m"
        d.mkdir()
        (d / "0001_a.sql").write_text("CREATE EXTENSION IF NOT EXISTS vector; CREATE TABLE IF NOT EXISTS mig_a (v vector(@EMBEDDING_DIM@));")
        (d / "0002_b.sql").write_text("CREATE TABLE IF NOT EXISTS mig_b (x int);")
        assert await migrate.apply(conn, 8, d) == ["0001_a", "0002_b"]
        assert await migrate.apply(conn, 8, d) == []                       # up to date: nothing runs
        assert await conn.fetchval("SELECT atttypmod FROM pg_attribute WHERE attrelid='mig_a'::regclass "
                                   "AND attname='v'") == 8
        (d / "0002_b.sql").write_text("CREATE TABLE IF NOT EXISTS mig_b (x int, y int);")
        with pytest.raises(migrate.MigrationError, match="edited"):
            await migrate.apply(conn, 8, d)
        (d / "0002_b.sql").write_text("CREATE TABLE IF NOT EXISTS mig_b (x int);")
        (d / "0003_bad.sql").write_text("CREATE TABLE mig_a (x int);")      # fails: rolled back, not recorded
        with pytest.raises(asyncpg.DuplicateTableError):
            await migrate.apply(conn, 8, d)
        assert (await migrate.status(conn, d))["pending"] == ["0003_bad"]
    finally:
        await conn.close()


async def test_real_migrations_applied_by_connect(dsn):
    from dixie.db import Database
    db = Database(dsn)
    await db.connect()
    try:
        async with db.acquire() as c:
            st = await migrate.status(c)
            assert st["pending"] == [] and st["applied"][-1] == migrate.latest_version()
            for t in ("jobs", "rss_items", "report_families", "import_claims", "graph_reviews", "disputes"):
                assert await c.fetchval("SELECT to_regclass($1) IS NOT NULL", t), t
            assert await c.fetchval("SELECT atttypmod FROM pg_attribute WHERE attrelid='chunks'::regclass "
                                    "AND attname='embedding'") == settings.dixie_embedding_dim
    finally:
        await db.close()


def test_no_ddl_outside_migrations():
    """Schema changes belong in migrations/. Exceptions: export.py (writes a SQLite file), the sourcecheck store
    (its own SQLAlchemy tables, worker-owned for now), migrate.py itself, and db.py's dimension check."""
    allowed = {"export.py", "sourcecheck_host.py", "migrate.py", "db.py"}
    ddl = re.compile(r"\b(CREATE\s+(UNIQUE\s+)?(TABLE|INDEX)|ALTER\s+TABLE|DROP\s+TABLE)\b", re.I)
    bad = []
    for f in sorted((ROOT / "dixie").rglob("*.py")):
        if f.name in allowed or "sourcecheck" in f.parts:
            continue
        for i, line in enumerate(f.read_text().splitlines(), 1):
            if ddl.search(line) and not line.lstrip().startswith("#"):
                bad.append(f"{f.relative_to(ROOT)}:{i}: {line.strip()[:90]}")
    assert not bad, "DDL outside migrations/:\n" + "\n".join(bad)
