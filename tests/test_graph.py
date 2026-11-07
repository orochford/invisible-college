"""The research graph: store, tools, extraction (scripted model) and cross-referencing."""
import json
from pathlib import Path

from dixie import tools as T
from dixie.db import Database
from dixie.graph import GraphStore
from dixie.models import Agent
from dixie.rag import RAG
from dixie.repo import Repo

FIX = Path(__file__).parent / "fixtures"


async def _setup(dsn, monkeypatch):
    import dixie.llm as llm
    from dixie.config import settings

    async def fake_embed(model, texts):
        return [[float((i + len(t)) % 5) for i in range(settings.dixie_embedding_dim)] for t in texts]

    monkeypatch.setattr(llm, "embed", fake_embed)
    db = Database(dsn)
    await db.connect()
    repo = Repo(db)
    await repo.seed_defaults()
    rag = RAG(repo)
    pdf_id, _, _ = await rag.ingest_target(str(FIX / "uap_notes.pdf"), ["uap"], "you")

    async def yes(*a):
        return True

    agent = Agent(id=1, name="researcher", model=None, system_prompt="", tools=T.GRAPH + T.GRAPH_ADMIN)
    ctx = T.ToolContext(repo=repo, rag=rag, workspace=settings.workspace_path, agent=agent, default_model=None,
                        approve=yes)
    return db, repo, ctx, pdf_id


async def test_store_dedupe_link_path_merge_crossref(dsn, monkeypatch):
    db, repo, ctx, pdf_id = await _setup(dsn, monkeypatch)
    try:
        g = GraphStore(db)
        a, created = await g.upsert("David Fravor", "person", ["Fravor", "Commander Fravor"])
        assert created
        same, created = await g.upsert("fravor", "person", ["Dave Fravor"])
        assert not created and same.id == a.id and "Dave Fravor" in same.aliases

        ok, out, _ = await T.execute(ctx, "graph_link", {
            "src": "Commander Fravor", "rel": "participated in", "dst": "Tic Tac encounter", "dst_type": "event",
            "date_from": "2004-11", "document_id": pdf_id, "quote": "Commander David Fravor led the intercept"})
        assert ok and "participated_in" in out and "evidence" in out
        await T.execute(ctx, "graph_link", {"src": "Tic Tac encounter", "rel": "located_in", "dst": "San Diego",
                                            "dst_type": "place"})
        await T.execute(ctx, "graph_link", {"src": "Luis Elizondo", "src_type": "person", "rel": "works_for",
                                            "dst": "AATIP", "dst_type": "program", "date_to": "2017"})

        ok, card, _ = await T.execute(ctx, "graph_entity", {"entity": "Fravor"})
        assert "David Fravor [person]" in card and "—participated_in→ Tic Tac encounter" in card
        assert "UAP Briefing Notes p. 1" in card or "p. 1" in card

        ok, out, _ = await T.execute(ctx, "graph_path", {"a": "David Fravor", "b": "San Diego"})
        assert ok and out.startswith("2 hop(s)")
        ok, out, _ = await T.execute(ctx, "graph_path", {"a": "David Fravor", "b": "AATIP"})
        assert "No path" in out
        ok, out, _ = await T.execute(ctx, "graph_neighbors", {"entity": "David Fravor", "depth": 2})
        assert "San Diego" in out and "via Tic Tac encounter" in out
        ok, out, _ = await T.execute(ctx, "graph_timeline", {})
        assert "2004-11  David Fravor participated_in Tic Tac encounter" in out

        ok, out, _ = await T.execute(ctx, "graph_crossref", {"entity": "Luis Elizondo", "record": True})
        assert ok and "mentioned on 1 page(s)" in out and "p. 2" in out

        dup, _ = await g.upsert("Lue Elizondo", "person")
        await T.execute(ctx, "graph_link", {"src": "Lue Elizondo", "rel": "testified_to", "dst": "Congress",
                                            "dst_type": "org"})
        ok, out, _ = await T.execute(ctx, "graph_merge", {"keep": "Luis Elizondo", "merge": "Lue Elizondo"})
        assert ok and "Lue Elizondo" in out
        merged = await g.find("Lue Elizondo", "person")
        assert merged.name == "Luis Elizondo"
        assert {e.rel for e in await g.edges(merged.id)} == {"works_for", "testified_to"}
        stats = await g.stats()
        assert stats["entities"] >= 6 and stats["relations"] == 4
    finally:
        await db.close()


async def test_extract_from_marks_with_scripted_model(dsn, monkeypatch):
    db, repo, ctx, pdf_id = await _setup(dsn, monkeypatch)
    try:
        pages = await repo.get_pages(pdf_id)
        t = pages[1][2]
        await repo.add_annotation(pdf_id, 1, "AATIP, a Pentagon program", "", "highlight", [], "you",
                                  t.index("AATIP"), t.index("AATIP") + 25)
        await repo.add_annotation(pdf_id, 1, "Luis Elizondo said he resigned in protest", "", "highlight", [], "you",
                                  t.index("Luis"), t.index("Luis") + 41)
        import dixie.llm as llm
        reply = {"entities": [{"name": "AATIP", "type": "program", "aliases": ["Advanced Aerospace Threat "
                                                                              "Identification Program"],
                               "description": "Pentagon UAP program"},
                              {"name": "Luis Elizondo", "type": "person", "aliases": ["Lue Elizondo"]},
                              {"name": "Pentagon", "type": "org"}],
                 "relations": [{"src": "AATIP", "rel": "part_of", "dst": "Pentagon", "quote": "AATIP, a Pentagon program"},
                               {"src": "Luis Elizondo", "rel": "resigned_from", "dst": "AATIP",
                                "quote": "Luis Elizondo said he resigned in protest", "date_from": "2017"}]}

        async def fake_complete(ref, messages, temperature=0.7, usage_meta=None, **kw):
            assert "AATIP, a Pentagon program" in messages[0]["content"]
            return "```json\n" + json.dumps(reply) + "\n```"

        monkeypatch.setattr(llm, "complete", fake_complete)
        ok, out, _ = await T.execute(ctx, "graph_extract", {"document_id": pdf_id})
        assert ok, out
        assert "3 new entities, 2 new relations, 2 relations with a located quote" in out
        g = GraphStore(db)
        el = await g.find("Lue Elizondo", "person")
        ev = await g.evidence_for(relation_id=(await g.edges(el.id))[0].id)
        assert ev and ev[0]["quote"] == "Luis Elizondo said he resigned in protest" and ev[0]["page_idx"] == 1
        # running it again converges instead of duplicating
        ok, out, _ = await T.execute(ctx, "graph_extract", {"document_id": pdf_id})
        assert "0 new entities, 0 new relations" in out
    finally:
        await db.close()


async def test_graph_tab_explore_and_open_source(dsn, monkeypatch):
    from dixie.app import DixieApp
    from dixie.widgets.graphpane import GraphPane, LinkItem
    from dixie.widgets.reader import AnnotatedTextArea, ReaderScreen
    import dixie.llm as llm
    from dixie.config import settings

    async def fake_embed(model, texts):
        return [[float((i + len(t)) % 5) for i in range(settings.dixie_embedding_dim)] for t in texts]

    monkeypatch.setattr(llm, "embed", fake_embed)
    app = DixieApp(dsn=dsn)
    async with app.run_test(size=(170, 50)) as pilot:
        await pilot.pause()
        pdf_id, _, _ = await app.rag.ingest_target(str(FIX / "uap_notes.pdf"), ["uap"], "you")
        pane = app.query_one(GraphPane)
        ctx = pane._ctx()
        await T.execute(ctx, "graph_link", {"src": "David Fravor", "src_type": "person", "rel": "participated_in",
                                            "dst": "Tic Tac encounter", "dst_type": "event", "document_id": pdf_id,
                                            "quote": "Commander David Fravor led the intercept"})
        await T.execute(ctx, "graph_link", {"src": "Tic Tac encounter", "rel": "located_in", "dst": "San Diego",
                                            "dst_type": "place"})
        await pilot.press("f8")
        await pilot.pause(0.3)
        assert len(pane.rows) == 3
        fravor = next(e for e in pane.rows if e.name == "David Fravor")
        await pane.focus_entity(fravor.id)
        links = list(pane.query(LinkItem))
        assert [l.edge.other_name for l in links] == ["Tic Tac encounter"]
        pane.query_one("#graph-links").focus()
        await pilot.press("enter")
        await pilot.pause(0.3)
        assert pane.current.name == "Tic Tac encounter" and pane.history == [fravor.id]
        await pilot.press("backspace")
        await pilot.pause(0.3)
        assert pane.current.name == "David Fravor"
        pane.query_one("#graph-links").focus()
        await pilot.press("o")
        await pilot.pause(0.5)
        assert isinstance(app.screen, ReaderScreen)
        ta = app.screen.query_one(AnnotatedTextArea)
        assert ta.selected_text == "Commander David Fravor led the intercept"
