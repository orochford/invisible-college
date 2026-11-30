"""One install, several research areas (profiles): the worker's tool bridge names the area (`profile`), the job
runner serves several (--profiles), and feature modules (dixie/modules.py) gate tools, presets, commands and
job work. Every database here is a throwaway one (the `dsn` fixtures)."""
import json
import uuid

import asyncpg
import pytest
from starlette.testclient import TestClient

from dixie import jobs_runner, modules, worker_api
from dixie.profile import load_profile
from tests.conftest import ADMIN_DSN
from tests.test_tool_bridge import _seed


@pytest.fixture
async def dsn2():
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


def test_shipped_profiles_have_their_modules():
    assert load_profile("invisible-college").features == {"core", "sightings", "uap-stats", "sky"}
    assert load_profile("esoteric").features == {"core", "texts"}
    assert load_profile(None).features == {"core"}                      # the stock (osint) profile
    assert modules.names() == ["core", "sightings", "uap-stats", "sky", "texts", "creatures", "osint"]
    with pytest.raises(ValueError, match="unknown feature module"):
        modules.parse_features(["ghosts"])
    eso = load_profile("esoteric")
    assert "Sightings module" in modules.refuse_command(eso, "geocode")
    assert "Sky module" in modules.refuse_command(eso, "catalog")
    assert modules.refuse_command(eso, "import") is None
    assert modules.refuse_command(load_profile("invisible-college"), "skycheck") is None


def test_modules_json_covers_every_command():
    from dixie import cli
    assert set(cli.COMMANDS) <= set(modules._map()["commands"])
    assert set(jobs_runner.KINDS) | set(jobs_runner.ROLLBACK_KINDS) <= set(modules._map()["job_kinds"])
    from dixie.tools import PRESETS
    assert set(PRESETS) <= set(modules._map()["presets"])


async def test_bridge_serves_each_area_from_its_own_database(dsn, dsn2, monkeypatch, tmp_path):
    aid = await _seed(dsn, monkeypatch, tmp_path)                        # UFO books, web token "webtok"
    db = await asyncpg.connect(dsn2)
    try:
        from dixie.db import Database
        from dixie.repo import Repo
        d2 = Database(dsn2)
        await d2.connect()
        await Repo(d2).seed_defaults()
        await d2.close()
        bid = await db.fetchval("INSERT INTO agents(name, tools) VALUES('scribe', ARRAY['list_collections', "
                                "'gematria', 'sighting_search']) RETURNING id")
        await db.execute("INSERT INTO collections(name, slug) VALUES('Hermetica', 'hermetica')")
        await db.execute("INSERT INTO settings(key, value) VALUES('web_token', 'esotok') "
                         "ON CONFLICT (key) DO UPDATE SET value=excluded.value")
    finally:
        await db.close()
    envs = worker_api.ToolEnvs(worker_api.ToolEnv("invisible-college", dsn=dsn, workspace=tmp_path),
                               {"esoteric": worker_api.ToolEnv("esoteric", dsn=dsn2, workspace=tmp_path / "eso")})
    with TestClient(worker_api.build_app(None, envs)) as c:
        w = {"x-dixie-web-token": "webtok"}
        # one web token for the install: the default area's, also for the other area's tools
        assert c.get("/tools?profile=esoteric", headers={"x-dixie-web-token": "esotok"}).status_code == 403
        eso = c.get("/tools?profile=esoteric", headers=w).json()
        names = {t["name"] for t in eso["tools"]}
        assert "gematria" in names and "list_collections" in names
        assert not names & {"sighting_search", "sighting_stats", "event_get", "sky_check"}
        assert "analysis" not in eso["presets"] and "sighting_search" not in eso["presets"]["read_only"]
        uap = c.get("/tools", headers=w).json()                       # no profile: the worker's own (UAP)
        names = {t["name"] for t in uap["tools"]}
        assert {"sighting_search", "sky_check"} <= names and "gematria" not in names   # esoteric's plugin stays there
        assert "analysis" in uap["presets"]
        assert eso["profile"] == "esoteric" and uap["profile"] == "invisible-college"   # Go checks the answer's area
        assert c.get("/tools?profile=nope", headers=w).status_code == 404
        assert c.get("/tools?profile=../etc", headers=w).status_code == 404

        call = {"agent_id": bid, "name": "list_collections", "args": {}, "profile": "esoteric"}
        r = c.post("/tools/call", headers=w, json=call).json()
        assert r["ok"] and "Hermetica" in r["output"] and "UFO books" not in r["output"]
        r = c.post("/tools/call", headers=w, json={"agent_id": aid, "name": "list_collections", "args": {}}).json()
        assert r["ok"] and "UFO books" in r["output"] and "Hermetica" not in r["output"]
        r = c.post("/tools/call", headers=w, json={**call, "name": "sighting_search", "args": {"query": "x"}}).json()
        assert not r["ok"] and "not available in this research area" in r["output"]
        r = c.post("/tools/call", headers=w, json={**call, "name": "gematria", "args": {"text": "אמת"}}).json()
        assert r["ok"], r
        assert c.post("/tools/call", headers=w, json={**call, "profile": "nope"}).status_code == 404
        # the agents of the area's profile.toml
        agents = c.get("/agent-defaults?profile=esoteric").json()["agents"]
        assert agents[0]["name"] == "scribe"


async def test_overrides_are_per_task():
    """Tool settings (enabled/approval) of one area's request never leak into a request for another: each
    request (an asyncio task) has its own."""
    import asyncio

    from dixie import tools as toolkit

    async def uap():
        toolkit.use_overrides({"list_tags": {"enabled": False}})
        await asyncio.sleep(0.02)
        return toolkit.is_enabled("list_tags")

    async def eso():
        toolkit.use_overrides({})
        await asyncio.sleep(0.01)
        return toolkit.is_enabled("list_tags")
    assert await asyncio.gather(uap(), eso()) == [False, True]


async def test_runner_gates_by_module(dsn, monkeypatch, tmp_path):
    from dixie import news_sightings, rss
    from tests.test_analysis import _setup
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    eso, uap = load_profile("esoteric"), load_profile("invisible-college")
    try:
        assert jobs_runner.area_kinds(eso, ["cli", "news.sightings", "dossier.build"]) == ["cli", "news.sightings",
                                                                                           "dossier.build"]
        ran = []

        async def fake_cli(repo, rag, ws, args):
            ran.append(args["argv"])
            return {"summary": "ran"}
        monkeypatch.setattr(jobs_runner, "KINDS", {**jobs_runner.KINDS, "cli": fake_cli})
        async with db.acquire() as c:
            j1 = await c.fetchval("INSERT INTO jobs(kind, args, max_attempts) VALUES('cli', $1, 1) RETURNING id",
                                  json.dumps({"argv": ["geocode", "--limit", "3"]}))
            j2 = await c.fetchval("INSERT INTO jobs(kind, args, max_attempts) VALUES('cli', $1, 1) RETURNING id",
                                  json.dumps({"argv": ["import", "x"]}))
        assert await jobs_runner.run_one(repo, rag, tmp_path, "me", ["cli"], eso)
        assert await jobs_runner.run_one(repo, rag, tmp_path, "me", ["cli"], eso)
        async with db.acquire() as c:
            r1 = await c.fetchrow("SELECT status, error FROM jobs WHERE id=$1", j1)
            r2 = await c.fetchrow("SELECT status FROM jobs WHERE id=$1", j2)
        assert r1["status"] == "failed" and "Sightings module, which is not enabled" in r1["error"]
        assert r2["status"] == "done" and ran == [["import", "x"]]

        # news.sightings in an area without sightings: the saves happen, the sighting extraction doesn't
        calls = []

        async def save_item(repo, rag, item_id, collection, created_by="you"):
            calls.append(("save", item_id))
            return 1

        async def enabled(repo):
            return True

        async def run(repo, rag, limit=5, classify_first=True):
            calls.append(("sightings", limit))
            return {"rows": 0, "processed": 0}
        monkeypatch.setattr(rss, "save_item", save_item)
        monkeypatch.setattr(news_sightings, "enabled", enabled)
        monkeypatch.setattr(news_sightings, "run", run)
        args = {"auto": [{"feed": "F", "collection": "News", "ids": [4]}], "limit": 2}
        await jobs_runner.run_news_sightings(repo, rag, tmp_path, {**args, "_no_sightings": True})
        assert calls == [("save", 4)]
        await jobs_runner.run_news_sightings(repo, rag, tmp_path, args)
        assert calls[1:] == [("save", 4), ("sightings", 2)]
        assert uap.features >= {"sightings"}
    finally:
        await db.close()


def test_runner_takes_several_profiles(monkeypatch):
    seen = {}

    async def serve_all(names, kinds, parallel=1):
        seen.update(names=names, kinds=kinds, parallel=parallel)
    monkeypatch.setattr(jobs_runner, "serve_all", serve_all)
    # dossier.build runs in the Go executor now: asked for, it is not taken (main keeps the kinds in KINDS)
    jobs_runner.main(["--profiles", "invisible-college,esoteric,flatline", "--kinds", "cli,dossier.build",
                      "--parallel", "2"])
    assert seen == {"names": ["invisible-college", "esoteric", None], "kinds": ["cli"], "parallel": 2}
    monkeypatch.setenv("DIXIE_PROFILES", "esoteric")
    jobs_runner.main([])
    assert seen["names"] == ["esoteric"] and "cli" not in seen["kinds"]


def test_runner_serves_one_loop_per_database():
    # invisible-college is DB dixie, esoteric dixie_esoteric; a second name on one database is dropped
    assert jobs_runner.distinct_databases(["invisible-college", "esoteric", "invisible-college"]) == [
        "invisible-college", "esoteric"]


async def test_serve_all_runs_every_area_behind_one_gate(monkeypatch):
    import asyncio
    seen = []

    async def serve(name, kinds, gate=None):
        seen.append((name, gate))
    monkeypatch.setattr(jobs_runner, "serve", serve)
    monkeypatch.setattr(jobs_runner, "distinct_databases", lambda names: names)
    await jobs_runner.serve_all(["a", "b"], ["cli"], parallel=1)
    assert [n for n, _ in seen] == ["a", "b"] and seen[0][1] is seen[1][1] and isinstance(seen[0][1], asyncio.Semaphore)


def test_cli_refuses_a_command_of_a_disabled_module(capsys, monkeypatch):
    from dixie import cli

    async def no_database(*a):           # the refusal comes first: never open (or create) a real database
        raise AssertionError("opened a database")
    monkeypatch.setattr(cli, "_env", no_database)
    assert cli.main(["--profile", "esoteric", "geocode"]) == 2
    assert "not enabled for the research area 'esoteric'" in capsys.readouterr().err


def test_stock_profile_features_from_the_environment(monkeypatch):
    monkeypatch.setenv("DIXIE_FEATURES", "sightings,sky")
    assert load_profile(None).features == {"core", "sightings", "sky"}
    monkeypatch.delenv("DIXIE_FEATURES")
    assert load_profile(None).features == {"core"}
