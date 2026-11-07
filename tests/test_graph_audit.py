"""Finding and undoing bad merges."""
from dixie.graph_audit import check_entity, person_name
from tests.test_analysis import _setup


def test_name_parsing_and_checks():
    assert person_name("Kuchar, Mike") == ("mike", "kuchar")
    assert person_name("Dr. J. Allen Hynek") == ("j", "hynek")
    assert person_name("Swedish Air Force pilot") is None and person_name("ten-year old boy") is None
    kinds = lambda e: {p["kind"].split(" (")[0] for p in check_entity(e)}
    assert "different first names" in kinds({"name": "Neil Armstrong", "type": "person",
                                             "aliases": ["Mary Lou Armstrong", "ARMSTRONG"]})
    assert "different surnames" in kinds({"name": "Michael Collins", "type": "person",
                                          "aliases": ["Mike Levine", "John Collins", "ten-year old boy"]})
    assert "descriptions as aliases" in kinds({"name": "Michael Collins", "type": "person",
                                               "aliases": ["ten-year old boy"]})
    assert kinds({"name": "J. Vallee", "type": "person", "aliases": ["Jacques Vallée", "Jacques Valle"]}) == set()
    assert kinds({"name": "Dr Hynek", "type": "person",
                  "aliases": ["J. Allen Hynek", "Allen Hynek", "Josef Allen Hynek"]}) == set()
    assert "catch-all" in kinds({"name": "the committee", "type": "org",
                                 "aliases": ["University of Colorado UFO Investigating Committee",
                                             "SAB Ad Hoc Committee", "KISR committee"]})
    assert kinds({"name": "Project Blue Book", "type": "program", "aliases": ["Blue Book", "Project Blue Book files"]}) == set()


async def test_split_moves_quoted_links(dsn, monkeypatch, tmp_path):
    from dixie import tools as T
    from dixie.graph import GraphStore
    from dixie.graph_audit import audit, split_entity
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        g = GraphStore(db)
        doc, _ = await rag.ingest_text_id("memo", "memo://a", "Neil Armstrong flew Apollo 11. Mary Lou Armstrong resigned.")
        neil, _ = await g.upsert("Neil Armstrong", "person", ["Mary Lou Armstrong", "Lieutenant Armstrong"])
        apollo, _ = await g.upsert("Apollo 11", "program")
        committee, _ = await g.upsert("Condon Committee", "org")
        r1, _ = await g.link(neil.id, "member_of", apollo.id)
        await g.add_evidence(relation_id=r1, document_id=doc, page_idx=0, quote="Neil Armstrong flew Apollo 11")
        r2, _ = await g.link(neil.id, "resigned_from", committee.id)
        await g.add_evidence(relation_id=r2, document_id=doc, page_idx=0, quote="Mary Lou Armstrong resigned")
        found = await audit(db)
        assert found and found[0]["id"] == neil.id
        ctx.agent.tools = list(ctx.agent.tools) + ["graph_audit", "graph_split"]
        ok, out, _ = await T.execute(ctx, "graph_audit", {})
        assert ok and "Mary Lou Armstrong" in out
        res = await split_entity(repo, neil.id, ["Mary Lou Armstrong"])
        assert res["created"] and res["relations_moved"] == 1 and res["relations_kept"] == 1
        mary = await g.get(res["to_id"])
        assert mary.name == "Mary Lou Armstrong"
        assert {e.rel for e in await g.edges(mary.id)} == {"resigned_from"}
        assert {e.rel for e in await g.edges(neil.id)} == {"member_of"}
        assert "Mary Lou Armstrong" not in (await g.get(neil.id)).aliases
        assert await audit(db) == []
    finally:
        await db.close()


async def test_plan_and_apply_fix(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    from dixie import graph_audit as ga
    from tests.test_analysis import _setup
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async with db.acquire() as c:
            eid = await c.fetchval("INSERT INTO entities(name,type,aliases) VALUES('John Keel','person', "
                                   "ARRAY['Alva John Kiehl','Budd Hopkins','the author','he']) RETURNING id")
            doc = await c.fetchval("INSERT INTO documents(title,source) VALUES('d','s') RETURNING id")
            await c.execute("INSERT INTO evidence(entity_id, document_id, page_idx, quote) VALUES($1,$2,0,$3)",
                            eid, doc, "Budd Hopkins hypnotised the witness")
            await c.execute("INSERT INTO evidence(entity_id, document_id, page_idx, quote) VALUES($1,$2,0,$3)",
                            eid, doc, "Keel wrote it up")

        async def fake(ref, messages, **kw):
            assert "Alva John Kiehl" in messages[0]["content"] and "- he\n" not in messages[0]["content"]
            return ('{"keep": ["Alva John Kiehl"], "groups": [{"name": "Budd Hopkins", "type": "person", '
                    '"aliases": ["Budd Hopkins"]}], "drop": ["the author", "invented name"]}')
        monkeypatch.setattr(llm, "complete", fake)
        plan = await ga.plan_fix(repo, eid)
        assert plan["keep"] == ["Alva John Kiehl"] and plan["drop"] == ["he", "the author"]
        assert plan["groups"] == [{"name": "Budd Hopkins", "type": "person", "aliases": ["Budd Hopkins"]}]
        assert "→ Budd Hopkins" in ga.describe_plan(plan)
        res = await ga.apply_plan(repo, plan)
        assert res["split"] == 1 and res["evidence_moved"] == 1 and res["dropped"] == 2
        async with db.acquire() as c:
            keel = await c.fetchrow("SELECT aliases, attrs FROM entities WHERE id=$1", eid)
            hop = await c.fetchval("SELECT id FROM entities WHERE name='Budd Hopkins'")
            moved = await c.fetchval("SELECT entity_id FROM evidence WHERE quote LIKE 'Budd%'")
        assert list(keel["aliases"]) == ["Alva John Kiehl"] and moved == hop
        assert "the author" in keel["attrs"]
    finally:
        await db.close()


async def test_reassign_links(dsn, monkeypatch, tmp_path):
    from dixie import graph_audit as ga
    from tests.test_analysis import _setup
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async with db.acquire() as c:
            pilot = await c.fetchval("INSERT INTO entities(name,type,aliases) VALUES('Navy pilot','person', "
                                     "ARRAY['pilot']) RETURNING id")
            hop = await c.fetchval("INSERT INTO entities(name,type) VALUES('Budd Hopkins','person') RETURNING id")
            other = await c.fetchval("INSERT INTO entities(name,type) VALUES('MUFON','org') RETURNING id")
            doc = await c.fetchval("INSERT INTO documents(title,source) VALUES('d','s') RETURNING id")
            for rel, quote in (("member_of", "the pilot Budd Hopkins joined MUFON"), ("met", "the pilot met MUFON")):
                rid = await c.fetchval("INSERT INTO relations(src_id,dst_id,rel) VALUES($1,$2,$3) RETURNING id",
                                       pilot, other, rel)
                await c.execute("INSERT INTO evidence(relation_id, document_id, page_idx, quote) VALUES($1,$2,0,$3)",
                                rid, doc, quote)
        plan = {"id": pilot, "name": "Navy pilot", "keep": ["pilot"], "drop": [],
                "groups": [{"name": "Budd Hopkins", "type": "person", "aliases": ["Hopkins"]}]}
        res = await ga.reassign_links(repo, plan)
        assert res == {"relations_moved": 1, "relations_left": 1, "evidence_moved": 0, "targets": 1}
        async with db.acquire() as c:
            assert await c.fetchval("SELECT src_id FROM relations WHERE rel='member_of'") == hop
            assert await c.fetchval("SELECT src_id FROM relations WHERE rel='met'") == pilot
    finally:
        await db.close()
