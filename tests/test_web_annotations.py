"""The reader's highlights and notes: stored in `annotations` as the TUI and the agent tools store them."""
import httpx
import pymupdf

from tests.test_analysis import _setup


def _pdf(path):
    doc = pymupdf.open()
    for text in ("Report of an object over Sandia Base at dusk", "Second page: radar returns at 0400"):
        doc.new_page().insert_text((72, 100), text, fontsize=14)
    doc.save(path)


def test_helpers():
    from dixie import web_annotations as wa
    assert wa.split_note("odd claim #grusch #Testimony") == ("odd claim", ["grusch", "Testimony"])
    assert wa.split_note("line one\nline #two two") == ("line one\nline two", ["two"])
    assert wa.with_colour(["x", "hl-blue"], "green") == ["x", "hl-green"]
    assert wa.with_colour(["hl-blue"], "yellow") == [] and wa.colour_of(["hl-pink"]) == "pink"
    text = "An object  over\nSandia Base"
    assert wa.place(text, "object", 3, 9) == (3, 9)
    assert wa.place(text, "object", 0, 6) == (3, 9)                      # stale offsets: found again
    assert wa.place(text, "object over sandia", None, None) == (3, 22)  # whitespace and case ignored
    assert wa.place(text, "radar", None, None) is None


async def test_annotation_routes(dsn, monkeypatch, tmp_path):
    from dixie import llm
    from dixie import pageview as pv
    from dixie import tools as T
    from dixie.webui import WebUI
    monkeypatch.setattr(pv, "CACHE", tmp_path / "cache")
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        pdf = tmp_path / "r.pdf"
        _pdf(pdf)
        doc_id, _, _ = await rag.ingest_target(str(pdf))
        [(_, _, p0), (_, _, p1)] = await repo.get_pages(doc_id)
        w = WebUI(dsn, "tok", port=8796)
        w.start()
        try:
            base = "http://127.0.0.1:8796"
            ok = {"Origin": base}
            async with httpx.AsyncClient(base_url=base, timeout=30) as h:
                t = {"t": "tok"}
                url = f"/doc/{doc_id}/annotations"
                assert (await h.get(url)).status_code == 403
                assert (await h.get(url, params=t)).json() == []
                # the reader page carries the Notes tab and the selection toolbar
                page = (await h.get(f"/doc/{doc_id}", params=t)).text
                assert 'data-tab="notes"' in page and 'id="seltool"' in page

                start = p0.index("object over")
                hl = {"page": 0, "start": start, "end": start + len("object over Sandia Base"),
                      "quote": "object over Sandia Base", "colour": "green"}
                assert (await h.post(url, params=t, json=hl)).status_code == 403              # no origin
                assert (await h.post(url, params={"t": "x"}, json=hl, headers=ok)).status_code == 403
                assert (await h.post(url, params=t, json=hl, headers={"Origin": "http://evil"})).status_code == 403
                assert (await h.post(url, params=t, content="page=0", headers={**ok, "Content-Type":
                        "application/x-www-form-urlencoded"})).status_code == 403
                r = (await h.post(url, params=t, json=hl, headers=ok)).json()
                a = r["annotation"]
                assert r["embedded"] is True and "warning" not in r
                assert a["kind"] == "highlight" and a["colour"] == "green" and a["at"] == [hl["start"], hl["end"]]
                assert a["tags"] == [] and a["by"] == "you"

                # stale offsets are corrected from the quote; a quote not on the page is refused
                r2 = (await h.post(url, params=t, headers=ok, json={"page": 1, "start": 0, "end": 5, "quote": "radar returns",
                                                                      "note": "check the time #radar"})).json()["annotation"]
                assert r2["kind"] == "note" and r2["note"] == "check the time" and r2["tags"] == ["radar"]
                assert r2["at"] == [p1.index("radar"), p1.index("radar") + len("radar returns")]
                bad = await h.post(url, params=t, headers=ok, json={"page": 1, "quote": "Sandia Base"})
                assert bad.status_code == 409
                assert (await h.post(url, params=t, headers=ok, json={"page": 9, "quote": "x"})).status_code == 404
                assert (await h.post(url, params=t, headers=ok, json={"page": 0, "quote": "dusk",
                                                                        "colour": "red"})).status_code == 400
                assert (await h.post(url, params=t, headers=ok, json={"page": 0, "quote": ""})).status_code == 400

                # a note on the whole page, without a quote; embedding down -> saved anyway, and said so
                async def down(model, texts):
                    raise RuntimeError("worker down")
                good_embed = llm.embed
                monkeypatch.setattr(llm, "embed", down)
                r3 = (await h.post(url, params=t, headers=ok, json={"page": 0, "quote": "", "note": "whole page"})).json()
                assert r3["embedded"] is False and "without a search embedding" in r3["warning"]
                assert r3["annotation"]["quote"] == "" and r3["annotation"]["at"] is None
                monkeypatch.setattr(llm, "embed", good_embed)

                rows = (await h.get(url, params=t)).json()
                assert [x["id"] for x in rows] == [a["id"], r3["annotation"]["id"], r2["id"]]

                # the agent tools see them
                listed = await T.list_annotations(ctx, document_id=doc_id)
                assert "object over Sandia Base" in listed and "check the time #radar" in listed
                found = await T.search_annotations(ctx, "radar returns", document_id=doc_id)
                assert "radar returns" in found and "whole page" not in found      # no vector: not searchable
                async with db.acquire() as c:
                    assert await c.fetchval("SELECT count(*) FROM annotations WHERE document_id=$1 AND embedding IS NULL",
                                            doc_id) == 1
                # the page payload (This page tab) still lists them
                assert len((await h.get(f"/doc/{doc_id}/text/0", params=t)).json()["notes"]) == 2

                # edit: a note on a highlight makes it a note; tags from #words; colour change kept apart
                u = (await h.post(f"{url}/{a['id']}", params=t, headers=ok,
                                  json={"note": "Sandia sighting #nm", "colour": "pink"})).json()
                assert u["embedded"] is True
                u = u["annotation"]
                assert u["kind"] == "note" and u["note"] == "Sandia sighting" and u["tags"] == ["nm"]
                assert u["colour"] == "pink" and u["at"] == a["at"]
                stored = await repo.get_annotation(a["id"])
                assert sorted(stored.tags) == ["hl-pink", "nm"]
                u = (await h.post(f"{url}/{a['id']}", params=t, headers=ok, json={"note": ""})).json()["annotation"]
                assert u["kind"] == "highlight" and u["note"] == "" and u["tags"] == [] and u["colour"] == "pink"
                assert (await h.post(f"{url}/{r3['annotation']['id']}", params=t, headers=ok,
                                     json={"note": " "})).status_code == 400              # page note can't be emptied
                assert (await h.post(f"{url}/{a['id']}", params=t, json={"note": "x"})).status_code == 403

                # delete: only this document's annotations, and only with the origin
                async with db.acquire() as c:
                    other = await c.fetchval("INSERT INTO documents(title, kind, source) VALUES('other', 'note', 'test') RETURNING id")
                assert other != doc_id
                assert (await h.post(f"/doc/{other}/annotations/{a['id']}/delete", params=t, headers=ok,
                                     json={})).status_code == 404
                assert (await h.post(f"{url}/{a['id']}/delete", params=t, json={})).status_code == 403
                assert (await h.post(f"{url}/{a['id']}/delete", params=t, headers=ok, json={})).json() == {"deleted": a["id"]}
                assert await repo.get_annotation(a["id"]) is None
                assert len((await h.get(url, params=t)).json()) == 2
        finally:
            w.stop()
    finally:
        await db.close()
