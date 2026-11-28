"""Headless commands for long jobs (run them in tmux or with nohup over SSH):

  dixie import <folder|file> [--collection NAME] [--tag T ...] [--graph] [--ocr local|hosted|off]
  dixie fetch <release page URL> [--into DIR] [--follow REGEX] [--max-mb N] [--dry-run] [--import ...]
  dixie research "<topic>" [--depth quick|standard|deep] [--library-only] [--tag T ...] [--no-graph]
  dixie sightings -c NAME [--concurrency N] [--redo]      extract the sightings table
  dixie sightings [-c NAME] --export FILE.csv | --stats decade|country|sensor|outcome|…
  dixie graph-clean [--apply] [--no-review]               delete junk entities, merge duplicates
  dixie graph-audit [--limit N] [--type person]           find bad merges (clashing names, catch-alls)
  dixie graph-communities [--rebuild] [--types …]         communities and brokers in the graph
  dixie graph-audit --fix IDS|top · --apply-plan FILE     sort their names with a model, then split
  dixie timeline "Hynek" [--with "Vallee,Project Blue Book"]  dated roles, cases, publications; warnings
  dixie dossier e:123 | s:456 | entity:789 | "Socorro 1964"   a cited case dossier on one incident
  dixie claims [--threads] [--claim TEXT|ID] [--list …]   claim lineage: earliest source, citations, cycles
  dixie retellings [--event N] [--top N]               same wording / citations between documents per incident
  dixie backup [--list] [--restore FILE --yes]          graph backups (nightly via cron; keeps 14)
  dixie geocode [-c NAME] [--redo]                        place names -> coordinates (OpenStreetMap, cached)
  dixie skycheck [-c NAME] [--redo] [--only fireball,balloon,weather]   sky, launches, fireballs, balloons, weather
  dixie events [--show N] [--cross]                       group sightings into events · list the best-corroborated
  dixie catalog bluebook|geipan|nuforc [FILE] [--dry-run] import a case catalogue (Blue Book, GEIPAN CSV, NUFORC)
  dixie refcounts [--list]                                official yearly report totals (AARO, ODNI, Canada…)
  dixie geipan FILE.csv [--apply]                         import GEIPAN's case file (preview without --apply)
  dixie atlas [--out FILE.html]                           the sightings map and timeline page
  dixie web [--lan] [--port N]                            serve the analysis web UI until Ctrl-C
  dixie process -c NAME                                   graph, sightings, places, sky checks, events for new docs
  dixie export [--out DIR] [--chat] [--no-dump] [--no-sqlite]   the library as a dump, CSVs and one SQLite file
  dixie watch list | check [NAME…] [--due] [--baseline] | add NAME URL -c COLL [--match RE] [--every H] |
              enable|disable|remove NAME                  feeds: source pages checked for new files
  dixie news list | refresh [ID…] [--due] | add URL [--folder F] [--every MIN] [--auto COLL] | remove ID |
             items [--unread] [--search Q] | save ITEM [-c COLL] | import-opml FILE | export-opml FILE |
             schedule on|off | score [--redo] | score links | watch [add TERM | remove ID] |
             sightings [ITEM…] [--backfill] [--limit N] [--redo] | sightings on|off
                                                          RSS/Atom reader (the News tab)

Each uses the same database and workspace as the app for the chosen --profile.
"""
from __future__ import annotations

import argparse
import asyncio
import sys
from pathlib import Path

COMMANDS = ("import", "fetch", "research", "books", "graph", "sightings", "graph-clean", "geocode", "skycheck",
            "events", "geipan", "atlas", "web", "watch", "export", "process", "graph-audit", "news", "backup", "catalog", "refcounts", "graph-communities", "dossier", "claims", "families", "flaps", "disputes", "timeline", "retellings", "resemblance")


async def _env(profile_name: str | None):
    from . import usage
    from .config import settings
    from .db import Database
    from .profile import ensure_database, load_profile
    from .rag import RAG
    from .repo import Repo
    profile = load_profile(profile_name)
    if profile.database:
        await ensure_database(profile)
    db = Database(profile.dsn if profile.database else None)
    await db.connect()
    repo = Repo(db)
    await repo.seed_defaults(profile.agents or None, profile.aliases or None, profile.name,
                             profile.default_agent)
    await usage.attach(repo)          # record model calls, with costs from the aliases' prices
    workspace = profile.workspace_path if profile.workspace else settings.workspace_path
    return db, repo, RAG(repo, workspace), workspace


async def _say(msg: str) -> None:
    print(msg, flush=True)


def _add_import_flags(p: argparse.ArgumentParser) -> None:
    p.add_argument("--collection", "-c", help="collection to import into, created if new, e.g. 'UAP release 2026'")
    p.add_argument("--kind", choices=["records", "books", "research", "web", "mixed"],
                   help="kind for a new collection (default records)")
    p.add_argument("--copy", action="store_true", default=None,
                   help="keep a copy under <workspace>/collections/<name>/ (default: the collection's setting)")
    p.add_argument("--tag", "-t", action="append", default=[], help="extra tag (repeatable)")
    p.add_argument("--graph", action="store_true", default=None,
                   help="extract entities and relations into the graph (default: the collection's setting)")
    p.add_argument("--graph-pages", type=int, default=40, help="max pages per document sent to the graph (default 40)")
    p.add_argument("--ocr", choices=["local", "hosted", "off"], default="local",
                   help="scanned pages: local CPU OCR (default), hosted vision model, or off")
    p.add_argument("--no-vision", action="store_true", help="do not describe images and video frames")
    p.add_argument("--no-transcribe", action="store_true", help="do not transcribe speech")
    p.add_argument("--max-frames", type=int, default=24, help="keyframes described per video (default 24)")
    p.add_argument("--no-folder-tags", action="store_true", help="do not turn subfolder names into tags")
    p.add_argument("--reverse", action="store_true",
                   help="work from the end of the file list (run a second import on the same folder)")


async def job_import(repo, rag, ws: Path, a, progress=_say, stop=None):
    from .importer import ImportOptions, import_drop
    from .media import MediaOptions
    src = Path(a.path).expanduser()
    if src.suffix.lower() == ".zip" and src.is_file():          # unpack, then import the folder
        import asyncio as _aio

        from .fetcher import safe_unzip
        from .research import slugify
        dest = ws / "collections" / (slugify(a.collection, 60) if a.collection else "imports") / src.stem
        files = await _aio.to_thread(safe_unzip, src, dest)
        await progress(f"unpacked {len(files)} file(s) from {src.name} into {dest}")
        a.path = str(dest)
    opts = ImportOptions(tags=a.tag, collection=a.collection, collection_kind=getattr(a, "kind", None),
                         source_url=getattr(a, "source_url", None), copy=getattr(a, "copy", None),
                         folder_tags=not a.no_folder_tags, graph=a.graph, graph_pages=a.graph_pages,
                         reverse=getattr(a, "reverse", False), created_by=getattr(a, "created_by", None) or "import",
                         media=MediaOptions(ocr=a.ocr, vision=not a.no_vision, transcribe=not a.no_transcribe,
                                            max_frames=a.max_frames, repo=repo))
    return await import_drop(repo, rag, a.path, ws, opts, progress=progress, stop=stop)


async def job_fetch(repo, rag, ws: Path, a, progress=_say, stop=None):
    from .fetcher import fetch_listing
    from .research import slugify
    into = (Path(a.into).expanduser() if a.into else
            ws / "collections" / slugify(a.collection, 60) if a.collection else ws / "downloads" / "release")
    res = await fetch_listing(a.url, into, max_mb=a.max_mb, follow=a.follow, max_pages=a.max_pages,
                              progress=progress, dry_run=a.dry_run, match=getattr(a, "match", None),
                              keep_zips=getattr(a, "keep_zips", False))
    if not a.dry_run:
        await progress(f"downloaded {len(res['downloaded'])}, skipped {len(res['skipped'])}, "
                       f"failed {len(res['failed'])} into {into}")
        for link, why in res["failed"][:20]:
            await progress(f"failed {link}: {why}")
        if a.import_after:
            a.path = str(into)
            a.source_url = a.url
            res["imported"] = await job_import(repo, rag, ws, a, progress, stop)
    return res


async def job_research(repo, rag, ws: Path, a, progress=_say):
    from .models import TaskStatus
    from .research import ResearchOptions, run_research
    task = await repo.create_task(f"Research: {a.topic}"[:120], f"depth {a.depth}", None, TaskStatus.IN_PROGRESS)
    coll_ids = []
    for name in getattr(a, "collection", None) or []:
        c = await repo.get_collection(name)
        if not c:
            raise ValueError(f"no collection '{name}'")
        coll_ids.append(c.id)
    opts = ResearchOptions(depth=a.depth, library_tags=a.tag, use_web=not a.library_only, graph=not a.no_graph,
                           library_collections=coll_ids)
    try:
        res = await run_research(repo, rag, ws, a.topic, opts, progress=progress, task_id=task.id)
    except Exception as exc:
        task.result = f"failed: {type(exc).__name__}: {exc}"
        await repo.update_task(task)
        raise
    task.result = (f"Report: {res.path}\nLibrary doc {res.doc_id}, {len([s for s in res.sources if s.notes])} "
                   f"sources, tag #{res.tag}\n{res.verification}")
    task.status = TaskStatus.REVIEW
    await repo.update_task(task)
    return res


async def job_books(repo, rag, ws: Path, a, progress=_say, stop=None):
    from .webbooks import import_html_books
    res = await import_html_books(repo, rag, ws, a.target, a.collection, a.section, a.max_books, a.delay,
                                  a.max_pages, a.tag, progress, stop)
    await progress(f"books: {len(res['imported'])} imported, {len(res['skipped'])} already there, "
                   f"{len(res['errors'])} error(s)" + (" (stopped: the site refused)" if res["blocked"] else ""))
    for e in res["errors"][:10]:
        await progress(f"  {e}")
    return res


async def job_graph(repo, rag, ws: Path, a, progress=_say, stop=None):
    from .datasets import rebuild_graph
    c = await repo.get_collection(a.collection)
    if not c:
        raise ValueError(f"no collection '{a.collection}'")
    out = await rebuild_graph(repo, rag, ws, c, a.scope, progress, a.max_pages, a.concurrency, a.redo,
                              model=a.model or "small", parallel_pages=a.parallel_pages)
    await progress(out)
    return out


async def _headless(job, a) -> int:
    db, repo, rag, ws = await _env(a.profile)
    try:
        res = await job(repo, rag, ws, a)
    except Exception as exc:
        print(f"failed: {type(exc).__name__}: {exc}", file=sys.stderr)
        return 1
    finally:
        await db.close()
    if job is job_research:
        print(f"\n{res.path}")
    elif job is job_fetch and a.dry_run:
        print("\n".join(res["links"]))
    return 0


async def job_sightings(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import sightings as sg
    filters = {"collection": a.collection} if a.collection else {}
    if a.export:
        n = await sg.export_csv(repo.db, Path(a.export).expanduser(), filters)
        await progress(f"exported {n} sighting(s) to {a.export}")
        return n
    if a.stats:
        total, groups = await sg.sighting_stats(repo.db, a.stats, filters, 60)
        await progress(f"{total} sighting(s) by {a.stats}:")
        for k, n in groups:
            await progress(f"  {k:<40} {n:>5}")
        return total
    if a.reprocess:
        return await _reprocess(repo, a, filters, progress)
    if not a.collection:
        raise ValueError("--collection is required to extract (bare `sightings` in chat shows a summary)")
    c = await repo.get_collection(a.collection)
    if not c:
        raise ValueError(f"no collection '{a.collection}'")
    res = await sg.extract_sightings(repo, c, a.model or "small", a.concurrency, a.redo, progress=progress, stop=stop,
                                     fallback=a.fallback)
    await progress(f"sightings: {res['rows']} row(s) from {res['done']} document(s), {res['skipped']} already done, "
                   f"{res['calls']} model call(s), {res['errors']} error(s)")
    return res


async def _reprocess(repo, a, filters: dict, progress):
    """--reprocess 12,40 · unlocated (rows whose quote wasn't found on their page) · unpaged (documents with such
    rows and no page recorded, re-extracted whole) · doc:123,456 (whole documents). Never loses a row: earlier
    rows the new pass doesn't find again are kept."""
    from . import sightings as sg
    model, fallback = a.model or sg.GLM_FAST, a.fallback or sg.GLM_SLOW
    spec = a.reprocess.strip().lower()
    whole_docs: set[int] = set()
    async with repo.db.acquire() as c:
        if spec == "unlocated":
            where, args = sg._where(filters)
            rows = await c.fetch(f"SELECT s.id, s.document_id, s.page_idx {sg.BASE} WHERE {where} "
                                 "AND NOT s.quote_located AND s.page_idx IS NOT NULL", *args)
        elif spec.startswith("doc:"):
            rows = []
            whole_docs = {int(x) for x in spec[4:].split(",") if x.strip()}
        elif spec == "unpaged":
            where, args = sg._where(filters)
            whole_docs = {r["document_id"] for r in await c.fetch(
                f"SELECT DISTINCT s.document_id {sg.BASE} WHERE {where} AND NOT s.quote_located "
                "AND s.page_idx IS NULL", *args)}
            rows = []
        else:
            ids = [int(x) for x in spec.replace(" ", "").split(",") if x]
            rows = await c.fetch("SELECT id, document_id, page_idx FROM sightings WHERE id = ANY($1::int[])", ids)
            missing = set(ids) - {r["id"] for r in rows}
            if missing:
                await progress(f"no sighting(s) {', '.join(map(str, sorted(missing)))}")
    if whole_docs:
        await progress(f"re-extracting {len(whole_docs)} whole document(s); earlier rows the new pass doesn't find "
                       "are kept")
        for doc_id in sorted(whole_docs):
            res = await sg.reprocess_document(repo, doc_id, model=model, fallback=fallback)
            await progress(f"doc {doc_id}: {res['rows_before']} → {res['rows_after']} sighting(s) "
                           f"({res['kept_earlier']} earlier kept)" + (f" · {len(res['errors'])} error(s)"
                                                                    if res["errors"] else ""))
        return {"documents": len(whole_docs)}
    by_doc: dict[int, set[int]] = {}
    for r in rows:
        if r["page_idx"] is not None:
            by_doc.setdefault(r["document_id"], set()).add(r["page_idx"])
    if not by_doc:
        await progress("nothing to reprocess")
        return {"documents": 0}
    await progress(f"reprocessing {sum(map(len, by_doc.values()))} page(s) in {len(by_doc)} document(s)"
                   + (" (re-reading pages first)" if a.reread else ""))
    totals = {"documents": 0, "before": 0, "after": 0, "errors": 0}
    for doc_id, idxs in sorted(by_doc.items()):
        try:
            res = await sg.reprocess_pages(repo, doc_id, idxs, reread=a.reread, model=model, fallback=fallback)
        except Exception as exc:
            await progress(f"doc {doc_id}: failed: {type(exc).__name__}: {exc}")
            totals["errors"] += 1
            continue
        totals["documents"] += 1
        totals["before"] += res["rows_before"]
        totals["after"] += res["rows_after"]
        totals["errors"] += len(res["errors"])
        reread = "; ".join(f"p.{p} " + (f"{r['old_chars']}→{r['new_chars']} chars" if "old_chars" in r else "kept")
                           for p, r in res["reread"].items())
        await progress(f"doc {doc_id} pages {res['pages'][0]}–{res['pages'][-1]}: {res['rows_before']} → "
                       f"{res['rows_after']} sighting(s) ({res['kept_earlier']} earlier kept that the new pass "
                       f"didn't find)" + (f" · re-read {reread}" if reread else "")
                       + (f" · {len(res['errors'])} error(s)" if res["errors"] else ""))
    await progress(f"reprocessed {totals['documents']} document(s): {totals['before']} → {totals['after']} "
                   f"sighting(s), {totals['errors']} error(s)")
    return totals


async def job_graph_clean(repo, rag, ws: Path, a, progress=_say, stop=None):
    from .graph_clean import clean_graph
    return await clean_graph(repo, ws, apply=a.apply, review=not a.no_review, model=a.model, progress=progress)


class ArgError(ValueError):
    pass


class _ChatParser(argparse.ArgumentParser):
    def error(self, message):
        raise ArgError(f"{message}\n\n{self.format_usage()}")

    def exit(self, status=0, message=None):
        raise ArgError(message or self.format_help())


def build_parser(cls=argparse.ArgumentParser) -> argparse.ArgumentParser:
    parser = cls(prog="dixie", description="Dixie Flatline headless jobs")
    parser.add_argument("--profile", "-p", help="profile (instance), e.g. esoteric")
    sub = parser.add_subparsers(dest="cmd", required=True, parser_class=cls)
    p = sub.add_parser("import", help="import a folder or file (PDF, scans, images, video, audio, Office, text)")
    p.add_argument("path")
    _add_import_flags(p)
    p.add_argument("--created-by", default="import", help="provenance recorded on the documents (default import; "
                                                          "the web upload queues 'web upload')")
    p = sub.add_parser("fetch", help="download the files a release page links to")
    p.add_argument("url")
    p.add_argument("--into", help="folder to download into (default <workspace>/downloads/<collection>)")
    p.add_argument("--follow", help="regex: also read same-site pages whose URL matches (pagination)")
    p.add_argument("--max-pages", type=int, default=20)
    p.add_argument("--max-mb", type=int, default=2048, help="skip files larger than this (default 2048)")
    p.add_argument("--match", help="regex: only download links whose URL matches")
    p.add_argument("--keep-zips", action="store_true", help="keep ZIP files after unpacking them")
    p.add_argument("--dry-run", action="store_true", help="only list the links")
    p.add_argument("--import", dest="import_after", action="store_true", help="import the folder afterwards")
    _add_import_flags(p)
    p = sub.add_parser("research", help="write a cited research report on a topic")
    p.add_argument("topic", nargs="+")
    p.add_argument("--depth", choices=["quick", "standard", "deep"], default="standard")
    p.add_argument("--library-only", action="store_true", help="no web: use only what is in the library")
    p.add_argument("--tag", "-t", action="append", default=[], help="limit library sources to this tag")
    p.add_argument("--collection", "-c", action="append", default=[],
                   help="limit library sources to this collection (repeatable)")
    p.add_argument("--no-graph", action="store_true")
    p = sub.add_parser("books", help="import HTML books (index page + chapter pages) from a folder or a site")
    p.add_argument("target", help="book index URL or folder; with --section, a page listing books")
    p.add_argument("--collection", "-c", help="collection (created as kind books if new)")
    p.add_argument("--section", action="store_true", help="target lists books (one folder each); import them all")
    p.add_argument("--max-books", type=int, default=500)
    p.add_argument("--max-pages", type=int, default=2000, help="stop after fetching this many pages (HTTP)")
    p.add_argument("--delay", type=float, default=1.5, help="seconds between requests (robots.txt may raise it)")
    p.add_argument("--tag", "-t", action="append", default=[])
    p = sub.add_parser("graph", help="extract a collection's entities and relations into the graph")
    p.add_argument("--collection", "-c", required=True)
    p.add_argument("--scope", choices=["pages", "marks"], help="default: marks for books, pages otherwise")
    p.add_argument("--max-pages", type=int, default=40, help="pages per document (default 40)")
    p.add_argument("--concurrency", type=int, default=4, help="documents at a time (default 4)")
    p.add_argument("--redo", action="store_true", help="also redo documents already extracted")
    p.add_argument("--model", help="model or alias for extraction (default small)")
    p.add_argument("--parallel-pages", action="store_true",
                   help="--concurrency counts model calls across all documents, so long books run in parallel")
    p = sub.add_parser("sightings", help="extract, export or count the sightings table")
    p.add_argument("--collection", "-c")
    p.add_argument("--concurrency", type=int, default=6, help="model calls at a time (default 6)")
    p.add_argument("--redo", action="store_true", help="also redo documents already done")
    p.add_argument("--model", help="default: small for extraction; GLM-5.3-Flash on baseten for --reprocess")
    p.add_argument("--fallback", help="model for single pages the main model keeps timing out on (default: none, "
                                      "retry the main model; e.g. vision for speed over fidelity)")
    p.add_argument("--export", metavar="FILE.csv", help="write the table (or one collection's rows) to CSV")
    p.add_argument("--reprocess", metavar="IDS|unlocated|unpaged|doc:N",
                   help="redo sightings: these row ids (12,40), every row whose quote wasn't found on its page "
                        "(unlocated, with -c to limit), or all of one document's pages (doc:123). Each row's page "
                        "and the pages either side are extracted again and their rows replaced.")
    p.add_argument("--reread", action="store_true",
                   help="with --reprocess: first re-read those pages from the source file with the vision model "
                        "(for garbled OCR); the old text is kept in the document's page history")
    p.add_argument("--stats", choices=["year", "decade", "country", "region", "shape", "color", "witness_kind",
                                       "sensor", "outcome", "explanation", "collection", "document"])
    p = sub.add_parser("graph-clean", help="delete junk entities and merge duplicates (dry run unless --apply)")
    p.add_argument("--apply", action="store_true", help="make the changes (a backup is saved first)")
    p.add_argument("--no-review", action="store_true", help="skip the model-checked fuzzy merges")
    p.add_argument("--model", default="small")
    p = sub.add_parser("graph-communities", help="find communities and the people or bodies that bridge them "
                                                 "(Louvain + sampled betweenness); --list shows the latest run")
    p.add_argument("--types", default="person,org,program", help="entity types in the analysis graph (default "
                                                                 "person,org,program; add event,document to include them)")
    p.add_argument("--rebuild", action="store_true", help="compute a new run (default when none exists)")
    p.add_argument("--no-names", action="store_true", help="skip naming communities with the model")
    p.add_argument("--model", default="small")
    p = sub.add_parser("graph-audit", help="find entities whose names can't all be the same thing (bad merges)")
    p.add_argument("--limit", type=int, default=30)
    p.add_argument("--type", help="only this entity type")
    p.add_argument("--fix", help="IDS (comma-separated) or 'top': ask the model how to sort their names and write a "
                                 "plan file (nothing changes yet)")
    p.add_argument("--apply-plan", help="carry out a plan file written by --fix (the graph is backed up first)")
    p.add_argument("--reassign", help="after --apply-plan: move links whose quotes name exactly one split-off entity "
                                      "(plan file; backed up first)")
    p.add_argument("--assign", metavar="IDS", help="ask the model who each link left on these entities is really "
                                                   "about; writes a decisions file, changes nothing")
    p.add_argument("--sample", type=int, help="--assign: read only this many links in all, spread over the "
                                              "entities (to check the answers before a full run)")
    p.add_argument("--match-names", metavar="FILES", help="comma-separated --assign decision files: match the "
                                                         "names no entity had to existing entities (and spot "
                                                         "duplicates); writes a plan, changes nothing")
    p.add_argument("--apply-match", metavar="FILE", help="carry out a --match-names plan: merge the confirmed "
                                                         "duplicates and move the links (backup first)")
    p.add_argument("--page-candidates", action="store_true", help="--assign: also offer the model the entities of "
                                                                 "the same type that each link's page cites")
    p.add_argument("--apply-assign", metavar="FILE", help="move the links a decisions file marks (backup first)")
    p.add_argument("--model", default="small", help="--fix: model that sorts the names (default small, GLM-5.3-Flash; "
                                                    "the full GLM-5.3 tends to think until it runs out of tokens here)")
    p = sub.add_parser("geocode", help="geocode sightings' places (OpenStreetMap Nominatim, 1 lookup a second)")
    p.add_argument("--collection", "-c")
    p.add_argument("--redo", action="store_true", help="geocode rows that already have coordinates again")
    p.add_argument("--recheck", action="store_true", help="first apply the current checks to earlier lookups and "
                                                           "redo the sightings that fail them")
    p = sub.add_parser("skycheck", help="what was in the sky for each dated, geocoded sighting")
    p.add_argument("--collection", "-c")
    p.add_argument("--redo", action="store_true")
    p.add_argument("--only", metavar="CHECKS", help="only the context checks, on reports already sky-checked: "
                                                    "fireball,balloon,weather (any of them)")
    p = sub.add_parser("events", help="group sightings that describe the same incident into events")
    p.add_argument("--show", type=int, metavar="N", help="list the N events reported in the most documents "
                                                         "(no rebuild)")
    p.add_argument("--cross", action="store_true", help="with --show: only events found in more than one collection")
    p.add_argument("--review", action="store_true", help="have a model check near-miss pairs (same date, close or "
                                                          "sharing a place name) and join confirmed ones")
    p.add_argument("--max-pairs", type=int, default=1500)
    p = sub.add_parser("catalog", help="import a case catalogue: bluebook (Project Blue Book index from the "
                                       "Internet Archive), geipan FILE.csv (downloaded from cnes-geipan.fr) or "
                                       "nuforc (NUFORC reports as cleaned for TidyTuesday 2023)")
    p.add_argument("source", choices=["bluebook", "geipan", "nuforc"])
    p.add_argument("file", nargs="?", help="geipan: the CSV; bluebook: a folder of saved listing pages (optional); "
                                          "nuforc: a folder holding ufo_sightings.csv and places.csv (optional)")
    p.add_argument("--dry-run", action="store_true", help="read and show what would be imported; change nothing")
    p.add_argument("--no-embed", action="store_true", help="bluebook, nuforc: skip search embeddings for the index pages")
    p.add_argument("--embed-missing", action="store_true", help="nuforc: index the month pages for search (all of "
                                                              "each page, in chunks); resumable")
    p.add_argument("--verdicts", action="store_true", help="bluebook: read each case's Air Force verdict from its "
                                                         "record card (ranged downloads + vision model); resumable")
    p.add_argument("--limit", type=int, help="--verdicts: at most this many cases this run")
    p.add_argument("--concurrency", type=int, default=3, help="--verdicts: cases at a time (default 3)")
    p.add_argument("--redo", action="store_true", help="--verdicts: read cases again even if cached")
    p.add_argument("--dates", action="store_true", help="bluebook: read the full date and time from cards already "
                                                      "cached by --verdicts (model calls only, no downloads)")
    p.add_argument("--in-order", action="store_true", help="--verdicts with --limit: the first N cases by date "
                                                          "instead of N spread over the years")
    p = sub.add_parser("refcounts", help="load official and survey report totals (reference points, not rows) "
                                         "from dixie/data/reference_counts.json")
    p.add_argument("--list", action="store_true", help="show what's loaded instead of loading")
    p = sub.add_parser("geipan", help="import GEIPAN's 'All cases' CSV (downloaded from cnes-geipan.fr)")
    p.add_argument("file")
    p.add_argument("--apply", action="store_true", help="import it (without: show how the file was read)")
    p.add_argument("--collection", "-c", default="GEIPAN")
    p = sub.add_parser("watch", help="feeds: source pages checked on demand or on a schedule for new files")
    p.add_argument("action", nargs="?", default="list", choices=["list", "check", "add", "remove", "enable", "disable"])
    p.add_argument("names", nargs="*", help="check: feed names (default all enabled) · add: NAME URL · "
                                            "remove/enable/disable: NAME")
    p.add_argument("--collection", "-c", help="add: the collection new files go into")
    p.add_argument("--match", help="add: regex, only links whose URL matches count")
    p.add_argument("--follow", help="add: regex, also read same-site pages whose URL matches (pagination)")
    p.add_argument("--every", type=float, default=24, help="add: hours between scheduled checks (default 24)")
    p.add_argument("--due", action="store_true", help="check: only feeds whose next check is due (for cron)")
    p.add_argument("--baseline", action="store_true",
                   help="check/add: record what the page links to now as already seen, without downloading")
    p.add_argument("--no-process", action="store_true", help="check: download and import only")
    p = sub.add_parser("news", help="RSS/Atom reader: subscribe, refresh, list and save news items")
    p.add_argument("action", nargs="?", default="list",
                   choices=["list", "refresh", "add", "remove", "items", "save", "import-opml", "export-opml",
                            "schedule", "score", "watch", "sightings"])
    p.add_argument("args", nargs="*", help="refresh: feed ids · add: URL · remove: feed id · save: item id · "
                                           "import-opml/export-opml: file")
    p.add_argument("--folder", default="", help="add: folder to file the feed under")
    p.add_argument("--every", type=int, default=60, help="add: minutes between scheduled checks (default 60)")
    p.add_argument("--auto", help="add: save every new item into this collection")
    p.add_argument("--due", action="store_true", help="refresh: only feeds that are due (for cron)")
    p.add_argument("--unread", action="store_true", help="items: unread only")
    p.add_argument("--feed", type=int, help="items: one feed's id")
    p.add_argument("--search", help="items: words in the title or text")
    p.add_argument("--limit", type=int, default=30)
    p.add_argument("--collection", "-c", help="save: collection to put the article in")
    p.add_argument("--redo", action="store_true", help="score: score and link every item again · sightings: "
                                                       "process the given items again (replaces their rows)")
    p.add_argument("--backfill", action="store_true", help="sightings: work through every relevant item, not just "
                                                           "a refresh's worth")
    p.add_argument("--relevant", type=int, help="items: only relevance at least this (0–3)")
    p = sub.add_parser("process", help="run graph, sightings, places, sky checks and events on a collection's "
                                       "documents that haven't had them (after an import)")
    p.add_argument("--collection", "-c", required=True)
    p = sub.add_parser("export", help="export the library: full dump, CSV per table, one SQLite file")
    p.add_argument("--out", help="folder (default <workspace>/exports/export-<time>)")
    p.add_argument("--chat", action="store_true", help="also chat history and model usage")
    p.add_argument("--no-dump", action="store_true", help="skip the pg_dump backup")
    p.add_argument("--no-sqlite", action="store_true", help="skip the SQLite file")
    p = sub.add_parser("timeline", help="timeline of a person, organisation or programme: roles, cases, "
                                        "publications, statements, with where each date came from, and warnings")
    p.add_argument("entity", help="entity id or name")
    p.add_argument("--with", dest="others", help="other entities to list too, comma-separated")
    p.add_argument("--limit", type=int, default=60, help="facts to list per entity (default 60)")
    p = sub.add_parser("dossier", help="build a case dossier on one incident: every report, verdicts, sky checks, "
                                       "people, disagreements; cited and checked")
    p.add_argument("incident", nargs="+", help="e:<id>, e:<id>,<id>, s:<sighting id>, entity:<id>, or words such "
                                               "as 'Socorro 1964'")
    p.add_argument("--model", default="small", help="model for the summary (default small)")
    p = sub.add_parser("flaps", help="find flaps: bursts of reports close in place and time, against each place's "
                                     "usual rate; shown at /flaps")
    p.add_argument("--rebuild", action="store_true", help="scan again and replace the stored flaps (otherwise list them)")
    p.add_argument("--eps-km", type=float, default=50.0, help="neighbourhood size in km (default 50)")
    p.add_argument("--eps-days", type=int, default=3, help="neighbourhood size in days (default 3)")
    p.add_argument("--no-names", action="store_true", help="don't ask the model to name the flaps")
    p.add_argument("--model", default="small", help="model that names the flaps (default small)")
    p = sub.add_parser("resemblance", help="rank unexplained reports by how much they resemble explained ones (a review "
                                           "list, not verdicts); shown at /resemblance")
    p.add_argument("--train", action="store_true", help="train, evaluate (grouped CV, leave-one-source-out), score "
                                                       "and store; the model is saved for --score")
    p.add_argument("--score", action="store_true", help="score reports added since, with the saved model")
    p = sub.add_parser("families", help="group reports by what they describe (report families); shown at /families")
    p.add_argument("--k", type=int, help="number of families (default: chosen by silhouette from 24–64)")
    p.add_argument("--sample", type=int, help="fit the centres on at most this many reports (all are assigned)")
    p.add_argument("--rebuild", action="store_true", help="replace the stored families (otherwise list them)")
    p.add_argument("--model", default="small", help="model that names the families (default small)")
    p.add_argument("--assign", action="store_true", help="place reports added since the last build into the "
                                                         "existing families (no refit)")
    p = sub.add_parser("backup", help="back up the graph to <workspace>/graph/backups (keeps the newest 14), "
                                      "list backups, or restore one")
    p.add_argument("--keep", type=int, default=14, help="how many scheduled backups to keep (default 14)")
    p.add_argument("--list", action="store_true", help="list the backups instead of taking one")
    p.add_argument("--restore", metavar="FILE", help="replace the graph with this backup (any graph backup file, "
                                                     "including the ones taken before a fix); needs --yes")
    p.add_argument("--yes", action="store_true", help="confirm --restore")
    p = sub.add_parser("claims", help="claim lineage: who said a claim, where, when and citing whom; --threads "
                                      "groups reworded claims (model-checked)")
    p.add_argument("--threads", action="store_true", help="(re)build the claim threads")
    p.add_argument("--claim", help="a thread id, claim entity id or words of the claim: show its lineage")
    p.add_argument("--list", choices=["sources", "disputed", "asserted", "oldest"], help="list threads by this")
    p.add_argument("--model", default="small")
    p = sub.add_parser("disputes", help="open disputes: claims asserted by some sources and contradicted by others, "
                                        "rival claims, and incidents whose verdicts disagree; shown at /disputes")
    p.add_argument("--rebuild", action="store_true", help="find the disputes again and rewrite the summaries")
    p.add_argument("--show", type=int, metavar="ID", help="show one dispute in full")
    p.add_argument("--q", help="words to look for (listing)")
    p.add_argument("--no-summaries", action="store_true", help="--rebuild: skip the model-written summaries")
    p.add_argument("--min-sources", type=int, default=2, help="--rebuild: summarise disputes with at least this many "
                                                              "sources (default 2)")
    p.add_argument("--model", default="small")
    p = sub.add_parser("retellings", help="find documents that tell an incident in the same words or cite each "
                                          "other, and count independent accounts per incident")
    p.add_argument("--rebuild", action="store_true", help="recompute every incident (default: also recompute)")
    p.add_argument("--event", type=int, action="append", help="only this incident (repeatable)")
    p.add_argument("--top", type=int, default=15, help="list this many incidents with the most repeated accounts")
    p.add_argument("--no-citations", action="store_true", help="shared wording only")
    p = sub.add_parser("web", help="serve the analysis web UI (atlas) until stopped")
    p.add_argument("--lan", action="store_true", help="listen on every interface, not just this machine")
    p.add_argument("--port", type=int)
    p.add_argument("--newtoken", action="store_true", help="replace the link's token")
    p = sub.add_parser("atlas", help="write the map and timeline page from the current sightings")
    p.add_argument("--out", help="default: <workspace>/exports/atlas.html")
    for sp in sub.choices.values():   # allow --profile after the subcommand too
        sp.add_argument("--profile", "-p", dest="profile", default=argparse.SUPPRESS)
    return parser


def _finish(a):
    if not hasattr(a, "profile"):
        a.profile = None
    if a.cmd == "research":
        a.topic = " ".join(a.topic)
    return a


def parse_chat(cmd: str, rest: str):
    """Parse '/import …', '/fetch …' or '/research …' with the same flags as the shell commands.
    #tags in the text become --tag values."""
    import shlex
    words = shlex.split(rest)
    tags = [w[1:] for w in words if w.startswith("#") and len(w) > 1]
    words = [w for w in words if not (w.startswith("#") and len(w) > 1)]
    for t in tags:
        words += ["--tag", t]
    return _finish(build_parser(_ChatParser).parse_args([cmd] + words))


async def job_graph_communities(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import graph_analysis as gx
    async with repo.db.acquire() as c:
        have = await gx.latest_run(c)
    if a.rebuild or not have:
        r = await gx.build(repo, [t.strip() for t in a.types.split(",") if t.strip()], a.model,
                           name=not a.no_names, progress=progress)
        await progress(f"run {r['run']}: {r['communities']:,} communities over {r['nodes']:,} entities "
                       f"({r['edges']:,} ties), modularity {r['modularity']:.3f}, stability {r['stability']:.2f}, "
                       f"{r['runtime_s']:.0f}s")
    async with repo.db.acquire() as c:
        o = await gx.overview(c, 15, 15)
    await progress("largest communities:")
    for cm in o["communities"]:
        await progress(f"  {cm['cid']:>4} {cm['size']:>5}  {gx.label(cm)[:70]}")
    await progress("top brokers:")
    for b in o["brokers"]:
        await progress(f"  {b['name'][:40]:<40} betweenness {b['betweenness']:.3f} · participation "
                       f"{b['participation']:.2f} · bridges " + "; ".join((x.get('to_name') or str(x['to_cid']))[:30]
                                                                         for x in b["bridges"]))
    return o["run"]["id"]


async def job_graph_audit(repo, rag, ws: Path, a, progress=_say, stop=None):
    import json
    from datetime import datetime
    from . import graph_audit as ga
    if getattr(a, "assign", None):
        from . import link_assign as la
        ids = [int(x) for x in a.assign.split(",") if x.strip()]
        per = -(-a.sample // len(ids)) if a.sample else None
        plans = []
        for i in ids:
            await progress(f"reading the links on entity {i}…")
            p = await la.plan_assign(repo, ws, i, a.model, sample=per, progress=progress,
                                     page_candidates=getattr(a, "page_candidates", False), exclude=ids)
            plans.append(p)
            await progress(la.describe(p, show=per or 0))
        out = ws / "graph" / f"assign-{datetime.now():%Y%m%d-%H%M%S}{'-sample' if a.sample else ''}.json"
        out.write_text(json.dumps(plans, ensure_ascii=False, indent=1, default=str))
        await progress(f"decisions written to {out}; nothing changed yet. To move the marked links: "
                       f"graph-audit --apply-assign {out}")
        return plans
    if getattr(a, "match_names", None):
        from . import name_match as nm
        files = [str(Path(f).expanduser()) for f in a.match_names.split(",") if f.strip()]
        plans = [p for f in files for p in json.loads(Path(f).read_text())]
        m = await nm.plan_matches(repo, plans, a.model, progress=progress)
        m["files"] = files
        out = ws / "graph" / f"match-{datetime.now():%Y%m%d-%H%M%S}.json"
        out.write_text(json.dumps(m, ensure_ascii=False, indent=1, default=str))
        await progress(nm.describe(m, plans))
        await progress(f"plan written to {out}; nothing changed yet. To apply: graph-audit --apply-match {out}")
        return m
    if getattr(a, "apply_match", None):
        from . import name_match as nm
        from .graph_clean import backup_graph
        m = json.loads(Path(a.apply_match).expanduser().read_text())
        plans = [p for f in m["files"] for p in json.loads(Path(f).read_text())]
        bk = ws / "graph" / f"backup-before-match-{datetime.now():%Y%m%d-%H%M%S}.json.gz"
        await progress(f"backup: {await backup_graph(repo.db, bk)} rows in {bk}")
        r = await nm.apply_matches(repo, plans, m, progress=progress)
        await progress(f"{r['merged']} duplicate(s) merged, {r['moved']} link(s) moved, {r['held']} held back")
        return r
    if getattr(a, "apply_assign", None):
        from . import link_assign as la
        from .graph_clean import backup_graph
        plans = json.loads(Path(a.apply_assign).expanduser().read_text())
        bk = ws / "graph" / f"backup-before-assign-{datetime.now():%Y%m%d-%H%M%S}.json.gz"
        await progress(f"backup: {await backup_graph(repo.db, bk)} rows in {bk}")
        return [await la.apply_assign(repo, p, progress) for p in plans]
    if a.reassign:
        from .graph_clean import backup_graph
        plans = json.loads(Path(a.reassign).expanduser().read_text())
        bk = ws / "graph" / f"backup-before-reassign-{datetime.now():%Y%m%d-%H%M%S}.json.gz"
        await progress(f"backup: {await backup_graph(repo.db, bk)} rows in {bk}")
        return [await ga.reassign_links(repo, p, progress) for p in plans]
    if a.apply_plan:
        from .graph_clean import backup_graph
        plans = json.loads(Path(a.apply_plan).expanduser().read_text())
        bk = ws / "graph" / f"backup-before-fix-{datetime.now():%Y%m%d-%H%M%S}.json.gz"
        await progress(f"backup: {await backup_graph(repo.db, bk)} rows in {bk}")
        out = [await ga.apply_plan(repo, p, progress) for p in plans]
        return out
    if a.fix:
        ids = ([f["id"] for f in await ga.audit(repo.db, a.limit, [a.type] if a.type else None)] if a.fix == "top"
               else [int(x) for x in a.fix.split(",") if x.strip()])
        plans = []
        for i in ids:
            await progress(f"sorting the names of entity {i}…")
            try:
                plan = await ga.plan_fix(repo, i, a.model)
            except Exception as exc:
                await progress(f"  {i}: {type(exc).__name__}: {exc}")
                continue
            plans.append(plan)
            await progress(ga.describe_plan(plan))
        out = ws / "graph" / f"fix-plan-{datetime.now():%Y%m%d-%H%M%S}.json"
        out.parent.mkdir(parents=True, exist_ok=True)
        out.write_text(json.dumps(plans, ensure_ascii=False, indent=1))
        await progress(f"plan for {len(plans)} entit(ies) written to {out}; nothing changed yet. Review it, edit it "
                       f"if needed, then: graph-audit --apply-plan {out}")
        return plans
    found = await ga.audit(repo.db, a.limit, [a.type] if a.type else None)
    await progress(f"{len(found)} suspect entities (worst first):")
    for f in found:
        await progress(f"  {f['id']:>6} {f['name'][:50]:<50} {f['type']:<8} {f['degree']:>4} links  "
                       f"{f['n_aliases']:>3} aliases")
        for p in f["problems"]:
            await progress(f"         {p['kind']}: {p['detail'][:150]}")
    return found


async def job_geocode(repo, rag, ws: Path, a, progress=_say, stop=None):
    from .geocode import geocode_sightings, recheck_cache
    if a.recheck:
        r = await recheck_cache(repo)
        await progress(f"recheck: {r['cache_dropped']} cached lookups dropped, {r['sightings_reset']} sightings to redo")
    return await geocode_sightings(repo, a.collection, a.redo, progress=progress, stop=stop)


async def job_skycheck(repo, rag, ws: Path, a, progress=_say, stop=None):
    from .skycheck import run_sky_checks
    from .skycontext import CHECKS, run_context
    only = tuple(x.strip() for x in (getattr(a, "only", None) or "").split(",") if x.strip())
    bad = [x for x in only if x not in CHECKS]
    if bad:
        await progress(f"unknown check(s): {', '.join(bad)}; choose from {', '.join(CHECKS)}")
        return None
    res = {}
    if not only:
        res = await run_sky_checks(repo, a.collection, a.redo, progress=progress, stop=stop)
        await progress(f"sky checks: {res['done']} done, {res['skipped']} skipped of {res['rows']} dated, geocoded "
                       f"sighting(s)")
    ctx = await run_context(repo, only or CHECKS, a.redo if only else False, a.collection, progress=progress, stop=stop)
    await progress(f"context checks (fireballs, weather balloons, weather): {ctx['done']} report(s); "
                   + "; ".join(f"{k}: " + ", ".join(f"{s} {n}" for s, n in v.items()) for k, v in ctx["counts"].items()))
    res["context"] = ctx
    return res


async def job_events(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import events as ev
    if a.review:
        res = await ev.review_near_misses(repo, max_pairs=a.max_pairs, progress=progress)
        await progress(f"near-miss review: {res.get('same', 0)} of {res.get('reviewed', 0)} pairs were the same "
                       f"incident" + (f"; {res['failed_batches']} batch(es) failed" if res.get("failed_batches") else ""))
        return res
    if not a.show:
        return await ev.build_events(repo, progress=progress)
    rows = await ev.query_events(repo.db, min_documents=2, cross_collection=a.cross, limit=a.show)
    await progress(f"{rows[0]['_total'] if rows else 0} event(s) reported in 2+ documents"
                   + (" across collections" if a.cross else ""))
    for e in rows:
        await progress(f"  event {e['id']:>5} · {e['date'] or '?':<10} · {(e['place'] or '')[:40]:<40} · "
                       f"{e['n_reports']} reports in {e['n_documents']} docs / {e['n_collections']} collections · "
                       f"{e['match_basis']}")
    return len(rows)


async def job_geipan(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import geipan
    path = Path(a.file).expanduser()
    if not path.is_file():
        raise ValueError(f"no file {path}")
    if not a.apply:
        await progress(geipan.preview(path))
        await progress("this was a preview; add --apply to import")
        return 0
    res = await geipan.import_geipan(repo, path, a.collection, progress=progress)
    await progress(f"GEIPAN: {res['new']} new and {res['updated']} updated case(s) in {res['collection']}")
    return res


async def job_atlas(repo, rag, ws: Path, a, progress=_say, stop=None):
    from .atlas import build_atlas
    out = Path(a.out).expanduser() if a.out else ws / "exports" / "atlas.html"
    res = await build_atlas(repo, out)
    await progress(f"atlas: {res['sightings']} sightings, {res['placed']} on the map · {res['path']} "
                   f"({res['bytes'] / 1e6:.1f} MB)")
    return res


async def job_watch(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import feeds
    await feeds.ensure_tables(repo)
    if a.action == "list":
        await progress(feeds.describe(await feeds.list_feeds(repo)))
        return 0
    if a.action == "add":
        if len(a.names) != 2 or not a.collection:
            raise ValueError("usage: watch add NAME URL -c COLLECTION [--match RE] [--every HOURS] [--baseline]")
        f = await feeds.add_feed(repo, a.names[0], a.names[1], a.collection, a.match, a.follow, a.every)
        await progress(f"feed {f['name']} → {f['collection']}, every {f['every_hours']:g} h")
        if a.baseline:
            await feeds.check(repo, rag, ws, [f["name"]], baseline=True, progress=progress)
        return 0
    if a.action in ("remove", "enable", "disable"):
        if len(a.names) != 1:
            raise ValueError(f"usage: watch {a.action} NAME")
        ok = (await feeds.remove_feed(repo, a.names[0]) if a.action == "remove"
              else await feeds.set_enabled(repo, a.names[0], a.action == "enable"))
        await progress(f"feed {a.names[0]} {a.action}d" if ok else f"no feed named {a.names[0]}")
        return 0
    res = await feeds.check(repo, rag, ws, a.names or None, only_due=a.due, baseline=a.baseline,
                            progress=progress)
    if not res:
        await progress("no feeds were due" if a.due else "nothing checked")
    return res


async def job_news(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import rss
    await rss.ensure_tables(repo)
    act, args = a.action, a.args

    def need(n: int, usage: str) -> None:
        if len(args) != n:
            raise ValueError(f"usage: news {usage}")
    if act == "list":
        await progress(rss.describe(await rss.list_feeds(repo)))
        return 0
    if act == "score":
        from . import news_intel
        if args[:1] == ["links"]:
            n = await news_intel.relink_all(repo)
            await progress(f"{n} entity link(s) rebuilt")
            return n
        res = await news_intel.backfill(repo, redo=a.redo, progress=progress)
        await progress(f"{res['scored']} item(s) scored, {res['linked']} entity link(s), "
                       f"{len(res['hits'])} new watchlist match(es)")
        return res
    if act == "sightings":
        from . import news_sightings as ns
        if args[:1] in (["on"], ["off"]):
            await repo.set_setting(ns.SETTING, args[0])
            await progress(f"sightings from news after each refresh: {args[0]}")
            return args[0]
        ids = [int(x) for x in args if x.isdigit()] or None
        res = await ns.run(repo, rag, ids, limit=0 if a.backfill else a.limit, redo=a.redo, progress=progress)
        await progress(f"news sightings: {res['classified']} item(s) classified, {res['processed']} processed, "
                       f"{res['rows']} sighting(s) extracted" + (f", {res['queued']} still queued" if res["queued"] else ""))
        if res["rows"]:
            await progress(ns.describe(res, 30))
        return res
    if act == "watch":
        from . import news_intel
        sub_ = args[0] if args else "list"
        if sub_ == "add" and len(args) >= 2:
            w = await news_intel.add_watch(repo, " ".join(args[1:]))
            await progress(f"watching '{w['term']}'" + (f" (entity {w['entity_id']})" if w.get("entity_id") else ""))
        elif sub_ == "remove" and len(args) == 2:
            ok = await news_intel.remove_watch(repo, args[1])
            await progress("removed" if ok else f"no watch {args[1]}")
        ws = await news_intel.list_watch(repo)
        await progress("\n".join(f"- [{w['id']}] {w['term']}" + (f" → {w['entity_name']}" if w.get("entity_name") else "")
                                  + f" · {w['hits']} match(es)" for w in ws) or
                       "watchlist empty: `news watch add <term>`")
        return 0
    if act == "schedule":
        if args and args[0] in ("on", "off"):
            await repo.set_setting("news_schedule", args[0])
        await progress(f"scheduled news refresh while the app runs: {await repo.get_setting('news_schedule', 'on')}")
        return 0
    if act == "add":
        need(1, "add URL [--folder F] [--every MIN] [--auto COLLECTION]")
        f = await rss.subscribe(repo, args[0], a.folder, every_minutes=a.every, auto_collection=a.auto)
        await progress(f"subscribed [{f['id']}] {f['title']} ({f['url']}): {f['new']} item(s)")
        return f["id"]
    if act == "remove":
        need(1, "remove FEED_ID")
        f = await rss.find_feed(repo, args[0])
        ok = bool(f) and await rss.unsubscribe(repo, f["id"])
        await progress(f"unsubscribed from {f['title']}" if ok else f"no feed {args[0]}")
        return 0
    if act == "refresh":
        ids = []
        for x in args:
            f = await rss.find_feed(repo, x)
            if not f:
                raise ValueError(f"no feed {x}")
            ids.append(f["id"])
        return await rss.refresh(repo, rag, ids or None, only_due=a.due, progress=progress)
    if act == "items":
        items = await rss.list_items(repo, feed_id=a.feed, unread_only=a.unread, query=a.search, limit=a.limit,
                                     min_relevance=a.relevant)
        await progress("\n".join(
            f"[{i['id']}] {(i['published'] or i['created_at']):%Y-%m-%d} "
            f"{'' if i.get('relevance') is None else str(i['relevance']) + ' '}{'' if i['read'] else '• '}{i['title']} "
            f"· {i['feed_title']}" + (f" · doc {i['document_id']}" if i["document_id"] else "") for i in items)
            or "no items")
        return len(items)
    if act == "save":
        need(1, "save ITEM_ID [-c COLLECTION]")
        doc_id = await rss.save_item(repo, rag, int(args[0]), a.collection)
        await progress(f"item {args[0]} saved as library doc {doc_id}")
        return doc_id
    if act == "import-opml":
        need(1, "import-opml FILE")
        res = await rss.import_opml(repo, Path(args[0]), progress)
        await progress(f"OPML: {res['subscribed']} of {res['total']} subscribed"
                       + "".join(f"\n- failed {u}: {e}" for u, e in res["failed"][:20]))
        return res
    need(1, "export-opml FILE")
    out = Path(args[0]).expanduser()
    if not out.is_absolute():
        out = ws / out
    out.write_text(await rss.export_opml(repo), encoding="utf-8")
    await progress(f"feeds written to {out}")
    return str(out)


async def job_process(repo, rag, ws: Path, a, progress=_say, stop=None):
    from .feeds import run_chain
    out = await run_chain(repo, rag, ws, a.collection, progress)
    await progress(f"processed {a.collection}: " + "; ".join(out))
    return out


async def job_export(repo, rag, ws: Path, a, progress=_say, stop=None):
    from .export import export_all
    res = await export_all(repo, repo.db.dsn, ws, Path(a.out).expanduser() if a.out else None, chat=a.chat,
                           dump=not a.no_dump, sqlite=not a.no_sqlite, progress=progress)
    await progress(f"export done: {res['path']}" + (f" · dump {res['dump']}" if res.get("dump") else "")
                   + (f" · SQLite {res['sqlite']}" if res.get("sqlite") else ""))
    return res


async def job_web(repo, rag, ws: Path, a, progress=_say, stop=None):
    import os
    from .profile import load_profile
    from .webui import DEFAULT_PORT, WebUI, web_token
    profile = load_profile(a.profile)
    server = WebUI(repo.db.dsn, await web_token(repo, a.newtoken), host="0.0.0.0" if a.lan else "127.0.0.1",
                   port=a.port or int(os.environ.get("DIXIE_WEB_PORT", DEFAULT_PORT)), title=profile.title.title(),
                   profile=profile)
    server.start()
    await progress(f"web UI on: {server.url()}\n(Ctrl-C to stop)")
    try:
        while server.running:
            await asyncio.sleep(1)
    except (KeyboardInterrupt, asyncio.CancelledError):
        pass
    finally:
        server.stop()
    return 0


async def job_dossier(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import dossier
    res = await dossier.build(repo, rag, ws, " ".join(a.incident), a.model, created_by="cli", progress=progress)
    if "choices" in res:
        await progress("several incidents match; run again with one of these:")
        for c in res["choices"]:
            await progress(f"  dossier {c['query']}   {c['label']}")
    elif "error" in res:
        await progress(res["error"])
    else:
        c = res["check"]
        await progress(f"{res['reports']} report(s) · summary check: {c.get('verified', 0)} verified, "
                       f"{c.get('partial', 0)} partly, {len(res['dropped'])} left out · library doc {res['doc_id']}\n"
                       f"{res['path']}\n{res['html']}")
    return res


async def job_flaps(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import flaps as fp
    if a.rebuild or not (await fp.latest(repo))[0]:
        r = await fp.build(repo, a.eps_km, a.eps_days, a.model, name=not a.no_names, progress=progress)
        await progress(f"{r['flaps']} flap(s) among {r['points']:,} dated, placed reports in {r['seconds']} s. "
                       f"See /flaps in the web UI.")
        return {k: v for k, v in r.items() if k != "top"}
    run, rows = await fp.latest(repo)
    await progress(f"run {run['id']} ({run['created_at']:%Y-%m-%d %H:%M}): {run['n_flaps']} flaps from "
                   f"{run['n_points']:,} reports. --rebuild to redo.")
    for f in rows[:40]:
        await progress(f"  {f['n_reports']:>5}  {f['start_date']}  {f['kind']:<13} {f['name'][:70]}")
    return rows


async def job_resemblance(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import resemblance as rs
    if a.train:
        r = await rs.build(repo, ws, progress)
        cv = r["metrics"]["grouped_cv"]["all"]
        await progress(f"run {r['run_id']}: trained on {r['n_train']:,} adjudicated report(s); grouped-CV accuracy "
                       f"{cv.get('accuracy')}, AUC explained/unexplained {cv.get('auc_explained_vs_unexplained')}; "
                       f"{r['n_scored']:,} report(s) scored, {r['n_mislabel']:,} possible mislabel(s); "
                       f"{r['seconds']:.0f} s. See /resemblance.")
        return r
    if a.score:
        r = await rs.rescore(repo, ws, progress)
        await progress(f"{r['rescored']:,} report(s) scored with the saved model")
        return r
    run = await rs.latest_run(repo)
    if not run:
        await progress("not built yet: resemblance --train")
        return None
    for c in await rs.family_counts(repo):
        await progress(f"  {c['n']:>6,} resemble {c['family']} ({c['strong']:,} with p ≥ 0.5)")
    return run


async def job_families(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import families as fm
    if getattr(a, "assign", False):
        r = await fm.assign_new(repo, progress)
        await progress(r.get("note") or f"{r['assigned']:,} report(s) placed; {r.get('outliers', 0):,} fit no family; "
                                         f"{r.get('resembles_explained', 0):,} resemble explained ones")
        return r
    if a.rebuild or not (await fm.families(repo))[0]:
        r = await fm.build(repo, a.k, a.sample, a.model, progress)
        await progress(f"{r['k']} families ({r['merged']} near-duplicates merged) grouped under {r['groups']} broad kinds of report, from "
                       f"{r['n_clustered']:,} of {r['n_rows']:,} reports in {r['seconds']} s; "
                       f"{r['outliers']:,} fit no family; {r['resembles_explained']:,} unexplained reports resemble "
                       f"explained ones. See /families in the web UI.")
        return r
    run, fams = await fm.families(repo)
    await progress(f"run {run['id']} ({run['created_at']:%Y-%m-%d %H:%M}): {run['k']} families, "
                   f"{run['n_clustered']:,} of {run['n_rows']:,} reports. --rebuild to redo.")
    for f in fams:
        await progress(f"  {f['size']:>6,}  {f['name']}")
    return fams


async def job_backup(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import backup as bk
    if a.restore:
        path = Path(a.restore).expanduser()
        if not path.is_absolute() and not path.exists():
            path = bk.backup_dir(ws) / a.restore
        if not a.yes:
            await progress(f"restoring {path} replaces the whole graph (the current one is backed up first). "
                           f"Run again with --yes to do it.")
            return None
        return await bk.restore_graph(repo, ws, path, progress)
    if a.list:
        files = bk.list_backups(ws) + sorted((ws / "graph").glob("backup-*.json.gz"))
        for f in files:
            await progress(f"  {f}  {f.stat().st_size / 1e6:.1f} MB")
        await progress(f"{len(files)} backup(s)")
        return [str(f) for f in files]
    r = await bk.scheduled_backup(repo, ws, a.keep)
    await progress(f"backup: {r['rows']} rows in {r['path']}" +
                   (f"; removed {len(r['removed'])} older" if r["removed"] else ""))
    return r


async def job_catalog(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import catalog as cat
    if a.source == "geipan":
        from . import geipan
        if not a.file:
            await progress("GEIPAN's site doesn't allow automated downloads (robots.txt disallows its case search "
                           "and export). Download 'All cases' as CSV from https://www.cnes-geipan.fr/fr/recherche/cas "
                           "in a browser, then: catalog geipan FILE.csv")
            return None
        path = Path(a.file).expanduser()
        if a.dry_run:
            await progress(geipan.preview(path))
            return None
        return await geipan.import_geipan(repo, path, progress=progress)
    if a.source == "nuforc":
        from . import catalog_nuforc as nf
        if getattr(a, "embed_missing", False):
            r = await nf.embed_missing(repo, progress=progress)
            await progress(f"indexed {r['pages']} page(s), {r['chunks']} chunk(s)")
            return r
        folder = Path(a.file).expanduser() if a.file else ws / "catalogs" / "nuforc"
        if not all((folder / f).exists() for f in nf.FILES):
            await progress(f"downloading the TidyTuesday 2023 NUFORC files from GitHub into {folder}…")
            await nf.download(folder)
        rows = nf.read_reports(folder)
        await progress(nf.describe(rows))
        if a.dry_run:
            return {"reports": len(rows)}
        res = await nf.import_nuforc(repo, rows, embed=not a.no_embed, progress=progress)
        await progress(f"imported {res['rows']} report(s) in {res['documents']} yearly document(s) into "
                       f"'{res['collection']}' (places already geocoded; no outcome: NUFORC doesn't adjudicate).")
        return res
    if getattr(a, "dates", False):
        from . import bluebook_verdicts as bv
        res = await bv.read_dates(repo, ws, limit=a.limit, concurrency=a.concurrency, progress=progress)
        await progress(f"dates: {res['ok']} stored, {res['mismatch']} disagree with the index (kept the index), "
                       f"{res['unreadable']} not legible, {res['failed']} failed of {res['asked']}")
        return res
    if a.verdicts:
        from . import bluebook_verdicts as bv
        res = await bv.read_verdicts(repo, ws, limit=a.limit, concurrency=a.concurrency, redo=a.redo,
                                     in_order=a.in_order, progress=progress)
        await progress(f"verdicts: {res['read']} read, {res['unreadable']} not legible, {res['failed']} failed of "
                       f"{res['asked']} · {res['bytes'] / 1e6:.1f} MB in {res['requests']} requests · "
                       f"{res['seconds'] / 60:.1f} min")
        return res
    folder = ws / "catalogs" / "bluebook"
    folder.mkdir(parents=True, exist_ok=True)
    src = Path(a.file).expanduser() if a.file else folder
    listings = {}
    for z in cat.BLUEBOOK_ZIPS:
        saved = src / f"{z}.html"
        if saved.exists() and saved.stat().st_size > 1000 and "</table>" in saved.read_text(errors="replace"):
            listings[z] = cat.parse_listing(saved.read_text(errors="replace"))
            await progress(f"{z}: {len(listings[z])} case files (saved listing)")
            continue
        await progress(f"{z}: reading the zip's table of contents on the Internet Archive (a few slow requests)…")
        try:
            names = await cat.fetch_listing(z)
        except Exception as exc:
            await progress(f"  {z}: {type(exc).__name__}: {exc}; stopping, nothing imported")
            return None
        (folder / f"{z}.html").write_text("<table>" + "".join(f'<a href="">{n}</a>' for n in names) + "</table>")
        listings[z] = names
        await progress(f"  {z}: {len(names)} case files")
    cases, bad = cat.bluebook_cases(listings)
    await progress(cat.describe(cases, bad))
    if a.dry_run:
        return {"cases": len(cases), "not_understood": len(bad)}
    res = await cat.import_bluebook(repo, cases, embed=not a.no_embed, progress=progress)
    await progress(f"imported {res['rows']} case(s) in {res['documents']} yearly index document(s) into "
                   f"'{res['collection']}'. Next: geocode -c '{res['collection']}', then events.")
    return res


async def job_refcounts(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import refcounts as rc
    if not a.list:
        n = await rc.load(repo)
        await progress(f"{n} reference figure(s) loaded from {rc.DATA}")
    rows = await rc.listing(repo)
    await progress(rc.describe(rows, rc.read().get("not_included")))
    return rows


async def job_claims(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import claims as cl
    if a.threads:
        r = await cl.build_threads(repo, a.model, progress=progress)
        await progress(f"{r['threads']} claim thread(s) from {r['confirmed']} confirmed of {r['pairs']} candidate pairs "
                       f"({r['claims']} claims)")
        return r
    if a.claim:
        lin = await cl.lineage(repo, a.claim)
        await progress(cl.describe(lin))
        return lin
    rows = await cl.list_threads(repo, order=a.list or "sources", limit=40)
    for t in rows:
        await progress(f"  {t['id']:>5} · {t['n_sources']:>3} sources · {t['n_disputes']:>2} disputes · "
                       f"{t['earliest_year'] or '????'} · {t['title'][:80]}")
    if not rows:
        await progress("no claim threads yet: run `claims --threads`")
    return rows


async def job_disputes(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import disputes as dp
    if a.rebuild:
        r = await dp.build(repo, a.model, summaries=not a.no_summaries, min_sources=a.min_sources, progress=progress)
        await progress(f"{r['disputes']} dispute(s): " + ", ".join(f"{v} {k}" for k, v in r["kinds"].items())
                       + f" · {r['runtime_s']} s" + (f" · {r['summary_failures']} summary failure(s)"
                                                     if r["summary_failures"] else ""))
        return r
    if a.show:
        d = await dp.get(repo, a.show)
        await progress(dp.describe(d, quotes=8) if d else f"no dispute {a.show}")
        return d
    rows = await dp.list_disputes(repo, q=a.q, limit=40)
    await progress(dp.describe_list(rows))
    return rows


async def job_timeline(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import timelines as tl
    refs = [a.entity] + [x.strip() for x in (a.others or "").split(",") if x.strip()]
    out = []
    for r in refs:
        t = await tl.timeline(repo, r)
        await progress(tl.describe(t, a.limit))
        out.append(t)
    return out


async def job_retellings(repo, rag, ws: Path, a, progress=_say, stop=None):
    from . import retelling as rt
    res = await rt.build(repo, a.event, citations=not a.no_citations, progress=progress)
    await progress(rt.describe(res))
    for x in await rt.top(repo, a.top):
        await progress(f"  e{x['event_id']:<7} {(x['date'] or '?'):<10} {(x['place'] or '')[:34]:<34} "
                       f"{x['n_documents']:>2} documents → {x['n_independent']} independent · earliest "
                       f"{x['earliest_year'] or '?'}")
    return res


JOBS = {"import": job_import, "fetch": job_fetch, "research": job_research, "books": job_books, "graph": job_graph,
        "sightings": job_sightings, "graph-clean": job_graph_clean, "geocode": job_geocode,
        "skycheck": job_skycheck, "events": job_events, "geipan": job_geipan, "atlas": job_atlas,
        "web": job_web, "watch": job_watch, "export": job_export,
        "process": job_process, "graph-audit": job_graph_audit, "graph-communities": job_graph_communities, "news": job_news,
        "backup": job_backup, "families": job_families, "resemblance": job_resemblance, "flaps": job_flaps, "dossier": job_dossier, "timeline": job_timeline, "catalog": job_catalog,
        "refcounts": job_refcounts, "claims": job_claims, "disputes": job_disputes, "retellings": job_retellings}


def main(argv: list[str]) -> int:
    a = _finish(build_parser().parse_args(argv))
    return asyncio.run(_headless(JOBS[a.cmd], a))
