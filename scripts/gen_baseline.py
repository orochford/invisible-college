"""One-off: build migrations/0001_baseline.sql from the DDL the code runs today (db.SCHEMA + every ensure_tables).

A recording connection captures each statement the ensure functions execute, so the baseline is exactly what
the old code path created. The embedding dimension is left as the placeholder @EMBEDDING_DIM@ (the runner
fills it from DIXIE_EMBEDDING_DIM, as db.SCHEMA.format(dim=...) did).
"""
import asyncio
import contextlib
from pathlib import Path

from dixie import db


class Rec:
    def __init__(self):
        self.sql = []

    async def execute(self, sql, *a):
        s = sql.strip()
        if s and s not in self.sql:
            self.sql.append(s)

    async def fetchval(self, *a):
        return None

    async def fetch(self, *a):
        return []

    async def fetchrow(self, *a):
        return None


class FakeDB:
    def __init__(self, rec):
        self.rec = rec

    @contextlib.asynccontextmanager
    async def acquire(self):
        yield self.rec


class FakeRepo:
    def __init__(self, rec):
        self.db = FakeDB(rec)


async def main():
    rec = Rec()
    repo = FakeRepo(rec)
    from dixie import (claims, disputes, families, feeds, flaps, graph_analysis, news_intel, news_sightings,
                       resemblance, retelling, rss)
    # dependency order: rss before news_*; entities (db.SCHEMA) before news_intel
    for mod in (rss, news_intel, news_sightings, feeds, claims, disputes, flaps, families, graph_analysis,
                resemblance, retelling):
        await mod.ensure_tables(repo)
    extra = [
        "CREATE TABLE IF NOT EXISTS graph_reviews (a INTEGER NOT NULL, b INTEGER NOT NULL, same BOOLEAN NOT NULL, "
        "at TIMESTAMPTZ NOT NULL DEFAULT now(), PRIMARY KEY (a, b))",
        "CREATE TABLE IF NOT EXISTS import_claims (sha256 TEXT PRIMARY KEY, claimed_at TIMESTAMPTZ NOT NULL DEFAULT now())",
        "ALTER TABLE import_claims ADD COLUMN IF NOT EXISTS host TEXT, ADD COLUMN IF NOT EXISTS pid INTEGER",
    ]
    base = db.SCHEMA.format(dim="@EMBEDDING_DIM@").strip()
    parts = ["-- 0001 baseline: the schema as the Python code created it on 2026-11-27 (db.SCHEMA plus every\n"
             "-- module's ensure_tables). Idempotent: existing databases already have these objects.\n"
             "-- @EMBEDDING_DIM@ is filled from DIXIE_EMBEDDING_DIM by the migration runner.\n",
             "-- ── core (db.py) ──", base]
    parts.append("-- ── feature modules (formerly created lazily by each module's ensure_tables) ──")
    for s in rec.sql + extra:
        parts.append(s.rstrip().rstrip(";") + ";")
    out = Path(__file__).resolve().parent.parent / "migrations" / "0001_baseline.sql"
    out.write_text("\n\n".join(parts) + "\n")
    print(out, len(rec.sql) + len(extra), "module statements")


asyncio.run(main())
