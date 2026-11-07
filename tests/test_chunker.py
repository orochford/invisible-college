from dixie.rag import chunk_text


def test_short_text_single_chunk():
    assert chunk_text("hello world", size=100, overlap=10) == ["hello world"]


def test_empty():
    assert chunk_text("   ", size=100, overlap=10) == []


def test_chunks_cover_text_with_overlap():
    text = "\n\n".join(f"Paragraph {i} " + "lorem ipsum " * 20 for i in range(12))
    chunks = chunk_text(text, size=500, overlap=50)
    assert len(chunks) > 3
    assert all(len(c) <= 500 for c in chunks)
    # every paragraph header appears somewhere
    for i in range(12):
        assert any(f"Paragraph {i} " in c for c in chunks)


def test_prefers_paragraph_boundary():
    text = ("a" * 400) + "\n\n" + ("b" * 400)
    chunks = chunk_text(text, size=500, overlap=20)
    assert chunks[0].strip() == "a" * 400
