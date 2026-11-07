"""Collections (datasets), scoped search, books metadata, migration, export, and the Library tab."""
import json
from pathlib import Path

import pytest

from dixie import books
from dixie.db import Database
from dixie.importer import ImportOptions, import_drop
from dixie.rag import RAG
from dixie.repo import Repo

FIX = Path(__file__).parent / "fixtures"


def fake_embedder(monkeypatch):
    import dixie.llm as llm
    from dixie.config import settings
    dim = settings.dixie_embedding_dim

    async def embed(model, texts):
        out = []
        for t in texts:
            v = [0.0] * dim
            for w in t.lower().split():
                v[hash(w) % dim] += 1.0
            v[0] += 0.01
            out.append(v)
        return out
    monkeypatch.setattr(llm, "embed", embed)


@pytest.fixture
async def env(dsn, monkeypatch, tmp_path):
    fake_embedder(monkeypatch)
    db = Database(dsn)
    await db.connect()
    repo = Repo(db)
    await repo.seed_defaults()
    yield repo, RAG(repo, tmp_path / "ws"), tmp_path
    await db.close()


def book_pdf(path: Path, isbn: str = "0-306-40615-2") -> Path:
    import pymupdf
    doc = pymupdf.open()
    texts = ["The Hynek Report", f"Copyright © 1977 by J. Allen Hynek\nISBN {isbn}\nAll rights reserved.",
             "Chapter One. Close encounters of the first kind are sightings at close range.",
             "Chapter Two. Project Blue Book collected 12,618 reports."]
    for t in texts:
        page = doc.new_page()
        page.insert_text((72, 72), t)
    doc.set_page_labels([{"startpage": 0, "prefix": "", "style": "r", "firstpagenum": 1},
                         {"startpage": 2, "prefix": "", "style": "D", "firstpagenum": 1}])
    doc.set_metadata({"title": "The Hynek UFO Report", "author": "J. Allen Hynek",
                      "creationDate": "D:20190105000000"})
    doc.save(path)
    return path


def test_isbn_and_copyright():
    assert books.isbn_valid("0-306-40615-2") == "0306406152"
    assert books.isbn_valid("978-0-306-40615-7") == "9780306406157"
    assert books.isbn_valid("978-0-306-40615-8") is None
    assert books.find_isbns("ISBN 0-306-40615-2 and 9780306406157") == ["0306406152", "9780306406157"]
    assert books.copyright_year("Copyright © 1972 by J. Allen Hynek. Reprinted 1998") == "1972"


def test_pdf_printed_page_labels_and_hints(tmp_path):
    from dixie.sources import read_pdf
    src = read_pdf(book_pdf(tmp_path / "b.pdf"))
    assert [p.label for p in src.pages] == ["i", "ii", "1", "2"]
    assert src.meta["printed_page_numbers"] is True
    assert src.meta["book"]["isbn"] == "0306406152" and src.meta["book"]["copyright_year"] == "1977"


async def test_collection_crud_stats_and_scoped_search(env):
    repo, rag, tmp = env
    a = await repo.ensure_collection("AARO imagery", "records", "official videos", "https://www.aaro.mil/")
    b = await repo.ensure_collection("UAP books", "books")
    assert (await repo.ensure_collection("aaro imagery")).id == a.id          # by name, case-insensitive
    assert (await repo.get_collection("aaro-imagery")).id == a.id             # by slug
    with pytest.raises(ValueError):
        await repo.update_collection(a.id, kind="nonsense")
    await rag.ingest_text("gimbal", "mem://gimbal", "Gimbal video rotating object over the ocean")
    await rag.ingest_text("hynek", "mem://hynek", "Hynek close encounters classification")
    for title, cid in (("gimbal", a.id), ("hynek", b.id)):
        doc = next(d for d in await repo.list_documents() if d.title == title)
        await repo.set_document_collection([doc.id], cid)
    cols = {c.name: c for c in await repo.list_collections()}
    assert cols["AARO imagery"].documents == 1 and cols["AARO imagery"].pages == 1
    assert cols["UAP books"].kinds == {"note": 1}
    hits = await rag.search("rotating object ocean", collections=[b.id])
    assert {h.document_title for h in hits} == {"hynek"}                      # filter holds even for a poor match
    rag.scope = [a.id]
    assert {h.document_title for h in await rag.search("close encounters")} == {"gimbal"}
    assert len(await rag.search("close encounters", collections=[])) == 2      # [] = whole library
    rag.scope = []
    loose = await repo.list_documents(no_collection=True)
    assert loose == []
    renamed = await repo.update_collection(b.id, name="Books on UAP", settings={"enrich": False})
    assert renamed.slug == "books-on-uap" and renamed.settings == {"enrich": False}
    assert await repo.delete_collection(a.id, with_documents=False) == 0
    assert (await repo.list_documents(no_collection=True))[0].title == "gimbal"
    assert await repo.delete_collection(b.id, with_documents=True) == 1
    assert [d.title for d in await repo.list_documents()] == ["gimbal"]


async def test_import_into_books_collection_with_lookup_and_copy(env, monkeypatch):
    repo, rag, tmp = env
    drop = tmp / "shelf"
    drop.mkdir()
    book_pdf(drop / "hynek.pdf")
    (drop / "skies.epub").write_bytes((FIX / "skies.epub").read_bytes())

    async def fake_lookup(isbn=None, title=None, author=None, limit=3):
        if isbn == "0306406152":
            return [{"title": "The Hynek UFO Report", "author": "J. Allen Hynek", "year": "1977",
                     "publisher": "Dell", "isbn": isbn, "subjects": ["Unidentified flying objects"], "key": "/works/OL1W"}]
        return [{"title": title, "author": "Someone Else", "year": "2001", "publisher": "Big House",
                 "isbn": None, "subjects": [], "key": "/works/OL2W"}]
    monkeypatch.setattr(books, "openlibrary_lookup", fake_lookup)
    await repo.ensure_collection("UAP books", "books", settings={"copy": True})
    res = await import_drop(repo, rag, drop, tmp / "ws", ImportOptions(collection="UAP books"))
    assert [r.status for r in res] == ["imported", "imported"]
    docs = {d.kind: d for d in await repo.list_documents()}
    pdf, epub = docs["pdf"], docs["epub"]
    assert pdf.published == "1977"                       # copyright page, not the 2019 scan date
    assert pdf.meta["book"]["publisher"] == "Dell" and pdf.meta["book"]["openlibrary"].endswith("OL1W")
    assert pdf.citation == "J. Allen Hynek, The Hynek UFO Report (1977)"
    assert epub.author == "B. Writer"                    # kept: a conflicting lookup only reports
    assert "differs (kept)" in next(r.message for r in res if r.path.endswith(".epub"))
    stored = tmp / "ws" / "collections" / "uap-books"
    assert (stored / "hynek.pdf").exists() and pdf.meta["original_path"] == str(stored / "hynek.pdf")
    pages = await repo.get_pages(pdf.id)
    assert [p[1] for p in pages] == ["i", "ii", "1", "2"]


async def test_duplicates_join_a_collection_and_health(env):
    repo, rag, tmp = env
    drop = tmp / "d"
    drop.mkdir()
    (drop / "a.txt").write_text("The ODNI preliminary assessment covered 144 reports.")
    (drop / "bad.pdf").write_bytes(b"not a pdf")
    await import_drop(repo, rag, drop, tmp / "ws", ImportOptions())                      # no collection
    res = await import_drop(repo, rag, drop, tmp / "ws", ImportOptions(collection="ODNI"))
    dup = next(r for r in res if r.path.endswith("a.txt"))
    assert dup.status == "duplicate" and "moved into ODNI" in dup.message
    c = await repo.get_collection("ODNI")
    assert c.documents == 1
    from dixie import datasets as ds
    h = ds.import_health(tmp / "ws", c.slug)
    assert [Path(r["path"]).name for r in h.failed] == ["bad.pdf"]
    card = ds.describe(c, tmp / "ws")
    assert "1 file(s) failed" in card and "bad.pdf" in card


async def test_migration_v12_turns_collection_tags_into_collections(env):
    repo, rag, tmp = env
    async with repo.db.acquire() as c:
        await c.execute("INSERT INTO documents(title, source, tags, meta) VALUES "
                        "('memo', 'x1', '{uap-2026,scans}', '{\"collection\": \"UAP 2026\"}'), "
                        "('report', 'x2', '{research-tic-tac,report}', '{}'), ('loose', 'x3', '{misc}', '{}')")
        await c.execute("UPDATE documents SET kind='report' WHERE title='report'")
        await c.execute("UPDATE settings SET value='11' WHERE key='seed_version'")
    await repo.seed_defaults()
    docs = {d.title: d for d in await repo.list_documents()}
    assert docs["memo"].collection_name == "UAP 2026" and docs["memo"].tags == ["scans"]
    assert docs["report"].collection_name == "Research"
    assert docs["loose"].collection_name is None


async def test_export_collection(env):
    repo, rag, tmp = env
    c = await repo.ensure_collection("Shelf", "books")
    doc_id, _, _ = await rag.ingest_target(str(FIX / "uap_notes.pdf"), [], "you", c.id)
    await repo.add_annotation(doc_id, 0, "Commander David Fravor led the intercept.", note="key witness",
                              kind="note", tags=["nimitz"])
    from dixie import datasets as ds
    out = await ds.export_collection(repo, tmp / "ws", (await repo.get_collection(c.id)))
    assert (out / "catalog.csv").read_text().count("\n") == 2
    marks = (out / "marks.md").read_text()
    assert "> Commander David Fravor led the intercept." in marks and "key witness" in marks and "#nimitz" in marks
    assert json.loads((out / "graph.json").read_text())["collection"] == "Shelf"


async def test_collection_tools(env):
    repo, rag, tmp = env
    from dixie.importer import operator_ctx
    from dixie.tools import execute
    ctx = operator_ctx(repo, rag, tmp / "ws")
    ctx.agent.tools += ["list_collections", "collection_info", "move_to_collection", "search_knowledge",
                        "list_documents"]
    await rag.ingest_text("note", "mem://n", "Grusch testified in July 2023")
    doc = (await repo.list_documents())[0]
    ok, out, _ = await execute(ctx, "move_to_collection", {"document_ids": [doc.id], "collection": "Hearings"})
    assert ok and "moved 1" in out
    ok, out, _ = await execute(ctx, "list_collections", {})
    assert "Hearings [records]: 1 docs" in out
    ok, out, _ = await execute(ctx, "search_knowledge", {"query": "Grusch", "collections": ["Hearings"]})
    assert ok and "note" in out
    ok, out, _ = await execute(ctx, "search_knowledge", {"query": "Grusch", "collections": ["Nope"]})
    assert not ok and "no collection" in out
    ok, out, _ = await execute(ctx, "list_documents", {"collection": "Hearings"})
    assert "in Hearings" in out


async def test_library_tab_and_commands(dsn, monkeypatch, tmp_path):
    from dixie.app import DixieApp
    from dixie.widgets.chat import ChatBubble
    from dixie.widgets.knowledge import KnowledgePane
    fake_embedder(monkeypatch)

    async def no_match(*a, **k):
        return []
    monkeypatch.setattr(books, "openlibrary_lookup", no_match)
    app = DixieApp(dsn=dsn)
    async with app.run_test(size=(180, 50)) as pilot:
        await pilot.pause()
        app.workspace = tmp_path / "ws"
        app.rag.workspace = app.workspace
        box = app.query_one("#chat-input")
        box.focus()
        await pilot.press(*'/collection new UAP books --kind books --description "Shelf"', "enter")
        await pilot.pause(0.5)
        c = await app.repo.get_collection("UAP books")
        assert c and c.kind == "books" and c.description == "Shelf"
        pane = app.query_one(KnowledgePane)
        await pilot.press("f5")
        await pane.refresh_docs()
        pane.selected = c.id
        await pane.refresh_docs()
        pane.query_one("#ingest-path").value = str(FIX / "uap_notes.pdf")
        pane.ingest(str(FIX / "uap_notes.pdf"))
        for _ in range(80):
            await pilot.pause(0.1)
            if (await app.repo.get_collection(c.id)).documents:
                break
        assert (await app.repo.get_collection(c.id)).documents == 1
        await pilot.pause(0.3)
        assert pane.query_one("#docs-table").row_count == 1
        assert "author" in str(pane.query_one("#docs-table").columns[list(pane.query_one("#docs-table").columns)[1]].label)
        box.focus()
        await pilot.press(*"/use UAP books", "enter")
        await pilot.pause(0.4)
        assert app.rag.scope == [c.id]
        assert await app.repo.get_setting("library_scope") == json.dumps([c.id])
        await pilot.press(*"/collection UAP books", "enter")
        await pilot.pause(0.4)
        texts = [b._text for b in app.query(ChatBubble)]
        assert any("### UAP books" in t and "in use" in t for t in texts)
        await pilot.press(*"/use all", "enter")
        await pilot.pause(0.3)
        assert app.rag.scope == []


async def test_parallel_graph_rebuild_skips_finished(env, monkeypatch):
    repo, rag, tmp = env
    import dixie.importer as imp
    from dixie import datasets as ds
    calls = []

    async def fake_extract(repo_, rag_, ws, doc_id, pages, model, max_pages, **kw):
        calls.append(doc_id)
        return "1 entities, 1 relations, 1 quoted"
    monkeypatch.setattr(imp, "extract_graph", fake_extract)
    c = await repo.ensure_collection("Recs")
    for i in range(5):
        await rag.ingest_text(f"d{i}", f"mem://{i}", f"document number {i} about radar")
    ids = [d.id for d in await repo.list_documents()]
    await repo.set_document_collection(ids, c.id)
    await imp.mark_graphed(repo, ids[0], "pages", 1)
    out = await ds.rebuild_graph(repo, rag, tmp / "ws", await repo.get_collection(c.id), concurrency=3)
    assert "of 4 document(s)" in out and "1 already done" in out
    assert sorted(calls) == sorted(ids[1:])
    again = await ds.rebuild_graph(repo, rag, tmp / "ws", await repo.get_collection(c.id))
    assert "of 0 document(s)" in again and len(calls) == 4
    redo = await ds.rebuild_graph(repo, rag, tmp / "ws", await repo.get_collection(c.id), redo=True)
    assert "of 5 document(s)" in redo
