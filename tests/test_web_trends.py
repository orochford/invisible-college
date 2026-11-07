"""Trends page: normalising free text, Wilson intervals, the aggregate, and the token-checked routes."""
import httpx

from tests.test_analysis import _setup


def test_wilson_and_buckets():
    from dixie import web_trends as wt
    lo, hi = wt.wilson(8, 10)
    assert round(lo, 3) == 0.490 and round(hi, 3) == 0.943
    assert wt.wilson(0, 0) == (0.0, 0.0) and wt.wilson(0, 5)[0] == 0.0
    assert wt.shape_family("Flying saucer") == "disc" and wt.shape_family("cigar-shaped") == "cigar / cylinder"
    assert wt.shape_family("") is None and wt.shape_family("teardrop") == "other"
    assert wt.evidence_bucket(["visual"]) == "visual only"
    assert wt.evidence_bucket(["visual", "radar"]) == "visual + 1 instrument type"
    assert wt.evidence_bucket(["FLIR", "radar"]) == "2+ instrument types"
    assert wt.evidence_bucket(["camera"]) == "instrument only" and wt.evidence_bucket([]) is None
    assert wt.witness_bucket("Kenneth Arnold") == "one"
    assert wt.witness_bucket("two fishermen") == "two or three"
    assert wt.witness_bucket("five U.S. Army service members") == "four or more"
    assert wt.witness_bucket("hundreds of people") == "four or more"
    assert wt.witness_bucket("Betty and Barney Hill") == "several (not counted)"
    assert wt.witness_bucket("P2V3 No. 7 crew") == "several (not counted)"
    assert wt.witness_bucket("unspecified observers") is None
    assert wt.decade(1932) == "before 1940" and wt.decade(1957) == "1950s" and wt.decade(None) is None
    assert wt.outcome_norm("insufficient_data") == "insufficient data"


def test_aggregate():
    from dixie import web_trends as wt
    raw = [{"id": i, "year": y, "coll": c, "shape": s, "sensors": sen, "witnesses": w, "witness_kind": "civilian",
            "outcome": o, "source_class": None, "light": "night", "ndocs": nd}
           for i, (y, c, s, sen, w, o, nd) in enumerate([
               (1952, "PURSUE", "disc", ["visual", "radar"], "two pilots", "unresolved", 2),
               (1957, "PURSUE", "sphere", ["visual"], "a farmer", "resolved", 1),
               (1966, "books", "light", ["visual"], "a woman", "unresolved", 1),
               (None, "books", "", ["photo"], "", "hoax", None)])]
    d = wt.aggregate(wt.prepare(raw))
    assert d["n"] == 4 and d["undated"] == 1 and d["decades"] == ["1950s", "1960s"]
    assert d["volume"][0] == {"decade": "1950s", "n": 2, "by": {"PURSUE": 2}}
    assert d["unresolved"]["k"] == 2 and d["unresolved"]["n"] == 4
    shape = d["compositions"][0]
    assert shape["rows"][0]["by"] == {"disc": 1, "sphere / orb": 1} and shape["stated"] == 3
    corro = next(p for p in d["rates"] if p["key"] == "corroboration")["rows"]
    assert [r["label"] for r in corro] == ["1 document", "2 documents", "not grouped into an incident"]
    f = wt.aggregate(wt.prepare(raw), coll="PURSUE", y0=1955, y1=1960)
    assert f["n"] == 1 and f["year_filter"] and f["unresolved"]["k"] == 0


def test_matching_for_atlas():
    from dixie import web_trends as wt
    raw = [{"id": i, "year": y, "coll": c, "shape": None, "sensors": sen, "witnesses": None, "witness_kind": None,
            "outcome": o, "source_class": None, "light": None, "ndocs": nd}
           for i, (y, c, sen, o, nd) in enumerate([
               (1952, "PURSUE", ["visual", "radar"], "unresolved", 2),
               (1957, "PURSUE", ["visual"], None, None),
               (1966, "books", ["visual", "radar"], "resolved", 1),
               (None, "books", ["radar"], "unresolved", None)], start=10)]
    rows = wt.prepare(raw)
    assert not wt.wants_filter({}) and not wt.wants_filter({"k": "nonsense", "v": "x"})
    ids, label = wt.matching(rows, {"d": "1950s"})
    assert ids == [10, 11] and label == "1950s"
    ids, label = wt.matching(rows, {"k": "evidence", "v": "visual + 1 instrument type"})
    assert ids == [10, 12] and "Sensors" in label and "stated outcome" in label
    # the row counts only sightings with an outcome, like the bar; the year filter drops undated ones
    assert wt.matching(rows, {"k": "corroboration", "v": "not grouped into an incident"})[0] == [13]
    assert wt.matching(rows, {"c": "books", "from": "1960"})[0] == [12]
    # same totals as the bars they come from
    d = wt.aggregate(rows)
    ev = next(p for p in d["rates"] if p["key"] == "evidence")["rows"]
    assert {r["label"]: r["n"] for r in ev}["visual + 1 instrument type"] == 2
    assert next(r for r in d["volume"] if r["decade"] == "1950s")["n"] == 2


async def test_routes(dsn, monkeypatch, tmp_path):
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        p = tmp_path / "r.txt"
        p.write_text("A report of a disc over the base.")
        doc_id, _, _ = await rag.ingest_target(str(p))
        async with db.acquire() as c:
            for y, o, sh in ((1952, "unresolved", "disc"), (1953, "resolved", "saucer"), (1971, "unresolved", "light")):
                await c.execute("INSERT INTO sightings(document_id, year, outcome, shape, sensors, summary) "
                                "VALUES($1,$2,$3,$4,'{visual}','x')", doc_id, y, o, sh)
            dropped = await c.fetchval("INSERT INTO sightings(document_id, year, outcome, shape, sensors, summary, "
                                       "review) VALUES($1,1955,'unresolved','disc','{visual}','x','dropped') "
                                       "RETURNING id", doc_id)
            keep = [r["id"] for r in await c.fetch("SELECT id FROM sightings WHERE year < 1960 AND review IS NULL "
                                                   "ORDER BY id")]
        w = WebUI(dsn, "tok", port=8791)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8791", timeout=30) as h:
                assert (await h.get("/trends")).status_code == 403
                assert (await h.get("/trends/data")).status_code == 403
                page = await h.get("/trends", params={"t": "tok"})
                assert page.status_code == 200 and "How unresolved rates vary" in page.text
                assert "Patterns in reported UFO sightings" in page.text and "Reports in view" not in page.text  # drawn by JS
                assert "methodology" in page.text and "Within each collection" in page.text
                for part in ("What changed over time?", "How far can the counts be trusted?", "Waves:",
                             "null check", "What was in the sky", "Data quality by collection",
                             "How do sources compare?", "Verdicts by source", "Comparing sources."):
                    assert part in page.text
                d = (await h.get("/trends/data", params={"t": "tok"})).json()
                assert d["n"] == 3 and d["decades"] == ["1950s", "1970s"]
                assert d["compare"]["groups"] == ["Documents and books"] and d["compare"]["outcome"][0]["n"] == 3
                q = d["more"]["quality"]["rows"]
                assert sum(r["dropped"] for r in q) == 1 and sum(r["reports"] for r in q) == 3   # dropped: counted here only
                assert d["compositions"][0]["rows"][0]["by"] == {"disc": 2}
                inc = (await h.get("/trends/data", params={"t": "tok", "m": "incidents"})).json()
                assert inc["mode"] == "incidents" and inc["unit"] == "incidents" and inc["n"] == 3
                d = (await h.get("/trends/data", params={"t": "tok", "from": "1960", "to": "abc"})).json()
                assert d["n"] == 1 and d["unresolved"]["rate"] == 1.0
                assert "/trends?t=tok" in (await h.get("/", params={"t": "tok"})).text
                # a bar's click-through: the atlas carries only that decade, dropped rows stay out
                plain = (await h.get("/atlas", params={"t": "tok"})).text
                assert '<script id="atlas-only" type="application/json">null</script>' in plain
                a = await h.get("/atlas", params={"t": "tok", "d": "1950s"})
                assert a.status_code == 200
                import re, json
                only = json.loads(re.search(r'id="atlas-only" type="application/json">(.*?)</script>', a.text).group(1))
                assert sorted(only["ids"]) == keep and dropped not in only["ids"] and only["label"] == "1950s"
                b = await h.get("/atlas", params={"t": "tok", "k": "evidence", "v": "visual only", "from": "1970"})
                only = json.loads(re.search(r'id="atlas-only" type="application/json">(.*?)</script>', b.text).group(1))
                assert len(only["ids"]) == 1 and only["back"] == {"from": "1970"}
                assert (await h.get("/atlas", params={"d": "1950s"})).status_code == 403
        finally:
            w.stop()
    finally:
        await db.close()


def test_eda_normalisers():
    from dixie import web_trends as wt
    assert wt.part_of_day("21:30") == ("night", 21) and wt.part_of_day("about 3 p.m.") == ("afternoon", 15)
    assert wt.part_of_day("0230 hrs") == ("night", 2) and wt.part_of_day("late evening") == ("evening", None)
    assert wt.part_of_day("daylight") == ("daytime (no hour)", None) and wt.part_of_day("unknown") == (None, None)
    assert wt.month_of("1947-07-04") == 7 and wt.month_of("1947") is None and wt.month_of(None) is None
    assert wt.explanation_family("planet (Venus)") == "star / planet / moon"       # not "plane"
    assert wt.explanation_family("aircraft (vapor trails from two B-29s)") == "aircraft / drone"
    assert wt.explanation_family("hoax (part of the Ummo affair)") == "hoax"
    assert wt.explanation_family("fishing nets") == "other" and wt.explanation_family("") is None
    assert wt.country_norm("USA") == "United States" and wt.country_norm(" ") is None


def _raw(rows):
    keys = ("year", "coll", "shape", "sensors", "outcome", "date", "time_of_day", "country", "explanation",
            "event_id", "ndocs", "event_outcome", "event_year")
    return [{"id": i, "witnesses": None, "witness_kind": None, "source_class": None, "light": None, "color": None,
             "duration": None, "placed": False, **dict(zip(keys, r))} for i, r in enumerate(rows, start=1)]


def test_denominators_colours_small_n_and_incidents():
    from dixie import web_trends as wt
    raw = _raw([
        (1952, "PURSUE", "disc", ["visual"], "unresolved", "1952-07-19", "21:40", "USA", None, 1, 2, "unresolved", 1952),
        (1952, "books", "saucer", ["visual"], "unresolved", "1952-07-19", "night", "United States", None, 1, 2, None, 1952),
        (1957, "PURSUE", None, ["radar"], "resolved", "1957", None, "France", "balloon", 2, 1, None, 1957),
        (None, "books", "light", ["visual"], "unresolved", None, None, None, None, 3, 1, None, None),
        (None, "AARO", None, ["FLIR"], None, None, None, None, None, 4, 1, None, None)])
    rows = wt.prepare(raw)
    d = wt.aggregate(rows)
    # every chart's exclusions add up to what's in view
    assert d["n"] == 5 and d["dated"] == 3 and d["undated_in_view"] == 2
    out = next(c for c in d["compositions"] if c["key"] == "outcome")
    assert out["stated"] == 3 and out["excluded"] == {"undated": 2, "not_stated": 0} and d["unresolved"]["n"] == 4
    shape = next(c for c in d["compositions"] if c["key"] == "shape")
    assert shape["stated"] == 2 and shape["excluded"]["not_stated"] == 1
    e = d["eda"]
    assert e["hours"]["stated"] == 1 and e["hours"]["counts"][21] == 1
    assert e["months"]["stated"] == 2 and e["countries"]["rows"][0] == {"label": "United States", "n": 2}
    assert e["explanations"]["rows"][0]["label"] == "balloon / lantern" and e["explanations"]["resolved_with"] == 1
    assert {r["label"]: r["n"] for r in e["completeness"]["rows"]}["date (year)"] == 3
    # small samples are flagged; within-collection comparisons exist
    ev = next(p for p in d["rates"] if p["key"] == "evidence")
    assert all(r["small"] for r in ev["rows"]) and {w["coll"] for w in ev["within"]} == {"PURSUE", "books"}
    assert ev["with_outcome"] == 4 and ev["with_field"] == 4
    # colours come from fixed lists, not from what is in view
    a = wt.aggregate(rows, coll="AARO")
    assert a["colors"] == d["colors"] and a["colors"]["evidence"][0] == "visual only"
    # incidents: the two 1952 reports are one incident, which takes the event's outcome
    inc = wt.aggregate(rows, mode="incidents")
    assert inc["n"] == 4 and inc["reports_total"] == 5 and inc["unit"] == "incidents"
    assert inc["volume"] == [{"decade": "1950s", "n": 2, "by": {"PURSUE": 2}}] and inc["corroborated"] == 1
    # a collection filter keeps an incident if any of its reports match; the atlas gets all its reports
    assert wt.aggregate(rows, coll="books", mode="incidents")["n"] == 2
    ids, label = wt.matching(rows, {"m": "incidents", "d": "1950s"})
    assert sorted(ids) == [1, 2, 3] and "incident" in label


def test_more_normalisers():
    from dixie import web_trends as wt
    d = wt.duration_seconds
    assert d("about five minutes") == 300 and d("two or three minutes") == 150 and d("15 min") == 900
    assert d("half an hour") == 1800 and d("a few seconds") == 3 and d("1.5 hours") == 5400
    assert d("brief") is None and d("") is None and d("for 2 hrs") == 7200
    assert wt.duration_bin(30) == "10–60 s" and wt.duration_bin(300) == "5–15 min" and wt.duration_bin(None) is None
    ob = wt.objects_bucket
    assert [ob(x) for x in ("1", "2", "five or six", "12", "several", "a couple", "", "unknown")] == \
        ["1", "2", "4–9", "10 or more", "several (not counted)", "several (not counted)", None, None]
    assert wt.moon_phase8("2000-01-06") == 0 and wt.moon_phase8("2000-01-21") == 4 and wt.moon_phase8("2000-01") is None
    assert wt.weekday("2026-11-07") == 5 and wt.weekday("1947") is None
    sky = wt.sky_flags({"sky_basis": "21:30 local", "sun_alt": "-20",
                        "sky_bodies": '[{"name": "Venus", "alt": 10, "mag": -4.2}, {"name": "Vega", "alt": 50, "mag": 0, "star": true}]',
                        "sky_moon": {"alt": 20, "lit": 80}, "sky_showers": [{"zhr": 100, "days_from_peak": 1}],
                        "sky_launches": [{"km": 800, "hours_before": 1.5}]})
    assert sky["basis"] == "clock" and all(sky["flags"].values())
    day = wt.sky_flags({"sky_basis": "date only: checked at 22:00 local", "sun_alt": "5",
                        "sky_bodies": [{"name": "Venus", "alt": 10, "mag": -4}]})
    assert day["basis"] == "date" and not day["flags"]["Venus up"]          # sun up: not visible
    assert wt.sky_flags({}) is None


def test_waves_repeats_sky_quality():
    from dixie import web_trends as wt
    raw = []
    i = 0
    for y in range(1940, 1961):                       # a quiet baseline of 3 a year, and a 1947 wave of 40
        for _ in range(40 if y == 1947 else 3):
            i += 1
            raw.append({"shape": None, "sensors": [], "witnesses": None, "witness_kind": None, "source_class": None,
                        "light": None, "color": None, "time_of_day": None, "explanation": None,
                        "event_outcome": None, "event_year": None, "placed": False,
                        "id": i, "year": y, "coll": "books" if i % 2 else "files", "date": f"{y}-07-0{1 + i % 7}",
                        "country": "United States", "outcome": "unresolved" if i % 3 else "resolved",
                        "event_id": 1 if y == 1947 and i % 4 == 0 else 1000 + i, "ndocs": 3 if y == 1947 and i % 4 == 0 else 1,
                        "duration": "about five minutes" if i % 5 == 0 else None, "object_count": "2" if i % 2 else "1",
                        "sky_basis": "21:00 local" if i % 2 else "date only: checked at 22:00 local", "sun_alt": "-15",
                        "sky_bodies": [{"name": "Jupiter", "alt": 20, "mag": -2.3}] if i % 3 == 0 else [],
                        "quote_located": i % 10 != 0})
    rows = wt.prepare(raw)
    w = wt.waves(rows)
    assert [x["year"] for x in w["waves"]] == [1947] and w["waves"][0]["n"] == 40
    assert w["waves"][0]["incidents"] < 40 and w["waves"][0]["expected"] == 3
    rp = wt.repeats(rows, {1: {"date": "1947-07-04", "place": "Roswell", "country": "United States", "summary": "x"}})
    assert rp["top"][0]["event"] == 1 and rp["top"][0]["reports"] == 10 and rp["top"][0]["place"] == "Roswell"
    assert sum(x["n"] for x in rp["by_reports"]) == rp["incidents"] and rp["multi_doc"] == 1
    sk = wt.sky(rows)
    planet = next(f for f in sk["flags"] if f["flag"] == "bright planet up")
    assert planet["n"] == sk["basis"]["clock"] and planet["timed"]               # clock times only
    shower = next(f for f in sk["flags"] if f["flag"].startswith("meteor"))
    assert shower["n"] == sk["checked"] and not shower["timed"]
    assert {o["label"] for o in planet["by_outcome"]} == {"unresolved", "resolved or hoax", "insufficient data"}
    q = wt.quality(rows, [{"coll": "books", "ok": 2, "fixed": 1, "dropped": 4}])
    books = next(r for r in q["rows"] if r["coll"] == "books")
    assert books["ok"] == 2 and books["dropped"] == 4 and books["fields"]["year"] == books["reports"]
    d = wt.aggregate(rows)
    m = d["more"]
    assert m["durations"]["parsed"] == m["durations"]["stated"] > 0
    assert m["dow"]["total"] == len(rows) and len(m["moon"]["counts"]) == 8 and m["dow"]["crit05"] == 12.59
    assert {r["label"] for r in m["objects"]["rows"]} == {"1", "2"}
    assert next(p for p in d["rates"] if p["key"] == "objects")["rows"]
    assert {c["key"] for c in d["compositions"]} >= {"coll", "kind", "explanation", "shape", "evidence"}
    # atlas: one incident (all its reports), one wave year
    ids, label = wt.matching(rows, {"e": "1"})
    assert len(ids) == 10 and "incident 1" in label and wt.wants_filter({"e": "1"}) and wt.wants_filter({"y": "1947"})
    assert len(wt.matching(rows, {"y": "1947"})[0]) == 40


def test_context_checks():
    from dixie import web_trends as wt
    fb_ok = {"status": "checked", "match": True}
    rs_ok = {"status": "checked", "match": False, "stations": [{"id": "X", "per_day": 2.0}]}
    wx_ok = {"status": "checked", "cloudy": True, "obscured": False, "fog_likely": True, "precip": False}
    raw = []
    for i in range(40):
        raw.append({"id": i, "year": 1995 if i < 30 else 1970, "coll": "files", "date": "1995-05-05",
                    "shape": None, "sensors": [], "witnesses": None, "witness_kind": None, "source_class": None,
                    "light": None, "color": None, "time_of_day": "21:00", "explanation": None, "country": None,
                    "duration": None, "object_count": None, "placed": True, "event_id": None, "ndocs": 1,
                    "event_outcome": None, "event_year": None, "quote_located": True,
                    "outcome": "unresolved" if i % 2 else "resolved",
                    "ctx_fb": fb_ok if i < 30 else {"status": "not covered (database starts 1988-04-15)"},
                    "ctx_rs": rs_ok if i % 4 else {"status": "no clock time", "match": None},
                    "ctx_wx": wx_ok if i < 10 else {"status": "no station within range"}})
    raw.append({**raw[0], "id": 99, "ctx_fb": None, "ctx_rs": None, "ctx_wx": None})     # never checked
    rows = wt.prepare(raw)
    cx = wt.context_checks(rows)
    by = {f["flag"]: f for f in cx["flags"]}
    assert cx["with"] == 40 and cx["total"] == 41
    fire = by[wt.CTX_FLAGS[0]]
    assert fire["n"] == 30 and fire["k"] == 30                      # 1970 reports: not covered, left out
    balloon = by[wt.CTX_FLAGS[1]]
    assert balloon["n"] == 30 and balloon["k"] == 0 and balloon["chance"] == 0.25
    fog = by[wt.CTX_FLAGS[3]]
    assert fog["n"] == 10 and fog["k"] == 10 and fog["small"]
    assert cx["status"]["weather"] == {"checked": 10, "no station within range": 30}
    assert cx["decades"] == ["1970s", "1990s"]
    # an unread time with no date is not a clock time
    assert wt.sky_flags({"sky_basis": "time not read: 'late'; date only: checked at 22:00 local"})["basis"] == "date"
    assert "context" in wt.aggregate(rows)["more"]


def test_sankey_flows():
    from dixie import web_trends as wt
    raw = [{"id": i, "year": y, "coll": c, "shape": sh, "sensors": sen, "witnesses": None, "witness_kind": None,
            "outcome": o, "source_class": None, "light": None, "ndocs": None}
           for i, (y, c, sh, sen, o) in enumerate([
               (1952, "PURSUE", "disc", ["visual", "radar"], "unresolved"),
               (1953, "PURSUE", "disc", ["visual"], "resolved"),
               (1966, "books", "light", ["visual"], "unresolved"),
               (1967, "books", None, [], None)], start=1)]
    rows = wt.prepare(raw)
    assert wt.sankey_stages("collection,outcome") == ["collection", "outcome"]
    assert wt.sankey_stages("nonsense") == wt.SANKEY_DEFAULT and wt.sankey_stages("shape,shape") == wt.SANKEY_DEFAULT
    assert len(wt.sankey_stages("collection,decade,shape,outcome,sensors")) == 4
    s = wt.sankey(rows, ["collection", "sensors", "outcome"])
    # every stage adds up to the total; "not stated" is a grey node, so nothing drops out
    assert s["total"] == 4 and s["excluded"] == 0 and s["by_outcome"]
    for i in range(3):
        assert sum(n["n"] for n in s["nodes"] if n["stage"] == i) == 4
    assert {n["label"] for n in s["nodes"] if n["kind"] == "missing"} == {"not stated"}
    first = [l for l in s["links"] if s["nodes"][l["source"]]["stage"] == 0]
    assert sum(l["n"] for l in first) == 4 and all(l["outcome"] for l in first)   # split by outcome
    off = wt.sankey(rows, ["collection", "sensors", "outcome"], missing=False)
    assert off["total"] == 3 and off["excluded"] == 1 and not any(n["kind"] == "missing" for n in off["nodes"])
    # beyond the top values per stage the rest is "other"; decades are never folded
    few = wt.sankey(rows, ["shape", "decade"], top=1)
    assert {n["label"] for n in few["nodes"] if n["stage"] == 0} == {"disc", "other", "not stated"}
    assert few["folded"]["shape"] == 1
    assert {n["label"] for n in few["nodes"] if n["stage"] == 1} == {"1950s", "1960s"}
    # incident mode: one row per incident
    inc = wt.incidents(rows)
    assert wt.sankey(inc, ["collection", "outcome"])["total"] == len(inc)
    # a band's atlas link selects exactly the band's reports, and a node's link its reports
    ids, label = wt.matching(rows, {"sk": "collection,sensors,outcome", "s1": "collection", "v1": "PURSUE",
                                    "s2": "sensors", "v2": "visual only", "s3": "outcome", "v3": "resolved"})
    assert ids == [2] and "Collection: PURSUE" in label and "Outcome: resolved" in label
    assert wt.matching(rows, {"sk": "collection,outcome", "s1": "outcome", "v1": "not stated"})[0] == [4]
    assert wt.matching(rows, {"sk": "collection,outcome", "sm": "0", "s1": "collection", "v1": "books"})[0] == [3]
    assert wt.wants_filter({"s1": "collection", "v1": "x"}) and not wt.wants_filter({"s1": "bogus", "v1": "x"})
    d = wt.aggregate(rows, stages=["decade", "outcome"], missing=False)
    assert d["sankey"]["stages"][0]["key"] == "decade" and d["sankey"]["total"] == 3


async def test_sankey_routes(dsn, monkeypatch, tmp_path):
    import json, re
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        p = tmp_path / "r.txt"
        p.write_text("A report of a disc over the base.")
        doc_id, _, _ = await rag.ingest_target(str(p))
        async with db.acquire() as c:
            for y, o in ((1952, "unresolved"), (1953, "resolved"), (1971, None)):
                await c.execute("INSERT INTO sightings(document_id, year, outcome, shape, sensors, summary) "
                                "VALUES($1,$2,$3,'disc','{visual}','x')", doc_id, y, o)
        w = WebUI(dsn, "tok", port=8794)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8794", timeout=30) as h:
                t = {"t": "tok"}
                page = (await h.get("/trends", params=t)).text
                assert "How reports flow" in page and 'id="fs1"' in page and "include “not stated”" in page
                d = (await h.get("/trends/data", params=t)).json()
                assert [s["key"] for s in d["sankey"]["stages"]] == ["collection", "sensors", "outcome"]
                assert d["sankey"]["total"] == 3
                d = (await h.get("/trends/data", params={**t, "sk": "decade,outcome", "sm": "0"})).json()
                assert [s["key"] for s in d["sankey"]["stages"]] == ["decade", "outcome"]
                assert d["sankey"]["total"] == 2 and d["sankey"]["excluded"] == 1
                a = (await h.get("/atlas", params={**t, "sk": "decade,outcome", "sm": "0", "s1": "decade",
                                                   "v1": "1950s", "s2": "outcome", "v2": "resolved"})).text
                only = json.loads(re.search(r'id="atlas-only" type="application/json">(.*?)</script>', a).group(1))
                assert len(only["ids"]) == 1 and "Decade: 1950s" in only["label"]
                assert only["back"] == {"sk": "decade,outcome", "sm": "0"}
                assert (await h.get("/trends/data", params={"sk": "decade,outcome"})).status_code == 403
        finally:
            w.stop()
    finally:
        await db.close()


def test_coverage_and_caption():
    from dixie import web_trends as wt
    raw = []
    i = 0
    for y in range(1950, 1970):                       # a big source that stops in 1969
        for _ in range(30):
            i += 1
            raw.append({"id": i, "year": y, "coll": "Project Blue Book index", "outcome": None})
    for y in range(1960, 1990):                       # a small one that carries on
        i += 1
        raw.append({"id": i, "year": y, "coll": "UFO books", "outcome": None})
    raw.append({"id": i + 1, "year": None, "coll": "UFO books", "outcome": None})
    rows = wt.prepare([{**r, "shape": None, "sensors": [], "witnesses": None, "witness_kind": None,
                        "source_class": None, "light": None, "ndocs": None} for r in raw])
    cv = wt.coverage(rows, ["Project Blue Book index", "UFO books"])
    bb, books = cv["rows"]
    assert (bb["first"], bb["last"], bb["dated"], bb["peak"]) == (1950, 1969, 600, 1950)
    assert books["undated"] == 1 and books["first"] == 1960 and books["core"][0] >= 1960
    assert "closed in December 1969" in bb["note"] and cv["from"] == 1950 and cv["to"] == 1989
    assert cv["caption"].startswith("The drop after 1969 reflects the sources: Project Blue Book index ends in 1969")
    assert "no source in the library" in cv["caption"]          # 1 a year after, against 31 before
    # a source that takes over is named
    more = rows + wt.prepare([{"id": 10_000 + k, "year": 1975, "coll": "NUFORC", "outcome": None, "shape": None,
                               "sensors": [], "witnesses": None, "witness_kind": None, "source_class": None,
                               "light": None, "ndocs": None} for k in range(40)])
    cap = wt.coverage(more)["caption"]
    assert "after it mainly NUFORC" in cap
    # no big source ending early: nothing to explain
    flat = wt.coverage([r for r in rows if r["coll"] == "UFO books"])
    assert flat["caption"] == ""
    assert wt.coll_note("NUFORC reports (TidyTuesday 2023)").startswith("self-reported")
    d = wt.aggregate(rows)
    assert d["coverage"]["rows"] and d["reference"] == [] and "Project Blue Book index" in d["coll_notes"]


async def test_reference_counts_missing_empty_and_present(dsn, monkeypatch, tmp_path):
    from dixie import web_trends as wt
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async with db.acquire() as c:
            await c.execute("DROP TABLE IF EXISTS reference_counts")
            assert await wt.reference_counts(c) == []                      # missing: nothing, no error
            await c.execute("CREATE TABLE reference_counts (source text, year int, count int, scope text, kind text, "
                            "url text, note text, retrieved_at timestamptz DEFAULT now())")
            assert await wt.reference_counts(c) == []                      # empty
            await c.execute("INSERT INTO reference_counts(source, year, count, scope, kind, url) VALUES "
                            "('AARO', 2023, 291, 'US government', 'reports received', 'https://example.org/a')")
            ref = await wt.reference_counts(c)
            assert ref[0]["source"] == "AARO" and ref[0]["count"] == 291
            extra = await wt.load_extra(repo)
            assert extra["reference"][0]["year"] == 2023
            await c.execute("DROP TABLE reference_counts")
            await c.execute("CREATE TABLE reference_counts (other text)")   # another shape: still no error
            assert await wt.reference_counts(c) == []
            await c.execute("DROP TABLE reference_counts")
        rows = wt.prepare([{"id": 1, "year": 2023, "coll": "x", "shape": None, "sensors": [], "witnesses": None,
                            "witness_kind": None, "outcome": None, "source_class": None, "light": None, "ndocs": None}])
        d = wt.aggregate(rows, extra={"reference": ref}, y0=2000)
        assert d["reference"] == ref and wt.aggregate(rows, extra={"reference": ref}, y1=2020)["reference"] == []
    finally:
        await db.close()


async def test_collection_colours_follow_creation_order(dsn, monkeypatch, tmp_path):
    import httpx
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async with db.acquire() as c:
            first = await c.fetchval("INSERT INTO collections(name, slug) VALUES('small early', 'small-early') RETURNING id")
            later = await c.fetchval("INSERT INTO collections(name, slug) VALUES('big later', 'big-later') RETURNING id")
            for cid, n in ((first, 1), (later, 5)):
                doc = await c.fetchval("INSERT INTO documents(title, source, collection_id) VALUES('d','s',$1) RETURNING id", cid)
                for _ in range(n):
                    await c.execute("INSERT INTO sightings(document_id, year, summary) VALUES($1, 1990, 'x')", doc)
        w = WebUI(dsn, "tok", port=8795)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8795", timeout=30) as h:
                d = (await h.get("/trends/data", params={"t": "tok"})).json()
                # the bigger collection added later doesn't take the first colour
                assert d["collections"].index("small early") < d["collections"].index("big later")
                again = (await h.get("/trends/data", params={"t": "tok"})).json()
                assert again == d                                   # the same filters: served from memory
        finally:
            w.stop()
    finally:
        await db.close()


def test_compare_sources():
    from dixie import web_trends as wt
    assert wt.source_group("Project Blue Book index") == "Project Blue Book" and wt.source_group("GEIPAN") == "GEIPAN"
    assert wt.source_group("NUFORC reports (TidyTuesday 2023)") == "NUFORC (self-reported)"
    assert wt.source_group("UFO books") == "Documents and books"
    assert [wt.verdict(o) for o in ("resolved", "hoax", "insufficient data", "unresolved", "under analysis", None)] == \
        ["explained", "explained", "insufficient data", "unexplained", "not stated", "not stated"]
    assert wt.geipan_family("Observation astronomique de Vénus.") == "star / planet / moon"
    assert wt.geipan_family("probable observation d'un ballon (météo)") == "balloon / lantern"
    assert wt.geipan_family("passage ISS.") == "satellite / rocket / debris"
    assert wt.geipan_family("Observation de la rentrée probable d'un objet dans l'atmosphère.") == \
        "satellite / rocket / debris"
    assert wt.geipan_family("Observation de cercles de blé") == "other" and wt.geipan_family("") is None
    assert wt.geipan_family("la lunette") == "other"                      # words, not substrings
    raw = []
    i = 0

    def add(coll, year, outcome, expl=None, event=None, shape=None, n=1):
        nonlocal i
        for _ in range(n):
            i += 1
            raw.append({"id": i, "year": year, "coll": coll, "shape": shape, "sensors": ["visual"], "witnesses": None,
                        "witness_kind": None, "outcome": outcome, "explanation": expl, "source_class": None,
                        "event_id": event, "light": None, "ndocs": None})
    add("Project Blue Book index", 1952, "resolved", "Balloon (probable)", n=20)
    add("Project Blue Book index", 1952, "unresolved", event=7, n=1)
    add("Project Blue Book index", 1953, None, n=50)                          # not read yet
    add("GEIPAN", 1980, "resolved", n=25)
    add("GEIPAN", 1980, "unresolved", n=10)
    add("UFO books", 1952, "resolved", event=7)                               # disagrees with Blue Book on incident 7
    add("NUFORC reports (TidyTuesday 2023)", 2005, None, shape="triangle", n=30)
    prepared = wt.prepare(raw)
    gx = {r["id"]: "Observation astronomique de Vénus." for r in raw if r["coll"] == "GEIPAN" and r["outcome"] == "resolved"}
    c = wt.compare(prepared, gx, {7: {"date": "1952-07-19", "place": "Washington"}})
    out = {o["group"]: o for o in c["outcome"]}
    assert out["Project Blue Book"]["n"] == 21 and out["Project Blue Book"]["not_stated"] == 50
    assert c["bluebook"] == {"read": 21, "total": 71}
    assert out["GEIPAN"]["by"] == {"explained": 25, "insufficient data": 0, "unexplained": 10}
    lo, hi = out["GEIPAN"]["ci"]["unexplained"]
    assert lo < 10 / 35 < hi and not out["NUFORC (self-reported)"]["adjudicating"]
    ex = {e["group"]: e for e in c["explanations"]}
    assert ex["Project Blue Book"]["by"] == {"balloon / lantern": 20}
    assert ex["GEIPAN"]["by"] == {"star / planet / moon": 25}                # French text mapped by keyword
    assert "NUFORC (self-reported)" not in ex
    dec = {b["group"]: b["points"] for b in c["by_decade"]}
    assert [p["decade"] for p in dec["GEIPAN"]] == ["1980s"] and dec["Documents and books"] == []   # n < 30: left out
    assert c["agreement"] == [{"a": "Project Blue Book", "b": "Documents and books", "n": 1, "agree": 0, "rate": 0.0,
                               "lo": 0.0, "hi": c["agreement"][0]["hi"], "small": True}]
    assert c["disagreements"][0]["event"] == 7 and c["disagreements"][0]["place"] == "Washington"
    shapes = {r["group"]: r for r in c["describe"]["shape"]["rows"]}
    assert shapes["NUFORC (self-reported)"]["by"] == {"triangle": 30}
    # the atlas: one source and one verdict (or every report with a verdict)
    ids, label = wt.matching(prepared, {"g": "GEIPAN", "o": "unexplained"})
    assert len(ids) == 10 and label == "GEIPAN · unexplained"
    ids, label = wt.matching(prepared, {"g": "Project Blue Book", "o": "stated", "d": "1950s"})
    assert len(ids) == 21 and "with a verdict" in label
    assert wt.wants_filter({"g": "GEIPAN"}) and not wt.wants_filter({"g": "nonsense"})
