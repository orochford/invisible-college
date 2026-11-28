"""Library page: true totals, filters whose counts respect the other filters, paging, full-text search."""
import pytest
from starlette.datastructures import QueryParams

from dixie import web_library as wl
from dixie.db import Database
from dixie.rag import RAG
from dixie.repo import Repo

from test_collections import fake_embedder


@pytest.fixture
async def repo(dsn, monkeypatch, tmp_path):
    fake_embedder(monkeypatch)
    db = Database(dsn)
    await db.connect()
    r = Repo(db)
    await r.seed_defaults()
    rag = RAG(r, tmp_path / "ws")
    books = await r.ensure_collection("UFO books", "books")
    files = await r.ensure_collection("Files", "records")
    for i in range(60):
        await rag.ingest_text(f"case {i:02d}", f"mem://c{i}", f"report number {i} of lights", tags=["case"])
    await rag.ingest_text("Rendlesham diary", "mem://r", "Colonel Halt at Rendlesham Forest", tags=["uk"])
    docs = {d.title: d for d in await r.list_documents(limit=500)}
    await r.set_document_collection([docs["Rendlesham diary"].id], books.id)
    await r.set_document_collection([d.id for t, d in docs.items() if t.startswith("case")], files.id)
    async with db.acquire() as c:
        await c.execute("UPDATE documents SET published='1980-12-27' WHERE title='Rendlesham diary'")
    yield r
    await db.close()


async def run(repo, qs):
    f = wl.parse(QueryParams(qs))
    d = await wl.query(repo, f)
    return f, d, wl.render(f, d, "tok", "IC")


async def test_totals_paging_and_facets(repo):
    f, d, html = await run(repo, "t=tok")
    assert d["total"] == 61 and d["pages"] == 2 and len(d["rows"]) == 50
    assert "<b>61</b> documents" in html and "showing 1–50" in html and 'rel="next"' in html
    assert dict(d["c"]) == {"Files": 60, "UFO books": 1}
    f, d, html = await run(repo, "t=tok&page=2")
    assert len(d["rows"]) == 11 and 'rel="prev"' in html
    f, d, html = await run(repo, "t=tok&c=UFO+books")
    assert d["total"] == 1 and dict(d["c"]) == {"Files": 60, "UFO books": 1}     # own facet ignores itself
    assert dict(d["tag"]) == {"uk": 1} and "Clear all" in html and "<b>1</b> of 61 documents" in html


async def test_full_text_year_and_tag(repo):
    f, d, _ = await run(repo, "t=tok&q=Halt&in=text")
    assert [r["title"] for r in d["rows"]] == ["Rendlesham diary"]
    f, d, _ = await run(repo, "t=tok&q=Halt")                     # titles only: no match
    assert d["total"] == 0
    f, d, _ = await run(repo, "t=tok&y0=1975&y1=1985")
    assert d["total"] == 1
    f, d, html = await run(repo, "t=tok&tag=case&sort=added")
    assert d["total"] == 60 and 'value="added" selected' in html


async def test_badges_header_and_empty_state(repo):
    f, d, html = await run(repo, "t=tok")
    assert 'class="topbar"' in html and 'href="/?t=tok"' in html and 'class="pill dot h' in html
    f, d, html = await run(repo, "t=tok&q=Halt&c=Files")
    assert d["total"] == 0 and "Nothing matches" in html
    assert "in=text" in html and "keep the search, drop the filters" in html


def test_bad_input_is_ignored():
    f = wl.parse(QueryParams("t=x&page=abc&sort=drop&f=nonsense&y0=19"))
    assert f["page"] == 1 and f["sort"] == "title" and f["f"] == [] and f["y0"] is None
