"""Scheduled graph backups (entities, relations, evidence) and restoring one.

Backups are the same gzipped JSON that graph-clean and graph-audit write before they change anything, so any
of those files can be restored too.
"""
from __future__ import annotations

import gzip
import json
from datetime import datetime
from pathlib import Path

from .graph_clean import backup_graph

PREFIX = "graph-"
TABLES = ("entities", "relations", "evidence")


def backup_dir(ws: Path) -> Path:
    return ws / "graph" / "backups"


def list_backups(ws: Path) -> list[Path]:
    return sorted(backup_dir(ws).glob(f"{PREFIX}*.json.gz"))


async def scheduled_backup(repo, ws: Path, keep: int = 14) -> dict:
    """Write a backup into <workspace>/graph/backups and keep only the newest `keep` there.
    Backups taken before a fix or cleanup (in <workspace>/graph) are never removed."""
    stamp = f"{datetime.now():%Y%m%d-%H%M%S}"
    path, n = backup_dir(ws) / f"{PREFIX}{stamp}.json.gz", 1
    while path.exists():   # two in the same second
        n += 1
        path = backup_dir(ws) / f"{PREFIX}{stamp}_{n}.json.gz"   # "_" sorts after "."
    rows = await backup_graph(repo.db, path)
    removed = []
    if keep > 0:
        for old in list_backups(ws)[:-keep]:
            old.unlink()
            removed.append(old.name)
    return {"path": str(path), "rows": rows, "removed": removed}


def read_backup(path: Path) -> dict:
    with gzip.open(path, "rt") as f:
        data = json.load(f)
    missing = [t for t in TABLES if t not in data]
    if missing:
        raise ValueError(f"{path} is not a graph backup (missing {', '.join(missing)})")
    for e in data["entities"]:
        if isinstance(e.get("attrs"), str):   # jsonb was dumped as text
            e["attrs"] = json.loads(e["attrs"] or "{}")
    return data


async def restore_graph(repo, ws: Path, path: Path, progress=None, batch: int = 20000) -> dict:
    """Replace the graph with a backup, in one transaction. The current graph is backed up first.
    News watch terms keep their entity if it exists in the backup; news-to-entity links are rebuilt."""
    async def say(m):
        if progress:
            await progress(m)

    data = read_backup(path)
    safety = ws / "graph" / f"backup-before-restore-{datetime.now():%Y%m%d-%H%M%S}.json.gz"
    await say(f"current graph saved first: {await backup_graph(repo.db, safety)} rows in {safety}")
    async with repo.db.acquire() as c:
        has_news = await c.fetchval("SELECT to_regclass('news_watch') IS NOT NULL")
        watch = await c.fetch("SELECT id, entity_id FROM news_watch") if has_news else []
        async with c.transaction():
            await c.execute("DELETE FROM entities")   # cascades to relations, evidence, news links
            for t in TABLES:
                rows = data[t]
                for i in range(0, len(rows), batch):
                    await c.execute(f"INSERT INTO {t} SELECT * FROM jsonb_populate_recordset(NULL::{t}, $1::jsonb)",
                                    json.dumps(rows[i:i + batch], default=str))
                await c.execute(f"SELECT setval(pg_get_serial_sequence('{t}','id'), "
                                f"GREATEST((SELECT COALESCE(max(id), 0) FROM {t}), 1))")
                await say(f"{t}: {len(rows)} restored")
            ids = {e["id"] for e in data["entities"]}
            for w in watch:
                if w["entity_id"] in ids:
                    await c.execute("UPDATE news_watch SET entity_id=$1 WHERE id=$2", w["entity_id"], w["id"])
    relinked = 0
    if has_news:
        from . import news_intel
        relinked = await news_intel.relink_all(repo)
        await say(f"news: {relinked} entity link(s) rebuilt")
    return {"restored": {t: len(data[t]) for t in TABLES}, "safety_backup": str(safety), "news_links": relinked}
