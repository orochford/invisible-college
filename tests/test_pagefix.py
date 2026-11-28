"""Page fixes and the sightings review: page text edit / re-read / revert (pagefix), review actions (sightings)."""
import json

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


