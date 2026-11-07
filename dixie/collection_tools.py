"""Agent tools for collections (datasets) and book catalogue lookups."""
from __future__ import annotations

from .tools import ToolContext, ToolError, tool, truncate


async def _coll(ctx: ToolContext, name: str):
    c = await ctx.repo.get_collection(name)
    if not c:
        names = ", ".join(x.name for x in await ctx.repo.list_collections()) or "none yet"
        raise ToolError(f"no collection '{name}' (collections: {names})")
    return c


@tool("list_collections", "List the library's collections (datasets: records releases, book shelves, research "
      "sources) with document, page and highlight counts, and which ones searches are currently limited to.", {})
async def list_collections(ctx: ToolContext) -> str:
    cols = await ctx.repo.list_collections()
    scope = set(getattr(ctx.rag, "scope", []) or [])
    if not cols:
        return "No collections yet. Imports with a collection name create one."
    return "\n".join(f"- {c.name} [{c.kind}]{' (in use)' if c.id in scope else ''}: {c.documents} docs, {c.pages} pages, "
                     f"{c.annotations} highlights" + (f"; {c.description}" if c.description else "") for c in cols)


@tool("collection_info", "One collection in detail: contents by type, size, video hours, highlights, graph "
      "entities, source, import defaults, failed and unsupported files, and its documents.",
      {"name": {"type": "string"}, "documents": {"type": "integer", "description": "How many documents to list (default 30)"}},
      ["name"], summary_keys=("name",))
async def collection_info(ctx: ToolContext, name: str, documents: int = 30) -> str:
    from .datasets import describe
    c = await _coll(ctx, name)
    docs = await ctx.repo.list_documents(collection_id=c.id, limit=max(1, min(documents, 300)),
                                         order="author" if c.kind == "books" else "recent")
    return truncate(describe(c, ctx.workspace) + "\n\nDocuments:\n" + "\n".join(
        f"{d.id}: [{d.kind}] {d.citation} · {d.page_count} pages · {d.annotation_count} marks"
        + (f" · #{' #'.join(d.tags)}" if d.tags else "") for d in docs))


@tool("move_to_collection", "Move documents into a collection (created if new) or out of any collection "
      "(collection ''). A document is in one collection at a time; tags are unchanged.",
      {"document_ids": {"type": "array", "items": {"type": "integer"}},
       "collection": {"type": "string", "description": "Collection name, or '' for none"},
       "kind": {"type": "string", "enum": ["records", "books", "research", "web", "mixed"],
                "description": "Kind, if the collection is new"}},
      ["document_ids", "collection"], summary_keys=("document_ids", "collection"))
async def move_to_collection(ctx: ToolContext, document_ids: list[int], collection: str, kind: str = "") -> str:
    if collection.strip():
        c = await ctx.repo.ensure_collection(collection.strip(), kind or None)
        n = await ctx.repo.set_document_collection(document_ids, c.id)
        return f"moved {n} document(s) into {c.name}"
    n = await ctx.repo.set_document_collection(document_ids, None)
    return f"removed {n} document(s) from their collection"


@tool("book_lookup", "Look a book up in Open Library by ISBN or title/author and, for a library document, fill its "
      "missing catalogue fields (author, year, publisher, ISBN, subjects). Existing values are kept unless "
      "overwrite is set; differences are reported.",
      {"document_id": {"type": "integer", "description": "Library document to enrich (optional)"},
       "isbn": {"type": "string"}, "title": {"type": "string"}, "author": {"type": "string"},
       "overwrite": {"type": "boolean"}},
      [], summary_keys=("document_id", "isbn", "title"))
async def book_lookup(ctx: ToolContext, document_id: int | None = None, isbn: str = "", title: str = "",
                      author: str = "", overwrite: bool = False) -> str:
    from .books import enrich_document, openlibrary_lookup
    if document_id:
        found = await ctx.repo.get_document(document_id)
        if not found:
            raise ToolError(f"no document {document_id}")
        cand = None
        if isbn or title:
            cands = await openlibrary_lookup(isbn or None, title or None, author or None)
            cand = cands[0] if cands else None
            if not cand:
                return "no Open Library match"
        return await enrich_document(ctx.repo, found[0], overwrite=overwrite, candidate=cand)
    if not (isbn or title):
        raise ToolError("give a document_id, an isbn, or a title")
    cands = await openlibrary_lookup(isbn or None, title or None, author or None, limit=5)
    return "\n".join(f"- {c['title']} · {c.get('author') or '?'} · {c.get('year') or '?'} · {c.get('publisher') or '?'}"
                     f" · ISBN {c.get('isbn') or '-'} · https://openlibrary.org{c.get('key')}" for c in cands) or "no match"
