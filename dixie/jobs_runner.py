"""Executes queued jobs (table jobs) with the existing Python code, while those jobs aren't ported to Go.

    python -m dixie.jobs_runner --profile invisible-college

The Go server's scheduler enqueues feeds.check, news.refresh and backup.graph (as the TUI's timers used to run
them); this loop claims them with FOR UPDATE SKIP LOCKED, keeps the lease alive while working, and stores the
result. It wakes on NOTIFY dixie_jobs and also polls every 30 s. Same claim contract as internal/jobs (Go).
"""
from __future__ import annotations

import asyncio
import json
import logging
import os
import socket
import time

log = logging.getLogger("dixie.jobs")
LEASE = "2 minutes"


async def run_feeds_check(repo, rag, ws, args) -> dict:
    from . import feeds
    lines: list[str] = []

    async def keep(msg: str) -> None:
        lines.append(msg)
    res = await feeds.check(repo, rag, ws, only_due=True, progress=keep)
    news = [r for r in res if r.get("new") or r.get("error")]
    summary = "; ".join(f"{r['feed']}: {r.get('report') or r.get('error')}" for r in news)
    return {"feeds": len(res), "new_or_failed": news, "summary": summary or "nothing new", "log": lines[-20:]}


async def run_news_refresh(repo, rag, ws, args) -> dict:
    from . import rss
    res = await rss.refresh(repo, rag, only_due=True)
    out = {"summary": rss.describe_refresh(res) if res.get("new") else "nothing new"}
    sg = res.get("sightings") or {}
    if sg.get("rows"):
        from .news_sightings import describe as describe_sightings
        out["sightings"] = describe_sightings(sg)
    if res.get("hits"):
        from .news_intel import describe_hits
        out["watchlist"] = describe_hits(res["hits"])
    out["raw"] = json.loads(json.dumps(res, default=str))
    return out


async def run_news_process(repo, rag, ws, args) -> dict:
    """What rss.refresh does after fetching, for items the Go server fetched (job news.fetch): save items of
    feeds with an auto-collection, score/link/watch-match the new items, then a few sighting checks."""
    from . import news_intel, news_sightings, rss
    new_ids = [int(i) for i in args.get("new_ids") or []]
    out = {"new": len(new_ids), "saved": 0, "errors": list(args.get("errors") or []),
           "by_feed": args.get("by_feed") or {}, "hits": [],
           "feeds": args.get("feeds", 0)}
    for a in args.get("auto") or []:
        for item_id in a.get("ids") or []:
            try:
                await rss.save_item(repo, rag, int(item_id), a["collection"])
                out["saved"] += 1
            except Exception as exc:
                out["errors"].append([a.get("feed", "?"), f"could not save item {item_id}: {type(exc).__name__}: {exc}"])
    if new_ids:
        tri = await news_intel.process_items(repo, new_ids)
        out.update(scored=tri["scored"], linked=tri["linked"], hits=tri["hits"])
    try:
        if await news_sightings.enabled(repo):
            out["sightings"] = await news_sightings.run(repo, rag, limit=news_sightings.PER_REFRESH)
    except Exception as exc:
        out["sightings_error"] = f"{type(exc).__name__}: {exc}"
    res = {"summary": rss.describe_refresh(out)}
    sg = out.get("sightings") or {}
    if sg.get("rows"):
        res["sightings"] = news_sightings.describe(sg)
    if out.get("hits"):
        res["watchlist"] = news_intel.describe_hits(out["hits"])
    res["raw"] = json.loads(json.dumps(out, default=str))
    return res


async def run_backup_graph(repo, rag, ws, args) -> dict:
    from . import backup
    files = backup.list_backups(ws)
    if files and time.time() - max(f.stat().st_mtime for f in files) < 86400 and not args.get("force"):
        return {"summary": "skipped: the newest backup is less than a day old"}
    r = await backup.scheduled_backup(repo, ws)
    return {"summary": f"graph backed up ({r['rows']} rows)", **json.loads(json.dumps(r, default=str))}


KINDS = {"feeds.check": run_feeds_check, "news.refresh": run_news_refresh, "news.process": run_news_process,
         "backup.graph": run_backup_graph}


async def claim(conn, me: str, kinds: list[str]):
    return await conn.fetchrow(
        f"UPDATE jobs SET status='running', locked_by=$1, locked_until=now()+interval '{LEASE}', started_at=now(), "
        "attempts=attempts+1 WHERE id = (SELECT id FROM jobs WHERE status='queued' AND kind = ANY($2) "
        "AND run_after <= now() ORDER BY priority, id FOR UPDATE SKIP LOCKED LIMIT 1) RETURNING id, kind, args",
        me, kinds)


async def finish(conn, job_id: int, me: str, result: dict | None, error: str | None) -> None:
    if error is None:
        await conn.execute("UPDATE jobs SET status='done', result=$3::jsonb, error=NULL, finished_at=now(), "
                           "locked_by=NULL, locked_until=NULL WHERE id=$1 AND locked_by=$2",
                           job_id, me, json.dumps(result, default=str))
    else:
        await conn.execute(
            "UPDATE jobs SET status = CASE WHEN attempts < max_attempts AND NOT cancel_requested THEN 'queued' "
            "ELSE 'failed' END, run_after = now() + make_interval(secs => 30 * attempts * attempts), error=$3, "
            "finished_at = CASE WHEN attempts < max_attempts AND NOT cancel_requested THEN NULL ELSE now() END, "
            "locked_by=NULL, locked_until=NULL WHERE id=$1 AND locked_by=$2", job_id, me, error[:4000])


async def run_one(repo, rag, ws, me: str, kinds: list[str]) -> bool:
    """Claim and run one job; False when nothing was ready."""
    async with repo.db.acquire() as c:
        row = await claim(c, me, kinds)
    if not row:
        return False
    fn = KINDS[row["kind"]]
    from . import usage
    await usage.load_prices(repo)       # prices may have changed in System → Models
    args = json.loads(row["args"]) if isinstance(row["args"], str) else (row["args"] or {})

    async def heartbeat():
        while True:
            await asyncio.sleep(30)
            async with repo.db.acquire() as c:
                await c.execute(f"UPDATE jobs SET locked_until=now()+interval '{LEASE}' WHERE id=$1 AND locked_by=$2",
                                row["id"], me)
    hb = asyncio.create_task(heartbeat())
    started = time.monotonic()
    try:
        result, error = await fn(repo, rag, ws, args), None
    except Exception as exc:  # recorded on the job; the queue retries with back-off
        result, error = None, f"{type(exc).__name__}: {exc}"
        log.exception("job %s %s failed", row["id"], row["kind"])
    finally:
        hb.cancel()
    async with repo.db.acquire() as c:
        await finish(c, row["id"], me, result, error)
    log.info("job %s %s %s in %.1fs: %s", row["id"], row["kind"], "failed" if error else "done",
             time.monotonic() - started, error or (result or {}).get("summary", ""))
    return True


async def serve(profile_name: str | None, kinds: list[str]) -> None:
    import asyncpg

    from .cli import _env
    db, repo, rag, ws = await _env(profile_name)
    me = f"py:{socket.gethostname()}:{os.getpid()}"
    wake = asyncio.Event()
    listener = await asyncpg.connect(db.dsn)
    await listener.add_listener("dixie_jobs", lambda *a: wake.set())
    log.info("job runner %s on %s for %s", me, profile_name or "default", ", ".join(kinds))
    try:
        while True:
            while await run_one(repo, rag, ws, me, kinds):
                pass
            wake.clear()
            try:
                await asyncio.wait_for(wake.wait(), timeout=30)
            except asyncio.TimeoutError:
                pass
    finally:
        await listener.close()
        await db.close()


def main(argv: list[str] | None = None) -> None:
    import argparse
    p = argparse.ArgumentParser(prog="dixie-jobs")
    p.add_argument("--profile", "-p", default=os.environ.get("DIXIE_PROFILE"))
    p.add_argument("--kinds", default=",".join(KINDS), help="comma-separated job kinds to run")
    a = p.parse_args(argv)
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(name)s %(message)s")
    kinds = [k for k in a.kinds.split(",") if k in KINDS]
    asyncio.run(serve(a.profile, kinds))


if __name__ == "__main__":
    main()
