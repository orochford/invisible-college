"""Web UI: highlights and notes made in the reader (/doc/<id>), stored in `annotations`.

GET  /doc/<id>/annotations               every highlight and note on the document, page order; each says where
                                         it sits on its page now (`at`: [start, end] in the page text, or null
                                         when the quote can no longer be found there)
POST /doc/<id>/annotations               {page, quote, start?, end?, note?, colour?, tags?}: a highlight (no note)
                                         or a note; the quote is checked against the page text (offsets first,
                                         then the quote's first occurrence); quote "" = a note on the whole page
POST /doc/<id>/annotations/<aid>         {note?, colour?, tags?}: change a note, its colour or its tags
POST /doc/<id>/annotations/<aid>/delete  delete it

The rows are the ones the TUI reader and the agent tools (annotate, list_annotations, search_annotations) use:
kind `highlight` or `note`, created_by `you`, quote and offsets into the page text, `#tags` written in the note
become tags. The colour is kept as a tag `hl-<colour>` (yellow, the default, has none). Each write embeds
"quote\\nnote" for search_annotations; when the embedding service is down the annotation is saved without a
vector and the response says so (`embedded: false`).

Writes need the token, a JSON body and an Origin (or Referer) of this server, like the chat's POSTs.
"""
from __future__ import annotations

import re

COLOURS = ("yellow", "green", "blue", "pink")
MAX_QUOTE = 4000
MAX_NOTE = 20000


def split_note(value: str) -> tuple[str, list[str]]:
    """'interesting claim #grusch #testimony' -> ('interesting claim', ['grusch', 'testimony']) (as the TUI)."""
    tags = re.findall(r"(?<!\S)#([\w-]+)", value)
    keep = re.sub(r"(?<!\S)#[\w-]+", "", value)
    keep = "\n".join(re.sub(r"[ \t]{2,}", " ", line).strip() for line in keep.split("\n"))
    return keep.strip(), tags


def colour_of(tags: list[str]) -> str:
    for t in tags:
        if t.startswith("hl-") and t[3:] in COLOURS:
            return t[3:]
    return "yellow"


def with_colour(tags: list[str], colour: str) -> list[str]:
    out = [t for t in tags if not (t.startswith("hl-") and t[3:] in COLOURS)]
    return out + ([f"hl-{colour}"] if colour in COLOURS and colour != "yellow" else [])


def place(text: str, quote: str, start: int | None, end: int | None) -> tuple[int, int] | None:
    """Where a quote sits in a page's text: the stored offsets if they still hold, else its first occurrence
    (exact, then ignoring case and runs of whitespace)."""
    if not quote:
        return None
    if start is not None and end is not None and 0 <= start < end <= len(text) and text[start:end] == quote:
        return start, end
    from .tools import locate_quote
    hit = locate_quote([(0, "", text)], quote, 0)
    return (hit[1], hit[2]) if hit else None


def _json(a, at=None) -> dict:
    return {"id": a.id, "page": a.page_idx, "label": a.page_label, "quote": a.quote, "note": a.note, "kind": a.kind,
            "tags": [t for t in a.tags if not (t.startswith("hl-") and t[3:] in COLOURS)],
            "colour": colour_of(a.tags), "by": a.created_by, "at": list(at) if at else None,
            "created": a.created_at.isoformat() if a.created_at else None,
            "updated": a.updated_at.isoformat() if a.updated_at else None}


async def list_for_document(repo, doc_id: int) -> list[dict]:
    rows = await repo.list_annotations(doc_id, limit=5000)
    idxs = sorted({a.page_idx for a in rows})
    texts: dict[int, str] = {}
    if idxs:
        async with repo.db.acquire() as c:
            for r in await c.fetch("SELECT idx, text FROM doc_pages WHERE document_id=$1 AND idx = ANY($2::int[])",
                                   doc_id, idxs):
                texts[r["idx"]] = r["text"] or ""
    return [_json(a, place(texts.get(a.page_idx, ""), a.quote, a.start_offset, a.end_offset)) for a in rows]


async def _embed(quote: str, note: str) -> list[float] | None:
    try:
        from . import llm
        from .config import settings
        [vec] = await llm.embed(settings.dixie_embedding_model, [f"{quote}\n{note}"[:8000]])
        return vec
    except Exception:
        return None


EMBED_WARNING = ("saved without a search embedding (the embedding service did not answer): "
                 "list_annotations shows it, search_annotations will not find it until the note is saved again")


def routes(env) -> list:
    from starlette.responses import JSONResponse
    from starlette.routing import Route

    from .web_chat import same_origin

    def bad(msg: str, code: int = 400):
        return JSONResponse({"error": msg}, status_code=code, headers=env.headers)

    async def body(request) -> dict | None:
        if not same_origin(request) or not request.headers.get("content-type", "").startswith("application/json"):
            return None
        try:
            data = await request.json()
        except ValueError:
            return None
        return data if isinstance(data, dict) else None

    def note_tags(data: dict) -> tuple[str, list[str]]:
        note, tags = split_note(str(data.get("note") or "")[:MAX_NOTE])
        extra = data.get("tags")
        if isinstance(extra, list):
            tags += [str(t) for t in extra if str(t).strip()][:30]
        return note, tags

    async def listing(request):
        if not env.authorized(request):
            return env.denied()
        if request.method == "POST":
            return await create(request)
        return JSONResponse(await list_for_document(await env.repo(), request.path_params["doc_id"]),
                            headers=env.headers)

    async def create(request):
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        doc_id = request.path_params["doc_id"]
        try:
            idx = int(data.get("page"))
        except (TypeError, ValueError):
            return bad("page needed")
        repo = await env.repo()
        async with repo.db.acquire() as c:
            text = await c.fetchval("SELECT text FROM doc_pages WHERE document_id=$1 AND idx=$2", doc_id, idx)
        if text is None:
            return bad("no such page", 404)
        quote = str(data.get("quote") or "")[:MAX_QUOTE]
        note, tags = note_tags(data)
        colour = str(data.get("colour") or "yellow")
        if colour not in COLOURS:
            return bad(f"colour is one of {', '.join(COLOURS)}")
        start = end = None
        if quote.strip():
            def num(k):
                try:
                    return int(data[k])
                except (KeyError, TypeError, ValueError):
                    return None
            at = place(text, quote, num("start"), num("end"))
            if at is None:
                return bad("the selected text was not found on this page", 409)
            start, end = at
            quote = text[start:end]
        elif not note:
            return bad("select a passage, or write a note")
        else:
            quote = ""
        vec = await _embed(quote, note)
        aid = await repo.add_annotation(doc_id, idx, quote, note, "note" if note else "highlight",
                                        with_colour(tags, colour), "you", start, end, vec)
        a = await repo.get_annotation(aid)
        out = {"annotation": _json(a, (start, end) if quote else None), "embedded": vec is not None}
        if vec is None:
            out["warning"] = EMBED_WARNING
        return JSONResponse(out, headers=env.headers)

    async def own(request):
        repo = await env.repo()
        a = await repo.get_annotation(request.path_params["aid"])
        return repo, (a if a and a.document_id == request.path_params["doc_id"] else None)

    async def update(request):
        if not env.authorized(request):
            return env.denied()
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        repo, a = await own(request)
        if a is None:
            return bad("no such annotation on this document", 404)
        tags = list(a.tags)
        note, kind, vec = None, None, None
        if "note" in data or "tags" in data:
            note, new_tags = note_tags({"note": data.get("note", a.note), "tags": data.get("tags")})
            if not note and not a.quote:
                return bad("a page note needs some text; delete it instead")
            keep_ask = [t for t in tags if t == "ask"]
            tags = keep_ask + new_tags + [t for t in tags if t.startswith("hl-")]
            kind = "question" if a.kind == "question" else ("note" if note else "highlight")
            vec = await _embed(a.quote, note)
        if "colour" in data:
            if data["colour"] not in COLOURS:
                return bad(f"colour is one of {', '.join(COLOURS)}")
            tags = with_colour(tags, data["colour"])
        a = await repo.update_annotation(a.id, note, kind, add_tags=tags, remove_tags=[t for t in a.tags if t not in tags],
                                         embedding=vec)
        out = {"annotation": _json(a, place(await _page_text(repo, a), a.quote, a.start_offset, a.end_offset)),
               "embedded": vec is not None if note is not None else None}
        if note is not None and vec is None:
            out["warning"] = EMBED_WARNING
        return JSONResponse(out, headers=env.headers)

    async def _page_text(repo, a) -> str:
        async with repo.db.acquire() as c:
            return await c.fetchval("SELECT text FROM doc_pages WHERE document_id=$1 AND idx=$2",
                                    a.document_id, a.page_idx) or ""

    async def delete(request):
        if not env.authorized(request):
            return env.denied()
        if await body(request) is None:
            return bad("needs the token, JSON and this page's origin", 403)
        repo, a = await own(request)
        if a is None:
            return bad("no such annotation on this document", 404)
        await repo.delete_annotation(a.id)
        return JSONResponse({"deleted": a.id}, headers=env.headers)

    return [Route("/doc/{doc_id:int}/annotations", listing, methods=["GET", "POST"]),
            Route("/doc/{doc_id:int}/annotations/{aid:int}", update, methods=["POST"]),
            Route("/doc/{doc_id:int}/annotations/{aid:int}/delete", delete, methods=["POST"])]

