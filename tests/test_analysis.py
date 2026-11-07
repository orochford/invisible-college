"""Graph cleanup (junk, exact and reviewed merges, evidence kept) and the sightings table."""
import json

from dixie import tools as T
from dixie.db import Database
from dixie.graph import GraphStore, entity_key, is_junk
from dixie.models import Agent
from dixie.rag import RAG
from dixie.repo import Repo


async def _setup(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    from dixie.config import settings

    async def fake_embed(model, texts):
        return [[float((i + len(t)) % 5) for i in range(settings.dixie_embedding_dim)] for t in texts]

    monkeypatch.setattr(llm, "embed", fake_embed)
    db = Database(dsn)
    await db.connect()
    repo = Repo(db)
    await repo.seed_defaults()
    rag = RAG(repo, tmp_path)

    async def yes(*a):
        return True

    agent = Agent(id=1, name="dixie", model=None, system_prompt="", tools=T.READ_ONLY + T.GRAPH_ADMIN)
    ctx = T.ToolContext(repo=repo, rag=rag, workspace=tmp_path, agent=agent, default_model=None, approve=yes)
    return db, repo, rag, ctx


def test_junk_and_keys():
    for n in ("1.4(a)", "1.4a", "(b)(1)", "(b)(6), (b)(7)(C)", "NND 917033", "SECRET//NOFORN", "UNCLASSIFIED",
              "[REDACTED]", "S"):
        assert is_junk(n), n
    for n, t in (("Secret Service", "org"), ("Project Blue Book", "program"), ("1952", "date"),
                 ("62-83894-9", "document"), ("KINGPIN", "concept"), ("Confidential informant", "person")):
        assert not is_junk(n, t), n
    assert entity_key("Case #16814") == entity_key("Case 16814") == "case16814"


async def test_find_by_key_prevents_new_duplicates(dsn, monkeypatch, tmp_path):
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        g = GraphStore(db)
        a, created = await g.upsert("Washington, D.C.", "place")
        b, created2 = await g.upsert("Washington DC", "place")
        assert created and not created2 and a.id == b.id
    finally:
        await db.close()


async def test_clean_graph_junk_exact_review_and_evidence(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    from dixie.graph_clean import clean_graph
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        g = GraphStore(db)
        doc, _ = await rag.ingest_text_id("memo", "memo://1", "Wright-Patterson AFB received the report. 1.4(a)")
        async with db.acquire() as c:            # rows as an older extractor (no key matching) left them
            ids = {}
            for name, typ in (("Wright Patterson AFB", "place"), ("Wright-Patterson Air Force Base", "place"),
                              ("Case #16814", "document"), ("case 16814", "concept"), ("1.4(a)", "artifact"),
                              ("Report", "document"), ("Dayton", "place")):
                ids[name] = await c.fetchval("INSERT INTO entities(name,type) VALUES($1,$2) RETURNING id", name, typ)
        r1, _ = await g.link(ids["Report"], "sent_to", ids["Wright Patterson AFB"])
        r2, _ = await g.link(ids["Report"], "sent_to", ids["Wright-Patterson Air Force Base"])
        await g.add_evidence(relation_id=r2, document_id=doc, page_idx=0, quote="received the report")
        await g.link(ids["1.4(a)"], "mentions", ids["Report"])

        asked = []

        async def fake_complete(ref, messages, temperature=0.7, usage_meta=None, **kw):
            text = messages[0]["content"]
            asked.append(text)
            pairs = [line for line in text.splitlines() if line[:1].isdigit() and " vs " in line]
            same = [int(p.split(".")[0]) for p in pairs if "Wright" in p and "Dayton" not in p]
            return json.dumps({"same": same})

        monkeypatch.setattr(llm, "complete", fake_complete)
        dry = await clean_graph(repo, tmp_path, apply=False)
        assert dry["junk"] == 1 and dry["exact_merged"] == 1 and dry["review_merged"] == 1
        assert await g.get(ids["1.4(a)"])                       # dry run changes nothing
        rep = await clean_graph(repo, tmp_path, apply=True)
        assert rep["backup"] and (tmp_path / "graph").exists()
        assert await g.get(ids["1.4(a)"]) is None
        survivors = [e for e in (await g.search("Wright", limit=10))]
        assert len(survivors) == 1
        keep = survivors[0]
        assert {"Wright Patterson AFB", "Wright-Patterson Air Force Base"} - {keep.name} <= set(keep.aliases)
        edges = await g.edges(keep.id)
        assert len(edges) == 1                                  # the two sent_to links became one
        ev = await g.evidence_for(relation_id=edges[0].id)
        assert ev and ev[0]["quote"] == "received the report"   # evidence moved, not dropped
        assert len([e for e in await g.search("16814", limit=10)]) == 1
    finally:
        await db.close()


async def test_sightings_extract_query_stats_export(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    from dixie import sightings as sg
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        c = await repo.ensure_collection("Records", "records")
        page = ("MISSION REPORT. AT 310239ZJUL22 THE CREW OBSERVED AN UNIDENTIFIED AERIAL PHENOMENON IVO 37SFU271 "
                "MOVING FROM N TO S IN LESS THAN A MINUTE. NO FURTHER INFORMATION. ") * 2
        doc, _ = await rag.ingest_text_id("D16", "memo://d16", page)
        await repo.set_document_collection([doc], c.id)
        reply = {"sightings": [
            {"date": "2022-07-31", "location": "IVO 37SFU271", "country": "Syria", "duration": "less than a minute",
             "witnesses": "ISR aircrew", "witness_kind": "military aircrew", "sensors": ["visual", "FLIR"],
             "outcome": "Unresolved", "summary": "Aircrew saw a UAP moving north to south.", "page": "1",
             "quote": "the crew observed an unidentified aerial phenomenon ivo 37SFU271 moving from N to S"},
            {"date": "2022-07-31", "location": "IVO 37SFU2", "summary": "Same event, second mention", "page": "1",
             "sensors": "radar", "quote": "MOVING FROM N TO S IN LESS THAN A MINUTE"}]}

        async def fake_complete(ref, messages, temperature=0.7, usage_meta=None, **kw):
            return json.dumps(reply)

        monkeypatch.setattr(llm, "complete", fake_complete)
        res = await sg.extract_sightings(repo, c)
        assert res["rows"] == 1 and res["done"] == 1           # same date and place merged
        again = await sg.extract_sightings(repo, c)
        assert again["skipped"] == 1 and again["done"] == 0    # finished documents are skipped
        rows = await sg.query_sightings(db, {"country": "syria", "sensor": "flir"})
        r = rows[0]
        assert r["year"] == 2022 and r["outcome"] == "unresolved" and r["quote_located"]
        assert set(r["sensors"]) == {"visual", "flir", "radar"}
        assert "THE CREW OBSERVED" in r["quote"]                # the page's own words, not the model's copy
        total, groups = await sg.sighting_stats(db, "sensor", {"collection": "Records"})
        assert total == 1 and dict(groups)["flir"] == 1
        ok, out, _ = await T.execute(ctx, "sighting_stats", {"group_by": "decade"})
        assert ok and "2020s" in out
        ok, out, _ = await T.execute(ctx, "sighting_search", {"text": "north to south"})
        assert ok and "1 sighting(s) match" in out and "doc " in out
        n = await sg.export_csv(db, tmp_path / "s.csv", {})
        assert n == 1 and "37SFU271" in (tmp_path / "s.csv").read_text()
    finally:
        await db.close()


def test_sightings_filter_syntax():
    from dixie.widgets.sightingspane import parse_filters
    f = parse_filters('country=syria sensor:flir 2020-2024 unresolved c="PURSUE releases" red light')
    assert f == {"country": "syria", "sensor": "flir", "year_from": 2020, "year_to": 2024, "outcome": "unresolved",
                 "collection": "PURSUE releases", "text": "red light"}
    assert parse_filters("1950s")["year_to"] == 1959


async def test_reprocess_sighting_replaces_only_its_pages(dsn, monkeypatch, tmp_path):
    """Reprocessing one sighting redoes its page and neighbours, leaves other pages' rows alone, and
    re-reading replaces the page text (keeping the old text) before extracting again."""
    import pymupdf
    import dixie.llm as llm
    import dixie.media as media
    from dixie import sightings as sg
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        pdf = tmp_path / "report.pdf"
        d = pymupdf.open()
        for i in range(6):
            d.new_page().insert_text((72, 72), f"page {i + 1}")
        d.save(pdf)
        c = await repo.ensure_collection("Records", "records")
        doc = await repo.create_document("Report", "file://report", meta={"original_path": str(pdf), "ocr_pages": [5]},
                                         collection_id=c.id)
        good = "THE PILOT REPORTED A BRIGHT LIGHT PACING THE AIRCRAFT FOR TEN MINUTES OVER THE LAKE. " * 2
        texts = [good.replace("LAKE", f"LAKE {i}") for i in range(6)]
        texts[4] = "TH3 P1L0T R3P0RT3D A BR1GHT L1GHT ~~ garbled ~~ " * 4
        await repo.add_pages(doc, [(str(i + 1), t) for i, t in enumerate(texts)])
        await repo.add_annotation(doc, 4, "TH3 P1L0T", "bad scan")

        def reply_for(prompt: str) -> str:
            import re
            rows = []
            for label in re.findall(r"\[page (\d+)\]", prompt):
                rows.append({"date": f"1952-07-{int(label):02d}", "location": f"Lake {int(label) - 1}",
                             "summary": f"light on page {label}", "page": label,
                             "quote": "a silver disc landed by the road" if label == "5" and "garbled" in prompt else "bright light pacing the aircraft"})
            return json.dumps({"sightings": rows})

        async def fake_complete(ref, messages, temperature=0.7, usage_meta=None, **kw):
            return reply_for(messages[0]["content"])

        async def fake_vision(opts, prompt, images, max_tokens=900):
            return ("THE PILOT REPORTED A BRIGHT LIGHT PACING THE AIRCRAFT FOR TEN MINUTES OVER THE LAKE 4. "
                    "TH3 P1L0T was the old reading.") * 2

        monkeypatch.setattr(llm, "complete", fake_complete)
        monkeypatch.setattr(media, "vision", fake_vision)
        await sg.extract_sightings(repo, c)
        rows = await sg.query_sightings(db, {}, 50)
        assert len(rows) == 6
        bad = next(r for r in rows if r["page_idx"] == 4)
        assert not bad["quote_located"]
        far = {r["id"] for r in rows if r["page_idx"] in (0, 1)}

        res = await sg.reprocess_sighting(repo, bad["id"], reread=True, model="x/y", fallback=None)
        assert res["pages"] == [4, 5, 6] and res["rows_before"] == 3 and res["rows_after"] == 3
        assert res["reread"][5]["changed"] and res["reread"][5]["annotations_moved"] == 1
        rows = await sg.query_sightings(db, {}, 50)
        assert len(rows) == 6 and far <= {r["id"] for r in rows}          # pages 1–2 untouched
        new = next(r for r in rows if r["page_idx"] == 4)
        assert new["quote_located"] and "BRIGHT LIGHT" in new["quote"]
        pages = await repo.get_pages(doc)
        assert pages[4][2].startswith("THE PILOT REPORTED")
        async with db.acquire() as conn:
            meta = json.loads(await conn.fetchval("SELECT meta::text FROM documents WHERE id=$1", doc))
            n_chunks = await conn.fetchval("SELECT count(*) FROM chunks WHERE document_id=$1 AND page_idx=4", doc)
        assert "garbled" in meta["page_history"]["4"][0]["text"]
        assert meta["sightings"]["reprocessed"][0]["pages"] == [4, 5, 6] and meta["sightings"]["rows"] == 6
        assert n_chunks >= 1
        ok, out, _ = await T.execute(ctx, "sighting_reprocess", {"sighting_id": new["id"]})
        assert ok and "3 → 3" in out
    finally:
        await db.close()


def test_same_sighting_rule():
    from dixie.sightings import same_sighting
    a = {"page_idx": 9, "location": "Sarnia", "summary": "An object first appearing 70 degrees up"}
    assert same_sighting(a, {"page_idx": 9, "location": "Sarnia, Ontario", "summary": "x"})
    assert not same_sighting(a, {"page_idx": 10, "location": "Sarnia", "summary": "x"})
    assert same_sighting({"page_idx": 1, "location": "", "summary": "Pilots near Kennedy airport saw a fiery ball"},
                         {"page_idx": 1, "location": None, "summary": "Pilots near Kennedy Airport saw a fiery ball."})


async def test_reprocess_never_loses_rows(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    from dixie import sightings as sg
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        c = await repo.ensure_collection("Records", "records")
        doc = await repo.create_document("Clippings", "file://clip", collection_id=c.id)
        await repo.add_pages(doc, [("1", "A WOMAN REPORTED A RED GLOWING OBJECT SOUTH OF SPARTA. " * 3),
                                   ("2", "SIX TEENAGERS AT DUDDS PARK REPORTED BLINKING RED LIGHTS. " * 3)])
        replies = iter([
            {"sightings": [{"location": "south of Sparta", "summary": "red object", "page": "1",
                            "quote": "a red glowing object south of sparta"},
                           {"location": "Dudds Park", "summary": "teenagers", "page": "2",
                            "quote": "six teenagers at dudds park"}]},
            {"sightings": [{"location": "Dudds Park", "summary": "teenagers buzzed", "page": "2",
                            "quote": "six teenagers at dudds park reported blinking red lights"}]}])

        async def fake_complete(ref, messages, temperature=0.7, usage_meta=None, **kw):
            return json.dumps(next(replies))
        monkeypatch.setattr(llm, "complete", fake_complete)
        await sg.extract_sightings(repo, c)
        dudds = next(r for r in await sg.query_sightings(db, {}) if r["location"] == "Dudds Park")
        res = await sg.reprocess_sighting(repo, dudds["id"], model="x/y", fallback=None)
        assert res["new_pass"] == 1 and res["kept_earlier"] == 1 and res["rows_after"] == 2
        assert {r["location"] for r in await sg.query_sightings(db, {})} == {"south of Sparta", "Dudds Park"}
    finally:
        await db.close()


def test_vision_transcription_guard():
    from dixie.pagefix import unreliable
    assert "repeated" in unreliable("short page", "I looked out the window and saw a light. " * 10)
    assert "characters" in unreliable("x" * 1000, "word " * 2000)
    assert unreliable("x" * 4817, "y" * 4913) is None


def test_candidates_surname_and_common_words():
    from dixie.graph_clean import candidate_pairs
    ents = [{"id": i, "name": n, "type": t, "degree": 1, "ev": 1} for i, (n, t) in enumerate([
        ("Edward U. Condon", "person"), ("Ed Condon", "person"), ("Dr. Condon", "person"),
        ("Edward Uhler Condon", "person"), ("Edward V. Condon", "person"), ("Mary Condon", "person"),
        ("Condon committee", "org"), ("Condon Commission", "org")])]
    ents += [{"id": 100 + i, "name": f"Condon memo number {w}", "type": "document", "degree": 1, "ev": 1}
             for i, w in enumerate("abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwxyz")]   # make 'condon' common
    ents.append({"id": 99, "name": "Condon investigator", "type": "person", "degree": 1, "ev": 1})
    ents.append({"id": 98, "name": "CUFOS investigator", "type": "person", "degree": 1, "ev": 1})
    pairs = {(a["name"], b["name"]) for _, a, b, _ in candidate_pairs(ents)}
    norm = {tuple(sorted(p)) for p in pairs}
    assert tuple(sorted(("Edward U. Condon", "Dr. Condon"))) in norm
    assert tuple(sorted(("Edward U. Condon", "Edward Uhler Condon"))) in norm
    assert tuple(sorted(("Edward U. Condon", "Ed Condon"))) in norm
    assert tuple(sorted(("Edward U. Condon", "Mary Condon"))) not in norm      # different first names
    assert tuple(sorted(("Condon committee", "Condon Commission"))) in norm   # common word, same type
    assert tuple(sorted(("Condon investigator", "CUFOS investigator"))) not in norm   # not a surname
    skip = candidate_pairs(ents, reviewed={(0, 2)})
    assert ("Edward U. Condon", "Dr. Condon") not in {(a["name"], b["name"]) for _, a, b, _ in skip}


async def test_cleanup_never_chains_different_people(dsn, monkeypatch, tmp_path):
    """'Armstrong' may be judged the same as Neil Armstrong and as Mary Lou Armstrong, but the two must not merge."""
    import dixie.llm as llm
    from dixie.graph_clean import clean_graph
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async with db.acquire() as c:
            for n in ("Neil Armstrong", "Mary Lou Armstrong", "Armstrong"):
                await c.execute("INSERT INTO entities(name,type) VALUES($1,'person')", n)

        async def yes_to_all(ref, messages, temperature=0.7, usage_meta=None, **kw):
            n = sum(1 for line in messages[0]["content"].splitlines() if line[:1].isdigit() and " vs " in line)
            return json.dumps({"same": list(range(1, n + 1))})
        monkeypatch.setattr(llm, "complete", yes_to_all)
        rep = await clean_graph(repo, tmp_path, apply=True)
        async with db.acquire() as c:
            names = {r["name"] for r in await c.fetch("SELECT name FROM entities WHERE type='person'")}
        assert "Neil Armstrong" in names and "Mary Lou Armstrong" in names and rep["blocked"] >= 1
    finally:
        await db.close()
