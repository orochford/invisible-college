"""Report families: features, clustering, the two review lists, storage, web pages and the atlas filter."""
import json

import httpx

from dixie import families as fm
from tests.test_analysis import _setup


def test_features_keep_out_verdicts():
    bb = {"summary": "Project Blue Book case file 9668825: Montgomery, Alabama (1947-06). Air Force verdict: "
                     "\"BALLOON\"", "coll": "Project Blue Book index"}
    assert fm.document(bb) is None                                   # index line: nothing described
    fr = {"summary": "Boule lumineuse orange, sans bruit, immobile dans le ciel. Le GEIPAN classe ce cas en A : "
                     "lanterne thaïlandaise.", "coll": "GEIPAN"}
    words = fm.text_tokens(fr)
    assert {"ball", "luminous", "orange", "silent", "stationary", "sky"} <= set(words)
    assert "lantern" not in words and "noise" not in words          # the classification sentence is gone
    en = {"summary": "Witness reported an explained hoax: three orange lights hovering over the lake", "coll": "UFO books",
          "shape": "light", "time_of_day": "21:30", "sensors": ["visual", "radar"]}
    w = fm.text_tokens(en)
    assert "hoax" not in w and "explained" not in w and "orange" in w and "lights" in w
    f = fm.feature_tokens(en)
    assert any(t.startswith("shape_") for t in f) and any(t.startswith("sensor_") for t in f)
    assert fm.document({"summary": "a light", "coll": "x"}) is None   # too little to place


def _rows():
    rows, i = [], 0
    themes = [("orange lights drifting slowly in formation over the lake", "resolved", "lantern"),
              ("triangular craft with three white lights hovering silently above the highway", "unresolved", None),
              ("metallic disc reflecting sunlight seen from the car during the afternoon", "insufficient data", None)]
    for t, (text, outcome, expl) in enumerate(themes):
        for j in range(35):
            i += 1
            o = outcome if not (t == 0 and j < 2) else "unresolved"       # two unexplained among the explained
            rows.append({"id": i, "summary": f"{text} near town {j} witnesses watched", "coll": "UFO books",
                         "shape": None, "time_of_day": None, "duration": None, "object_count": None, "sensors": [],
                         "outcome": o, "explanation": expl if o == "resolved" else None, "country": "USA",
                         "year": 1950 + j, "date": None, "location": f"town {j}", "document_id": 1, "page_idx": 0})
    i += 1
    rows.append({"id": i, "summary": "a glowing humanoid figure walked out of the reservoir carrying strange "
                                     "crystalline tubes and spoke backwards", "coll": "UFO books", "shape": None,
                 "time_of_day": None, "duration": None, "object_count": None, "sensors": [], "outcome": None,
                 "explanation": None, "country": "UK", "year": 1977, "date": None, "location": "x", "document_id": 1,
                 "page_idx": 0})
    return rows


def test_fit_and_mark():
    res = fm.mark(fm.fit(_rows(), k=3))
    assert res["k"] == 3 and res["n_clustered"] == 106
    labs = res["labels"]
    assert len(set(labs[:35])) == 1 and len(set(labs[35:70])) == 1 and len(set(labs[70:105])) == 1
    assert len({labs[0], labs[35], labs[70]}) == 3                     # the three themes come apart
    expl = res["stats"][labs[0]]
    assert expl["mostly_explained"] and expl["explanations"]
    assert sum(1 for f in res["flags"] if f["resembles_explained"]) >= 1
    assert res["flags"][-1]["outlier"]                                 # the odd one fits no family
    assert any("orange" in t or "lights" in t for t in res["top"][labs[0]])


async def test_build_store_pages_and_atlas(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        coll = await repo.ensure_collection("UFO books", "books")
        async with db.acquire() as c:
            doc = await c.fetchval("INSERT INTO documents(title,source,collection_id) VALUES('b','s',$1) RETURNING id",
                                   coll.id)
            for r in _rows():
                await c.execute("INSERT INTO sightings(document_id,page_idx,summary,outcome,explanation,country,year,"
                                "location) VALUES($1,0,$2,$3,$4,$5,$6,$7)", doc, r["summary"], r["outcome"],
                                r["explanation"], r["country"], r["year"], r["location"])

        async def fake(ref, messages, **kw):
            text = messages[0]["content"].split("Most typical reports:")[1]
            name = ("orange lights in formation" if "orange" in text else
                    "triangle of white lights" if "triangular" in text else "daytime metallic disc")
            return json.dumps({"name": name, "description": "what they share"})
        monkeypatch.setattr(llm, "complete", fake)
        r = await fm.build(repo, k=3)
        assert r["k"] == 3 and r["n_clustered"] == 106 and r["resembles_explained"] >= 1 and r["outliers"] >= 1
        run, fams = await fm.families(repo)
        assert run["n_rows"] == 106 and {f["name"] for f in fams} == {"orange lights in formation",
                                                                     "triangle of white lights", "daytime metallic disc"}
        orange = next(f for f in fams if f["name"].startswith("orange"))
        total, rows = await fm.members(repo, family=orange["id"], limit=5)
        assert total >= 35 and rows[0]["typicality"] >= rows[-1]["typicality"]
        n_res, res_rows = await fm.members(repo, flag="resembles")
        assert n_res >= 1 and all(x["resembles_explained"] for x in res_rows)
        w = WebUI(dsn, "tok", port=8797)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8797", timeout=30) as h:
                t = {"t": "tok"}
                assert (await h.get("/families")).status_code == 403
                page = await h.get("/families", params=t)
                assert page.status_code == 200 and "orange lights in formation" in page.text
                assert "resemble explained" in page.text and "fit no family" in page.text and "<svg" in page.text
                assert "report families" in page.text and " kinds\n" not in page.text and 'class="topbar"' in page.text
                assert "families in" not in page.text                                  # not "N families in M kinds"
                one = await h.get(f"/families/{orange['id']}", params=t)
                assert one.status_code == 200 and "most typical first" in one.text and "case card" in one.text
                assert (await h.get("/families/999999", params=t)).status_code == 404
                lst = await h.get("/families/list/resembles", params=t)
                assert lst.status_code == 200 and "resemble explained" in lst.text.lower()
                assert (await h.get("/families/list/nope", params=t)).status_code == 404
                atlas = await h.get("/atlas", params={**t, "fam": orange["id"]})
                assert atlas.status_code == 200 and "report family: orange lights in formation" in atlas.text
                assert "/families?t=tok" in (await h.get("/", params=t)).text      # listed on the index
        finally:
            w.stop()
        from dixie.web_trends import atlas_filter
        got = await atlas_filter(repo, {"fam": str(orange["id"])})
        assert len(got["ids"]) == orange["size"]
        got = await atlas_filter(repo, {"fl": "outliers"})
        assert got["ids"] and "fit no family" in got["label"]
    finally:
        await db.close()


def test_features_drop_places_institutions_directions():
    r = {"summary": "Bright orange lights moved north to south over Roswell, New Mexico near the Air Force base",
         "location": "Roswell, NM", "country": "USA", "coll": "x"}
    w = fm.text_tokens(r)
    assert {"bright", "orange", "lights"} <= set(w)
    assert not {"north", "south", "roswell", "new", "mexico", "air", "force"} & set(w)


def test_merge_groups_stability_neighbors_and_timeline():
    rows = _rows()
    for i, r in enumerate(rows):
        r["date"] = f"{2020 if i < 35 else 1975}-07-04"          # the orange family: all after 2019, on 4 July
        r["year"] = int(r["date"][:4])
        r["time_of_day"] = "21:30"
    res = fm.mark(fm.fit(rows, k=3))
    assert len(res["groups"]) == res["k"] and len(res["stability"]) == res["k"]
    assert all(0 <= s <= 1 for s in res["stability"]) and max(res["stability"]) > .5
    orange = res["labels"][0]
    st = res["stats"][orange]
    assert st["years"] == {"2020": 35} and st["hours"] == {"21": 35} and st["top_dates"][0] == ("2020-07-04", 35)
    sig = {x["key"]: x for x in st["signatures"]}
    assert sig["after_2019"]["notable"] and sig["after_2019"]["share"] == 1.0
    # the unexplained reports deep in the mostly-explained family get their explained neighbours
    flagged = [i for i, f in enumerate(res["flags"]) if f["resembles_explained"]]
    assert flagged and all(res["neighbors"][i] for i in flagged)
    assert all(rows[j]["outcome"] == "resolved" for i in flagged for j, _ in res["neighbors"][i])


async def test_saved_model_assigns_new_reports_and_finds_similar(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    monkeypatch.setattr(fm, "MODEL_DIR", tmp_path / "fam")
    fm._models.clear()
    try:
        coll = await repo.ensure_collection("UFO books", "books")
        async with db.acquire() as c:
            doc = await c.fetchval("INSERT INTO documents(title,source,collection_id) VALUES('b','s',$1) RETURNING id",
                                   coll.id)
            for r in _rows():
                await c.execute("INSERT INTO sightings(document_id,page_idx,summary,outcome,explanation,country,year,"
                                "location) VALUES($1,0,$2,$3,$4,$5,$6,$7)", doc, r["summary"], r["outcome"],
                                r["explanation"], r["country"], r["year"], r["location"])

        async def fake(ref, messages, **kw):
            return json.dumps({"name": "a family", "description": "what they share"})
        monkeypatch.setattr(llm, "complete", fake)
        await fm.build(repo, k=3)
        assert list((tmp_path / "fam").glob("*.joblib"))
        run, fams = await fm.families(repo)
        assert all(f["stability"] is not None for f in fams) and run["groups"]
        async with db.acquire() as c:
            assert await c.fetchval("SELECT count(*) FROM sighting_family_neighbors") >= 1
            new = await c.fetchval(
                "INSERT INTO sightings(document_id,page_idx,summary,outcome,country,year,location) VALUES($1,1,"
                "'orange lights drifting slowly in formation over the river while neighbours watched','unresolved',"
                "'USA',2024,'elsewhere') RETURNING id", doc)
        r = await fm.assign_new(repo)
        assert r["assigned"] == 1
        async with db.acquire() as c:
            got = await c.fetchrow("SELECT f.*, rf.idx FROM sighting_family f JOIN report_families rf ON rf.id=f.family_id "
                                   "WHERE sighting_id=$1", new)
            orange_idx = await c.fetchval("SELECT rf.idx FROM sighting_family f JOIN report_families rf ON "
                                          "rf.id=f.family_id JOIN sightings s ON s.id=f.sighting_id "
                                          "WHERE s.summary LIKE 'orange%' AND NOT f.assigned_later LIMIT 1")
        assert got["assigned_later"] and got["idx"] == orange_idx          # joined the orange family
        assert (await fm.assign_new(repo))["assigned"] == 0                 # nothing left to place
        sim = await fm.similar_reports(repo, [new], 3)
        assert len(sim[new]["similar"]) == 3 and all("orange" in x["summary"] for x in sim[new]["similar"])
    finally:
        await db.close()
