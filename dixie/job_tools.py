"""Agent tools for the long jobs: bulk import, fetching a release page, deep research reports."""
from __future__ import annotations

from types import SimpleNamespace

from .tools import ToolContext, ToolError, resolve_in_workspace, tool, truncate


async def _noop(_msg: str) -> None:
    return None


@tool("import_folder", "Bulk import a folder (or file) from the workspace into the library: PDFs with OCR for scanned "
      "pages, images (text + description), video and audio (transcript + keyframe descriptions), Word/Excel/PowerPoint, "
      "text. Skips files already imported. Optionally extracts entities and relations into the graph.",
      {"path": {"type": "string", "description": "Folder or file inside the workspace"},
       "collection": {"type": "string", "description": "Name for this drop, becomes a tag"},
       "graph": {"type": "boolean", "description": "Also extract into the graph (slower, uses the small model)"}},
      ["path"], approval=True, summary_keys=("path", "collection", "graph"))
async def import_folder(ctx: ToolContext, path: str, collection: str = "", graph: bool = False) -> str:
    from .cli import job_import
    from .importer import summary
    target = resolve_in_workspace(ctx, path)
    a = SimpleNamespace(path=str(target), tag=[], collection=collection or None, kind=None, copy=None,
                        source_url=None, no_folder_tags=False, graph=graph or None,
                        graph_pages=40, ocr="local", no_vision=False, no_transcribe=False, max_frames=24)
    results = await job_import(ctx.repo, ctx.rag, ctx.workspace, a, _noop)
    imported = [r for r in results if r.status == "imported"]
    lines = [summary(results)] + [f"- doc {r.doc_id} {r.kind}: {r.title} ({r.pages} page(s)"
                                  + (f"; {r.message}" if r.message else "") + ")" for r in imported[:60]]
    return truncate("\n".join(lines))


@tool("fetch_files", "Download every importable file (PDF, video, images, Office, text) that a web page links to, "
      "e.g. a government records release, into the workspace; optionally import them right away.",
      {"url": {"type": "string"},
       "collection": {"type": "string", "description": "Name for this release; folder and tag"},
       "import_after": {"type": "boolean", "description": "Import the downloaded files (default true)"},
       "graph": {"type": "boolean", "description": "Extract into the graph when importing"},
       "follow": {"type": "string", "description": "Regex for same-site listing pages to follow (pagination)"},
       "dry_run": {"type": "boolean", "description": "Only list the file links"}},
      ["url"], approval=True, summary_keys=("url", "collection"))
async def fetch_files(ctx: ToolContext, url: str, collection: str = "", import_after: bool = True,
                      graph: bool = False, follow: str = "", dry_run: bool = False) -> str:
    from .cli import job_fetch
    from .importer import summary
    if not url.startswith(("http://", "https://")):
        raise ToolError("give an http(s) URL")
    a = SimpleNamespace(url=url, into=None, collection=collection or None, max_mb=2048, follow=follow or None,
                        match=None, keep_zips=False,
                        max_pages=20, dry_run=dry_run, import_after=import_after and not dry_run, path=None, tag=[],
                        kind=None, copy=None, no_folder_tags=False, graph=graph or None, graph_pages=40, ocr="local", no_vision=False,
                        no_transcribe=False, max_frames=24)
    res = await job_fetch(ctx.repo, ctx.rag, ctx.workspace, a, _noop)
    if dry_run:
        return truncate(f"{len(res['links'])} file link(s):\n" + "\n".join(res["links"]))
    out = (f"downloaded {len(res['downloaded'])}, skipped {len(res['skipped'])}, failed {len(res['failed'])} "
           f"of {len(res['links'])} link(s)")
    if not res["links"]:
        out += ("\nThe page links to no files Dixie can import. If the URL is meant to be a document itself "
                "(an HTML article), use ingest_url instead.")
    for link, why in res["skipped"][:15]:
        out += f"\nskipped {link}: {why}"
    for link, why in res["failed"][:15]:
        out += f"\nfailed {link}: {why}"
    if res.get("imported"):
        out += "\n" + summary(res["imported"])
    return truncate(out)


@tool("deep_research", "Run a full research pipeline on a topic and return the cited report: plans questions, "
      "gathers library and web sources (imported into the library), extracts verbatim quotes, writes a report "
      "with [FACT]/[INFERRED]/[HYPOTHESIS] markers, checks citations, and builds the graph. Takes minutes.",
      {"topic": {"type": "string"},
       "depth": {"type": "string", "enum": ["quick", "standard", "deep"], "description": "Default standard"},
       "library_only": {"type": "boolean", "description": "Use only the library, no web"},
       "tags": {"type": "array", "items": {"type": "string"}, "description": "Limit library sources to these tags"},
       "collections": {"type": "array", "items": {"type": "string"},
                       "description": "Limit library sources to these collections (names)"}},
      ["topic"], approval=True, summary_keys=("topic", "depth"))
async def deep_research(ctx: ToolContext, topic: str, depth: str = "standard", library_only: bool = False,
                        tags: list[str] | None = None, collections: list[str] | None = None) -> str:
    from .cli import job_research
    a = SimpleNamespace(topic=topic, depth=depth, tag=tags or [], library_only=library_only, no_graph=False,
                        collection=collections or [])
    res = await job_research(ctx.repo, ctx.rag, ctx.workspace, a, _noop)
    return truncate(f"Report saved to {res.path} (library doc {res.doc_id}, sources tagged #{res.tag}).\n\n{res.report}")
