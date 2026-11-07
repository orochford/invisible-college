"""Case catalogues: the Project Blue Book index (network mocked) and the catalog command."""
import io
import zipfile

from dixie import catalog as cat
from tests.test_analysis import _setup

NAMES = ["1940s/1947-06-9668874-Boise-Idaho.pdf", "1940s/1947-06-9668857-LasCruces-N-M.pdf",
         "1940s/1947-07-9669361-Chengtu-China.pdf", "1940s/1949-xx-6792134-[Illegible]-[Blank]-.pdf",
         "1950s/1953-08-6979324-RapidCity-Blackhawk-SoughDakotaArea.pdf",
         "1940s/1945-11-7276022-TomsRiver-NewJersey-2853-.pdf", "1940s/1947-06-9668874-Boise-Idaho.pdf",
         "1940s/notes.txt"]


def test_parse_names():
    c = cat.parse_name(NAMES[0])
    assert (c["date"], c["place"], c["state"], c["country"], c["number"]) == \
        ("1947-06", "Boise", "Idaho", "United States", "9668874")
    assert cat.parse_name(NAMES[1])["state"] == "New Mexico" and cat.parse_name(NAMES[1])["place"] == "Las Cruces"
    assert cat.parse_name(NAMES[2])["country"] == "China" and cat.parse_name(NAMES[2])["state"] is None
    odd = cat.parse_name(NAMES[3])
    assert odd["date"] == "1949" and odd["month"] is None and odd["place"] is None
    assert cat.parse_name(NAMES[4])["state"] == "South Dakota"
    assert cat.parse_name(NAMES[5])["place"] == "Toms River"
    assert cat.parse_name("1940s/notes.txt") is None
    cases, bad = cat.bluebook_cases({"1940s": NAMES})
    assert len(cases) == 6 and bad == ["1940s/notes.txt"]          # duplicate case number kept once
    assert [c["date"] for c in cases][:2] == ["1945-11", "1947-06"]
    assert "6 case(s)" in cat.describe(cases, bad)


def test_zip_directory_by_ranges(monkeypatch):
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w") as z:
        for n in NAMES[:3]:
            z.writestr(n, b"%PDF-1.4 " + b"x" * 5000)
    data = buf.getvalue()

    class Resp:
        def __init__(self, status, content=b"", headers=None):
            self.status_code, self.content, self.headers, self.url = status, content, headers or {}, "u"

        def raise_for_status(self):
            pass

    class Client:
        calls = 0

        def __init__(self, *a, **k):
            pass

        def __enter__(self):
            return self

        def __exit__(self, *a):
            pass

        def head(self, url, **k):
            return Resp(200, headers={"content-length": str(len(data))})

        def get(self, url, headers):
            Client.calls += 1
            a, b = headers["Range"].split("=")[1].split("-")
            return Resp(206, data[int(a):int(b) + 1])
    import httpx
    monkeypatch.setattr(httpx, "Client", Client)
    assert cat._zip_names("https://example/x.zip", 10) == NAMES[:3]
    assert Client.calls <= 2


async def test_import_bluebook_idempotent(dsn, monkeypatch, tmp_path):
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        cases, _ = cat.bluebook_cases({"1940s": NAMES[:4], "1950s": NAMES[4:5]})
        r1 = await cat.import_bluebook(repo, cases, embed=False)
        assert r1["rows"] == 5 and r1["documents"] == 3             # one per year: 1947, 1949, 1953
        r2 = await cat.import_bluebook(repo, cases, embed=False)
        assert r2["replaced_documents"] == r1["documents"]
        async with db.acquire() as c:
            n = await c.fetchval("SELECT count(*) FROM sightings WHERE model='catalog: bluebook'")
            row = await c.fetchrow("SELECT s.*, d.title, p.text FROM sightings s JOIN documents d ON d.id=s.document_id "
                                   "JOIN doc_pages p ON p.document_id=d.id AND p.idx=s.page_idx "
                                   "WHERE s.case_ref='BB 9668874'")
            coll = await c.fetchval("SELECT c.name FROM collections c JOIN documents d ON d.collection_id=c.id "
                                    "WHERE d.id=$1", row["document_id"])
        assert n == 5 and coll == cat.BLUEBOOK_COLLECTION
        assert row["outcome"] is None and row["source_class"] == cat.SOURCE_CLASS and row["region"] == "Idaho"
        assert row["quote"] in row["text"] and "archive.org/download/bluebook" in row["quote"]
        from dixie.sightings import format_row
        assert "GEIPAN" not in format_row({**dict(row), "document": row["title"]})
    finally:
        await db.close()


def _case_zip():
    """A stored zip holding one case PDF whose first page is a JPEG 'record card' (nested page tree)."""
    import pymupdf
    from PIL import Image
    im = Image.new("L", (300, 200), 255)
    b = io.BytesIO()
    im.save(b, "JPEG")
    doc = pymupdf.open()
    for _ in range(3):
        p = doc.new_page(width=300, height=200)
        p.insert_image(p.rect, stream=b.getvalue())
    pdf = doc.tobytes(garbage=0, deflate=False)
    zb = io.BytesIO()
    with zipfile.ZipFile(zb, "w", zipfile.ZIP_STORED) as z:
        z.writestr("1950s/1952-07-7480923-Redondo-Washington.pdf", pdf)
    data = zb.getvalue()
    info = zipfile.ZipFile(io.BytesIO(data)).infolist()[0]
    return data, {"name": info.filename, "offset": info.header_offset, "csize": info.compress_size,
                  "size": info.file_size, "method": 0}


class _Resp:
    def __init__(self, content, status=206):
        self.status_code, self.content, self.headers = status, content, {}


class _Client:
    data = b""

    def __init__(self, *a, **k):
        pass

    def __enter__(self):
        return self

    def __exit__(self, *a):
        pass

    def get(self, url, headers):
        a, b = map(int, headers["Range"].split("=")[1].split("-"))
        return _Resp(self.data[a:b + 1])


def test_map_verdict_and_card_reader():
    from dixie import bluebook_verdicts as bv
    assert bv.map_verdict("Unknown") == ("unresolved", None)
    assert bv.map_verdict("Unidentified") == ("unresolved", None)
    assert bv.map_verdict("Insufficient Data for Evaluation") == ("insufficient data", None)
    assert bv.map_verdict("Probably Balloon") == ("resolved", "balloon (probable)")
    assert bv.map_verdict("Astro (METEOR)") == ("resolved", "astronomical")
    assert bv.map_verdict("Possibly Aircraft") == ("resolved", "aircraft (possible)")
    assert bv.map_verdict("Other (HOAX)") == ("hoax", "hoax")
    assert bv.map_verdict("Satellite") == ("resolved", "satellite")
    assert bv.map_verdict("") == (None, None)
    data, e = _case_zip()
    _Client.data = data
    rd = bv.CaseReader(_Client(), "u", e)
    img, filt = rd.card_image()
    assert filt == "DCTDecode" and img[:2] == b"\xff\xd8"
    assert rd.bytes > 0 and bv.to_jpeg(img, filt)[:2] == b"\xff\xd8"


async def test_read_verdicts_resumable(dsn, monkeypatch, tmp_path):
    import json as _json
    import httpx
    from dixie import bluebook_verdicts as bv
    from dixie import media
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        cases, _ = cat.bluebook_cases({"1950s": ["1950s/1952-07-7480923-Redondo-Washington.pdf"]})
        await cat.import_bluebook(repo, cases, embed=False)
        data, e = _case_zip()
        base = tmp_path / "catalogs" / "bluebook"
        base.mkdir(parents=True)
        for z in ("1940s", "1960s", "19XXs"):
            (base / f"{z}.json").write_text(_json.dumps({"url": "u", "files": []}))
        (base / "1950s.json").write_text(_json.dumps({"url": "u", "files": [e]}))
        _Client.data = data
        monkeypatch.setattr(httpx, "Client", _Client)
        calls = []

        async def fake_vision(opts, prompt, images, max_tokens=900):
            calls.append(1)
            return '{"card": true, "verdict": "Balloon", "confidence": "high", "note": ""}'
        monkeypatch.setattr(media, "vision", fake_vision)
        r = await bv.read_verdicts(repo, tmp_path)
        assert r["read"] == 1 and r["failed"] == 0 and r["bytes"] > 0
        async with db.acquire() as c:
            row = await c.fetchrow("SELECT outcome, explanation, summary FROM sightings WHERE case_ref='BB 7480923'")
        assert row["outcome"] == "resolved" and row["explanation"] == "balloon"
        assert 'Air Force verdict: "Balloon"' in row["summary"] and "not in the index" not in row["summary"]
        assert (base / "verdicts" / "7480923.jpg").exists()
        r2 = await bv.read_verdicts(repo, tmp_path)               # cached: nothing to do
        assert r2["asked"] == 0 and len(calls) == 1
    finally:
        await db.close()
