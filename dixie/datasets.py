"""Collections (datasets): health from import logs, retry, graph rebuild, export, delete, scope.

A collection groups documents: a records release, a book shelf, research sources. Each document is
in at most one collection; tags cut across. This module holds the operations the Library tab, the
/collection commands, the CLI and the agent tools share.
"""
from __future__ import annotations

import csv
import json
import shutil
from collections import Counter
from collections.abc import Awaitable, Callable
from dataclasses import dataclass, field
from datetime import datetime
from pathlib import Path

from .models import Collection

Progress = Callable[[str], Awaitable[None]] | None


def fmt_bytes(n: int) -> str:
    for unit in ("B", "KB", "MB", "GB", "TB"):
        if n < 1024 or unit == "TB":
            return f"{n:.0f} {unit}" if unit == "B" else f"{n:.1f} {unit}"
        n /= 1024
    return f"{n} B"


def fmt_duration(seconds: float) -> str:
    s = int(seconds)
    return f"{s // 3600}h{s % 3600 // 60:02d}m" if s >= 3600 else f"{s // 60}m{s % 60:02d}s"


@dataclass
class Health:
    failed: list[dict] = field(default_factory=list)       # last attempt failed
    unsupported: list[dict] = field(default_factory=list)
    runs: int = 0
    last_run: str | None = None


def import_health(workspace: Path, slug: str) -> Health:
    """Latest outcome per file across this collection's import logs."""
    latest: dict[str, dict] = {}
    logs = sorted((workspace / "imports").glob(f"{slug}-*.jsonl"))
    for log in logs:
        for line in log.read_text().splitlines():
            try:
                row = json.loads(line)
            except json.JSONDecodeError:
                continue
            latest[row["path"]] = row
    h = Health(runs=len(logs), last_run=logs[-1].stem.rsplit("-", 2)[-2] if logs else None)
    for row in latest.values():
        if row["status"] == "failed":
            h.failed.append(row)
        elif row["status"] == "unsupported":
            h.unsupported.append(row)
    return h


def storage_dir(workspace: Path, c: Collection) -> Path:
    return workspace / "collections" / c.slug


def disk_usage(path: Path) -> int:
    return sum(f.stat().st_size for f in path.rglob("*") if f.is_file()) if path.exists() else 0


def describe(c: Collection, workspace: Path, scoped: bool = False) -> str:
    """A collection card in Markdown."""
    h = import_health(workspace, c.slug)
    kinds = ", ".join(f"{n} {k}" for k, n in sorted(c.kinds.items(), key=lambda kv: -kv[1])) or "empty"
    store = storage_dir(workspace, c)
    lines = [f"### {c.name}  ·  {c.kind}" + ("  ·  in use" if scoped else ""),
             c.description or "", "",
             f"- **{c.documents}** documents ({kinds}), **{c.pages}** pages"
             + (f", **{fmt_duration(c.media_seconds)}** of video/audio" if c.media_seconds else ""),
             f"- {fmt_bytes(c.bytes)} imported" + (f"; {fmt_bytes(disk_usage(store))} kept in `{store}`"
                                                    if store.exists() else ""),
             f"- {c.annotations} highlights and notes, {c.entities} graph entities with evidence here"]
    if c.source_url:
        lines.append(f"- source: {c.source_url}")
    if c.settings:
        lines.append("- import defaults: " + ", ".join(f"{k}={v}" for k, v in c.settings.items()))
    if h.runs:
        lines.append(f"- {h.runs} import run(s); {len(h.failed)} file(s) failed, {len(h.unsupported)} unsupported")
        for row in h.failed[:8]:
            lines.append(f"  - ✗ `{Path(row['path']).name}`: {row.get('message', '')[:120]}")
        if h.unsupported:
            exts = Counter(Path(r["path"]).suffix.lower() or "(none)" for r in h.unsupported)
            lines.append("  - unsupported: " + ", ".join(f"{e} {n}" for e, n in exts.most_common()))
    return "\n".join(ln for ln in lines if ln is not None)


async def retry_failed(repo, rag, workspace: Path, c: Collection, progress: Progress = None) -> list:
    """Re-run the import for files whose last attempt failed."""
    from .importer import ImportOptions, import_drop
    h = import_health(workspace, c.slug)
    paths = [Path(r["path"]) for r in h.failed if Path(r["path"]).exists()]
    results = []
    for p in paths:
        results += await import_drop(repo, rag, p, workspace, ImportOptions(collection=c.name, folder_tags=False),
                                     progress)
    if progress and not paths:
        await progress("nothing to retry: no failed files that still exist")
    return results


async def rebuild_graph(repo, rag, workspace: Path, c: Collection, scope: str | None = None,
                        progress: Progress = None, max_pages: int = 40, concurrency: int = 4,
                        redo: bool = False, model: str = "small", parallel_pages: bool = False) -> str:
    """Extract entities and relations for the collection's documents, several at a time. Books default to
    their highlights and notes only (whole books are slow and costly); records to their pages (up to
    max_pages each). Documents whose extraction already finished are skipped unless redo.
    parallel_pages: concurrency counts model calls across all documents, so a long book's pages run in
    parallel too (otherwise it counts documents, each read piece by piece)."""
    import asyncio

    from .importer import extract_graph, mark_graphed, operator_ctx
    from .tools import execute
    scope = scope or ("marks" if c.kind == "books" else "pages")
    docs = await repo.list_documents(collection_id=c.id, limit=100000, order="title")
    todo = [d for d in docs if redo or not (d.meta.get("graph") or {}).get("at")]
    ctx = operator_ctx(repo, rag, workspace)
    sem = asyncio.Semaphore(max(1, concurrency) if not parallel_pages else 10_000)
    calls = asyncio.Semaphore(max(1, concurrency)) if parallel_pages else None
    counts = {"done": 0, "skipped": len(docs) - len(todo), "no_marks": 0, "failed": 0}

    async def one(d):
        async with sem:
            try:
                if scope == "marks":
                    if not await repo.list_annotations(d.id, limit=1):
                        counts["no_marks"] += 1
                        return
                    ok, out, _ = await execute(ctx, "graph_extract", {"document_id": d.id, "scope": "marks"})
                    pages = 0
                else:
                    pages = min(d.page_count or len(await repo.get_pages(d.id)), max_pages)
                    out = await extract_graph(repo, rag, workspace, d.id, pages, model, max_pages, calls=calls,
                                              progress=progress, label=f"doc {d.id} {d.title[:30]}")
                await mark_graphed(repo, d.id, scope, pages)
                counts["done"] += 1
                if progress:
                    await progress(f"[{counts['done']}/{len(todo)}] doc {d.id} {d.title[:50]}: {out[:120]}")
            except Exception as exc:
                counts["failed"] += 1
                if progress:
                    await progress(f"doc {d.id}: failed {type(exc).__name__}: {str(exc)[:120]}")
    await asyncio.gather(*(one(d) for d in todo))
    return (f"graph from {scope} of {counts['done']} document(s) in {c.name}"
            + (f"; {counts['skipped']} already done" if counts["skipped"] else "")
            + (f"; {counts['no_marks']} without highlights" if counts["no_marks"] else "")
            + (f"; {counts['failed']} failed" if counts["failed"] else ""))


async def export_collection(repo, workspace: Path, c: Collection) -> Path:
    """catalog.csv, marks.md (highlights and notes with citations) and graph.json for the collection."""
    out = workspace / "exports" / f"{c.slug}-{datetime.now():%Y%m%d-%H%M}"
    out.mkdir(parents=True, exist_ok=True)
    docs = await repo.list_documents(collection_id=c.id, limit=100000, order="author" if c.kind == "books" else "title")
    with open(out / "catalog.csv", "w", newline="") as f:
        w = csv.writer(f)
        w.writerow(["id", "kind", "title", "author", "published", "pages", "marks", "tags", "url", "file", "sha256",
                    "isbn", "publisher"])
        for d in docs:
            book = d.meta.get("book") or {}
            w.writerow([d.id, d.kind, d.title, d.author or "", d.published or "", d.page_count, d.annotation_count,
                        " ".join(d.tags), d.url or "", d.meta.get("original_path", ""), d.meta.get("sha256", ""),
                        book.get("isbn", ""), book.get("publisher", "")])
    lines = [f"# {c.name}: highlights and notes", ""]
    for d in docs:
        marks = await repo.list_annotations(d.id)
        if not marks:
            continue
        lines += [f"## {d.citation}", ""]
        for a in sorted(marks, key=lambda a: (a.page_idx, a.start_offset or 0)):
            where = f"p. {a.page_label}" if (a.page_label or "").isdigit() else (a.page_label or f"#{a.page_idx + 1}")
            lines.append(f"> {a.quote}\n\n— {where}" + (f" · **{a.kind}**: {a.note}" if a.note else f" · {a.kind}")
                         + (f" · {' '.join('#' + t for t in a.tags)}" if a.tags else "") + "\n")
    (out / "marks.md").write_text("\n".join(lines))
    ids = [d.id for d in docs]
    async with repo.db.acquire() as conn:
        ents = await conn.fetch(
            "SELECT DISTINCT en.id, en.name, en.type, en.aliases, en.description FROM entities en "
            "JOIN evidence e ON e.entity_id=en.id WHERE e.document_id = ANY($1::int[]) "
            "UNION SELECT DISTINCT en.id, en.name, en.type, en.aliases, en.description FROM entities en "
            "JOIN relations r ON en.id IN (r.src_id, r.dst_id) JOIN evidence e ON e.relation_id=r.id "
            "WHERE e.document_id = ANY($1::int[])", ids)
        rels = await conn.fetch(
            "SELECT r.id, r.src_id, r.rel, r.dst_id, r.date_from, r.date_to, "
            "json_agg(json_build_object('document_id', e.document_id, 'page_idx', e.page_idx, 'quote', e.quote)) AS evidence "
            "FROM relations r JOIN evidence e ON e.relation_id=r.id WHERE e.document_id = ANY($1::int[]) "
            "GROUP BY r.id", ids)
    graph = {"collection": c.name, "entities": [dict(e) | {"aliases": list(e["aliases"] or [])} for e in ents],
             "relations": [dict(r) | {"evidence": json.loads(r["evidence"]) if isinstance(r["evidence"], str)
                                      else r["evidence"]} for r in rels]}
    (out / "graph.json").write_text(json.dumps(graph, indent=1, default=str))
    (out / "README.md").write_text(
        f"# {c.name}\n\n{c.description}\n\nExported {datetime.now():%Y-%m-%d %H:%M}: {len(docs)} documents, "
        f"{sum(d.annotation_count for d in docs)} highlights, {len(graph['entities'])} entities, "
        f"{len(graph['relations'])} relations.\n\nFiles: catalog.csv, marks.md, graph.json\n")
    return out


async def delete(repo, workspace: Path, c: Collection, with_documents: bool, remove_files: bool = False) -> str:
    n = await repo.delete_collection(c.id, with_documents)
    msg = f"deleted collection {c.name}" + (f" and {n} document(s)" if with_documents else
                                           "; its documents are kept, without a collection")
    store = storage_dir(workspace, c)
    if remove_files and store.exists():
        shutil.rmtree(store)
        msg += f"; removed {store}"
    return msg


async def resolve_many(repo, names: list[str]) -> tuple[list[Collection], list[str]]:
    found, missing = [], []
    for n in names:
        c = await repo.get_collection(n)
        (found.append(c) if c else missing.append(n))
    return found, missing
