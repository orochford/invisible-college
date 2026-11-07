"""Bulk import of a document drop (a folder of PDFs, scans, images, video, audio, Office files, text).

For each file: hash it and skip it if that content is already in the library, read it with the right
reader (OCR, vision, transcription), store pages and chunks with provenance, then optionally extract
entities and relations into the graph. Resumable: run it again and finished files are skipped.
Every run writes a JSON-lines log to <workspace>/imports/.

Used by `dixie import` (headless, for big drops over SSH), `/import` in chat and the Library tab.
"""
from __future__ import annotations

import json
import re
import time
from collections import Counter
from collections.abc import Awaitable, Callable
from dataclasses import dataclass, field
from datetime import datetime
from pathlib import Path

from .media import AUDIO, IMAGE, LEGACY_OFFICE, MEDIA, VIDEO, MediaOptions, read_any, sha256_file
from .repo import normalize_tags
from .sources import UPLOADABLE

SUPPORTED = UPLOADABLE | MEDIA | {".pdf", ".epub"} | {
    ".py", ".js", ".ts", ".tsx", ".yaml", ".yml", ".toml", ".sql", ".sh", ".go", ".rs", ".java", ".c", ".h", ".cpp"}
SKIP_DIRS = {".git", "__pycache__", "node_modules"}

Progress = Callable[[str], Awaitable[None]] | None


@dataclass
class ImportOptions:
    tags: list[str] = field(default_factory=list)
    collection: str | None = None        # e.g. "UAP release 2026"; created if it does not exist
    collection_kind: str | None = None   # records | books | research | web | mixed (for a new collection)
    source_url: str | None = None        # where the collection came from
    folder_tags: bool = True             # subfolders of the import root become tags
    graph: bool | None = None            # extract entities/relations; None = the collection's default (off)
    copy: bool | None = None             # copy files into <workspace>/collections/<slug>/; None = collection default
    graph_pages: int = 40                # at most this many pages per document go to the graph
    graph_model: str = "small"
    media: MediaOptions = field(default_factory=MediaOptions)
    created_by: str = "import"
    reverse: bool = False                # work from the end of the file list (a second worker on one folder)


@dataclass
class FileResult:
    path: str
    status: str                  # imported | duplicate | failed | unsupported
    doc_id: int | None = None
    title: str = ""
    kind: str = ""
    pages: int = 0
    chunks: int = 0
    seconds: float = 0.0
    message: str = ""
    graph: str = ""


def kind_of(path: Path) -> str:
    s = path.suffix.lower()
    return ("video" if s in VIDEO else "audio" if s in AUDIO else "image" if s in IMAGE else
            "office" if s in {".docx", ".xlsx", ".pptx"} else "pdf" if s == ".pdf" else "text")


def collect_files(root: Path) -> tuple[list[Path], list[Path]]:
    """(supported files, unsupported files) under root, sorted, hidden files and keyframe folders skipped."""
    if root.is_file():
        return ([root], []) if root.suffix.lower() in SUPPORTED else ([], [root])
    ok, bad = [], []
    for f in sorted(root.rglob("*")):
        rel = f.relative_to(root).parts
        if not f.is_file() or any(p.startswith(".") or p in SKIP_DIRS for p in rel):
            continue
        (ok if f.suffix.lower() in SUPPORTED else bad).append(f)
    return ok, bad


def plan_summary(files: list[Path], unsupported: list[Path]) -> str:
    kinds = Counter(kind_of(f) for f in files)
    size = sum(f.stat().st_size for f in files)
    legacy = [f for f in unsupported if f.suffix.lower() in LEGACY_OFFICE]
    line = (f"{len(files)} file(s), {size / 1e6:.1f} MB: " + ", ".join(f"{n} {k}" for k, n in kinds.most_common()))
    if unsupported:
        exts = Counter(f.suffix.lower() or "(none)" for f in unsupported)
        line += f"; {len(unsupported)} unsupported (" + ", ".join(f"{e} {n}" for e, n in exts.most_common(8)) + ")"
    if legacy:
        line += f"; {len(legacy)} old-format .doc/.xls/.ppt need saving as .docx/.xlsx/.pptx"
    return line


def operator_ctx(repo, rag, workspace: Path, name: str = "import"):
    from .models import Agent
    from .tools import GRAPH, GRAPH_ADMIN, VERIFY, ToolContext

    async def approve(*_a, **_k) -> bool:
        return True
    return ToolContext(repo=repo, rag=rag, workspace=workspace, agent=Agent(id=0, name=name, model=None,
                       system_prompt="", tools=GRAPH + GRAPH_ADMIN + VERIFY + ["web_search"]), default_model=None, approve=approve, kind="import")


def _all_skipped(out: str) -> bool:
    """graph_extract's summary says every unit of the piece failed ("… (pages, 3 unit(s)) … Skipped: a; b; c")."""
    m = re.search(r"\((?:pages|marks), (\d+) unit\(s\)\)", out)
    if not m or "Skipped:" not in out:
        return False
    return len(out.split("Skipped:", 1)[1].split("; ")) >= int(m.group(1))


async def extract_graph(repo, rag, workspace: Path, doc_id: int, pages: int, model: str, max_pages: int,
                        calls=None, progress=None, label: str = "") -> str:
    """Graph extraction over a document's pages in 5-page pieces. With a shared semaphore (calls) the pieces
    run in parallel, bounded across all documents; without one they run one after another."""
    import asyncio
    from .tools import execute
    ctx = operator_ctx(repo, rag, workspace)
    totals = Counter()
    starts = list(range(1, min(pages, max_pages) + 1, 5))
    done = 0

    async def piece(start: int) -> None:
        nonlocal done
        if calls is not None:
            async with calls:
                ok, out, _ = await execute(ctx, "graph_extract", {"document_id": doc_id, "scope": "pages",
                                                                  "start": start, "count": min(5, max_pages - start + 1),
                                                                  "model": model})
        else:
            ok, out, _ = await execute(ctx, "graph_extract", {"document_id": doc_id, "scope": "pages", "start": start,
                                                              "count": min(5, max_pages - start + 1), "model": model})
        for lab, key in (("new entities", "ent"), ("new relations", "rel"), ("with a located quote", "q")):
            m = re.search(rf"(\d+) [^,.]*{lab}", out) if ok else None
            totals[key] += int(m.group(1)) if m else 0
        if not ok or _all_skipped(out):
            totals["failed"] += 1
        done += 1
        if progress and len(starts) > 40 and done % 40 == 0:
            await progress(f"  {label or f'doc {doc_id}'}: {done}/{len(starts)} pieces, {totals['ent']} entities")

    if calls is None:
        for st in starts:
            await piece(st)
    else:
        await asyncio.gather(*(piece(st) for st in starts))
    if starts and totals["failed"] > len(starts) / 2:
        raise RuntimeError(f"{totals['failed']} of {len(starts)} pieces failed (model errors); not marked as done, "
                           "so the next run tries again")
    return (f"{totals['ent']} entities, {totals['rel']} relations, {totals['q']} quoted"
            + (f", {totals['failed']} piece(s) failed" if totals["failed"] else ""))


async def claim(repo, sha: str) -> bool:
    """Take a short-lived claim on a file's content hash so two imports running at once never read the
    same file twice. A claim held by a process that has died on this machine is taken over at once; other
    claims expire after six hours."""
    import os
    import socket
    host, pid = socket.gethostname(), os.getpid()
    async with repo.db.acquire() as c:
        await c.execute("CREATE TABLE IF NOT EXISTS import_claims (sha256 TEXT PRIMARY KEY, "
                        "claimed_at TIMESTAMPTZ NOT NULL DEFAULT now())")
        await c.execute("ALTER TABLE import_claims ADD COLUMN IF NOT EXISTS host TEXT, "
                        "ADD COLUMN IF NOT EXISTS pid INTEGER")
        await c.execute("DELETE FROM import_claims WHERE claimed_at < now() - interval '6 hours'")
        held = await c.fetchrow("SELECT host, pid FROM import_claims WHERE sha256=$1", sha)
        if held and held["host"] == host and held["pid"] and not _alive(held["pid"]):
            await c.execute("DELETE FROM import_claims WHERE sha256=$1 AND pid=$2", sha, held["pid"])
        r = await c.fetchval("INSERT INTO import_claims(sha256, host, pid) VALUES($1,$2,$3) ON CONFLICT DO NOTHING "
                             "RETURNING sha256", sha, host, pid)
    return r is not None


def _alive(pid: int) -> bool:
    import os
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    return True


async def release(repo, sha: str) -> None:
    async with repo.db.acquire() as c:
        await c.execute("DELETE FROM import_claims WHERE sha256=$1", sha)


async def mark_graphed(repo, doc_id: int, scope: str, pages: int) -> None:
    """Record that a document's graph extraction finished, so later runs can skip it."""
    await repo.update_document_fields(doc_id, meta_merge={"graph": {"scope": scope, "pages": pages,
                                                                    "at": datetime.now().isoformat(timespec="seconds")}})


async def import_drop(repo, rag, root: str | Path, workspace: Path, opts: ImportOptions | None = None,
                      progress: Progress = None, stop: Callable[[], bool] | None = None) -> list[FileResult]:
    """Import every supported file under root. Returns one FileResult per file seen."""
    opts = opts or ImportOptions()
    root = Path(root).expanduser().resolve()
    if not root.exists():
        raise FileNotFoundError(str(root))
    files, unsupported = collect_files(root)
    if opts.reverse:
        files.reverse()
    base_tags = normalize_tags(opts.tags)
    coll = None
    if opts.collection:
        coll = await repo.ensure_collection(opts.collection, opts.collection_kind, source_url=opts.source_url)
    defaults = coll.settings if coll else {}
    graph = defaults.get("graph", False) if opts.graph is None else opts.graph
    copy = defaults.get("copy", False) if opts.copy is None else opts.copy
    media_over = {k: defaults[k] for k in ("ocr", "vision", "transcribe", "max_frames") if k in defaults}
    if not (opts.media.ocr != "local" or not opts.media.vision or not opts.media.transcribe or opts.media.max_frames != 24):
        opts.media = MediaOptions(**{**opts.media.__dict__, **media_over})   # flags left at defaults: collection wins
    store = workspace / "collections" / coll.slug if (coll and copy) else None
    log_dir = workspace / "imports"
    log_dir.mkdir(parents=True, exist_ok=True)
    stamp = datetime.now().strftime("%Y%m%d-%H%M%S")
    log_path = log_dir / f"{coll.slug if coll else 'import'}-{stamp}.jsonl"
    results: list[FileResult] = [FileResult(str(f), "unsupported", message=f"{f.suffix or 'no extension'} not supported")
                                 for f in unsupported]

    async def say(msg: str) -> None:
        if progress:
            await progress(msg)

    await say(f"import {root}: {plan_summary(files, unsupported)}; log {log_path}")
    with open(log_path, "a") as log:
        for r in results:
            log.write(json.dumps(r.__dict__) + "\n")
        for n, f in enumerate(files, 1):
            if stop and stop():
                await say("import stopped; run it again to continue (finished files are skipped)")
                break
            started = time.monotonic()
            res = FileResult(str(f), "failed", kind=kind_of(f))
            sha = None
            try:
                sha = sha256_file(f)
                dup = await repo.find_document_by_hash(sha)
                if not dup and not await claim(repo, sha):
                    res.status, res.message = "duplicate", "another import is reading this file now"
                    results.append(res)
                    log.write(json.dumps(res.__dict__) + "\n")
                    continue
                if dup:
                    res.status, res.doc_id, res.title, res.message = "duplicate", dup[0], dup[1], "already imported"
                    if coll and dup[2] is None:
                        await repo.set_document_collection([dup[0]], coll.id)
                        res.message = f"already imported; moved into {coll.name}"
                    elif coll and dup[2] != coll.id:
                        other = await repo.get_collection(dup[2])
                        res.message = f"already imported, in collection {other.name if other else dup[2]}"
                    results.append(res)
                    log.write(json.dumps(res.__dict__) + "\n")
                    continue
                await say(f"[{n}/{len(files)}] {f.name}")
                rel_parts = f.relative_to(root).parts[:-1] if root.is_dir() else ()
                tags = normalize_tags(base_tags + ([p for p in rel_parts] if opts.folder_tags else []))
                media = MediaOptions(**{**opts.media.__dict__, "frames_dir": workspace / "media" / sha[:16],
                                        "repo": opts.media.repo or repo})
                path = f
                if store is not None and store not in f.parents:
                    import shutil
                    path = store / (f.relative_to(root) if root.is_dir() else f.name)
                    path.parent.mkdir(parents=True, exist_ok=True)
                    if not path.exists():
                        shutil.copy2(f, path)
                src = await read_any(path, media, progress)
                src.meta.update(sha256=sha, original_path=str(path), file_name=f.name, size=f.stat().st_size,
                                imported_at=datetime.now().isoformat(timespec="seconds"),
                                **({"copied_from": str(f)} if path != f else {}))
                if opts.source_url and not src.url:
                    src.meta.setdefault("release", opts.source_url)
                is_book = coll is not None and coll.kind == "books" and src.kind in ("pdf", "epub")
                if is_book and (src.meta.get("book") or {}).get("copyright_year"):
                    src.published = src.meta["book"]["copyright_year"]     # file dates are scan dates
                doc_id, chunks = await rag.ingest_source(src, f"file:{sha}", tags, opts.created_by,
                                                         coll.id if coll else None)
                if doc_id is None:
                    res.status, res.message = "failed", "no text could be extracted"
                else:
                    res.status, res.doc_id, res.title, res.chunks = "imported", doc_id, src.title, chunks
                    res.pages = len(src.pages)
                    extra = []
                    if src.meta.get("ocr_pages"):
                        extra.append(f"OCR {len(src.meta['ocr_pages'])} page(s)")
                    if src.meta.get("described_pages"):
                        extra.append(f"{len(src.meta['described_pages'])} image page(s) described")
                    if src.meta.get("speech_segments"):
                        extra.append(f"{src.meta['speech_segments']} speech segment(s)")
                    if src.meta.get("frames"):
                        extra.append(f"{len(src.meta['frames'])} keyframe(s)")
                    if is_book and defaults.get("enrich", True):
                        try:
                            from .books import enrich_document
                            found = await repo.get_document(doc_id)
                            extra.append("catalogue: " + (await enrich_document(repo, found[0])).split(": ", 1)[-1][:160])
                        except Exception as exc:
                            extra.append(f"catalogue lookup failed ({type(exc).__name__})")
                    res.message = ", ".join(extra)
                    if graph and not is_book:
                        await say(f"[{n}/{len(files)}] {f.name}: graph extraction")
                        res.graph = await extract_graph(repo, rag, workspace, doc_id, res.pages, opts.graph_model,
                                                        opts.graph_pages)
                        await mark_graphed(repo, doc_id, "pages", min(res.pages, opts.graph_pages))
            except Exception as exc:
                res.status, res.message = "failed", f"{type(exc).__name__}: {exc}"[:400]
            finally:
                if sha and res.message != "another import is reading this file now":
                    await release(repo, sha)
            res.seconds = round(time.monotonic() - started, 1)
            results.append(res)
            log.write(json.dumps(res.__dict__) + "\n")
            log.flush()
            await say(f"[{n}/{len(files)}] {f.name}: {res.status}"
                      + (f" as doc {res.doc_id}, {res.pages} page(s)" if res.status == "imported" else "")
                      + (f"; {res.message}" if res.message else "") + (f"; graph {res.graph}" if res.graph else ""))
    await say(summary(results))
    return results


def summary(results: list[FileResult]) -> str:
    c = Counter(r.status for r in results)
    secs = sum(r.seconds for r in results)
    out = (f"done: {c['imported']} imported, {c['duplicate']} already there, {c['failed']} failed, "
           f"{c['unsupported']} unsupported, {secs / 60:.1f} min")
    fails = [r for r in results if r.status == "failed"][:10]
    if fails:
        out += "\nfailed:\n" + "\n".join(f"- {Path(r.path).name}: {r.message}" for r in fails)
    return out
