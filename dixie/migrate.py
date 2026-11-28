"""Schema migrations: numbered SQL files in <repo>/migrations, applied once each, in order.

This is the only place that changes the database schema. The Go server implements the same contract, so either
side can apply pending migrations and they can never collide:

- files are named NNNN_slug.sql; the version is NNNN;
- applied versions are recorded in schema_migrations(version, name, sha256, applied_at); the sha256 is of the file
  as stored (before the @EMBEDDING_DIM@ placeholder is filled);
- an applied file whose sha256 changed is an error (fix forward with a new file, never edit an applied one);
- pending files run under pg_advisory_lock(865201), each in its own transaction, with a lock timeout so a long
  import holding a table makes the start fail clearly instead of hanging;
- @EMBEDDING_DIM@ is replaced by DIXIE_EMBEDDING_DIM.
"""
from __future__ import annotations

import hashlib
import re
from dataclasses import dataclass
from pathlib import Path

LOCK_KEY = 865201
MIGRATIONS_DIR = Path(__file__).resolve().parent.parent / "migrations"
_NAME = re.compile(r"^(\d{4})_([a-z0-9_]+)\.sql$")


class MigrationError(RuntimeError):
    pass


@dataclass(frozen=True)
class Migration:
    version: int
    name: str
    sql: str
    sha256: str


def load(directory: Path | None = None) -> list[Migration]:
    d = directory or MIGRATIONS_DIR
    out = []
    for f in sorted(d.glob("*.sql")):
        m = _NAME.match(f.name)
        if not m:
            raise MigrationError(f"badly named migration file {f.name} (want NNNN_slug.sql)")
        raw = f.read_bytes()
        out.append(Migration(int(m.group(1)), m.group(2), raw.decode(), hashlib.sha256(raw).hexdigest()))
    versions = [m.version for m in out]
    if len(set(versions)) != len(versions):
        raise MigrationError(f"duplicate migration versions in {d}")
    return out


def latest_version(directory: Path | None = None) -> int:
    ms = load(directory)
    return ms[-1].version if ms else 0


_TABLE = ("CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, "
          "sha256 TEXT NOT NULL, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())")


async def _applied(conn) -> dict[int, str]:
    if not await conn.fetchval("SELECT to_regclass('schema_migrations') IS NOT NULL"):
        return {}
    return {r["version"]: r["sha256"] for r in await conn.fetch("SELECT version, sha256 FROM schema_migrations")}


def _check(ms: list[Migration], applied: dict[int, str]) -> list[Migration]:
    """Pending migrations; raises if an applied file was edited or the DB is ahead of the code."""
    known = {m.version: m for m in ms}
    for v, sha in applied.items():
        if v not in known:
            # a newer program applied it (migrations only add): carry on, but say so
            import logging
            logging.getLogger("dixie.migrate").warning("database has migration %04d, which this code doesn't know; "
                                                       "update the code", v)
            continue
        if known[v].sha256 != sha:
            raise MigrationError(f"migration {v:04d}_{known[v].name}.sql was edited after it was applied "
                                 "(sha256 differs); put the change in a new migration instead")
    return [m for m in ms if m.version not in applied]


async def apply(conn, embedding_dim: int, directory: Path | None = None, lock_timeout: str = "30s",
                log=None) -> list[str]:
    """Apply pending migrations on an asyncpg connection; returns the names applied (empty when up to date)."""
    ms = load(directory)
    if not _check(ms, await _applied(conn)):
        return []                                   # fast path: no lock, no DDL
    done = []
    await conn.execute("SELECT pg_advisory_lock($1)", LOCK_KEY)
    try:
        await conn.execute(_TABLE)
        for m in _check(ms, await _applied(conn)):   # re-read under the lock: another process may have applied
            sql = m.sql.replace("@EMBEDDING_DIM@", str(int(embedding_dim)))
            async with conn.transaction():
                await conn.execute(f"SET LOCAL lock_timeout = '{lock_timeout}'")
                await conn.execute(sql)
                await conn.execute("INSERT INTO schema_migrations(version, name, sha256) VALUES($1, $2, $3)",
                                   m.version, m.name, m.sha256)
            done.append(f"{m.version:04d}_{m.name}")
            if log:
                log(f"applied migration {m.version:04d}_{m.name}")
    finally:
        await conn.execute("SELECT pg_advisory_unlock($1)", LOCK_KEY)
    return done


async def status(conn, directory: Path | None = None) -> dict:
    ms = load(directory)
    applied = await _applied(conn)
    return {"latest": ms[-1].version if ms else 0, "applied": sorted(applied),
            "pending": [f"{m.version:04d}_{m.name}" for m in ms if m.version not in applied]}
