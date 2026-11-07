"""Re-read one page of a document from its source file, when the stored text is bad (garbled OCR, a missed
scan). PDFs are rendered and transcribed by the vision model, which reads poor scans better than the local
OCR used at import. The old text is kept in the document's meta["page_history"], the page's search chunks are
rebuilt, and highlights on the page are re-anchored where their quote is still found."""
from __future__ import annotations

import asyncio
import json
from datetime import datetime, timezone
from pathlib import Path


class PageFixError(ValueError):
    pass


async def _render(path: Path, idx: int) -> bytes:
    import pymupdf

    def go() -> bytes:
        doc = pymupdf.open(path)
        try:
            if idx >= len(doc):
                raise PageFixError(f"the PDF has {len(doc)} pages; page {idx + 1} is not in it")
            return doc[idx].get_pixmap(dpi=220).tobytes("png")
        finally:
            doc.close()
    return await asyncio.to_thread(go)


def unreliable(old: str, new: str) -> str | None:
    """Signs a vision transcription went wrong: a sentence repeated over and over (a generation loop), or far
    more text than the page had."""
    import re
    from collections import Counter
    pieces = [p.strip().lower() for p in re.split(r"(?<=[.!?])\s+|\n+", new) if len(p.strip()) >= 20]
    if pieces:
        top, n = Counter(pieces).most_common(1)[0]
        if n >= 4:
            return f"'{top[:40]}…' repeated {n} times"
    if old and len(new) > max(3 * len(old), len(old) + 6000):
        return f"{len(new)} characters where the page had {len(old)}"
    return None


async def _write_page(repo, doc_id: int, idx: int, new: str, history: dict) -> dict:
    """Store a page's new text: rebuild its search chunks, save page_history, and re-anchor the highlights and
    sighting quotes on the page where their quote is still found. Returns the counts."""
    from . import llm
    from .config import settings
    from .rag import chunk_text
    from .tools import locate_quote
    from pgvector import Vector
    chunks = chunk_text(new)
    vectors = await llm.embed(settings.dixie_embedding_model, chunks) if chunks else []
    moved = lost = found = unfound = 0
    async with repo.db.acquire() as c:
        async with c.transaction():
            await c.execute("UPDATE doc_pages SET text=$3 WHERE document_id=$1 AND idx=$2", doc_id, idx, new)
            await c.execute("DELETE FROM chunks WHERE document_id=$1 AND page_idx=$2", doc_id, idx)
            start = await c.fetchval("SELECT coalesce(max(idx), -1) + 1 FROM chunks WHERE document_id=$1", doc_id)
            await c.executemany(
                "INSERT INTO chunks(document_id,idx,content,embedding,page_idx) VALUES($1,$2,$3,$4,$5)",
                [(doc_id, start + i, t, Vector(v), idx) for i, (t, v) in enumerate(zip(chunks, vectors))])
            await c.execute("UPDATE documents SET meta = meta || $2::jsonb, updated_at=now() WHERE id=$1", doc_id,
                            json.dumps({"page_history": history}))
            # Highlights on this page: move them to where their quote now is; leave the rest untouched.
            for a in await c.fetch("SELECT id, quote FROM annotations WHERE document_id=$1 AND page_idx=$2",
                                   doc_id, idx):
                loc = locate_quote([(idx, "", new)], a["quote"] or "", idx) if a["quote"] else None
                if loc:
                    await c.execute("UPDATE annotations SET start_offset=$2, end_offset=$3 WHERE id=$1",
                                    a["id"], loc[1], loc[2])
                    moved += 1
                else:
                    lost += 1
            # Sightings from this page: is their quote still on it?
            for r in await c.fetch("SELECT id, quote FROM sightings WHERE document_id=$1 AND page_idx=$2 "
                                   "AND quote <> ''", doc_id, idx):
                ok = bool(locate_quote([(idx, "", new)], r["quote"], idx))
                await c.execute("UPDATE sightings SET quote_located=$2 WHERE id=$1", r["id"], ok)
                found, unfound = found + ok, unfound + (not ok)
    return {"annotations_moved": moved, "annotations_unplaced": lost, "sighting_quotes_found": found,
            "sighting_quotes_not_found": unfound}


async def _page_state(repo, doc_id: int, idx: int) -> tuple[str, dict]:
    async with repo.db.acquire() as c:
        raw = await c.fetchval("SELECT meta::text FROM documents WHERE id=$1", doc_id)
        old = await c.fetchval("SELECT text FROM doc_pages WHERE document_id=$1 AND idx=$2", doc_id, idx)
    if raw is None:
        raise PageFixError(f"no document {doc_id}")
    if old is None:
        raise PageFixError(f"document {doc_id} has no page {idx + 1}")
    return old, json.loads(raw or "{}")


async def replace_page_text(repo, doc_id: int, idx: int, new: str, method: str = "hand edit") -> dict:
    """Replace a page's text by hand (or from any other source), keeping the old text in page_history so
    revert_page can undo it. Returns {changed, old_chars, new_chars, ...re-anchoring counts}."""
    old, meta = await _page_state(repo, doc_id, idx)
    new = new.strip()
    if not new:
        raise PageFixError("the new text is empty; the page was left as it was")
    if new == (old or "").strip():
        return {"changed": False, "old_chars": len(old or ""), "new_chars": len(new), "method": method}
    history = meta.get("page_history") or {}
    history.setdefault(str(idx), []).append({"at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
                                             "replaced_by": method, "text": old})
    counts = await _write_page(repo, doc_id, idx, new, history)
    return {"changed": True, "old_chars": len(old or ""), "new_chars": len(new), "method": method, **counts}


async def revert_page(repo, doc_id: int, idx: int) -> dict:
    """Undo the last change to a page (re-read or hand edit): restore the text from page_history and rebuild
    its chunks."""
    _, meta = await _page_state(repo, doc_id, idx)
    history = meta.get("page_history") or {}
    hist = history.get(str(idx)) or []
    if not hist:
        raise PageFixError(f"page {idx + 1} of document {doc_id} has no earlier text to go back to")
    old = hist.pop()
    if hist:
        history[str(idx)] = hist
    else:
        history.pop(str(idx), None)
    counts = await _write_page(repo, doc_id, idx, old["text"], history)
    return {"restored_chars": len(old["text"]), "undid": old.get("replaced_by"), **counts}


async def reread_page(repo, doc_id: int, idx: int) -> dict:
    """Transcribe page idx again from the source file. Returns {old_chars, new_chars, changed, annotations}."""
    from .media import IMAGE_PROMPT, OCR_PROMPT, MediaOptions, shrink_for_model, vision

    async with repo.db.acquire() as c:
        d = await c.fetchrow("SELECT meta, kind FROM documents WHERE id=$1", doc_id)
        old = await c.fetchval("SELECT text FROM doc_pages WHERE document_id=$1 AND idx=$2", doc_id, idx)
    if d is None:
        raise PageFixError(f"no document {doc_id}")
    if old is None:
        raise PageFixError(f"document {doc_id} has no page {idx + 1}")
    meta = json.loads(d["meta"]) if isinstance(d["meta"], str) else (d["meta"] or {})
    path = Path(meta.get("original_path") or "")
    if not path.is_file():
        raise PageFixError(f"the source file is not on disk ({path or 'no path recorded'}), so the page can't be re-read")
    suffix = path.suffix.lower()
    opts = MediaOptions(repo=repo)
    if suffix == ".pdf":
        png = await _render(path, idx)
        new = await vision(opts, OCR_PROMPT, [await asyncio.to_thread(shrink_for_model, png, 2000)], max_tokens=4000)
        method = "vision OCR"
        if len(new.strip()) < 40:          # an image page: describe it as the importer does
            desc = await vision(opts, IMAGE_PROMPT, [await asyncio.to_thread(shrink_for_model, png)])
            new = ((new.strip() + "\n\n") if new.strip() else "") + "[page image]\n" + desc.strip()
            method = "vision description"
    elif suffix in {".png", ".jpg", ".jpeg", ".tif", ".tiff", ".webp", ".gif", ".bmp"} and idx == 0:
        data = await asyncio.to_thread(path.read_bytes)
        new = await vision(opts, IMAGE_PROMPT, [await asyncio.to_thread(shrink_for_model, data)])
        method = "vision description"
    else:
        raise PageFixError(f"re-reading is supported for PDF pages and images, not {suffix or 'this file'}")
    new = new.strip()
    if not new:
        raise PageFixError("the vision model returned no text; the page was left as it was")
    if (why := unreliable(old or "", new)):
        raise PageFixError(f"the vision transcription looks unreliable ({why}); the page was left as it was")
    changed = new != (old or "").strip()
    counts = {"annotations_moved": 0, "annotations_unplaced": 0}
    if changed:
        history = meta.get("page_history") or {}
        history.setdefault(str(idx), []).append({"at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
                                                 "replaced_by": method, "text": old})
        counts = await _write_page(repo, doc_id, idx, new, history)
    return {"old_chars": len(old or ""), "new_chars": len(new), "changed": changed, "method": method, **counts}
