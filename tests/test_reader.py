"""Library import (PDF, EPUB), the reader, annotations and passages sent to chat, headless."""
from pathlib import Path

from textual.widgets.text_area import Selection

from dixie.app import DixieApp
from dixie.widgets.chat import ChatPane
from dixie.widgets.forms import TextPrompt
from dixie.widgets.reader import AnnotatedTextArea, ReaderScreen

FIX = Path(__file__).parent / "fixtures"


async def test_import_read_annotate_and_ask(dsn, monkeypatch):
    import dixie.llm as llm
    from dixie.config import settings

    async def fake_embed(model, texts):
        return [[float((i * 3 + len(t)) % 11) for i in range(settings.dixie_embedding_dim)] for t in texts]

    monkeypatch.setattr(llm, "embed", fake_embed)
    app = DixieApp(dsn=dsn)
    async with app.run_test(size=(170, 50)) as pilot:
        await pilot.pause()
        pdf_id, n_pdf, title = await app.rag.ingest_target(str(FIX / "uap_notes.pdf"), ["uap"], "you")
        epub_id, n_epub, etitle = await app.rag.ingest_target(str(FIX / "skies.epub"), ["uap", "book"], "you")
        assert title == "UAP Briefing Notes" and etitle == "Skies Unknown"
        docs = {d.id: d for d in await app.repo.list_documents()}
        assert docs[pdf_id].kind == "pdf" and docs[pdf_id].page_count == 3 and docs[pdf_id].author == "A. Analyst"
        assert docs[epub_id].kind == "epub" and docs[epub_id].page_count == 2

        # search results carry page labels for citations
        hits = await app.rag.search("AATIP Pentagon program", 3, ["uap"])
        assert any(h.document_id == pdf_id and h.page_label for h in hits)

        app.open_reader(pdf_id)
        await pilot.pause(0.3)
        reader = app.screen
        assert isinstance(reader, ReaderScreen)
        await pilot.press("right_square_bracket")
        await pilot.pause()
        assert reader.page_idx == 1
        ta = reader.query_one(AnnotatedTextArea)
        start = ta.text.index("AATIP")
        end = start + len("AATIP, a Pentagon program")
        doc = ta.document
        ta.selection = Selection(doc.get_location_from_index(start), doc.get_location_from_index(end))
        ta.focus()
        await pilot.press("h")
        await pilot.pause(0.3)
        marks = await app.repo.list_annotations(pdf_id)
        assert len(marks) == 1 and marks[0].quote == "AATIP, a Pentagon program" and marks[0].page_idx == 1
        assert (marks[0].start_offset, marks[0].end_offset) == (start, end)
        assert any(r[2] == "highlight" for r in ta.ranges)

        # a note with tags through the prompt
        s2 = ta.text.index("Luis Elizondo")
        ta.selection = Selection(doc.get_location_from_index(s2), doc.get_location_from_index(s2 + len("Luis Elizondo")))
        await pilot.press("n")
        await pilot.pause(0.3)
        assert isinstance(app.screen, TextPrompt)
        await pilot.press(*"key whistleblower #elizondo #aatip")
        await pilot.press("enter")
        await pilot.pause(0.4)
        marks = await app.repo.list_annotations(pdf_id)
        note = [m for m in marks if m.kind == "note"][0]
        assert note.note == "key whistleblower" and note.tags == ["elizondo", "aatip"]

        # send the selected passage to chat
        app.screen.query_one(AnnotatedTextArea).focus()
        await pilot.press("c")
        await pilot.pause(0.3)
        chat = app.query_one(ChatPane)
        assert chat.attachment and chat.attachment["where"] == "p. 2" and chat.attachment["document_id"] == pdf_id
        block = chat.passage_block(chat.attachment)
        assert "doc %d" % pdf_id in block and "> Luis Elizondo" in block

        # the library shows the marks count
        await app.query_one("KnowledgePane").refresh_docs()
        docs = {d.id: d for d in await app.repo.list_documents()}
        assert docs[pdf_id].annotation_count == 2
