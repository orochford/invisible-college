"""Which unexplained reports resemble explained ones: training, scoring, storage and the web page."""
import random

import httpx

from tests.test_analysis import _setup


def _rows():
    """Synthetic adjudicated reports: GEIPAN balloons and planets (French), documents with unexplained craft."""
    rng = random.Random(1)
    rows, i = [], 0

    def add(coll, summary, outcome, expl, shape=None, tod=None, event=None, country="France"):
        nonlocal i
        i += 1
        rows.append({"id": i, "summary": summary, "shape": shape, "color": None, "time_of_day": tod, "duration": "5 min",
                     "object_count": "1", "sensors": [], "outcome": outcome, "explanation": expl, "country": country,
                     "year": 1990 + rng.randint(0, 20), "date": None, "location": f"place {i}", "document_id": i,
                     "page_idx": 0, "coll": coll, "sky_basis": None, "event_id": event})
    for k in range(70):
        add("GEIPAN", "Une boule orange lumineuse silencieuse monte lentement puis disparait dans le ciel nocturne.",
            "resolved", "Ballon de type lanterne thaïlandaise", "sphere", "22:00", event=1000 + k // 2)
        add("GEIPAN", "Point lumineux tres brillant fixe bas sur l'horizon a l'ouest au crepuscule, scintille.",
            "resolved", "Planète Vénus", "light", "19:00")
    for k in range(80):
        add("UFO books", "A huge metallic disc-shaped craft hovered silently over the field then shot away at "
            "incredible speed, witnesses felt heat and the car engine stalled.", "unresolved", None, "disc",
            "afternoon", country="United States")
    for k in range(10):    # to be scored: unexplained, but described like the lanterns
        add("GEIPAN", "Une boule orange lumineuse silencieuse monte lentement et disparait, ciel nocturne.",
            "insufficient data", None, "sphere", "23:00")
    return rows


def test_train_and_score_pure():
    from dixie import resemblance as rs
    rows = _rows()
    assert rs.label(rows[0]) == "balloon / lantern" and rs.label(rows[1]) == "star / planet / moon"
    assert rs.label(rows[150]) == "unexplained" and rs.label(rows[-1]) is None
    assert "balloon" not in rs.description_words({"summary": "it turned out to be a weather balloon, orange glow",
                                                  "coll": "UFO books"})
    t = rs.train(rows)
    assert set(t["classes"]) == {"balloon / lantern", "star / planet / moon", "unexplained"}
    cv = t["metrics"]["grouped_cv"]["all"]
    assert cv["n"] == 220 and cv["accuracy"] > 0.8 and cv["auc_explained_vs_unexplained"] > 0.8
    assert "GEIPAN" in t["metrics"]["grouped_cv"]["by_source"] and t["metrics"]["calibration"]
    scored = rs.score(t)
    res = {s["sighting_id"]: s for s in scored if s["kind"] == "resembles"}
    lanterns_like = [res[r["id"]] for r in rows[-10:]]
    assert all(s["family"] == "balloon / lantern" and s["p"] > 0.5 for s in lanterns_like)
    nb = lanterns_like[0]["neighbours"]
    assert len(nb) == 3 and all(n["family"] == "balloon / lantern" for n in nb)
    assert lanterns_like[0]["top_features"] and lanterns_like[0]["stated"] == "insufficient data"
    # the unexplained discs were in training: scored out of fold, and they don't look like lanterns
    disc = res[rows[150]["id"]]
    assert disc["p_unexplained"] > 0.5


async def test_build_store_and_page(dsn, monkeypatch, tmp_path):
    from dixie import resemblance as rs
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        rows = _rows()
        async with db.acquire() as c:
            colls = {n: (await repo.ensure_collection(n, 'records')).id
                     for n in ("GEIPAN", "UFO books")}
            for r in rows:
                doc = await c.fetchval("INSERT INTO documents(title,source,collection_id) VALUES($1,$2,$3) RETURNING id",
                                       f"d{r['id']}", f"s{r['id']}", colls[r["coll"]])
                await c.execute("INSERT INTO sightings(document_id,page_idx,summary,shape,time_of_day,duration,"
                                "object_count,outcome,explanation,country,year,location) "
                                "VALUES($1,0,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)", doc, r["summary"], r["shape"],
                                r["time_of_day"], r["duration"], r["object_count"], r["outcome"], r["explanation"],
                                r["country"], r["year"], r["location"])
        out = await rs.build(repo, tmp_path)
        assert out["n_train"] == 220 and out["n_scored"] == 90          # 80 unexplained discs + 10 insufficient
        assert (tmp_path / "models").exists()
        total, top = await rs.ranked(repo, "resembles", "balloon / lantern")
        assert total >= 10 and top[0]["p"] >= top[-1]["p"] and top[0]["neighbours"]
        assert (await rs.rescore(repo, tmp_path))["rescored"] == 10      # the ones not in training
        w = WebUI(dsn, "tok", port=8797)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8797", timeout=30) as h:
                assert (await h.get("/resemblance")).status_code == 403
                page = await h.get("/resemblance", params={"t": "tok"})
                assert page.status_code == 200 and "decides nothing" in page.text and "Calibration" in page.text
                lst = await h.get("/resemblance/list/resembles", params={"t": "tok", "fam": "balloon / lantern"})
                assert lst.status_code == 200 and "/review?t=tok&amp;s=" in lst.text and "case card" in lst.text
                assert (await h.get("/resemblance/list/mislabel", params={"t": "tok"})).status_code == 200
                assert (await h.get("/resemblance/list/nope", params={"t": "tok"})).status_code == 404
                assert "/resemblance?t=tok" in (await h.get("/", params={"t": "tok"})).text
        finally:
            w.stop()
    finally:
        await db.close()
