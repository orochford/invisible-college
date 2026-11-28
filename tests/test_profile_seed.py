"""Profiles seed their agents next to the stock ones (cli._env -> Repo.seed_defaults), once."""
from dixie.db import Database
from dixie.profile import load_profile
from dixie.repo import Repo


async def test_invisible_college_seeds_its_agents_once(dsn):
    p = load_profile("invisible-college")
    assert p.default_agent == "curator" and p.conversation == "college" and p.database == "dixie"
    db = Database(dsn)
    await db.connect()
    try:
        repo = Repo(db)
        await repo.seed_defaults()                       # the stock instance first, sharing the database
        await repo.seed_defaults(p.agents or None, p.aliases or None, p.name, p.default_agent)
        names = {a.name for a in await repo.list_agents()}
        assert {"dixie", "osint", "curator", "archivist", "statistician", "skeptic", "copyist"} <= names
        skeptic = next(a for a in await repo.list_agents() if a.name == "skeptic")
        await repo.delete_agent(skeptic.id)
        await repo.seed_defaults(p.agents or None, p.aliases or None, p.name, p.default_agent)
        assert "skeptic" not in {a.name for a in await repo.list_agents()}   # a deleted agent stays deleted
    finally:
        await db.close()
