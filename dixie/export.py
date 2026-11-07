"""Export the library: a full database dump (exact restore) plus open formats anyone can read.

`dixie export` writes <workspace>/exports/export-<stamp>/ with:
  dixie.pgdump        pg_dump custom format: everything, restorable with pg_restore (the backup)
  csv/<table>.csv.gz  one CSV per research table (search vectors left out)
  library.sqlite      the same tables in one SQLite file, for Datasette, DB Browser, pandas or R
  schema.json         tables, columns and types; README.md says what each table holds
Chat history and model usage are left out unless --chat is given.
"""
from __future__ import annotations

import asyncio
import gzip
import json
import os
import shutil
import sqlite3
import subprocess
from datetime import datetime
from pathlib import Path

TABLES = {
    "collections": "datasets: records releases, book shelves",
    "documents": "one row per document: title, author, year, source, tags, collection, metadata (JSON)",
    "doc_pages": "the text of every page (OCR'd where scanned), by document and page index",
    "annotations": "highlights and notes on pages",
    "sightings": "one row per reported sighting: date, place, coordinates, objects, witnesses, sensors, "
                 "outcome, the located quote, source document and page",
    "sky_checks": "what was in the sky for a sighting (JSON data) and the time it assumed",
    "events": "incidents: sightings grouped across documents",
    "event_sightings": "which sightings belong to which event",
    "event_reviews": "model decisions on near-miss event pairs",
    "entities": "research graph: people, organisations, places, programmes, documents, claims",
    "relations": "research graph: typed links between entities",
    "evidence": "the quoted passages (document and page) behind entities and relations",
    "geocache": "place-name lookups and what they resolved to",
    "feeds": "watched source pages",
    "feed_links": "links each feed has seen",
    "graph_reviews": "model decisions on near-duplicate entity pairs",
    "rss_feeds": "news feeds subscribed to",
    "rss_items": "news items: title, link, summary, relevance score and reason",
    "rss_item_entities": "which graph entities each news item names",
    "news_watch": "watchlist terms (and the entity each points to)",
    "news_watch_hits": "news items that matched a watch term",
    "reference_counts": "official yearly totals (AARO, ODNI, national surveys) with their citations",
}
CHAT_TABLES = {"conversations": "chat conversations", "messages": "chat messages, reasoning and tool steps",
               "llm_usage": "model calls: tokens, latency, cost"}
SKIP_COLUMNS = {"embedding"}


async def _columns(c, table: str) -> list[tuple[str, str]]:
    rows = await c.fetch("SELECT column_name, data_type FROM information_schema.columns WHERE table_schema='public' "
                         "AND table_name=$1 ORDER BY ordinal_position", table)
    return [(r["column_name"], r["data_type"]) for r in rows if r["column_name"] not in SKIP_COLUMNS]


def _pg_dump(dsn: str, out: Path) -> str:
    """pg_dump from this machine, or from inside the database container when the versions don't match."""
    try:
        subprocess.run(["pg_dump", "-Fc", "--no-owner", "-f", str(out), dsn], check=True, capture_output=True,
                       timeout=3600)
        return "pg_dump"
    except (FileNotFoundError, subprocess.CalledProcessError) as exc:
        container = os.environ.get("DIXIE_DB_CONTAINER", "dixie_db")
        db = dsn.rsplit("/", 1)[1]
        user = dsn.split("://", 1)[1].split(":", 1)[0]
        with open(out, "wb") as f:
            r = subprocess.run(["docker", "exec", container, "pg_dump", "-U", user, "-Fc", "--no-owner", db],
                               stdout=f, stderr=subprocess.PIPE, timeout=3600)
        if r.returncode != 0:
            out.unlink(missing_ok=True)
            raise RuntimeError(f"pg_dump failed: {getattr(exc, 'stderr', b'')[:200]!r} / {r.stderr[:200]!r}")
        return f"pg_dump in container {container}"


def _sql_type(pg: str) -> str:
    return {"integer": "INTEGER", "bigint": "INTEGER", "smallint": "INTEGER", "boolean": "INTEGER",
            "real": "REAL", "double precision": "REAL", "numeric": "REAL"}.get(pg, "TEXT")


def _cell(v):
    if v is None or isinstance(v, (int, float, str)):
        return v
    if isinstance(v, bool):
        return int(v)
    if isinstance(v, (list, dict)):
        return json.dumps(v, ensure_ascii=False, default=str)
    return str(v)


async def export_all(repo, dsn: str, workspace: Path, out: Path | None = None, chat: bool = False,
                     dump: bool = True, sqlite: bool = True, progress=None) -> dict:
    async def say(m: str) -> None:
        if progress:
            await progress(m)
    out = out or workspace / "exports" / f"export-{datetime.now():%Y%m%d-%H%M%S}"
    (out / "csv").mkdir(parents=True, exist_ok=True)
    tables = dict(TABLES, **(CHAT_TABLES if chat else {}))
    report: dict = {"path": str(out), "tables": {}}
    if dump:
        await say("dumping the whole database (exact backup)…")
        how = await asyncio.to_thread(_pg_dump, dsn, out / "dixie.pgdump")
        report["dump"] = f"{(out / 'dixie.pgdump').stat().st_size / 1e6:.0f} MB via {how}"
    lite = sqlite3.connect(out / "library.sqlite") if sqlite else None
    schema = {}
    async with repo.db.acquire() as c:
        present = {r["table_name"] for r in await c.fetch(
            "SELECT table_name FROM information_schema.tables WHERE table_schema='public'")}
        for table, what in tables.items():
            if table not in present:
                continue
            cols = await _columns(c, table)
            names = [n for n, _ in cols]
            schema[table] = {"description": what, "columns": {n: t for n, t in cols}}
            sel = ", ".join(f'"{n}"' + ("::text" if t in ("jsonb", "json", "ARRAY", "USER-DEFINED") else "")
                            for n, t in cols)
            # CSV straight from Postgres, gzipped
            raw = out / "csv" / f"{table}.csv"
            with open(raw, "wb") as f:
                await c.copy_from_query(f"SELECT {sel} FROM {table}", output=f, format="csv", header=True)
            with open(raw, "rb") as src, gzip.open(f"{raw}.gz", "wb") as dst:
                shutil.copyfileobj(src, dst)
            raw.unlink()
            n = await c.fetchval(f"SELECT count(*) FROM {table}")
            report["tables"][table] = n
            if lite is not None:
                lite.execute(f'DROP TABLE IF EXISTS "{table}"')
                lite.execute(f'CREATE TABLE "{table}" (' + ", ".join(f'"{n}" {_sql_type(t)}' for n, t in cols) + ")")
                async with c.transaction():
                    cur = c.cursor(f"SELECT {sel} FROM {table}", prefetch=5000)
                    batch = []
                    async for row in cur:
                        batch.append(tuple(_cell(row[i]) for i in range(len(names))))
                        if len(batch) >= 5000:
                            lite.executemany(f'INSERT INTO "{table}" VALUES ({",".join("?" * len(names))})', batch)
                            batch = []
                    if batch:
                        lite.executemany(f'INSERT INTO "{table}" VALUES ({",".join("?" * len(names))})', batch)
                lite.commit()
            await say(f"{table}: {n:,} rows")
    if lite is not None:
        for idx in ("CREATE INDEX IF NOT EXISTS pages_doc ON doc_pages(document_id, idx)",
                    "CREATE INDEX IF NOT EXISTS sightings_doc ON sightings(document_id)",
                    "CREATE INDEX IF NOT EXISTS sightings_year ON sightings(year)",
                    "CREATE INDEX IF NOT EXISTS rel_src ON relations(src_id)",
                    "CREATE INDEX IF NOT EXISTS rel_dst ON relations(dst_id)",
                    "CREATE INDEX IF NOT EXISTS ev_rel ON evidence(relation_id)",
                    "CREATE INDEX IF NOT EXISTS es_event ON event_sightings(event_id)"):
            try:
                lite.execute(idx)
            except sqlite3.OperationalError:
                pass
        lite.commit()
        lite.close()
        report["sqlite"] = f"{(out / 'library.sqlite').stat().st_size / 1e6:.0f} MB"
    (out / "schema.json").write_text(json.dumps(schema, indent=1), encoding="utf-8")
    lines = ["# Library export", "", f"Exported {datetime.now():%Y-%m-%d %H:%M}.", "",
             "- `dixie.pgdump`: the whole database, for an exact restore: "
             "`pg_restore --no-owner -d <new database> dixie.pgdump`." if dump else "",
             "- `library.sqlite`: the tables below in one SQLite file (open with Datasette, DB Browser, pandas, R)."
             if sqlite else "",
             "- `csv/<table>.csv.gz`: one CSV per table, with a header row.",
             "- `schema.json`: columns and types.", "", "Search vectors are not in the CSV or SQLite files "
             "(they are in the dump). JSON columns (metadata, sky data) are JSON text.", "", "| table | rows | holds |",
             "|---|---|---|"]
    lines += [f"| {t} | {report['tables'][t]:,} | {tables[t]} |" for t in tables if t in report["tables"]]
    (out / "README.md").write_text("\n".join(x for x in lines if x is not None) + "\n", encoding="utf-8")
    return report
