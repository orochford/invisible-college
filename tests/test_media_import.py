"""Media readers, bulk import, fetch links and research, with model calls faked (no network)."""
import json
import subprocess
from pathlib import Path

import httpx
import pytest

from dixie import media
from dixie.importer import ImportOptions, collect_files, import_drop, plan_summary
from dixie.media import MediaOptions

FIX = Path(__file__).parent / "fixtures"


def fake_embedder(monkeypatch):
    import dixie.llm as llm
    from dixie.config import settings
    dim = settings.dixie_embedding_dim

    async def embed(model, texts):
        return [[float((i * 7 + len(t)) % 5) + 1.0 for i in range(dim)] for t in texts]
    monkeypatch.setattr(llm, "embed", embed)


def make_video(path: Path, seconds: int = 6) -> Path:
    subprocess.run([media.ffmpeg(), "-loglevel", "error", "-y", "-f", "lavfi", "-i",
                    f"testsrc=duration={seconds}:size=320x240:rate=10", "-f", "lavfi", "-i",
                    f"sine=frequency=440:duration={seconds}", "-shortest", "-c:v", "mpeg4", "-c:a", "aac",
                    str(path)], check=True)
    return path


def make_scan(path: Path) -> Path:
    import pymupdf
    src = pymupdf.open(FIX / "uap_notes.pdf")
    png = src[0].get_pixmap(dpi=150).tobytes("png")
    out = pymupdf.open()
    page = out.new_page(width=src[0].rect.width, height=src[0].rect.height)
    page.insert_image(page.rect, stream=png)
    out.save(path)
    return path


def make_office(folder: Path) -> None:
    import docx
    import openpyxl
    import pptx
    d = docx.Document()
    d.core_properties.author = "AARO"
    d.core_properties.title = "Case summary 2021-017"
    d.add_heading("Case 2021-017", 1)
    d.add_paragraph("Two aircrew reported a spherical object near Point Mugu.")
    t = d.add_table(rows=1, cols=2)
    t.cell(0, 0).text, t.cell(0, 1).text = "Sensor", "ATFLIR"
    d.save(folder / "case.docx")
    wb = openpyxl.Workbook()
    wb.active.title = "cases"
    wb.active.append(["case", "status"])
    wb.active.append(["2021-017", "Unresolved"])
    wb.save(folder / "log.xlsx")
    pr = pptx.Presentation()
    s = pr.slides.add_slide(pr.slide_layouts[1])
    s.shapes.title.text = "UAP briefing"
    s.placeholders[1].text = "Gimbal analysis"
    pr.save(folder / "brief.pptx")


async def test_office_readers(tmp_path):
    make_office(tmp_path)
    d = media.read_docx(tmp_path / "case.docx")
    assert d.kind == "docx" and d.title == "Case summary 2021-017" and d.author == "AARO"
    assert "## Case 2021-017" in d.pages[0].text and "Sensor | ATFLIR" in d.pages[0].text
    x = media.read_xlsx(tmp_path / "log.xlsx")
    assert x.pages[0].label == "sheet cases" and "2021-017\tUnresolved" in x.pages[0].text
    p = media.read_pptx(tmp_path / "brief.pptx")
    assert p.pages[0].label == "slide 1" and "Gimbal analysis" in p.pages[0].text


async def test_scanned_pdf_gets_local_ocr(tmp_path):
    src = await media.read_any(make_scan(tmp_path / "scan.pdf"), MediaOptions(ocr="local"))
    assert src.meta["ocr_pages"] == [1]
    assert "Fravor" in src.pages[0].text
    off = await media.read_any(tmp_path / "scan.pdf", MediaOptions(ocr="off"))
    assert "ocr_pages" not in off.meta


async def test_image_uses_vision_then_falls_back(tmp_path, monkeypatch):
    from PIL import Image
    Image.new("RGB", (64, 48), "white").save(tmp_path / "pic.png")
    calls = []

    async def fake_vision(opts, prompt, images, max_tokens=900):
        calls.append(prompt)
        return "TEXT: none\nDESCRIPTION: a blank white image"
    monkeypatch.setattr(media, "vision", fake_vision)
    src = await media.read_any(tmp_path / "pic.png", MediaOptions())
    assert src.kind == "image" and "blank white image" in src.pages[0].text and "width 64" in src.pages[0].text
    assert calls and src.meta["method"] == ["vision"]

    async def broken(*a, **k):
        raise RuntimeError("down")
    monkeypatch.setattr(media, "vision", broken)
    src = await media.read_any(tmp_path / "pic.png", MediaOptions())
    assert src.meta["method"] == ["ocr"] and "vision model failed" in src.pages[0].text


async def test_video_transcript_and_keyframes(tmp_path, monkeypatch):
    video = make_video(tmp_path / "clip.mp4")
    info = media.probe(video)
    assert 5.5 < info["duration"] < 6.5 and info["width"] == 320 and info["audio_codec"]

    async def fake_transcribe(pcm, window=30, progress=None, name=""):
        assert len(pcm) > 16000 * 2 * 5          # ~6 s of 16 kHz mono
        return [(0, "Look at that thing, it's rotating.")]

    async def fake_vision(opts, prompt, images, max_tokens=900):
        stamps = prompt.split("Timestamps: ")[1].split(", ")
        return "\n".join(f"{s}: colour bars, counter readout" for s in stamps)
    monkeypatch.setattr(media, "transcribe_pcm", fake_transcribe)
    monkeypatch.setattr(media, "vision", fake_vision)
    src = await media.read_any(video, MediaOptions(max_frames=3, frames_dir=tmp_path / "frames"))
    assert src.kind == "video" and len(src.meta["frames"]) == 3
    text = src.pages[0].text
    assert src.pages[0].label.startswith("00:00:00-") and "TRANSCRIPT:\nLook at that thing" in text
    assert text.count("colour bars") == 3 and "VISUAL:" in text
    assert all(Path(f).exists() for f in src.meta["frames"])


def test_silence_is_not_sent_to_whisper():
    assert media._rms(b"\x00\x00" * 16000) == 0.0


async def test_legacy_office_explains(tmp_path):
    (tmp_path / "old.doc").write_bytes(b"\xd0\xcf\x11\xe0")
    with pytest.raises(ValueError, match="save it as .docx"):
        await media.read_any(tmp_path / "old.doc", MediaOptions())


async def test_import_drop_tags_dedupes_and_resumes(dsn, monkeypatch, tmp_path):
    from dixie.db import Database
    from dixie.rag import RAG
    from dixie.repo import Repo
    fake_embedder(monkeypatch)
    drop = tmp_path / "drop"
    (drop / "docs" / "scans").mkdir(parents=True)
    (drop / "video").mkdir()
    make_office(drop / "docs")
    make_scan(drop / "docs" / "scans" / "memo.pdf")
    (drop / "docs" / "notes.txt").write_text("AATIP was a Pentagon program.")
    (drop / "docs" / "copy.txt").write_text("AATIP was a Pentagon program.")     # same content: duplicate
    (drop / "docs" / "old.doc").write_bytes(b"x")
    (drop / ".hidden").mkdir()
    (drop / ".hidden" / "x.txt").write_text("skip me")
    files, bad = collect_files(drop)
    assert len(files) == 6 and [f.name for f in bad] == ["old.doc"]
    assert "old-format" in plan_summary(files, bad)

    db = Database(dsn)
    await db.connect()
    try:
        repo = Repo(db)
        await repo.seed_defaults()
        rag = RAG(repo, tmp_path / "ws")
        said = []

        async def progress(m):
            said.append(m)
        res = await import_drop(repo, rag, drop, tmp_path / "ws", ImportOptions(collection="UAP 2026"), progress)
        by = {Path(r.path).name: r for r in res}
        assert by["memo.pdf"].status == "imported" and "OCR 1 page" in by["memo.pdf"].message
        assert {by["notes.txt"].status, by["copy.txt"].status} == {"imported", "duplicate"}
        assert by["old.doc"].status == "unsupported"
        docs = {d.title: d for d in await repo.list_documents()}
        assert set(docs["memo"].tags) == {"docs", "scans"}          # the collection is not also a tag
        assert docs["memo"].collection_name == "UAP 2026"
        assert docs["Case summary 2021-017"].kind == "docx"
        assert any("done: 5 imported, 1 already there" in m for m in said)
        logs = list((tmp_path / "ws" / "imports").glob("uap-2026-*.jsonl"))
        assert logs and len(logs[0].read_text().splitlines()) == 7
        again = await import_drop(repo, rag, drop, tmp_path / "ws", ImportOptions(collection="UAP 2026"))
        assert sum(r.status == "duplicate" for r in again) == 6
        stopped = await import_drop(repo, rag, drop, tmp_path / "ws", ImportOptions(), stop=lambda: True)
        assert all(r.status == "unsupported" for r in stopped)
    finally:
        await db.close()


def test_fetch_finds_file_links():
    from dixie.fetcher import file_links, page_links
    page = ('<a href="/files/report.pdf">r</a> <a href="https://media.defense.gov/x/GIMBAL.mp4">v</a>'
            '<a href="page2.html">next</a> <a href="/files/report.pdf#p2">dup</a> <a href="mailto:a@b">m</a>'
            '<img src="/img/photo.JPG">')
    links = file_links(page, "https://www.aaro.mil/UAP-Records/")
    assert links == ["https://www.aaro.mil/files/report.pdf", "https://media.defense.gov/x/GIMBAL.mp4",
                     "https://www.aaro.mil/img/photo.JPG"]
    assert page_links(page, "https://www.aaro.mil/UAP-Records/", r"page\d") == ["https://www.aaro.mil/UAP-Records/page2.html"]


async def test_url_to_file_detection(monkeypatch, tmp_path):
    from dixie.rag import RAG
    pdf = (FIX / "uap_notes.pdf").read_bytes()

    def handler(req: httpx.Request):
        if req.url.path.endswith("/page"):
            return httpx.Response(200, headers={"content-type": "text/html"}, text="<html></html>")
        return httpx.Response(200, headers={"content-type": "application/pdf"}, content=pdf)
    real = httpx.AsyncClient
    monkeypatch.setattr(httpx, "AsyncClient", lambda **kw: real(transport=httpx.MockTransport(handler), **kw))
    rag = RAG(None, tmp_path)
    assert await rag._download_if_file("https://example.gov/page") is None
    got = await rag._download_if_file("https://example.gov/docs/getfile?id=7")
    assert got and got.read_bytes() == pdf and got.suffix == ".pdf"


def test_chat_parsing_matches_cli():
    from dixie.cli import ArgError, parse_chat
    a = parse_chat("import", "'~/drop dir' --collection 'UAP 2026' --graph #primary")
    assert a.path == "~/drop dir" and a.collection == "UAP 2026" and a.graph and a.tag == ["primary"]
    r = parse_chat("research", "Tic Tac encounter --depth quick --library-only #uap-2026")
    assert r.topic == "Tic Tac encounter" and r.depth == "quick" and r.library_only and r.tag == ["uap-2026"]
    with pytest.raises(ArgError):
        parse_chat("research", "--depth nope topic")


def test_rank_urls_prefers_primary_and_caps_domains():
    from dixie.research import parse_search, rank_urls
    text = ("1. Blog\n   https://blog.example.com/a\n   s\n2. AARO\n   https://www.aaro.mil/report\n   s\n"
            "3. Video\n   https://www.youtube.com/watch?v=1\n   s\n4. Blog 2\n   https://blog.example.com/b\n   s\n"
            "5. Blog 3\n   https://blog.example.com/c\n   s")
    found = parse_search(text)
    assert len(found) == 5
    ranked = [u for _, u, _ in rank_urls(found, 10)]
    assert ranked[0] == "https://www.aaro.mil/report"
    assert "https://www.youtube.com/watch?v=1" not in ranked and len([u for u in ranked if "blog." in u]) == 2


async def test_research_pipeline_offline(dsn, monkeypatch, tmp_path):
    """Plan -> library source -> located quotes as highlights -> report with citations -> saved."""
    import dixie.llm as llm
    import dixie.tools as tools
    from dixie.db import Database
    from dixie.rag import RAG
    from dixie.repo import Repo
    from dixie.research import ResearchOptions, run_research
    fake_embedder(monkeypatch)

    async def fake_complete(model, messages, temperature=0.7, usage_meta=None, **kw):
        prompt = messages[0]["content"]
        if "planning a research report" in prompt:
            return json.dumps({"title": "Tic Tac", "questions": ["Who led the intercept?"], "queries": ["tic tac"]})
        if "From this source only" in prompt:
            return json.dumps({"notes": [
                {"q": 1, "claim": "Fravor led it", "quote": "Commander David Fravor led the intercept.", "page": "1"},
                {"q": 1, "claim": "invented", "quote": "This sentence is not in the source at all.", "page": "1"}]})
        if "Write a research report" in prompt:
            assert "Fravor led it" in prompt and "invented" not in prompt
            return "# Tic Tac\n\n## Summary\n- Commander David Fravor led the intercept [1]. [FACT]"
        return "{}"

    async def no_web(*a, **k):
        raise AssertionError("web must not be used")
    monkeypatch.setattr(llm, "complete", fake_complete)
    monkeypatch.setattr(tools, "web_search", no_web)
    db = Database(dsn)
    await db.connect()
    try:
        repo = Repo(db)
        await repo.seed_defaults()
        rag = RAG(repo, tmp_path)
        doc_id, _, _ = await rag.ingest_target(str(FIX / "uap_notes.pdf"), ["uap-2026"])
        res = await run_research(repo, rag, tmp_path, "Tic Tac encounter",
                                 ResearchOptions(depth="quick", use_web=False, library_tags=["uap-2026"], graph=False))
        assert [s.doc_id for s in res.sources if s.notes] == [doc_id]
        assert "## Sources\n1. UAP Briefing Notes" in res.report and res.path.exists()
        marks = await repo.list_annotations(doc_id)
        assert [m.quote for m in marks] == ["Commander David Fravor led the intercept."]
        assert res.tag in marks[0].tags and "q1" in marks[0].tags
        report_doc = await repo.get_document(res.doc_id)
        assert report_doc[0].kind == "report"
    finally:
        await db.close()


async def test_chat_import_command_runs_in_app(dsn, monkeypatch, tmp_path):
    from dixie.app import DixieApp
    from dixie.widgets.chat import ChatBubble
    fake_embedder(monkeypatch)
    drop = tmp_path / "drop"
    drop.mkdir()
    (drop / "a.txt").write_text("The 2021 ODNI preliminary assessment covered 144 reports.")
    app = DixieApp(dsn=dsn)
    async with app.run_test(size=(160, 50)) as pilot:
        await pilot.pause()
        app.workspace = tmp_path / "ws"
        app.rag.workspace = app.workspace
        box = app.query_one("#chat-input")
        box.focus()
        await pilot.press(*f"/import {drop} --collection Test", "enter")
        for _ in range(60):
            await pilot.pause(0.1)
            if await app.repo.list_documents():
                break
        await pilot.pause(1.2)
        docs = await app.repo.list_documents()
        assert docs and docs[0].collection_name == "Test"
        texts = [b._text for b in app.query(ChatBubble)]
        assert any("done: 1 imported" in t for t in texts)
        await pilot.press(*"/research", "enter")
        await pilot.pause(0.3)
        texts = [b._text for b in app.query(ChatBubble)]
        assert any("required" in t and "topic" in t for t in texts)


def test_safe_unzip(tmp_path):
    import zipfile
    from dixie.fetcher import safe_unzip
    z = tmp_path / "bundle.zip"
    with zipfile.ZipFile(z, "w") as f:
        f.writestr("bundle/DOE-UAP-D001_Image.pdf", "%PDF-1.4")
        f.writestr("__MACOSX/bundle/._DOE-UAP-D001_Image.pdf", "junk")
        f.writestr("bundle/notes.exe", "MZ")
        f.writestr("bundle/sub/clip.mp4", "x")
    files = safe_unzip(z, tmp_path / "out")
    assert sorted(p.relative_to(tmp_path / "out").as_posix() for p in files) == [
        "bundle/DOE-UAP-D001_Image.pdf", "bundle/sub/clip.mp4"]
    bad = tmp_path / "bad.zip"
    with zipfile.ZipFile(bad, "w") as f:
        f.writestr("../escape.pdf", "x")
    with pytest.raises(ValueError, match="escape"):
        safe_unzip(bad, tmp_path / "out2")
    assert not (tmp_path / "escape.pdf").exists()


def test_fetch_match_filter_and_zip_links():
    from dixie.fetcher import file_links
    page = '<a href="/medialink/ufo/bundle/Release_1.zip">1</a><a href="/release_03/uap_videos.zip">v</a>'
    assert len(file_links(page, "https://www.war.gov/ufo/")) == 2


async def test_image_only_pdf_page_is_described(tmp_path, monkeypatch):
    import pymupdf
    from PIL import Image
    Image.new("RGB", (300, 200), (200, 210, 220)).save(tmp_path / "sketch.png")
    doc = pymupdf.open()
    page = doc.new_page()
    page.insert_image(page.rect, filename=str(tmp_path / "sketch.png"))
    doc.save(tmp_path / "sketch.pdf")

    async def fake_vision(opts, prompt, images, max_tokens=900):
        return "TEXT: none\nDESCRIPTION: a pencil composite sketch of a disc-shaped object"
    monkeypatch.setattr(media, "vision", fake_vision)
    src = await media.read_any(tmp_path / "sketch.pdf", MediaOptions(ocr="local"))
    assert src.meta["described_pages"] == [1] and "composite sketch" in src.pages[0].text
    assert "ocr_pages" not in src.meta


async def test_concurrent_imports_never_read_a_file_twice(dsn, monkeypatch, tmp_path):
    import asyncio

    from dixie.db import Database
    from dixie.rag import RAG
    from dixie.repo import Repo
    fake_embedder(monkeypatch)
    drop = tmp_path / "drop"
    drop.mkdir()
    for i in range(8):
        (drop / f"f{i}.txt").write_text(f"document {i} about the 1952 Washington flap")
    db = Database(dsn)
    await db.connect()
    try:
        repo = Repo(db)
        await repo.seed_defaults()
        rag = RAG(repo, tmp_path / "ws")
        a, b = await asyncio.gather(import_drop(repo, rag, drop, tmp_path / "ws", ImportOptions()),
                                    import_drop(repo, rag, drop, tmp_path / "ws", ImportOptions(reverse=True)))
        imported = [r.path for r in a + b if r.status == "imported"]
        assert sorted(imported) == sorted(str(drop / f"f{i}.txt") for i in range(8))     # each exactly once
        assert len(await repo.list_documents()) == 8
        async with db.acquire() as c:
            assert await c.fetchval("SELECT count(*) FROM import_claims") == 0           # all released
    finally:
        await db.close()
