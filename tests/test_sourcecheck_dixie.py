"""Dixie's host for the vendored source-check package: citation extraction, stored-text checks,
the agent tools, and the append-only tables. No network: the cited host does not resolve."""
import asyncpg
import pytest

from dixie import sourcecheck_host as sch
from dixie import tools as T
from dixie.db import Database
from dixie.models import Agent
from dixie.rag import RAG
from dixie.repo import Repo
from dixie.sources import Page, Source


def test_citations_from_text_ported_from_monolith_hook():
    content = ("# Heading\n\n"
               "**Huntbase (UK-based)** says TA416 stayed hidden for 600+ days ([Huntbase post](https://bsky.app/profile/h/post/1)). "
               "They market at BSidesLondon ([Huntbase announcement](https://bsky.app/profile/h/post/2)).\n\n"
               "See the [Market briefing](https://bugfixing.aunoo.ai/api/report.html) for more context on this.")
    cits = sch.citations_from_text(content, own_hosts=["aunoo.ai"])
    assert [c["url"] for c in cits] == ["https://bsky.app/profile/h/post/1", "https://bsky.app/profile/h/post/2"]
    assert cits[0]["claim"] == "Huntbase (UK-based) says TA416 stayed hidden for 600+ days."
    assert cits[0]["title"] == "Huntbase post"
    assert cits[1]["claim"].startswith("They market at BSidesLondon")
    assert sch.citations_from_text("plain answer, no links at all") == []


async def test_stored_document_verifies_and_tables_are_append_only(dsn, monkeypatch):
    import dixie.llm as llm
    from dixie.config import settings

    async def fake_embed(model, texts):
        return [[float((i + len(t)) % 7) for i in range(settings.dixie_embedding_dim)] for t in texts]

    monkeypatch.setattr(llm, "embed", fake_embed)
    db = Database(dsn)
    await db.connect()
    try:
        repo = Repo(db)
        body = ("Senate hears UAP testimony. " + "David Grusch told the House Oversight subcommittee on 26 July 2023 "
                "that the government holds 'non-human biologics'. Lawmakers asked about 1,200 reported incidents. " * 4)
        await RAG(repo).ingest_source(Source(title="Senate hears UAP testimony", kind="web",
                                             url="https://library.invalid/uap-hearing", pages=[Page("1", body)]))
        agent = Agent(id=1, name="tester", model=None, system_prompt="", tools=list(T.VERIFY))

        async def yes(*a):
            return True

        ctx = T.ToolContext(repo=repo, rag=None, workspace=settings.workspace_path, agent=agent,
                            default_model=None, approve=yes)
        text = ("David Grusch told a House subcommittee that the government holds non-human biologics "
                "([Senate hears UAP testimony](https://library.invalid/uap-hearing)).")
        ok, out, _ = await T.execute(ctx, "check_text", {"text": text})
        assert ok, out
        assert '"verdict": "partial"' in out or '"verdict": "verified"' in out
        ok, out, _ = await T.execute(ctx, "check_sources", {"citations": [{
            "url": "https://library.invalid/uap-hearing",
            "claim": "Grusch said the government holds non-human biologics.",
            "quote": "the government holds 'non-human biologics'"}]})
        assert ok and '"verdict": "verified"' in out and "stored" in out
        ok, out, _ = await T.execute(ctx, "check_sources", {"citations": [{
            "url": "https://library.invalid/uap-hearing", "claim": "Grusch said 3,400 incidents were reported."}]})
        assert ok and '"verdict": "unsupported"' in out

        conn = await asyncpg.connect(dsn)
        try:
            assert await conn.fetchval("SELECT count(*) FROM source_check_runs") == 3
            with pytest.raises(asyncpg.RaiseError):
                await conn.execute("DELETE FROM source_checks")
        finally:
            await conn.close()
    finally:
        await db.close()
