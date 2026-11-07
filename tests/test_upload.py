"""Pasted-path parsing and the browser upload page."""
import socket
from pathlib import Path

import httpx
import pytest

from dixie.sources import missing_hint, parse_targets
from dixie.upload import UploadServer, safe_name

FIXTURES = Path(__file__).parent / "fixtures"


def test_parse_targets_handles_what_terminals_paste(tmp_path):
    f = tmp_path / "UAP notes 2024.pdf"
    f.write_text("x")
    g = tmp_path / "other.txt"
    g.write_text("y")
    escaped = str(f).replace(" ", "\\ ")
    for raw in [str(f), f"'{f}'", f'"{f}"', escaped, "file://" + str(f).replace(" ", "%20"), f"  {f}  "]:
        assert parse_targets(raw) == ([str(f)], []), raw
    assert parse_targets(f"'{f}' '{g}' #uap #Hearings") == ([str(f), str(g)], ["uap", "Hearings"])
    assert parse_targets("https://example.org/a?b=1 #web") == (["https://example.org/a?b=1"], ["web"])
    assert parse_targets("#only") == ([], ["only"])


def test_missing_hint_spots_laptop_paths():
    assert "not on this machine" in missing_hint("/Users/me/Downloads/x.pdf")
    assert "not on this machine" in missing_hint("C:\\Users\\me\\x.pdf")
    assert missing_hint("/nope/x.pdf").startswith("no such file")


def test_safe_name():
    assert safe_name("../../etc/passwd") == "passwd"
    assert safe_name("C:\\evil\\a.pdf") == "a.pdf"
    assert safe_name("\x00.") == "upload"


def _free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def test_upload_server_token_types_and_save(tmp_path):
    got = []
    server = UploadServer(tmp_path / "inbox", lambda paths, tags, coll=None: got.append((paths, tags)), port=_free_port())
    server.start()
    try:
        base = f"http://127.0.0.1:{server.port}"
        assert httpx.get(base + "/").status_code == 403
        assert httpx.get(base + "/?t=wrong").status_code == 403
        page = httpx.get(f"{base}/?t={server.token}")
        assert page.status_code == 200 and "Drop files" in page.text
        pdf = (FIXTURES / "uap_notes.pdf").read_bytes()
        r = httpx.post(f"{base}/upload?t={server.token}", files={"file": ("../sneaky notes.pdf", pdf)},
                       data={"tags": "#UAP hearings"})
        assert r.status_code == 200, r.text
        assert r.json()["saved"] == "sneaky notes.pdf"
        assert (tmp_path / "inbox" / "sneaky notes.pdf").read_bytes() == pdf
        assert got == [([tmp_path / "inbox" / "sneaky notes.pdf"], ["uap", "hearings"])]
        # same name again gets a suffix, not an overwrite
        r = httpx.post(f"{base}/upload?t={server.token}", files={"file": ("sneaky notes.pdf", b"%PDF")})
        assert r.json()["saved"] == "sneaky notes (1).pdf"
        assert httpx.post(f"{base}/upload?t={server.token}", files={"file": ("x.exe", b"MZ")}).status_code == 415
        assert httpx.post(f"{base}/upload?t=bad", files={"file": ("y.pdf", b"x")}).status_code == 403
    finally:
        server.stop()
    with pytest.raises(httpx.ConnectError):
        httpx.get(f"http://127.0.0.1:{server.port}/", timeout=1)


def test_upload_port_in_use_raises(tmp_path):
    port = _free_port()
    with socket.socket() as s:
        s.bind(("127.0.0.1", port))
        s.listen()
        with pytest.raises(OSError):
            UploadServer(tmp_path, lambda *a: None, port=port).start(wait=2)


def _fake_embedder(monkeypatch):
    import dixie.llm as llm
    from dixie.config import settings
    dim = settings.dixie_embedding_dim

    async def fake_embed(model, texts):
        return [[float((i * 31 + len(t)) % 7) + 1.0 for i in range(dim)] for t in texts]
    monkeypatch.setattr(llm, "embed", fake_embed)


async def _wait(pilot, cond, tries=60):
    for _ in range(tries):
        await pilot.pause(0.1)
        if await cond():
            return True
    return False


async def test_app_upload_page_and_pasted_paths(dsn, monkeypatch, tmp_path):
    import asyncio

    from dixie.app import DixieApp
    from dixie.config import settings
    _fake_embedder(monkeypatch)
    monkeypatch.setattr(settings, "dixie_workspace", str(tmp_path / "ws"))
    monkeypatch.setenv("DIXIE_UPLOAD_PORT", str(_free_port()))
    app = DixieApp(dsn=dsn)
    async with app.run_test(size=(160, 50)) as pilot:
        await pilot.pause()
        app.workspace = tmp_path / "ws"
        app.workspace.mkdir(parents=True, exist_ok=True)

        # /upload from chat starts the page
        chat_input = app.query_one("#chat-input")
        chat_input.focus()
        await pilot.press(*"/upload")
        await pilot.press("enter")
        await pilot.pause(0.3)
        assert app.uploads and app.uploads.running
        url = app.uploads.url
        base = url.split("/?")[0]
        token = app.uploads.token
        pdf = (FIXTURES / "uap_notes.pdf").read_bytes()
        r = await asyncio.to_thread(httpx.post, f"{base}/upload?t={token}",
                                    files={"file": ("Briefing notes.pdf", pdf)}, data={"tags": "uap"})
        assert r.status_code == 200

        async def imported():
            return (app.workspace / "library" / "Briefing notes.pdf").exists() and \
                any(d.title == "UAP Briefing Notes" for d in await app.repo.list_documents())
        assert await _wait(pilot, imported)
        doc = next(d for d in await app.repo.list_documents() if d.title == "UAP Briefing Notes")
        assert doc.tags == ["uap"]
        assert (app.workspace / "library" / "Briefing notes.pdf").exists()
        assert not (app.workspace / "inbox" / "Briefing notes.pdf").exists()

        # U in the Library tab toggles it off
        await pilot.press("f5")
        await pilot.pause(0.2)
        app.query_one("#docs-table").focus()
        await pilot.press("U")
        await pilot.pause(0.2)
        assert app.uploads is None

        # a quoted, dragged-in path with spaces imports from the Library box
        spaced = tmp_path / "drop dir" / "my notes.md"
        spaced.parent.mkdir()
        spaced.write_text("# Field notes\n\nLights over the ridge at 21:40.")
        box = app.query_one("#ingest-path")
        box.value = f"'{spaced}' #field"
        box.focus()
        await pilot.press("enter")

        async def md_imported():
            return any("field" in d.tags for d in await app.repo.list_documents())
        assert await _wait(pilot, md_imported)

        # a laptop path explains itself instead of a bare FileNotFoundError
        box.value = "/Users/me/Downloads/book.epub"
        box.focus()
        await pilot.press("enter")
        await pilot.pause(0.5)
        assert any("not on this machine" in n.message for n in app._notifications)


async def test_tools_tab_k_sets_missing_key_from_anywhere(dsn, monkeypatch, tmp_path):
    import dixie.secrets as sec
    from dixie.app import DixieApp
    from dixie.models import Integration
    from dixie.widgets.forms import SecretPrompt
    monkeypatch.setattr(sec, "SECRETS_FILE", tmp_path / "secrets.env")
    monkeypatch.delenv("TEST_SVC_KEY", raising=False)
    app = DixieApp(dsn=dsn)
    async with app.run_test(size=(160, 50)) as pilot:
        await pilot.pause()
        for i in await app.repo.list_integrations():
            await app.repo.delete_integration(i.name)
        await app.repo.save_integration(Integration(name="svc", description="", base_url="https://api.example.org",
                                                      auth_header="Authorization", auth_template="Bearer {secret}",
                                                      secret_name="TEST_SVC_KEY", approval="always"))
        await pilot.press("f6")
        await pilot.pause(0.2)
        from dixie.widgets.toolspane import ToolsPane
        await app.query_one(ToolsPane).refresh_integrations()
        app.query_one("#tools-table").focus()
        await pilot.press("k")
        await pilot.pause(0.2)
        assert isinstance(app.screen, SecretPrompt)
        await pilot.press(*"sk-test-123456")
        await pilot.press("enter")
        await pilot.pause(0.2)
        assert sec.get("TEST_SVC_KEY") == "sk-test-123456"
        assert "TEST_SVC_KEY=" in (tmp_path / "secrets.env").read_text()
    monkeypatch.delenv("TEST_SVC_KEY", raising=False)
