"""PDF pages rendered to the page cache and quote boxes on their text layer (the worker's /render and /boxes)."""
import pymupdf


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


