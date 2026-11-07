"""Case dossiers: resolving an incident, gathering, the sentence check, building and the web page."""
import json

import httpx

from dixie import dossier
from tests.test_analysis import _setup


async def _incident(db):
    """Two reports of one incident in two books, one GEIPAN case, a person cited on a page, a sky check."""
    async with db.acquire() as c:
        d1 = await c.fetchval("INSERT INTO documents(title,source,author) VALUES('The Hynek UFO Report','s1',"
                              "'J. Allen Hynek') RETURNING id")
        d2 = await c.fetchval("INSERT INTO documents(title,source,author) VALUES('Dimensions','s2','Jacques Vallee') "
                              "RETURNING id")
        await c.execute("INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,0,'171',$2)", d1,
                        "On April 24, 1964 Lonnie Zamora saw an egg-shaped object land near Socorro. "
                        "Four landing marks were found. Captain Holder measured them.")
        await c.execute("INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,0,'18',$2)", d2,
                        "Policeman Lonnie Zamora reported two small beings in white near a shiny object.")
        s1 = await c.fetchval(
            "INSERT INTO sightings(document_id,page_idx,date,year,time_of_day,location,country,witnesses,object_count,"
            "outcome,summary,quote,quote_located,lat,lon,geo_precision,model) VALUES($1,0,'1964-04-24',1964,'17:45',"
            "'Socorro','United States','Lonnie Zamora',1,'unresolved','An egg-shaped object landed near Socorro.',"
            "'Lonnie Zamora saw an egg-shaped object land near Socorro',true,34.06,-106.89,'place','m') RETURNING id", d1)
        s2 = await c.fetchval(
            "INSERT INTO sightings(document_id,page_idx,date,year,location,country,witnesses,object_count,outcome,"
            "summary,quote,quote_located,lat,lon,geo_precision,model) VALUES($1,0,'1964-04-25',1964,'Socorro',"
            "'United States','policeman Lonnie Zamora',2,'insufficient data','Two small beings in white were seen.',"
            "'two small beings in white',true,34.0,-106.9,'place','m') RETURNING id", d2)
        await c.execute("INSERT INTO sky_checks(sighting_id,time_basis,summary,data) VALUES($1,'17:45','Day (Sun +12°).'"
                        ",'{\"basis\": \"17:45 [America/Denver]\", \"weather\": {\"status\": \"no station within 100 km\"}}')",
                        s1)
        ev = await c.fetchval("INSERT INTO events(date,year,place,n_reports,n_documents,n_collections) "
                              "VALUES('1964-04-24',1964,'Socorro',2,2,1) RETURNING id")
        await c.executemany("INSERT INTO event_sightings(event_id,sighting_id) VALUES($1,$2)", [(ev, s1), (ev, s2)])
        holder = await c.fetchval("INSERT INTO entities(name,type) VALUES('Captain Holder','person') RETURNING id")
        landing = await c.fetchval("INSERT INTO entities(name,type) VALUES('Socorro landing','event') RETURNING id")
        rid = await c.fetchval("INSERT INTO relations(src_id,dst_id,rel) VALUES($1,$2,'investigated') RETURNING id",
                               holder, landing)
        await c.execute("INSERT INTO evidence(relation_id,document_id,page_idx,quote) VALUES($1,$2,0,"
                        "'Captain Holder measured them')", rid, d1)
    return {"d1": d1, "d2": d2, "s1": s1, "s2": s2, "ev": ev, "holder": holder, "landing": landing}


def test_specifics_and_html():
    assert dossier.specifics("Vallee's book says 24 April 1964 at Socorro [1, 2]") == ["24", "1964", "April", "Socorro"]
    html = dossier.markdown_to_html("# T\n\n- a [[1]](#r1) and [page](/doc/3?p=0&q=x+y) <script>\n\n| a | b |\n|---|---|\n| 1 | 2 |")
    assert '<a class="cite" href="#r1">[1]</a>' in html and "&lt;script&gt;" in html and "<table>" in html
    assert 'href="/doc/3?p=0&amp;q=x+y"' in html


async def test_resolve_gather_check_and_build(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        x = await _incident(db)
        r = await dossier.resolve(repo, f"e:{x['ev']}")
        assert r["subject"].kind == "event" and sorted(r["subject"].sighting_ids) == sorted([x["s1"], x["s2"]])
        assert (await dossier.resolve(repo, f"s:{x['s2']}"))["subject"].event_ids == [x["ev"]]
        ent = (await dossier.resolve(repo, f"entity:{x['landing']}"))["subject"]
        assert ent.kind == "entity" and x["s1"] in ent.sighting_ids
        ch = (await dossier.resolve(repo, "Socorro 1964"))["choices"]          # an entity and an incident match
        assert {c["query"] for c in ch} == {f"entity:{x['landing']}", f"e:{x['ev']}"}
        assert (await dossier.resolve(repo, "Socorro landing"))["subject"].kind == "entity"   # exact name
        assert "error" in await dossier.resolve(repo, "e:999999")

        data = await dossier.gather(repo, r["subject"])
        rep = {x_["n"]: x_ for x_ in data["reports"]}
        assert [p["name"] for p in data["people"]] == ["Captain Holder"]
        whats = {d["what"] for d in data["disagreements"]}
        assert {"full date", "number of objects", "verdict"} <= whats
        ok = dossier.check_sentence("On April 24, 1964 Lonnie Zamora saw an object near Socorro [1].", rep, data["pages"])
        assert ok["verdict"] == "verified"
        part = dossier.check_sentence("Captain Holder measured the marks [1].", rep, data["pages"])
        assert part["verdict"] == "partial"                 # on the cited page, not in the report's own fields
        bad = dossier.check_sentence("Zamora saw it at Roswell [1].", rep, data["pages"])
        assert bad["verdict"] == "unsupported" and "Roswell" in bad["why"]
        assert dossier.check_sentence("Zamora saw it.", rep, data["pages"])["verdict"] == "unsupported"

        prompts = []

        async def fake(ref, messages, **kw):
            prompts.append(messages[0]["content"])
            return json.dumps({"summary": ["On April 24, 1964 Lonnie Zamora saw an egg-shaped object near Socorro [1].",
                                           "The reports differ on the date [1, 2].",
                                           "It was later seen in Roswell [2]."],
                               "questions": ["Which date is right? A dated police log would settle it."]})
        monkeypatch.setattr(llm, "complete", fake)
        res = await dossier.build(repo, rag, tmp_path, f"e:{x['ev']}")
        assert "[1] book or document: The Hynek UFO Report by J. Allen Hynek" in prompts[0]
        assert res["check"]["verified"] == 2 and res["dropped"] == ["It was later seen in Roswell [2]."]
        md = (tmp_path / "dossiers" / f"{res['slug']}.md").read_text()
        for bit in ("## 1. Summary", "~~It was later seen in Roswell [2].~~", "## 3. Official verdicts",
                    "## 4. Sky", "weather: no station within 100 km", "[Captain Holder](/graph/entity/",
                    "**full date**", "_Suggestions from the model, not findings._", "/atlas?s=", "/doc/"):
            assert bit in md, bit
        assert (tmp_path / "dossiers" / f"{res['slug']}.html").exists()
        async with db.acquire() as c:
            coll = await c.fetchval("SELECT c.name FROM documents d JOIN collections c ON c.id=d.collection_id "
                                    "WHERE d.id=$1", res["doc_id"])
        assert coll == "Dossiers"
        again = await dossier.build(repo, rag, tmp_path, f"e:{x['ev']}")          # rebuilding replaces, not adds
        async with db.acquire() as c:
            assert await c.fetchval("SELECT count(*) FROM documents WHERE source LIKE 'dossier:%'") == 1
        assert again["slug"] == res["slug"] and dossier.list_dossiers(tmp_path)[0]["slug"] == res["slug"]

        ctx.agent.tools = list(ctx.agent.tools) + ["case_dossier"]
        from dixie import tools as T
        assert "case_dossier" in T.ANALYSIS
        okay, out, _ = await T.execute(ctx, "case_dossier", {"incident": f"e:{x['ev']}"})
        assert okay and "Summary check: 2 verified" in out
    finally:
        await db.close()


async def test_web_dossier(dsn, monkeypatch, tmp_path):
    import asyncio

    import dixie.llm as llm
    from dixie.profile import Profile
    from dixie.webui import WebUI
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        x = await _incident(db)

        async def fake(ref, messages, **kw):
            return json.dumps({"summary": ["Lonnie Zamora saw an object near Socorro [1]."], "questions": []})
        monkeypatch.setattr(llm, "complete", fake)
        base = "http://127.0.0.1:8796"
        w = WebUI(dsn, "tok", port=8796, profile=Profile(workspace=tmp_path))
        w.start()
        try:
            async with httpx.AsyncClient(base_url=base, timeout=30) as h:
                t, o = {"t": "tok"}, {"Origin": base}
                assert (await h.get("/dossier")).status_code == 403
                assert "/dossier?t=tok" in (await h.get("/", params=t)).text
                assert (await h.get("/dossier", params=t)).status_code == 200
                assert (await h.post("/dossier/resolve", params=t, json={"query": "x"})).status_code == 403   # origin
                r = (await h.post("/dossier/resolve", params=t, json={"query": f"e:{x['ev']}"}, headers=o)).json()
                assert r["subject"]["reports"] == 2
                assert (await h.post("/dossier/build", params=t, json={"query": f"e:{x['ev']}"}, headers=o)).status_code == 200
                for _ in range(60):
                    jobs = (await h.get("/dossier/status", params=t)).json()["jobs"]
                    if jobs[-1]["status"] in ("done", "failed"):
                        break
                    await asyncio.sleep(0.5)
                assert jobs[-1]["status"] == "done", jobs
                page = await h.get(f"/dossier/view/{jobs[-1]['slug']}", params=t)
                assert page.status_code == 200 and f"/doc/{x['d1']}?p=0&amp;q=" in page.text and "t=tok" in page.text
                assert (await h.get("/dossier/view/..%2Fetc", params=t)).status_code == 404
                assert (await h.get("/dossier/view/nope", params=t)).status_code == 404
        finally:
            w.stop()
    finally:
        await db.close()
