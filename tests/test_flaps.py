"""Flaps: bursts of reports close in place and time, against each place's usual rate."""
import random
from datetime import date, timedelta

import httpx

from dixie import flaps as fp
from tests.test_analysis import _setup


def _rows():
    rng = random.Random(1)
    rows, k = [], 0

    def add(lat, lon, d, coll="NUFORC", doc=1, cat=True):
        nonlocal k
        k += 1
        rows.append({"id": k, "date": d.isoformat(), "day": d.toordinal(), "lat": lat, "lon": lon, "location": "X",
                     "region": "", "country": "USA", "shape": "light", "outcome": None, "explanation": None,
                     "summary": "a light", "document_id": doc, "coll": coll, "catalogue": cat, "event_id": None})
    start = date(2000, 1, 1)
    for i in range(3000):                      # a busy city: steady background, ~1 report a day, no burst
        add(40.0 + rng.uniform(-.2, .2), -100.0 + rng.uniform(-.2, .2), start + timedelta(days=rng.randrange(2190)))
    for i in range(300):                       # a quiet town: sparse background
        add(35.0 + rng.uniform(-.2, .2), -90.0 + rng.uniform(-.2, .2), start + timedelta(days=rng.randrange(2190)))
    burst = date(2003, 6, 10)
    for i in range(25):                        # ... and a burst there, from two sources
        add(35.0 + rng.uniform(-.1, .1), -90.0 + rng.uniform(-.1, .1), burst + timedelta(days=rng.randrange(3)),
            coll="NUFORC" if i % 3 else "UFO books", doc=1 if i % 3 else 2, cat=bool(i % 3))
    return rows


def test_scan_finds_the_burst_not_the_busy_city():
    rows = _rows()
    res = fp.scan(rows)
    assert len(res["flaps"]) == 1
    f = res["flaps"][0]
    d = fp.describe(f, res["source_days"])
    assert abs(d["lat"] - 35.0) < .3 and d["start"].startswith("2003-06")
    assert d["n_reports"] >= 25 and d["kind"] == "multi-source" and f["ratio"] > 10
    assert len(d["typical"]) == 10 and all(0 < t <= 1 for t in d["typicality"].values())


def test_kind_rules():
    rows = [{"id": i, "lat": 1.0, "lon": 1.0, "day": 700000, "location": "A", "region": "", "country": "",
             "shape": "", "outcome": None, "explanation": None, "summary": "", "document_id": 7, "coll": "UFO books",
             "catalogue": False, "event_id": 3 if i < 4 else None} for i in range(6)]
    f = {"members": rows, "d0": 700000, "d1": 700000}
    d = fp.describe(f, {})
    assert d["kind"] == "one document" and d["n_incidents"] == 3          # four retellings of one incident + 2
    for r in rows:
        r["catalogue"] = True
    assert fp.describe(f, {})["kind"] == "single source"                   # a catalogue files separate reports


async def test_build_store_and_pages(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async with db.acquire() as c:
            coll = await c.fetchval("INSERT INTO collections(name, slug, kind) VALUES('NUFORC test','nuforc-test','records') RETURNING id")
            doc = await c.fetchval("INSERT INTO documents(title,source,collection_id) VALUES('n','catalog://nuforc/x',$1) "
                                   "RETURNING id", coll)
            rows = _rows()
            await c.executemany("INSERT INTO sightings(document_id,page_idx,date,year,lat,lon,location,country,shape,"
                                "summary,quote,geo_precision) VALUES($1,0,$2,$3,$4,$5,$6,$7,$8,$9,'',$10)",
                                [(doc, r["date"], int(r["date"][:4]), r["lat"], r["lon"], r["location"], r["country"],
                                  r["shape"], r["summary"], "place") for r in rows])
        monkeypatch.setattr(fp, "coincidences", lambda *a, **k: [{"kind": "holiday", "what": "test"}])

        async def fake(ref, messages, **kw):
            return '{"name": "Lights over X, June 2003", "description": "Lights."}'
        monkeypatch.setattr(llm, "complete", fake)
        r = await fp.build(repo, sensitivity=False)
        assert r["flaps"] == 1 and r["points"] == 3325
        run, flaps = await fp.latest(repo)
        assert flaps[0]["name"] == "Lights over X, June 2003" and flaps[0]["n_reports"] >= 25
        assert len(await fp.flap_ids(repo, flaps[0]["id"])) == flaps[0]["n_reports"]
        w = WebUI(dsn, "tok", port=8797)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8797", timeout=30) as h:
                assert (await h.get("/flaps")).status_code == 403
                page = await h.get("/flaps", params={"t": "tok"})
                assert page.status_code == 200 and "Lights over X, June 2003" in page.text
                one = await h.get(f"/flaps/{flaps[0]['id']}", params={"t": "tok"})
                assert one.status_code == 200 and "not an explanation" in one.text and "flap=" in one.text
                assert (await h.get("/flaps/999999", params={"t": "tok"})).status_code == 404
                atlas = await h.get("/atlas", params={"t": "tok", "flap": flaps[0]["id"]})
                assert atlas.status_code == 200 and "flap: Lights over X" in atlas.text
        finally:
            w.stop()
    finally:
        await db.close()
