"""Geocoding, sky checks, events and the GEIPAN import."""
import json

from dixie import tools as T
from tests.test_analysis import _setup


def test_geocode_checks():
    from dixie.geocode import acceptable, queries
    assert not acceptable({"label": "Embassy of France, Yarralumla, Australia", "category": "office"},
                          "South of France", "France")
    assert not acceptable({"label": "Cascade Range Street, Riverside, United States", "category": "highway"},
                          "Cascade Mountains, United States", "United States")
    assert acceptable({"label": "106 NW 1st Ave, Portland, Oregon, United States", "category": "highway"},
                      "106 N.W. First Ave., Portland", "USA")
    q = queries({"location": "between Chehalis and Yakima, Washington", "region": "Washington",
                 "country": "United States"})
    assert ("Washington, United States", "region") in q and ("Washington, United States", "place") not in q


def test_coordinates_from_text_and_queries():
    from dixie.geocode import from_text, queries
    lat, lon, label, prec = from_text("IVO 38SMB 4485")
    assert prec == "grid" and 33 < lat < 34 and 44 < lon < 45
    assert from_text("35°30'N 106°20'W")[:2] == (35.5, -106.33333333333333)
    assert queries({"location": "from the Gemini-7 spaceship, in orbit", "country": "United States"}) == []
    q = queries({"location": "3g Kensington Circle, Uniontown (home of Mrs. X)", "region": "Pennsylvania",
                 "country": "United States"})
    assert q[1] == ("Uniontown, Pennsylvania, United States", "place") and q[-1] == ("United States", "country")


def test_time_parsing_and_sky():
    from dixie.skycheck import check, parse_time
    assert parse_time("1500 hours (Eastern Daylight Saving Time)")[:2] == (15.0, -4)
    assert parse_time("0239Z")[:2] == (2.65, 0)
    assert parse_time("10:30 p.m")[0] == 22.5
    assert parse_time("evening")[0] == 20.5
    r = check({"date": "2017-12-22", "time_of_day": "17:35 PST", "lat": 34.05, "lon": -118.24,
               "geo_precision": "place"})
    assert "Falcon 9" in r["summary"] and "Ursids" in r["summary"]          # the Iridium-4 launch seen from LA
    assert r["data"]["light"] == "nautical twilight"
    assert check({"date": "1952", "lat": 1.0, "lon": 1.0}) is None            # needs a full date


def test_event_grouping_rules():
    from dixie.events import group
    rows = [
        {"id": 1, "document_id": 10, "date": "1952-07-19", "lat": 38.90, "lon": -77.03, "geo_precision": "place",
         "location": "Washington, D.C.", "country": "United States"},
        {"id": 2, "document_id": 20, "date": "1952-07-19", "lat": 38.85, "lon": -77.04, "geo_precision": "place",
         "location": "National Airport", "country": "United States"},
        {"id": 3, "document_id": 30, "date": "1952-07-20", "lat": 38.89, "lon": -77.02, "geo_precision": "place",
         "location": "Andrews AFB", "country": "United States"},              # a day later: kept apart
        {"id": 4, "document_id": 40, "date": "1952-07-19", "lat": 34.0, "lon": -118.2, "geo_precision": "place",
         "location": "Los Angeles", "country": "United States"},              # same day, far away
        {"id": 5, "document_id": 50, "date": "1952", "location": "Washington", "case_ref": "BB Case #12345"},
        {"id": 6, "document_id": 60, "date": None, "location": "somewhere", "case_ref": "bb case 12345"},
        {"id": 11, "document_id": 61, "date": "1947-07-08", "case_ref": "Incident 4"},
        {"id": 12, "document_id": 62, "date": "1948-08-03", "case_ref": "Incident 4"},     # local numbering
        {"id": 15, "document_id": 65, "date": "1947", "case_ref": "4AF-1208-I"},
        {"id": 16, "document_id": 66, "date": "1947-07-08", "case_ref": "4AF 1208 I"},
        {"id": 17, "document_id": 67, "date": "1947-07-29", "case_ref": "4AF1208-I"},      # a file, many cases
        {"id": 13, "document_id": 63, "date": "1950-01-01", "case_ref": "GEIPAN 1979-0312"},
        {"id": 14, "document_id": 64, "date": "1951-01-01", "case_ref": "GEIPAN 1979-0312"},  # dates disagree
        {"id": 7, "document_id": 70, "date": "1952-07-19", "lat": 39.0, "lon": -98.0, "geo_precision": "country",
         "location": "a farm near Alice", "country": "United States"},
        {"id": 8, "document_id": 80, "date": "1952-07-19", "lat": 39.0, "lon": -98.0, "geo_precision": "country",
         "location": "near Alice, Texas", "country": "United States"},
        {"id": 9, "document_id": 90, "date": "1949-04-24", "location": "New Mexico", "region": "New Mexico",
         "country": "United States"},
        {"id": 10, "document_id": 91, "date": "1949-04-24", "location": "New Mexico", "country": "United States"},
    ]
    groups = {frozenset(m["id"] for m in ms): why for ms, why in group(rows)}
    assert frozenset({9}) in groups and frozenset({10}) in groups      # a whole state is not a place
    assert frozenset({1, 2}) in groups and frozenset({3}) in groups
    assert frozenset({4}) in groups
    assert frozenset({11}) in groups and frozenset({12}) in groups
    assert {frozenset({15}), frozenset({16}), frozenset({17})} <= set(groups)
    assert frozenset({13}) in groups and frozenset({14}) in groups
    assert groups[frozenset({5, 6})] == {"same case reference"}
    assert frozenset({7}) in groups and frozenset({8}) in groups    # country-level coordinates never join


async def test_geocode_events_and_geipan(dsn, monkeypatch, tmp_path):
    import dixie.geocode as geo
    from dixie import events as ev
    from dixie import geipan
    from dixie import sightings as sg
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        # A GEIPAN file in the headerless, pipe-separated Latin-1 layout.
        csv = ("1|LYON (69) 12.03.1979|1979-03-12|69|Auvergne-Rhône-Alpes|Rhône||Lyon|Lumière orange immobile puis "
               "disparition rapide.||||D|2008-01-01|\n"
               "2|BREST (29) 05.11.1990|1990-11-05|29|Bretagne|Finistère||Brest|Rentrée atmosphérique observée par "
               "de nombreux témoins.||||A|1991-01-01|\n")
        f = tmp_path / "cases.csv"
        f.write_bytes(csv.encode("latin-1"))
        text = geipan.preview(f)
        assert "2 case(s)" in text and "no header" in text and "class D → unresolved" in text
        res = await geipan.import_geipan(repo, f)
        assert res["new"] == 2
        again = await geipan.import_geipan(repo, f)
        assert again["new"] == 0 and again["updated"] == 2                   # re-import refreshes, no duplicates
        rows = await sg.query_sightings(db, {"source_class": "D"})
        assert len(rows) == 1 and rows[0]["location"] == "Lyon" and rows[0]["outcome"] == "unresolved"
        assert rows[0]["date"] == "1979-03-12" and rows[0]["country"] == "France"

        # A second report of the Brest event from another collection, then geocode and group.
        c = await repo.ensure_collection("Records", "records")
        doc, _ = await rag.ingest_text_id("memo", "memo://brest", "Reentry seen over Brest on 5 November 1990.")
        await repo.set_document_collection([doc], c.id)
        async with db.acquire() as conn:
            await conn.execute("INSERT INTO sightings(document_id,page_idx,date,year,location,country,summary,quote,"
                               "quote_located,model) VALUES($1,0,'1990-11-05',1990,'Brest','France','reentry','',"
                               "false,'test')", doc)
        calls = []

        async def fake_nominatim(client, q):
            calls.append(q)
            places = {"lyon": (45.76, 4.84), "brest": (48.39, -4.49)}
            for name, (lat, lon) in places.items():
                if q.lower().startswith(name):
                    return {"lat": lat, "lon": lon, "display_name": f"{name.title()}, France", "place_rank": 16,
                            "category": "place"}
            return {}

        monkeypatch.setattr(geo, "_nominatim", fake_nominatim)
        counts = await geo.geocode_sightings(repo)
        assert counts["place"] == 3 and counts["none"] == 0
        assert len(calls) == len(set(calls)) == 3                             # each query looked up once
        again = await geo.geocode_sightings(repo, redo=True)
        assert again["place"] == 3 and len(calls) == 3                        # all from the cache
        built = await ev.build_events(repo)
        assert built["events"] == 2 and built["cross_collection"] == 1
        top = (await ev.query_events(db, min_documents=2))[0]
        assert top["n_documents"] == 2 and top["n_collections"] == 2 and top["has_record"]
        ok, out, _ = await T.execute(ctx, "event_search", {"cross_collection": True})
        assert ok and "2 documents" in out
        ok, out, _ = await T.execute(ctx, "event_get", {"event_id": top["id"]})
        assert ok and out.count("[sighting") == 2
        corroborated = await sg.query_sightings(db, {"corroborated": 2})
        assert len(corroborated) == 2 and all(r["event_documents"] == 2 for r in corroborated)
        ok, out, _ = await T.execute(ctx, "sky_check", {"sighting_id": corroborated[0]["id"]})
        assert ok and "Moon" in out and "22:00 local" in out                 # date only: checked at 22:00
    finally:
        await db.close()


def test_geipan_header_layout(tmp_path):
    from dixie import geipan
    f = tmp_path / "cases.csv"
    f.write_text("id_cas;cas_nom_dossier;cas_AAAA;cas_MM;cas_JJ;cas_zone_nom;cas_classification;cas_resume\n"
                 "77;TOULOUSE (31) 1995;1995;6;14;HAUTE-GARONNE (31);C;Point lumineux.\n", encoding="utf-8")
    cases, info = geipan.read_cases(f)
    assert info["header"] and info["delimiter"] == ";"
    s = geipan.to_sighting(cases[0])
    assert s["date"] == "1995-06-14" and s["source_class"] == "C" and s["outcome"] == "insufficient data"
    assert s["region"] == "HAUTE-GARONNE (31)" and s["case_ref"] == "GEIPAN 77"


async def test_atlas_page(dsn, monkeypatch, tmp_path):
    from dixie.atlas import build_atlas, _group
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        doc, _ = await rag.ingest_text_id("memo", "memo://a", "A light over Lyon </script> test.")
        async with db.acquire() as conn:
            await conn.execute("INSERT INTO sightings(document_id,page_idx,date,year,location,country,lat,lon,"
                               "geo_precision,summary,quote,quote_located,model,outcome) VALUES($1,0,'1979-03-12',"
                               "1979,'Lyon','France',45.76,4.84,'place','light </script> over Lyon','',false,'t',"
                               "'unresolved')", doc)
        res = await build_atlas(repo, tmp_path / "atlas.html")
        html = (tmp_path / "atlas.html").read_text()
        assert res["sightings"] == 1 and res["placed"] == 1
        assert html.startswith("<title>") and "light <\\/script> over Lyon" in html   # can't close the data block
        assert _group("resolved", None) == "explained" and _group(None, "D1") == "unexplained"
        # the year player: controls, keyboard, the big year label
        for bit in ('id="play"', 'id="back"', 'id="fwd"', 'id="p-win"', 'id="p-speed"', 'id="yearbig"',
                    'e.key === "ArrowRight"', "prefers-reduced-motion"):
            assert bit in html, bit
    finally:
        await db.close()


async def test_web_ui_serves_atlas_with_token(dsn, monkeypatch, tmp_path):
    import asyncio
    import socket
    import httpx
    from dixie.webui import WebUI, web_token
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        doc, _ = await rag.ingest_text_id("memo", "memo://w", "A light over Lyon.")
        async with db.acquire() as conn:
            await conn.execute("INSERT INTO sightings(document_id,page_idx,date,year,location,country,lat,lon,"
                               "geo_precision,summary,quote,quote_located,model) VALUES($1,0,'1979-03-12',1979,"
                               "'Lyon','France',45.76,4.84,'place','light over Lyon','',false,'t')", doc)
        tok = await web_token(repo)
        assert tok == await web_token(repo) and tok != await web_token(repo, renew=True)
        tok = await web_token(repo)
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            port = s.getsockname()[1]
        server = WebUI(dsn, tok, port=port, title="Test College")
        await asyncio.to_thread(server.start)
        try:
            async with httpx.AsyncClient(timeout=30) as c:
                assert (await c.get(f"http://127.0.0.1:{port}/atlas")).status_code == 403
                assert (await c.get(f"http://127.0.0.1:{port}/?t=wrong")).status_code == 403
                r = await c.get(server.url().replace("localhost", "127.0.0.1"))
                assert r.status_code == 200 and "<span class=\"lab\">Sightings</span>" in r.text and "</svg>1</span>" in r.text and "/atlas?t=" in r.text
                r = await c.get(server.url("atlas", s=1).replace("localhost", "127.0.0.1"))
                assert r.status_code == 200 and r.text.startswith("<!doctype html>")
                assert "Test College Atlas" in r.text and "light over Lyon" in r.text
        finally:
            await asyncio.to_thread(server.stop)
    finally:
        await db.close()


async def test_near_miss_review(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    from dixie import events as ev
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        ids = []
        for i, (loc, lat, lon, prec) in enumerate([("near Mt. Rainier", 46.85, -121.76, "place"),
                                                   ("Cascade mountains near Mount Rainier, Wash.", 47.5, -120.5,
                                                    "region"),
                                                   ("Boise, Idaho", 43.6, -116.2, "place")]):
            doc, _ = await rag.ingest_text_id(f"d{i}", f"memo://nm{i}", f"report {i}")
            async with db.acquire() as conn:
                ids.append(await conn.fetchval(
                    "INSERT INTO sightings(document_id,page_idx,date,year,location,country,lat,lon,geo_precision,"
                    "summary,quote,quote_located,model) VALUES($1,0,'1947-06-24',1947,$2,'United States',$3,$4,$5,"
                    "'Kenneth Arnold saw nine objects','',false,'t') RETURNING id", doc, loc, lat, lon, prec))
        await ev.build_events(repo)
        assert (await ev.query_events(db, min_documents=2)) == []        # the rules keep them apart
        pairs = await ev.near_miss_pairs(repo)
        assert len(pairs) == 1 and "rainier" in pairs[0][2]              # Boise is neither close nor named alike
        asked = []

        async def fake_complete(ref, messages, temperature=0.7, usage_meta=None, **kw):
            asked.append(messages[0]["content"])
            return '{"same": [1]}'
        monkeypatch.setattr(llm, "complete", fake_complete)
        res = await ev.review_near_misses(repo, model="x/y")
        assert res["same"] == 1
        top = (await ev.query_events(db, min_documents=2))[0]
        assert top["n_documents"] == 2 and "model-confirmed same incident" in top["match_basis"]
        again = await ev.review_near_misses(repo, model="x/y")
        assert again["pairs"] == 0 and len(asked) == 1                  # decisions are remembered
        await ev.build_events(repo)                                       # and survive a rebuild
        assert (await ev.query_events(db, min_documents=2))[0]["n_documents"] == 2
    finally:
        await db.close()
