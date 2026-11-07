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
    assert bv.map_verdict("Insuff Info") == ("insufficient data", None)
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
            if prompt == bv.ZOOM_PROMPT:
                return '{"note": "Balloon", "confidence": "high"}'
            if len(calls) == 1:          # page 1: an ATIC 329 card with a handwritten note
                return ('{"form": "ATIC 329", "box_verdict": "", "box_confidence": "low", "handwritten": '
                        '"Balloon", "handwritten_confidence": "high", "date": "27 Jul 52", "time": "27/2130Z", '
                        '"note": ""}')
            return ('{"form": "other", "box_verdict": "", "box_confidence": "low", "handwritten": "", '
                    '"handwritten_confidence": "low", "note": ""}')
        monkeypatch.setattr(media, "vision", fake_vision)
        r = await bv.read_verdicts(repo, tmp_path)
        assert r["read"] == 1 and r["failed"] == 0 and r["bytes"] > 0
        async with db.acquire() as c:
            row = await c.fetchrow("SELECT outcome, explanation, summary, date, year, time_of_day FROM sightings "
                                   "WHERE case_ref='BB 7480923'")
        assert row["outcome"] == "resolved" and row["explanation"] == "balloon"
        assert (row["date"], row["year"], row["time_of_day"]) == ("1952-07-27", 1952, "2130Z")
        assert 'Air Force verdict: "Balloon"' in row["summary"] and "not in the index" not in row["summary"]
        assert "handwritten note on Temporary ATIC Form 329" in row["summary"] and "confirmed" in row["summary"]
        assert (base / "verdicts" / "7480923.jpg").exists() and (base / "verdicts" / "7480923-p2.jpg").exists()
        r2 = await bv.read_verdicts(repo, tmp_path)               # cached: nothing to do
        assert r2["asked"] == 0 and len(calls) == 3              # page 1, page 2, the zoomed confirmation
    finally:
        await db.close()


SIGHTINGS_CSV = """reported_date_time,reported_date_time_utc,posted_date,city,state,country_code,shape,reported_duration,duration_seconds,summary,has_images,day_part
2022-08-29T06:03:00Z,2022-08-29T06:03:00Z,2022-09-09,Pinehurst,NC,US,NA,15 mins,900,"Saw multi color object, above horizon.",FALSE,night
1999-07-04T00:00:00Z,1999-07-04T05:00:00Z,1999-07-10,Leeds,ENG,GB,Triangle,2 minutes,120,"Three lights
in a triangle",FALSE,NA
"""
PLACES_CSV = """city,alternate_city_names,state,country,country_code,latitude,longitude,timezone,population,elevation_m
Pinehurst,NA,NC,USA,US,35.19543,-79.46948,America/New_York,15752,160
Leeds,NA,ENG,United Kingdom,GB,53.79648,-1.54785,Europe/London,455123,63
"""


def _nuforc_files(folder):
    folder.mkdir(parents=True, exist_ok=True)
    (folder / "ufo_sightings.csv").write_text(SIGHTINGS_CSV)
    (folder / "places.csv").write_text(PLACES_CSV)
    return folder


def test_read_nuforc(tmp_path):
    from dixie import catalog_nuforc as nf
    rows = nf.read_reports(_nuforc_files(tmp_path / "nuforc"))
    assert len(rows) == 2
    a, b = rows
    assert (a["date"], a["year"], a["time"], a["country"], a["shape"]) == ("2022-08-29", 2022, "06:03", "United States", None)
    assert round(a["lat"], 3) == 35.195 and a["summary"].startswith("Saw multi color object, above")
    assert b["time"] is None and b["shape"] == "triangle" and b["country"] == "United Kingdom"   # 00:00 = no time
    assert "\n" in b["summary"] and "2 report(s)" in nf.describe(rows)


async def test_import_nuforc_idempotent(dsn, monkeypatch, tmp_path):
    from dixie import catalog_nuforc as nf
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        rows = nf.read_reports(_nuforc_files(tmp_path / "nuforc"))
        r1 = await nf.import_nuforc(repo, rows, embed=False)
        r2 = await nf.import_nuforc(repo, rows, embed=False)
        assert r1["rows"] == r2["rows"] == 2 and r2["replaced_documents"] == r1["documents"] == 2
        async with db.acquire() as c:
            got = await c.fetch("SELECT s.year, s.time_of_day, s.geo_precision, s.geo_source, s.outcome, s.source_class, "
                                "s.quote_located, d.collection_id FROM sightings s JOIN documents d ON d.id=s.document_id "
                                "ORDER BY s.year")
            coll = await c.fetchval("SELECT name FROM collections WHERE id=$1", got[0]["collection_id"])
        assert len(got) == 2 and coll == nf.COLLECTION
        assert got[0]["time_of_day"] is None and got[1]["time_of_day"] == "06:03"
        assert all(g["geo_precision"] == "place" and g["geo_source"] == nf.GEO_SOURCE and g["outcome"] is None
                   and g["source_class"] == nf.SOURCE_CLASS and g["quote_located"] for g in got)
    finally:
        await db.close()


async def test_catalog_nuforc_command_offline(dsn, monkeypatch, tmp_path):
    """With the files already present, the command reads them and never touches the network."""
    from dixie import catalog_nuforc as nf
    from dixie.cli import build_parser, job_catalog
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)

    async def no_net(*a, **k):
        raise AssertionError("should not download")
    monkeypatch.setattr(nf, "download", no_net)
    try:
        folder = _nuforc_files(tmp_path / "catalogs" / "nuforc")
        said = []

        async def say(m):
            said.append(m)
        a = build_parser().parse_args(["catalog", "nuforc", str(folder), "--dry-run"])
        assert (await job_catalog(repo, rag, tmp_path, a, say))["reports"] == 2
        a = build_parser().parse_args(["catalog", "nuforc", "--no-embed"])
        res = await job_catalog(repo, rag, tmp_path, a, say)
        assert res["rows"] == 2 and any("no outcome" in m for m in said)
    finally:
        await db.close()



def test_choose_prefers_conclusion_box():
    from dixie import bluebook_verdicts as bv
    atic = {"page": 1, "form": "ATIC 329", "box_verdict": "", "box_confidence": "", "handwritten": "Balloon",
            "handwritten_confidence": "high", "note": ""}
    card = {"page": 2, "form": "10073", "box_verdict": "Probably Balloon", "box_confidence": "high",
            "handwritten": "", "handwritten_confidence": "", "note": ""}
    c = bv.choose([atic, card])
    assert c["verdict"] == "Probably Balloon" and c["page"] == 2 and "conclusion box" in c["method"]
    c = bv.choose([atic])
    assert c["verdict"] == "Balloon" and c["method"].startswith("handwritten note on Temporary ATIC Form 329")
    vague = {**atic, "handwritten": "B?ll..", "handwritten_confidence": "low"}
    assert bv.choose([vague])["verdict"] == ""


async def test_nuforc_embed_missing_is_resumable(dsn, monkeypatch, tmp_path):
    import dixie.llm as llm
    from dixie import catalog_nuforc as nf
    from tests.test_analysis import _setup
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        async with db.acquire() as c:
            doc = await c.fetchval("INSERT INTO documents(title,source) VALUES('NUFORC reports, 1999',"
                                   "'catalog://nuforc/1999') RETURNING id")
            await c.executemany("INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,$2,$3,$4)",
                                [(doc, 0, "1", "report one\\n" * 900), (doc, 1, "2", "report two")])
        calls = []

        async def fake_embed(model, texts):
            calls.append(len(texts))
            return [[0.0] * 1024 for _ in texts]
        monkeypatch.setattr(llm, "embed", fake_embed)
        from dixie.config import settings
        monkeypatch.setattr(settings, "dixie_embedding_dim", 1024, raising=False)
        r = await nf.embed_missing(repo)
        assert r["pages"] == 2 and r["chunks"] > 2          # the long page is split, not cut at 4,000 characters
        again = await nf.embed_missing(repo)
        assert again == {"pages": 0, "chunks": 0}
        async with db.acquire() as c:
            idx = [x["idx"] for x in await c.fetch("SELECT idx FROM chunks WHERE document_id=$1 ORDER BY idx", doc)]
        assert idx == list(range(len(idx)))                    # chunk numbers don't collide across pages
    finally:
        await db.close()



def test_parse_date_against_index():
    from dixie import bluebook_verdicts as bv
    assert bv.parse_date("15 April 66", 1966, 4) == ("1966-04-15", "ok")
    assert bv.parse_date("3 February, 1950", 1950, 2) == ("1950-02-03", "ok")
    assert bv.parse_date("6 Jun 49", 1949, 7)[1] == "mismatch"
    assert bv.parse_date("31 Feb 52", 1952, 2) == (None, "unreadable")
    assert bv.parse_date("", 1952, 2) == (None, "unreadable")
    assert bv.clean_time("16/0355Z") == "0355Z" and bv.clean_time("Night") is None


async def test_dates_pass_over_cached_cards(dsn, monkeypatch, tmp_path):
    import json as _json
    from dixie import bluebook_verdicts as bv
    from dixie import media
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        cases, _ = cat.bluebook_cases({"1950s": ["1950s/1952-07-7480923-Redondo-Washington.pdf",
                                                 "1950s/1952-07-7480924-Seattle-Washington.pdf"]})
        await cat.import_bluebook(repo, cases, embed=False)
        v = tmp_path / "catalogs" / "bluebook" / "verdicts"
        v.mkdir(parents=True)
        for num in ("7480923", "7480924"):
            (v / f"{num}.json").write_text(_json.dumps({"case": num, "verdict": "Balloon", "outcome": "resolved",
                                                        "page": 1}))
            from PIL import Image
            b = io.BytesIO()
            Image.new("L", (40, 30), 200).save(b, "JPEG")
            (v / f"{num}.jpg").write_bytes(b.getvalue())
        answers = iter(['{"date": "8 July 52", "time": "2130 local"}', '{"date": "8 June 52", "time": ""}'])

        async def fake_vision(opts, prompt, images, max_tokens=900):
            assert prompt == bv.DATE_PROMPT
            return next(answers)
        monkeypatch.setattr(media, "vision", fake_vision)
        r = await bv.read_dates(repo, tmp_path, concurrency=1)
        assert r["ok"] == 1 and r["mismatch"] == 1
        async with db.acquire() as c:
            rows = {x["case_ref"]: (x["date"], x["time_of_day"]) for x in await c.fetch(
                "SELECT case_ref, date, time_of_day FROM sightings")}
        assert rows["BB 7480923"] == ("1952-07-08", "2130 local") and rows["BB 7480924"] == ("1952-07", None)
        assert _json.loads((v / "7480924.json").read_text())["date_status"] == "mismatch"
        assert (await bv.read_dates(repo, tmp_path))["asked"] == 0          # resumable
    finally:
        await db.close()



def test_same_reading_and_long_remarks():
    from dixie import bluebook_verdicts as bv
    assert bv.same_reading("Balloon", "JAH Balloon") and bv.same_reading("Insuff Info", "Insuff Data")
    assert not bv.same_reading("Balloon", "") and not bv.same_reading("Balloon", "Prob Flare")
    assert bv.map_verdict("Source points out that although objects seemed authentic they were actually only "
                          "reflections of the sun") == (None, None)
