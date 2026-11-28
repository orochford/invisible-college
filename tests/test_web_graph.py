"""Web graph explorer: search, entity page with evidence linked to the page view, big-entity limits, audit flags."""
import re

import httpx

from tests.test_analysis import _setup


async def test_graph_pages(dsn, monkeypatch, tmp_path):
    from dixie import web_graph as wg
    from dixie.graph import GraphStore
    from dixie.webui import WebUI
    wg._cache.clear()
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        g = GraphStore(db)
        doc, _ = await rag.ingest_text_id("Blue Book memo", "memo://bb", "J. Allen Hynek consulted for Project Blue Book "
                                                                        "from 1952 until the project closed.")
        hynek, _ = await g.upsert("J. Allen Hynek", "person", ["Allen Hynek", "Mike Levine"])   # a bad merge
        bb, _ = await g.upsert("Project Blue Book", "program")
        rid, _ = await g.link(hynek.id, "consulted_for", bb.id, date_from="1952")
        await g.add_evidence(relation_id=rid, document_id=doc, page_idx=0,
                             quote="J. Allen Hynek consulted for Project Blue Book from 1952 until the project closed.")
        for i in range(30):                                   # a big group: 30 cases investigated
            case, _ = await g.upsert(f"Case {i:02d}", "event")
            await g.link(hynek.id, "investigated", case.id)
        w = WebUI(dsn, "tok", port=8792)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8792", timeout=30) as h:
                t = {"t": "tok"}
                assert (await h.get("/graph")).status_code == 403
                assert (await h.get(f"/graph/entity/{hynek.id}")).status_code == 403
                assert (await h.get("/graph/entity/1/rel.json")).status_code == 403
                assert "/graph?t=tok" in (await h.get("/", params=t)).text           # listed on the index
                top = await h.get("/graph", params=t)
                assert top.status_code == 200 and f"/graph/entity/{hynek.id}?t=tok" in top.text
                found = await h.get("/graph", params={**t, "q": "levine"})        # by alias
                assert f"/graph/entity/{hynek.id}?t=tok" in found.text and "as “Mike Levine”" in found.text
                none = await h.get("/graph", params={**t, "q": "levine", "type": "program"})
                assert "nothing matches" in none.text
                page = await h.get(f"/graph/entity/{hynek.id}", params=t)
                assert page.status_code == 200
                assert "Possible bad merge" in page.text and "different surnames" in page.text
                link = re.search(r'href="(/doc/\d+\?[^"]+)"', page.text).group(1).replace("&amp;", "&")
                assert link.startswith(f"/doc/{doc}?") and "p=0" in link and "q=J.+Allen+Hynek" in link and "t=tok" in link
                assert f"/graph/entity/{bb.id}?t=tok" in page.text
                # the 30-row group shows 12 and offers the rest
                m = re.search(r'data-rel="investigated" data-dir="out" data-off="(\d+)" data-n="(\d+)"', page.text)
                assert m and m.groups() == (str(wg.GROUP_ROWS), "30")
                more = (await h.get(f"/graph/entity/{hynek.id}/rel.json",
                                    params={**t, "rel": "investigated", "dir": "out", "offset": m.group(1)})).json()
                assert len(more) == 30 - wg.GROUP_ROWS and all(r["other_type"] == "event" for r in more)
                ev = (await h.get(f"/graph/entity/{hynek.id}/evidence.json", params={**t, "relation": rid})).json()
                assert ev["total"] == 1 and "/doc/" in ev["html"] and "consulted_for" in ev["html"]
                hood = wg.neighbourhood
                async with db.acquire() as c:
                    n = await hood(c, hynek.id, limit=10)
                assert len(n["nodes"]) == 11 and n["nodes"][0]["center"] and n["nodes"][0]["degree"] == 31
                assert (await h.get("/graph/entity/999999", params=t)).status_code == 404
        finally:
            w.stop()
    finally:
        await db.close()


async def test_split_from_graph_page(dsn, monkeypatch, tmp_path):
    import json
    import dixie.llm as llm
    from dixie import web_graph as wg
    from dixie.graph import GraphStore
    from dixie.profile import Profile
    from dixie.webui import WebUI
    wg._cache.clear()
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        g = GraphStore(db)
        doc, _ = await rag.ingest_text_id("memo", "memo://d", "Morehouse was a remote viewer. Grusch testified.")
        dave, _ = await g.upsert("Dave", "person", ["David Grusch", "Grusch", "Dave Morehouse", "Morehouse", "the witness"])
        nro, _ = await g.upsert("NRO", "org")
        stargate, _ = await g.upsert("Stargate", "program")
        r1, _ = await g.link(dave.id, "testified_to", nro.id)
        await g.add_evidence(relation_id=r1, document_id=doc, page_idx=0, quote="Grusch testified")
        r2, _ = await g.link(dave.id, "member_of", stargate.id)
        await g.add_evidence(relation_id=r2, document_id=doc, page_idx=0, quote="Morehouse was a remote viewer")
        async with db.acquire() as c:                                # already exists apart: the group joins it
            mid = await c.fetchval("INSERT INTO entities(name,type) VALUES('Dave Morehouse','person') RETURNING id")
        morehouse = await g.get(mid)

        async def fake(ref, messages, **kw):
            from dixie import usage                    # as the real call does: usage goes to the web's pool
            await usage.record(usage.UsageRecord(model="test-model", kind="graph_fix", prompt_tokens=7))
            return ('{"keep": [], "groups": [{"name": "David Grusch", "type": "person", "ids": [1, 2]}], '
                    '"drop": [5]}')
        monkeypatch.setattr(llm, "complete", fake)
        w = WebUI(dsn, "tok", port=8793, profile=Profile(workspace=tmp_path))
        w.start()
        base = "http://127.0.0.1:8793"
        hdr = {"Origin": base}
        plan = {"groups": [{"name": "David Grusch", "type": "person", "aliases": ["David Grusch", "Grusch"]},
                           {"name": "Dave Morehouse", "type": "person", "aliases": ["Dave Morehouse", "Morehouse"]}],
                "drop": ["the witness"]}
        url = f"/graph/entity/{dave.id}/split"
        try:
            async with httpx.AsyncClient(base_url=base, timeout=30) as h:
                t = {"t": "tok"}
                page = await h.get(f"/graph/entity/{dave.id}", params=t)
                assert 'id="split"' in page.text and "sp-preview" in page.text and '"the witness"' in page.text
                # token, origin and JSON are required
                assert (await h.post(f"{url}/preview", json=plan, headers=hdr)).status_code == 403
                assert (await h.post(f"{url}/preview", params=t, json=plan)).status_code == 403
                assert (await h.post(f"{url}/preview", params=t, json=plan,
                                     headers={"Origin": "http://evil.example"})).status_code == 403
                sug = (await h.post(f"{url}/suggest", params=t, json={}, headers=hdr)).json()
                assert sug["groups"][0]["aliases"] == ["David Grusch", "Grusch"] and sug["drop"] == ["the witness"]
                async with db.acquire() as c:
                    assert await c.fetchval("SELECT count(*) FROM llm_usage WHERE model='test-model'") == 1
                bad = await h.post(f"{url}/preview", params=t, headers=hdr,
                                   json={"groups": [{"name": "X", "aliases": ["Nobody"]}]})
                assert bad.status_code == 400 and "not a name" in bad.json()["error"]
                pv = (await h.post(f"{url}/preview", params=t, json=plan, headers=hdr)).json()
                by = {x["name"]: x for x in pv["groups"]}
                assert by["David Grusch"]["joins"] is None and by["David Grusch"]["relations"] == 1
                assert by["Dave Morehouse"]["joins"]["id"] == morehouse.id and by["Dave Morehouse"]["relations"] == 1
                assert pv["relations_staying"] == 0
                async with db.acquire() as c:                           # the preview changed nothing
                    assert await c.fetchval("SELECT count(*) FROM relations WHERE src_id=$1", dave.id) == 2
                assert (await h.post(f"{url}/apply", params=t, json=plan, headers=hdr)).status_code == 400
                done = (await h.post(f"{url}/apply", params=t, json={**plan, "confirm": True}, headers=hdr)).json()
                assert done["result"]["split"] == 2 and done["result"]["relations_moved"] == 2
                assert done["result"]["dropped"] == 1 and len(done["targets"]) == 2
                assert str(tmp_path) in done["backup"] and (tmp_path / "graph").exists()
        finally:
            w.stop()
        async with db.acquire() as c:
            owners = {r["rel"]: r["src_id"] for r in await c.fetch("SELECT rel, src_id FROM relations")}
            left = await c.fetchval("SELECT aliases FROM entities WHERE id=$1", dave.id)
        grusch = await g.find("David Grusch", "person")
        assert owners == {"testified_to": grusch.id, "member_of": morehouse.id} and list(left) == []
    finally:
        await db.close()


async def test_outliers(dsn, monkeypatch, tmp_path):
    """Each outlier list picks the entity built to stand out, and the Outliers tab shows them, filterable by type."""
    from dixie import web_graph as wg
    from dixie.graph import GraphStore
    from dixie.graph_analysis import ensure_tables
    from dixie.webui import WebUI
    wg._cache.clear()
    wg._tasks.clear()
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        g = GraphStore(db)
        docs = [(await rag.ingest_text_id(f"Report {i}", f"memo://r{i}", f"Report number {i} on the sightings."))[0]
                for i in range(6)]
        async with db.acquire() as c:
            cols = [await c.fetchval("INSERT INTO collections(name, slug) VALUES($1, $1) RETURNING id", f"c{i}")
                    for i in range(3)]
            for i, d in enumerate(docs):
                await c.execute("UPDATE documents SET collection_id=$1 WHERE id=$2", cols[i % 3], d)
        # widely cited, no links: quoted once in each of six documents, across three collections
        wide, _ = await g.upsert("Directorate for Analysis", "org", description="An office named in many reports.")
        for d in docs:
            await g.add_evidence(entity_id=wide.id, document_id=d, page_idx=0, quote="the Directorate for Analysis")
        # single source: nine quotes, all from one document, and well linked
        single, _ = await g.upsert("Paola Harris", "person")
        others = [(await g.upsert(f"Witness {n}", "person"))[0] for n in "ABCDEF"]
        for i in range(9):
            await g.add_evidence(entity_id=single.id, document_id=docs[0], page_idx=i, quote=f"Harris said {i}")
        # odd time spread: a person with dated links in five decades; the others have one year each
        for o in others:
            await g.link(single.id, "interviewed", o.id, date_from="1950")
        for y in ("1900", "1930", "1960", "1990", "2020"):
            ev, _ = await g.upsert(f"Event of {y}", "event")
            await g.link(single.id, "witnessed", ev.id, date_from=y)
        # a bad merge, as in the graph audit
        hynek, _ = await g.upsert("J. Allen Hynek", "person", ["Allen Hynek", "Mike Levine"])
        await g.link(hynek.id, "knew", others[0].id)
        async with db.acquire() as c:                     # everything so far is old ...
            await c.execute("UPDATE evidence SET created_at = now() - interval '60 days'")
        rising, _ = await g.upsert("1006th AISS", "org")   # ... and this one's quotes are new
        for i in range(4):
            await g.add_evidence(entity_id=rising.id, document_id=docs[1], page_idx=i, quote=f"1006th AISS {i}")
        await ensure_tables(repo)                         # a community run with one bridge
        async with db.acquire() as c:
            run = await c.fetchval("INSERT INTO graph_community_runs(method) VALUES('louvain') RETURNING id")
            await c.execute("INSERT INTO entity_community(run_id, entity_id, cid, role, participation) "
                            "VALUES($1, $2, 0, 'bridge', 0.8)", run, others[1].id)

        o = await wg.compute_outliers(db)
        top = {k: [x["id"] for x in v["all"]] for k, v in o["lists"].items()}
        assert top["wide"][0] == wide.id and o["lists"]["wide"]["all"][0]["n"] == 6
        assert "3 collections" in o["lists"]["wide"]["all"][0]["why"]
        assert top["single"][0] == single.id and o["lists"]["single"]["all"][0]["doc"] == docs[0]
        assert top["rising"] == [rising.id]
        assert top["time"][0] == single.id and o["lists"]["time"]["all"][0]["n"] == 6   # 1900s … 2020s
        assert hynek.id in top["merge"] and "different surnames" in o["lists"]["merge"]["all"][0]["why"]
        assert top["bridge"] == [others[1].id]
        assert wide.id in top["loose"] and single.id not in top["loose"]
        assert [x["id"] for x in o["lists"]["single"]["by_type"]["person"]][:1] == [single.id]
        assert o["ents"][wide.id]["name"] == "Directorate for Analysis"

        w = WebUI(dsn, "tok", port=8794)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8794", timeout=30) as h:
                t = {"t": "tok"}
                assert (await h.get("/graph", params={"view": "outliers"})).status_code == 403
                page = await h.get("/graph", params={**t, "view": "outliers"})
                assert page.status_code == 200 and "Widely cited, thinly linked" in page.text
                assert f"/graph/entity/{wide.id}?t=tok" in page.text and f"/graph/entity/{hynek.id}?t=tok#warnings" in page.text
                assert f"/doc/{docs[0]}?t=tok" in page.text and "Report 0" in page.text
                people = await h.get("/graph", params={**t, "view": "outliers", "type": "person"})
                assert f"/graph/entity/{single.id}?t=tok" in people.text
                assert f"/graph/entity/{wide.id}?t=tok" not in people.text          # an org
                ent = await h.get(f"/graph/entity/{hynek.id}", params=t)
                assert 'id="warnings"' in ent.text
        finally:
            w.stop()
    finally:
        await db.close()


def test_rank_outliers_skips_dull_types():
    from dixie import web_graph as wg
    base = dict(dlen=0, naliases=0, new=False, degree=0, nev=0, ndocs=0, ncoll=0, nrecent=0, top_doc=None,
                y0=None, y1=None, ny=0, nd=0)
    stats = [{**base, "id": 1, "type": "date", "ndocs": 9, "nev": 9, "ncoll": 1},
             {**base, "id": 2, "type": "place", "ndocs": 5, "nev": 5, "ncoll": 1, "degree": 1}]
    cut = wg.cut_outliers(wg.rank_outliers(stats))
    assert [x["id"] for x in cut["wide"]["all"]] == [2]                   # dates are left out of the all-types list
    assert [x["id"] for x in cut["wide"]["by_type"]["date"]] == [1]       # but shown when filtered to dates
