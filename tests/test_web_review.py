"""Fixing things in the browser: page text edit / re-read / revert, and the sightings review queue."""
import json

import httpx
import pymupdf

from tests.test_analysis import _setup


def _pdf(path):
    doc = pymupdf.open()
    for text in ("Report of an object over Sandia Base at dusk", "Second page: radar returns at 0400"):
        doc.new_page().insert_text((72, 100), text, fontsize=14)
    doc.save(path)


async def _rows(db, doc_id):
    async with db.acquire() as c:
        await c.execute("INSERT INTO sightings(document_id, page_idx, quote, summary, location, quote_located) "
                        "VALUES($1, 0, 'object over Sandia Base', 'light over base', 'Sandia Base', true), "
                        "($1, 1, 'a paraphrase not on the page', 'radar contact', 'Kirtland', false), "
                        "($1, NULL, 'nowhere', 'third', 'Albuquerque', false)", doc_id)
        return [r["id"] for r in await c.fetch("SELECT id FROM sightings ORDER BY id")]


async def test_page_edit_revert_and_quotes(dsn, monkeypatch, tmp_path):
    from dixie import pagefix
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        pdf = tmp_path / "r.pdf"
        _pdf(pdf)
        doc_id, _, _ = await rag.ingest_target(str(pdf))
        s1, s2, _ = await _rows(db, doc_id)
        res = await pagefix.replace_page_text(repo, doc_id, 1, "Second page: a paraphrase not on the page, radar", "hand edit (web)")
        assert res["changed"] and res["sighting_quotes_found"] == 1
        async with db.acquire() as c:
            assert await c.fetchval("SELECT quote_located FROM sightings WHERE id=$1", s2)
            meta = json.loads(await c.fetchval("SELECT meta::text FROM documents WHERE id=$1", doc_id))
            chunks = await c.fetch("SELECT content FROM chunks WHERE document_id=$1 AND page_idx=1", doc_id)
        assert meta["page_history"]["1"][-1]["replaced_by"] == "hand edit (web)"
        assert any("paraphrase" in r["content"] for r in chunks)
        assert (await pagefix.replace_page_text(repo, doc_id, 1, " Second page: a paraphrase not on the page, radar "))[
            "changed"] is False
        back = await pagefix.revert_page(repo, doc_id, 1)
        assert back["undid"] == "hand edit (web)" and back["sighting_quotes_not_found"] == 1
        async with db.acquire() as c:
            assert "radar returns" in await c.fetchval("SELECT text FROM doc_pages WHERE document_id=$1 AND idx=1", doc_id)
            assert not await c.fetchval("SELECT quote_located FROM sightings WHERE id=$1", s2)
        try:
            await pagefix.revert_page(repo, doc_id, 1)
            raise AssertionError("revert with no history should fail")
        except pagefix.PageFixError:
            pass
    finally:
        await db.close()


async def test_review_actions(dsn, monkeypatch, tmp_path):
    from dixie import sightings as sg
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        pdf = tmp_path / "r.pdf"
        _pdf(pdf)
        doc_id, _, _ = await rag.ingest_target(str(pdf))
        s1, s2, s3 = await _rows(db, doc_id)
        assert [r["id"] for r in await sg.review_queue(db)] == [s2, s3]
        res = await sg.review_sighting(repo, s2, "fix", {"quote": "radar returns at 0400", "location": "Kirtland AFB",
                                                         "date": "1952-07-20"})
        assert set(res["changed"]) >= {"quote", "location", "date", "year"} and res["sighting"]["quote_located"]
        assert res["sighting"]["year"] == 1952 and res["sighting"]["review"] == "fixed"
        assert "geocode" in res["rerun"]
        undo = await sg.review_sighting(repo, s2, "undo")
        assert undo["sighting"]["location"] == "Kirtland" and undo["sighting"]["review"] is None
        await sg.review_sighting(repo, s3, "drop")
        await sg.review_sighting(repo, s1, "ok")
        rows = await sg.query_sightings(db, {}, 50)
        assert {r["id"] for r in rows} == {s1, s2} and rows[0]["_total"] == 2           # dropped left out
        assert {r["id"] for r in await sg.query_sightings(db, {"review": "dropped"}, 50)} == {s3}
        assert len(await sg.query_sightings(db, {"review": "all"}, 50)) == 3
        total, _ = await sg.sighting_stats(db, "collection", {})
        assert total == 2
        assert [r["id"] for r in await sg.review_queue(db)] == [s2]
        assert await sg.review_counts(db) == {"open": 1, "dropped": 1}
        # a reprocess keeps the review on the row that replaces the reviewed one
        async with db.acquire() as c:
            earlier = [dict(r) for r in await c.fetch("SELECT * FROM sightings WHERE document_id=$1 AND page_idx=0",
                                                      doc_id)]
            await c.execute("DELETE FROM sightings WHERE id=$1", s1)
            await c.execute("INSERT INTO sightings(document_id, page_idx, quote, summary, location) "
                            "VALUES($1, 0, 'object over Sandia Base', 'light over base', 'Sandia Base')", doc_id)
        await sg.keep_unmatched(repo, doc_id, earlier)
        async with db.acquire() as c:
            assert await c.fetchval("SELECT review FROM sightings WHERE document_id=$1 AND page_idx=0", doc_id) == "ok"
    finally:
        await db.close()


async def test_review_web(dsn, monkeypatch, tmp_path):
    from dixie import pagefix
    from dixie import pageview as pv
    from dixie.webui import WebUI
    monkeypatch.setattr(pv, "CACHE", tmp_path / "cache")
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        pdf = tmp_path / "r.pdf"
        _pdf(pdf)
        doc_id, _, _ = await rag.ingest_target(str(pdf))
        s1, s2, s3 = await _rows(db, doc_id)

        async def fake_vision(opts, prompt, images, max_tokens=None):
            return "Report of an object over Sandia Base at dusk, seen by two guards"
        monkeypatch.setattr("dixie.media.vision", fake_vision)
        w = WebUI(dsn, "tok", port=8793)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8793", timeout=30) as h:
                t = {"t": "tok"}
                J = {"Content-Type": "application/json"}
                assert (await h.get("/review")).status_code == 403
                assert (await h.post(f"/review/s/{s2}/act", json={"action": "ok"})).status_code == 403
                assert (await h.post(f"/review/s/{s2}/act", params=t, data={"action": "ok"})).status_code == 400
                page = await h.get("/review", params=t)
                assert page.status_code == 200 and "Review" in page.text
                assert "/review?t=tok" in (await h.get("/", params=t)).text
                q = (await h.get("/review/queue", params=t)).json()
                assert q["ids"] == [s2, s3] and q["counts"] == {"open": 2}
                one = (await h.get(f"/review/s/{s2}", params=t)).json()
                assert one["view"] == "pdf" and len(one["pages"]) == 2 and one["location"] == "Kirtland"
                r = await h.post(f"/review/s/{s2}/act", params=t, headers=J,
                                 json={"action": "fix", "fields": {"location": "Kirtland AFB", "page_idx": 1}})
                assert r.status_code == 200 and r.json()["changed"] == ["location"]
                r = await h.post(f"/review/s/{s3}/act", params=t, json={"action": "drop"})
                assert r.json()["sighting"]["review"] == "dropped"
                assert (await h.post(f"/review/s/{s3}/act", params=t, json={"action": "zap"})).status_code == 400
                # the page view knows each sighting's review state, and links to its review
                states = {}
                for i in (0, 1):
                    for sg in (await h.get(f"/doc/{doc_id}/text/{i}", params=t)).json()["sightings"]:
                        states[sg["id"]] = sg["review"]
                assert states[s2] == "fixed" and states[s1] is None and s3 not in states   # s3 has no page
                assert f"let START = {s3};" in (await h.get("/review", params={**t, "s": s3})).text
                assert "let START = 0;" in (await h.get("/review", params={**t, "s": "x"})).text
                # page text: edit, revert, re-read
                assert (await h.post(f"/doc/{doc_id}/edit/0", json={"text": "x"})).status_code == 403
                r = await h.post(f"/doc/{doc_id}/edit/0", params=t, json={"text": "Edited: object over Sandia Base"})
                assert r.status_code == 200 and r.json()["changed"] and r.json()["sighting_quotes_found"] == 1
                txt = (await h.get(f"/doc/{doc_id}/text/0", params=t)).json()
                assert txt["text"].startswith("Edited:") and txt["history"] == 1 and txt["source"].startswith("re-read (hand edit")
                r = await h.post(f"/doc/{doc_id}/revert/0", params=t, json={})
                assert r.status_code == 200 and r.json()["undid"] == "hand edit (web)"
                assert (await h.post(f"/doc/{doc_id}/revert/0", params=t, json={})).status_code == 409
                r = await h.post(f"/doc/{doc_id}/reread/0", params=t, json={})
                assert r.status_code == 200 and r.json()["changed"] and r.json()["method"] == "vision OCR"
                assert (await h.post(f"/doc/{doc_id}/edit/0", params=t, json={"text": "  "})).status_code == 409
                doc = await h.get(f"/doc/{doc_id}", params=t)
                assert "Re-read with vision" in doc.text and "Edit text" in doc.text
                assert "not reviewed" in doc.text and 'q("/review", {s: s.id})' in doc.text
        finally:
            w.stop()
        assert pagefix  # imported for the monkeypatch target's module load
    finally:
        await db.close()
