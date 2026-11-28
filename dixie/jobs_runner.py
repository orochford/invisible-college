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


DEFAULT_TRIGGER_MESSAGE = ("The trigger \"{trigger}\" fired: {reason}.\n\n{events}\n\n"
                           "Look into these, using the library and your tools, and report briefly what matters and "
                           "what (if anything) should be done next.")
PROFILE = None      # the runner's profile (set by serve), for agent runs


async def run_agent_run(repo, rag, ws, args) -> dict:
    """Job agent.run, queued by an agent trigger (internal/web/triggers.go): one chat turn by the trigger's
    agent, written into the trigger's conversation (or a new one), with no one there to approve tools.
    The Go server runs this kind now (Server.AgentRunJob); the runner only takes it with --kinds agent.run."""
    from datetime import datetime, timezone

    from .web_chat import Turn, run_turn
    tid = int(args.get("trigger_id") or 0)
    async with repo.db.acquire() as c:
        tr = await c.fetchrow("SELECT t.*, a.name AS agent_name FROM agent_triggers t JOIN agents a ON a.id = t.agent_id "
                              "WHERE t.id=$1", tid)
        if tr is None:
            raise ValueError(f"trigger {tid} no longer exists")
        cid = tr["conversation_id"] if tr["conversation_mode"] == "thread" else None
        if cid is not None and not await c.fetchval("SELECT 1 FROM conversations WHERE id=$1", cid):
            cid = None
        if cid is None:
            stamp = "" if tr["conversation_mode"] == "thread" else " · " + datetime.now(timezone.utc).strftime("%-d %b %H:%M")
            cid = await c.fetchval("INSERT INTO conversations(title, agent_id, updated_at) VALUES($1, $2, now()) RETURNING id",
                                   f"⚡ {tr['name']}{stamp}", tr["agent_id"])
            if tr["conversation_mode"] == "thread":
                await c.execute("UPDATE agent_triggers SET conversation_id=$2 WHERE id=$1", tid, cid)
        else:
            await c.execute("UPDATE conversations SET agent_id=$2, updated_at=now() WHERE id=$1", cid, tr["agent_id"])
    events = [str(e) for e in (args.get("events") or [])]
    listing = "\n".join(f"- {e}" for e in events[:50]) or "- (no items: a scheduled run)"
    template = tr["message"].strip() or DEFAULT_TRIGGER_MESSAGE
    text = (template.replace("{events}", listing).replace("{count}", str(len(events)))
            .replace("{trigger}", tr["name"]).replace("{reason}", str(args.get("reason") or "")))
    if "{events}" not in template and events and tr["message"].strip():
        text += "\n\nNew items:\n" + listing
    text = f"[Automatic run · trigger “{tr['name']}”]\n\n" + text

    allow = bool(tr["allow_approval_tools"])
    refused: list[str] = []

    async def approve(agent, tool_name: str, tool_args: dict) -> bool:
        if not allow:
            refused.append(tool_name)
        return allow

    turn = Turn(cid)
    from .profile import load_profile
    profile = PROFILE or load_profile(None)
    await run_turn(repo, rag, ws, profile, cid, text, turn, approve)
    await turn.finish()
    final = "".join(e.get("v", "") for e in turn.events if e.get("t") == "text")
    errors = [str(e.get("v")) for e in turn.events if e.get("t") == "error"]
    calls = sum(1 for e in turn.events if e.get("t") == "call")
    if errors and not final.strip():
        raise RuntimeError("; ".join(errors)[:1000])
    summary = " ".join(final.split())[:240] or "(no text answer)"
    if refused:
        summary += f" — refused (needs approval): {', '.join(sorted(set(refused)))}"
    return {"summary": f"{tr['agent_name']}: {summary}", "conversation_id": cid, "tool_calls": calls,
            "refused": sorted(set(refused)), "errors": errors, "events": len(events)}


def _jsonable(v):
    """json.dumps default for job results: dataclasses (an import's FileResults) as their fields, else str."""
    import dataclasses
    if dataclasses.is_dataclass(v) and not isinstance(v, type):
        return dataclasses.asdict(v)
    return str(v)


def _progress_lines(repo, job_id):
    """A progress callback that keeps the job's last lines in jobs.progress ({"lines": [...]}, flushed at most
    every 2 s), as run_cli does; the web pages show the newest one."""
    lines: list[str] = []
    state = {"flushed": 0.0}

    async def progress(msg: str) -> None:
        lines.append(str(msg))
        del lines[:-200]
        if job_id and time.monotonic() - state["flushed"] > 2:
            state["flushed"] = time.monotonic()
            async with repo.db.acquire() as c:
                await c.execute("UPDATE jobs SET progress = jsonb_build_object('lines', $2::jsonb) WHERE id=$1",
                                job_id, json.dumps(lines))
    progress.lines = lines
    return progress


async def run_news_save(repo, rag, ws, args) -> dict:
    """Job news.save, queued by the news page's "Save to library" (internal/web/pages_news_write.go): fetch the
    item's article into the library (rss.save_item: parsing and embeddings)."""
    from . import rss
    item_id = int(args["item_id"])
    doc_id = await rss.save_item(repo, rag, item_id, args.get("collection") or None)
    return {"summary": f"news item {item_id} saved as library doc {doc_id}", "item_id": item_id, "document_id": doc_id}


async def run_dossier_build(repo, rag, ws, args) -> dict:
    """Job dossier.build, queued by the Dossiers page (internal/web/pages_dossier_write.go): resolve the incident,
    gather its reports, write and check the summary, keep the dossier (dossier.build). An ambiguous or unknown
    incident fails the job with the reason."""
    from . import dossier
    progress = _progress_lines(repo, args.get("_job_id"))
    res = await dossier.build(repo, rag, ws, str(args.get("query") or ""), created_by=args.get("created_by") or "web",
                              progress=progress)
    if "choices" in res or "error" in res:
        raise ValueError(res.get("error") or "the incident is ambiguous; pick one first")
    return {"summary": f"dossier {res['label']}: {res['reports']} report(s)", "slug": res["slug"], "label": res["label"],
            "check": res["check"], "dropped": len(res["dropped"]), "reports": res["reports"], "doc_id": res.get("doc_id"),
            "path": res["path"]}


async def run_cli(repo, rag, ws, args) -> dict:
    """Job cli: one of the shell commands (`dixie job import …` from the Go binary queues it), run in this
    process with the runner's profile. Output lines go into the job's progress as they come; a cancel request
    stops it at the next checkpoint."""
    import argparse

    from . import cli
    argv = [str(x) for x in (args.get("argv") or [])]
    if not argv or argv[0] in ("web",):
        raise ValueError(f"not a job command: {argv[:1]}")

    class Parser(argparse.ArgumentParser):
        def error(self, message):            # report bad arguments on the job instead of exiting the runner
            raise ValueError(f"{self.prog}: {message}")
    a = cli._finish(cli.build_parser(Parser).parse_args(argv))
    job_id = args.get("_job_id")
    lines: list[str] = []
    state = {"cancel": False, "flushed": 0.0}

    async def progress(msg: str) -> None:
        lines.append(str(msg))
        del lines[:-400]
        if job_id and time.monotonic() - state["flushed"] > 2:
            state["flushed"] = time.monotonic()
            async with repo.db.acquire() as c:
                state["cancel"] = bool(await c.fetchval(
                    "UPDATE jobs SET progress = jsonb_build_object('lines', $2::jsonb) WHERE id=$1 RETURNING cancel_requested",
                    job_id, json.dumps(lines[-200:])))

    result = await cli.JOBS[a.cmd](repo, rag, ws, a, progress=progress, stop=lambda: state["cancel"])
    if job_id:
        async with repo.db.acquire() as c:
            await c.execute("UPDATE jobs SET progress = jsonb_build_object('lines', $2::jsonb) WHERE id=$1",
                            job_id, json.dumps(lines[-200:]))
    return {"summary": lines[-1] if lines else f"{a.cmd}: done", "command": argv,
            "result": json.loads(json.dumps(result, default=_jsonable)) if isinstance(result, (dict, list, int, float, str)) else None}


async def run_backup_graph(repo, rag, ws, args) -> dict:
    from . import backup
    files = backup.list_backups(ws)
    if files and time.time() - max(f.stat().st_mtime for f in files) < 86400 and not args.get("force"):
        return {"summary": "skipped: the newest backup is less than a day old"}
    r = await backup.scheduled_backup(repo, ws)
    return {"summary": f"graph backed up ({r['rows']} rows)", **json.loads(json.dumps(r, default=str))}


KINDS = {"feeds.check": run_feeds_check, "news.refresh": run_news_refresh, "news.process": run_news_process,
         "news.save": run_news_save, "dossier.build": run_dossier_build,
         "backup.graph": run_backup_graph, "agent.run": run_agent_run, "cli": run_cli}
# Not run unless asked for with --kinds: cli has its own lane, and agent.run (trigger turns) moved to the Go server's
# job executor (internal/web/chat_trigger.go); run_agent_run stays for a Python-only setup.
NOT_DEFAULT = {"cli", "agent.run", "dossier.build"}   # long ones run in the jobs-heavy lane; agent.run is Go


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
    args = {**args, "_job_id": row["id"]}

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
    from .profile import load_profile
    global PROFILE
    PROFILE = load_profile(profile_name)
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
    p.add_argument("--kinds", default=",".join(k for k in KINDS if k not in NOT_DEFAULT),
                   help="comma-separated job kinds to run (long shell commands, kind cli, run in their own lane; "
                        "agent.run runs in the Go server)")
    a = p.parse_args(argv)
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(name)s %(message)s")
    kinds = [k for k in a.kinds.split(",") if k in KINDS]
    asyncio.run(serve(a.profile, kinds))


if __name__ == "__main__":
    main()
