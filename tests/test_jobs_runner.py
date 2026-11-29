"""The Python job runner: claims a queued job of its kinds, records the result or the error (with retry)."""
import json

from dixie import jobs_runner
from tests.test_analysis import _setup


async def test_run_one_done_and_failed(dsn, monkeypatch, tmp_path):
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async def ok(repo, rag, ws, args):
            return {"summary": f"did {args.get('n')}"}

        async def boom(repo, rag, ws, args):
            raise RuntimeError("feed down")
        monkeypatch.setattr(jobs_runner, "KINDS", {"t.ok": ok, "t.boom": boom})
        async with db.acquire() as c:
            a = await c.fetchval("INSERT INTO jobs(kind, args) VALUES('t.ok', '{\"n\": 3}') RETURNING id")
            b = await c.fetchval("INSERT INTO jobs(kind) VALUES('t.boom') RETURNING id")
            await c.execute("INSERT INTO jobs(kind) VALUES('other.kind')")
        assert await jobs_runner.run_one(repo, rag, tmp_path, "me", ["t.ok", "t.boom"])
        assert await jobs_runner.run_one(repo, rag, tmp_path, "me", ["t.ok", "t.boom"])
        assert not await jobs_runner.run_one(repo, rag, tmp_path, "me", ["t.ok", "t.boom"])   # other.kind left
        async with db.acquire() as c:
            ra = await c.fetchrow("SELECT status, result FROM jobs WHERE id=$1", a)
            rb = await c.fetchrow("SELECT status, error, attempts, run_after > now() AS later FROM jobs WHERE id=$1", b)
        assert ra["status"] == "done" and json.loads(ra["result"])["summary"] == "did 3"
        assert rb["status"] == "queued" and "feed down" in rb["error"] and rb["attempts"] == 1 and rb["later"]
    finally:
        await db.close()


async def test_news_process_scores_saves_and_reports(dsn, monkeypatch, tmp_path):
    from dixie import news_intel, news_sightings, rss
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        seen = {}

        async def process_items(repo, ids, progress=None):
            seen["scored"] = ids
            return {"scored": len(ids), "linked": 1, "hits": []}

        async def save_item(repo, rag, item_id, collection, created_by="you"):
            seen.setdefault("saved", []).append((item_id, collection))
            return 1

        async def enabled(repo):
            return False
        monkeypatch.setattr(news_intel, "process_items", process_items)
        monkeypatch.setattr(rss, "save_item", save_item)
        monkeypatch.setattr(news_sightings, "enabled", enabled)
        res = await jobs_runner.run_news_process(repo, rag, tmp_path, {
            "new_ids": [5, 6], "auto": [{"feed": "F", "collection": "News reports", "ids": [6]}],
            "by_feed": {"F": 2}, "errors": [["G", "HTTPStatusError: 404"]], "feeds": 2})
        assert seen == {"scored": [5, 6], "saved": [(6, "News reports")]}
        assert res["summary"].startswith("news: 2 feed(s) checked, 2 new item(s), 1 saved to the library (F 2)")
        assert "1 failed: G: HTTPStatusError: 404" in res["summary"]
    finally:
        await db.close()


async def test_news_sightings_saves_then_extracts_without_classifying(dsn, monkeypatch, tmp_path):
    """run_news_sightings (kept for a rollback; news.sightings runs in Go now, internal/clijobs/newsjobs.go): the
    auto-collection saves and the sighting extraction, skipping the classification news.process has done. None of
    the news kinds are claimed by the Python runner."""
    from dixie import news_sightings, rss
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        seen = {}

        async def save_item(repo, rag, item_id, collection, created_by="you"):
            if item_id == 7:
                raise ValueError("paywalled")
            seen.setdefault("saved", []).append((item_id, collection))
            return 1

        async def run(repo, rag, limit=5, classify_first=True, **kw):
            seen["run"] = (limit, classify_first)
            return {"classified": 0, "processed": 2, "rows": 3, "queued": 4, "results": [], "placed": None}
        monkeypatch.setattr(rss, "save_item", save_item)
        monkeypatch.setattr(news_sightings, "run", run)
        res = await jobs_runner.run_news_sightings(repo, rag, tmp_path, {
            "auto": [{"feed": "F", "collection": "News reports", "ids": [6, 7]}], "limit": 5})
        assert seen == {"saved": [(6, "News reports")], "run": (5, False)}
        assert res["summary"] == ("news sightings: news: 1 saved to the library; 3 new sighting(s) from 2 item(s) "
                                  "(4 item(s) queued); 1 failed: F: could not save item 7: ValueError: paywalled")
        assert not {"news.sightings", "news.save", "news.process", "news.refresh"} & set(jobs_runner.KINDS)
        assert {"news.sightings", "news.save"} <= set(jobs_runner.ROLLBACK_KINDS)
    finally:
        await db.close()


async def test_cli_kind_runs_a_shell_command(dsn, monkeypatch, tmp_path):
    from dixie import cli
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        seen = {}

        async def fake_events(repo, rag, ws, a, progress=None, stop=None):
            seen["stop"] = stop()
            await progress("grouping sightings")
            await progress("events: 3 incidents")
            return {"events": 3}
        monkeypatch.setitem(cli.JOBS, "events", fake_events)
        async with db.acquire() as c:
            jid = await c.fetchval("INSERT INTO jobs(kind, args) VALUES('cli', $1::jsonb) RETURNING id", json.dumps({"argv": ["events"]}))
        assert await jobs_runner.run_one(repo, rag, tmp_path, "me", ["cli"])
        async with db.acquire() as c:
            r = await c.fetchrow("SELECT status, result, progress FROM jobs WHERE id=$1", jid)
        res = json.loads(r["result"])
        assert r["status"] == "done" and res["summary"] == "events: 3 incidents" and res["result"] == {"events": 3}
        assert json.loads(r["progress"])["lines"] == ["grouping sightings", "events: 3 incidents"] and seen["stop"] is False
        with __import__("pytest").raises(ValueError, match="not a job command"):
            await jobs_runner.run_cli(repo, rag, tmp_path, {"argv": []})
        with __import__("pytest").raises(ValueError, match="invalid choice"):
            await jobs_runner.run_cli(repo, rag, tmp_path, {"argv": ["web"]})       # the web UI is the Go server
        with __import__("pytest").raises(ValueError, match="invalid choice|unrecognized|required"):
            await jobs_runner.run_cli(repo, rag, tmp_path, {"argv": ["nosuch"]})
    finally:
        await db.close()


async def test_cli_jobs_queued_for_go_are_left_to_the_go_executor(dsn, monkeypatch, tmp_path):
    """internal/clijobs marks the cli jobs Go runs ("runner": "go"); this runner never claims them, nor backup.graph
    (the Go server's executor runs it now)."""
    from dixie import cli
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        ran = []

        async def fake_events(repo, rag, ws, a, progress=None, stop=None):
            ran.append(a.cmd)
            return 0
        monkeypatch.setitem(cli.JOBS, "events", fake_events)
        async with db.acquire() as c:
            go = await c.fetchval("INSERT INTO jobs(kind, args) VALUES('cli', $1::jsonb) RETURNING id",
                                  json.dumps({"argv": ["events"], "runner": "go"}))
            py = await c.fetchval("INSERT INTO jobs(kind, args) VALUES('cli', $1::jsonb) RETURNING id",
                                  json.dumps({"argv": ["events"]}))
        assert "backup.graph" not in jobs_runner.KINDS
        assert await jobs_runner.run_one(repo, rag, tmp_path, "me", ["cli"])
        assert not await jobs_runner.run_one(repo, rag, tmp_path, "me", ["cli"])
        async with db.acquire() as c:
            st = {r["id"]: r["status"] for r in await c.fetch("SELECT id, status FROM jobs")}
        assert st == {go: "queued", py: "done"} and ran == ["events"]
    finally:
        await db.close()


async def test_cli_import_from_a_web_upload(dsn, monkeypatch, tmp_path):
    """The job the Go server's /add/upload queues: import one file with the web's provenance; the FileResults
    come back as fields, so /add/status can read the document id and message."""
    from dixie import importer
    from dixie.importer import FileResult
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        seen = {}

        async def fake_import(repo_, rag_, root, workspace, opts=None, progress=None, stop=None):
            seen.update(root=str(root), collection=opts.collection, tags=opts.tags, folder_tags=opts.folder_tags,
                        created_by=opts.created_by)
            await progress("import: 1 file")
            return [FileResult(str(root), "imported", doc_id=12, title="My Report", message="9 pages")]
        monkeypatch.setattr(importer, "import_drop", fake_import)
        f = tmp_path / "My Report.pdf"
        f.write_bytes(b"%PDF-1.4")
        res = await jobs_runner.run_cli(repo, rag, tmp_path, {"argv": [
            "import", str(f), "--collection", "New coll", "--tag", "uap", "--no-folder-tags", "--created-by", "web upload"]})
        assert seen == {"root": str(f), "collection": "New coll", "tags": ["uap"], "folder_tags": False,
                        "created_by": "web upload"}
        assert res["result"][-1]["doc_id"] == 12 and res["result"][-1]["status"] == "imported"
        assert res["result"][-1]["message"] == "9 pages"
    finally:
        await db.close()


async def test_news_save_and_dossier_build_kinds(dsn, monkeypatch, tmp_path):
    from dixie import dossier, rss
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async def save_item(repo, rag, item_id, collection=None, created_by="you"):
            assert (item_id, collection) == (4, None)
            return 31
        monkeypatch.setattr(rss, "save_item", save_item)
        res = await jobs_runner.run_news_save(repo, rag, tmp_path, {"item_id": 4, "collection": ""})
        assert res == {"summary": "news item 4 saved as library doc 31", "item_id": 4, "document_id": 31}

        async with db.acquire() as c:
            jid = await c.fetchval("INSERT INTO jobs(kind, args, max_attempts) VALUES('dossier.build', $1::jsonb, 1) RETURNING id",
                                   json.dumps({"query": "Socorro 1964"}))

        async def build(repo, rag, ws, query, created_by="dossier", progress=None):
            await progress(f"gathering the reports for {query}…")
            if query == "nowhere":
                return {"error": "nothing in the library matches 'nowhere'"}
            return {"slug": "socorro", "label": "Socorro", "path": "/x/socorro.md", "doc_id": 9, "reports": 2,
                    "check": {"verified": 1}, "dropped": ["a sentence"], "markdown": "#"}
        monkeypatch.setattr(dossier, "build", build)
        # dossier.build runs in the Go executor (internal/clijobs/dossier.go); the Python handler is kept for a rollback
        assert "dossier.build" not in jobs_runner.KINDS and "dossier.build" in jobs_runner.ROLLBACK_KINDS
        res = await jobs_runner.run_dossier_build(repo, rag, tmp_path, {"query": "Socorro 1964", "_job_id": jid})
        async with db.acquire() as c:
            r = await c.fetchrow("SELECT status, progress FROM jobs WHERE id=$1", jid)
        assert res["slug"] == "socorro" and res["dropped"] == 1 and res["reports"] == 2
        assert json.loads(r["progress"])["lines"] == ["gathering the reports for Socorro 1964…"]
        with __import__("pytest").raises(ValueError, match="nothing in the library matches"):
            await jobs_runner.run_dossier_build(repo, rag, tmp_path, {"query": "nowhere"})
    finally:
        await db.close()
