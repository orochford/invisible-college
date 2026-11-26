"""Feeds: source pages watched for new files (a new PURSUE release, a new AARO case), checked on demand or on a
schedule. A check lists the files the page links to, downloads only links it hasn't seen before, imports them
into the feed's collection, and runs the processing chain on what arrived: graph, sightings, places, sky checks
and events. Every link a feed has seen is remembered, so files deleted after unpacking (release ZIPs) are not
fetched again; `--baseline` records what a page links to now without downloading, for sources imported before
the feed existed.

Schedules: the app checks feeds that are due every few minutes while it runs, and `dixie watch check --due` does
the same headless (cron or a systemd timer). A Postgres advisory lock keeps two checkers from running at once.
"""
from __future__ import annotations

import argparse
import re
from datetime import datetime, timedelta, timezone
from pathlib import Path

LOCK_KEY = 0x0D1C5EE5           # pg advisory lock: one feed checker at a time per database
SEED = [
    {"name": "pursue", "url": "https://www.war.gov/ufo/", "collection": "PURSUE releases",
     "match": r"\.(zip|pdf|mp4|mov|jpe?g|png)(\?|$)", "every_hours": 24},
    {"name": "aaro-imagery", "url": "https://www.aaro.mil/UAP-Cases/Official-UAP-Imagery/",
     "collection": "AARO imagery", "match": None, "every_hours": 24},
]


async def ensure_tables(repo) -> None:
    async with repo.db.acquire() as c:
        await c.execute("""
            CREATE TABLE IF NOT EXISTS feeds (
                id SERIAL PRIMARY KEY, name TEXT UNIQUE NOT NULL, url TEXT NOT NULL, collection TEXT NOT NULL,
                match TEXT, follow TEXT, every_hours REAL NOT NULL DEFAULT 24, enabled BOOLEAN NOT NULL DEFAULT true,
                last_checked TIMESTAMPTZ, last_new INTEGER, last_error TEXT, last_report TEXT,
                created_at TIMESTAMPTZ NOT NULL DEFAULT now());
            CREATE TABLE IF NOT EXISTS feed_links (
                feed_id INTEGER NOT NULL REFERENCES feeds(id) ON DELETE CASCADE, url TEXT NOT NULL,
                first_seen TIMESTAMPTZ NOT NULL DEFAULT now(), status TEXT NOT NULL,
                PRIMARY KEY (feed_id, url));""")


async def list_feeds(repo) -> list[dict]:
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        return [dict(r) for r in await c.fetch(
            "SELECT f.*, (SELECT count(*) FROM feed_links l WHERE l.feed_id=f.id) AS seen FROM feeds f ORDER BY name")]


async def add_feed(repo, name: str, url: str, collection: str, match: str | None = None, follow: str | None = None,
                   every_hours: float = 24) -> dict:
    await ensure_tables(repo)
    if match:
        re.compile(match)
    async with repo.db.acquire() as c:
        row = await c.fetchrow(
            "INSERT INTO feeds(name,url,collection,match,follow,every_hours) VALUES($1,$2,$3,$4,$5,$6) "
            "ON CONFLICT(name) DO UPDATE SET url=EXCLUDED.url, collection=EXCLUDED.collection, match=EXCLUDED.match, "
            "follow=EXCLUDED.follow, every_hours=EXCLUDED.every_hours RETURNING *",
            name, url, collection, match, follow, every_hours)
    return dict(row)


async def set_enabled(repo, name: str, enabled: bool) -> bool:
    async with repo.db.acquire() as c:
        return (await c.execute("UPDATE feeds SET enabled=$2 WHERE name=$1", name, enabled)) == "UPDATE 1"


async def remove_feed(repo, name: str) -> bool:
    async with repo.db.acquire() as c:
        return (await c.execute("DELETE FROM feeds WHERE name=$1", name)) == "DELETE 1"


def due(feed: dict, now: datetime | None = None) -> bool:
    now = now or datetime.now(timezone.utc)
    return feed["enabled"] and (feed["last_checked"] is None or
                                feed["last_checked"] + timedelta(hours=feed["every_hours"]) <= now)


async def _links(feed: dict, into: Path, progress) -> list[str]:
    from .fetcher import fetch_listing
    res = await fetch_listing(feed["url"], into, follow=feed.get("follow"), max_pages=20, progress=None,
                              dry_run=True, match=feed.get("match"))
    return list(dict.fromkeys(res["links"]))


async def check_feed(repo, rag, workspace: Path, feed: dict, baseline: bool = False, process: bool = True,
                     progress=None) -> dict:
    """Check one feed. Returns {new, downloaded, imported, report}."""
    from .fetcher import fetch_listing
    from .research import slugify

    async def say(m: str) -> None:
        if progress:
            await progress(f"[{feed['name']}] {m}")

    into = workspace / "collections" / slugify(feed["collection"], 60)
    try:
        links = await _links(feed, into, progress)
    except Exception as exc:
        await _record(repo, feed, 0, f"{type(exc).__name__}: {exc}", None)
        await say(f"could not read {feed['url']}: {type(exc).__name__}: {exc}")
        return {"new": 0, "error": str(exc)}
    async with repo.db.acquire() as c:
        seen = {r["url"] for r in await c.fetch("SELECT url FROM feed_links WHERE feed_id=$1", feed["id"])}
    new = [u for u in links if u not in seen]
    if baseline:
        async with repo.db.acquire() as c:
            await c.executemany("INSERT INTO feed_links(feed_id,url,status) VALUES($1,$2,'baseline') "
                                "ON CONFLICT DO NOTHING", [(feed["id"], u) for u in new])
        report = f"baseline: {len(links)} link(s) recorded as already seen; nothing downloaded"
        await _record(repo, feed, 0, None, report)
        await say(report)
        return {"new": 0, "baseline": len(new), "report": report}
    if not new:
        report = f"nothing new ({len(links)} link(s), all seen before)"
        await _record(repo, feed, 0, None, report)
        await say(report)
        return {"new": 0, "report": report}
    await say(f"{len(new)} new link(s): " + ", ".join(Path(u.split("?")[0]).name for u in new[:8])
              + (" …" if len(new) > 8 else ""))
    exact = "^(" + "|".join(re.escape(u) for u in new) + ")$"
    res = await fetch_listing(feed["url"], into, follow=feed.get("follow"), max_pages=20, max_mb=8000,
                              progress=say, match=exact)
    failed = {link for link, _ in res["failed"]}
    async with repo.db.acquire() as c:
        await c.executemany("INSERT INTO feed_links(feed_id,url,status) VALUES($1,$2,$3) ON CONFLICT DO NOTHING",
                            [(feed["id"], u, "failed" if u in failed else "downloaded")
                             for u in new if u not in failed])
    report = [f"{len(new)} new link(s), {len(res['downloaded'])} downloaded, {len(failed)} failed"]
    imported = 0
    if res["downloaded"] and process:
        imported, chain = await process_collection(repo, rag, workspace, feed["collection"], into, say)
        report += [f"{imported} document(s) imported"] + chain
    text = "; ".join(report)
    await _record(repo, feed, len(new), (f"{len(failed)} download(s) failed" if failed else None), text)
    await say(text)
    return {"new": len(new), "downloaded": len(res["downloaded"]), "imported": imported, "report": text}


async def process_collection(repo, rag, workspace: Path, collection: str, folder: Path, say) -> tuple[int, list[str]]:
    """Import a folder into the collection, then graph, sightings, places, sky checks and events on what's new."""
    from . import cli
    a = argparse.Namespace(path=str(folder), collection=collection, kind=None, copy=None, tag=[], graph=False,
                           graph_pages=40, ocr="local", no_vision=False, no_transcribe=False, max_frames=24,
                           no_folder_tags=True, reverse=False, source_url=None, profile=None)
    results = await cli.job_import(repo, rag, workspace, a, say)
    imported = sum(1 for r in results or [] if getattr(r, "status", "") == "imported")
    return imported, await run_chain(repo, rag, workspace, collection, say)


async def run_chain(repo, rag, workspace: Path, collection: str, say) -> list[str]:
    """Graph, sightings, places, sky checks and events for a collection's documents that haven't had them."""
    from .datasets import rebuild_graph
    from .events import build_events, review_near_misses
    from .geocode import geocode_sightings
    from .sightings import GLM_FAST, GLM_SLOW, extract_sightings
    from .skycheck import run_sky_checks
    out: list[str] = []
    coll = await repo.get_collection(collection)
    if not coll:
        raise ValueError(f"no collection '{collection}'")
    g = await rebuild_graph(repo, rag, workspace, coll, None, say, 5000 if coll.kind == "books" else 400, 8,
                            False, model="small", parallel_pages=True)
    out.append(g)
    s = await extract_sightings(repo, coll, GLM_FAST, 6, False, progress=say, fallback=GLM_SLOW)
    out.append(f"{s['rows']} sighting(s) from {s['done']} document(s)")
    geo = await geocode_sightings(repo, progress=None)
    out.append(f"{geo['rows']} placed")
    sky = await run_sky_checks(repo, progress=None)
    out.append(f"{sky['done']} sky check(s)")
    try:
        from .families import assign_new
        fa = await assign_new(repo)
        out.append(f"{fa.get('assigned', 0)} placed in report families")
    except Exception as exc:                 # placing is a follow-up; never fail the chain over it
        out.append(f"report families: {type(exc).__name__}: {exc}")
    rv = await review_near_misses(repo, progress=None)
    ev = rv if "events" in rv else await build_events(repo)
    out.append(f"{ev.get('multi_document', '?')} incidents in 2+ documents")
    return out


async def _record(repo, feed: dict, n_new: int, error: str | None, report: str | None) -> None:
    async with repo.db.acquire() as c:
        await c.execute("UPDATE feeds SET last_checked=now(), last_new=$2, last_error=$3, last_report=coalesce($4, "
                        "last_report) WHERE id=$1", feed["id"], n_new, error, report)


async def check(repo, rag, workspace: Path, names: list[str] | None = None, only_due: bool = False,
                baseline: bool = False, progress=None) -> list[dict]:
    """Check the named feeds (or all enabled, or only those due), one checker at a time per database."""
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        got = await c.fetchval("SELECT pg_try_advisory_lock($1)", LOCK_KEY)
        if not got:
            if progress:
                await progress("another feed check is running; skipped")
            return []
        try:
            feeds = await list_feeds(repo)
            if names:
                missing = set(names) - {f["name"] for f in feeds}
                if missing and progress:
                    await progress(f"no feed named {', '.join(sorted(missing))}")
                feeds = [f for f in feeds if f["name"] in names]
            else:
                feeds = [f for f in feeds if f["enabled"] and (not only_due or due(f))]
            out = []
            for f in feeds:
                out.append({"feed": f["name"], **await check_feed(repo, rag, workspace, f, baseline=baseline,
                                                                   progress=progress)})
            return out
        finally:
            await c.execute("SELECT pg_advisory_unlock($1)", LOCK_KEY)


def describe(feeds: list[dict]) -> str:
    if not feeds:
        return "no feeds yet: `watch add <name> <page URL> -c <collection>`"
    lines = []
    for f in feeds:
        last = f["last_checked"].strftime("%Y-%m-%d %H:%M") if f["last_checked"] else "never"
        nxt = ("off" if not f["enabled"] else "due now" if due(f) else
               (f["last_checked"] + timedelta(hours=f["every_hours"])).strftime("%Y-%m-%d %H:%M"))
        lines.append(f"- **{f['name']}** → {f['collection']} · every {f['every_hours']:g} h · last check {last} · "
                     f"next {nxt} · {f['seen']} link(s) seen\n  {f['url']}"
                     + (f"\n  last: {f['last_report']}" if f.get("last_report") else "")
                     + (f"\n  error: {f['last_error']}" if f.get("last_error") else ""))
    return "\n".join(lines)
