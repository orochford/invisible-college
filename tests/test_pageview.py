"""Page view: PDF pages rendered beside their text, quote boxes, images and keyframes served, token required."""
import httpx
import pymupdf

from tests.test_analysis import _setup


def _pdf(path):
    doc = pymupdf.open()
    for text in ("Report of an object over Sandia Base at dusk", "Second page: radar returns at 0400"):
        page = doc.new_page()
        page.insert_text((72, 100), text, fontsize=14)
    doc.save(path)


def test_boxes_and_render(tmp_path, monkeypatch):
    from dixie import pageview as pv
    monkeypatch.setattr(pv, "CACHE", tmp_path / "cache")
    pdf = tmp_path / "r.pdf"
    _pdf(pdf)
    jpg = pv.render_pdf_page(pdf, 1, 150, key="abc")
    assert jpg[:3] == b"\xff\xd8\xff" and (tmp_path / "cache" / "abc" / "1-144.jpg").is_file()
    boxes = pv.pdf_boxes(pdf, 0, "an object over Sandia Base")
    assert len(boxes) == 5 and all(0 <= x <= 1 for b in boxes for x in b)
    assert pv.pdf_boxes(pdf, 0, "radar") == []           # word not on this page
    assert pv.text_source("pdf", {"ocr_pages": [1], "ocr": "local"}, 1) == "OCR (local)"
    assert pv.text_source("pdf", {"page_history": {"0": [{"replaced_by": "vision OCR", "at": "2026-11-01T00"}]}},
                          0).startswith("re-read (vision OCR")


async def test_web_routes(dsn, monkeypatch, tmp_path):
    from dixie import pageview as pv
    from dixie.webui import WebUI
    monkeypatch.setattr(pv, "CACHE", tmp_path / "cache")
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        pdf = tmp_path / "r.pdf"
        _pdf(pdf)
        frame = tmp_path / "f.jpg"
        frame.write_bytes(b"\xff\xd8\xff\xe0jpeg")
        doc_id, _, _ = await rag.ingest_target(str(pdf))
        await repo.update_document_fields(doc_id, meta_merge={"frames": [str(frame)]})
        async with db.acquire() as c:
            await c.execute("INSERT INTO sightings(document_id, page_idx, quote, summary) VALUES($1, 0, $2, 'x')",
                            doc_id, "object over Sandia Base")
            sid = await c.fetchval("SELECT max(id) FROM sightings")
        w = WebUI(dsn, "tok", port=8797)
        w.start()
        try:
            async with httpx.AsyncClient(base_url="http://127.0.0.1:8797", timeout=30) as h:
                t = {"t": "tok"}
                assert (await h.get(f"/doc/{doc_id}")).status_code == 403
                lib = await h.get("/library", params={**t, "q": "r"})
                assert f"/doc/{doc_id}?t=tok" in lib.text and "Page images" in lib.text
                page = await h.get(f"/doc/{doc_id}", params={**t, "s": sid})
                assert page.status_code == 200 and '"quote": "object over Sandia Base"' in page.text
                img = await h.get(f"/doc/{doc_id}/page/0.jpg", params=t)
                assert img.status_code == 200 and img.headers["content-type"] == "image/jpeg"
                assert (await h.get(f"/doc/{doc_id}/page/9.jpg", params=t)).status_code == 404
                txt = (await h.get(f"/doc/{doc_id}/text/0", params=t)).json()
                assert "Sandia Base" in txt["text"] and txt["sightings"][0]["id"] == sid
                assert txt["source"] == "the PDF's own text layer"
                boxes = (await h.get(f"/doc/{doc_id}/boxes/0", params={**t, "q": "object over Sandia Base"})).json()
                assert len(boxes) == 4
                hits = (await h.get(f"/doc/{doc_id}/find", params={**t, "q": "radar"})).json()
                assert [x["idx"] for x in hits] == [1]
                assert (await h.get(f"/doc/{doc_id}/frame/0", params=t)).content.startswith(b"\xff\xd8")
                assert (await h.get(f"/doc/{doc_id}/frame/1", params=t)).status_code == 404
                assert (await h.get(f"/doc/{doc_id}/file", params=t)).status_code == 404   # PDFs not served whole
        finally:
            w.stop()
    finally:
        await db.close()
