"""Agent tools for analysis: the sightings table and graph cleanup."""
from __future__ import annotations

from . import sightings as sg
from .tools import ToolContext, ToolError, tool, truncate

FILTERS = {
    "collection": {"type": "string", "description": "Collection name, e.g. 'PURSUE releases'"},
    "year_from": {"type": "integer"}, "year_to": {"type": "integer"},
    "country": {"type": "string"}, "region": {"type": "string", "description": "State, province or sea area"},
    "location": {"type": "string", "description": "Words in the place name (base, town)"},
    "shape": {"type": "string"}, "color": {"type": "string"},
    "sensor": {"type": "string", "description": "visual, radar, flir, infrared, camera, video, satellite…"},
    "witness_kind": {"type": "string", "description": "military pilot, police, civilian, scientist…"},
    "outcome": {"type": "string", "description": "unresolved, resolved, insufficient data, under analysis, hoax"},
    "explanation": {"type": "string", "description": "balloon, birds, aircraft, satellite, starlink…"},
    "text": {"type": "string", "description": "Words anywhere in the summary, behaviour, witnesses or quote"},
    "document_id": {"type": "integer"},
    "source_class": {"type": "string", "description": "An outside database's verdict, e.g. GEIPAN A, B, C, D"},
    "corroborated": {"type": "integer", "description": "Only sightings whose event is reported in at least this "
                                                       "many documents"},
}


def _filters(kw: dict) -> dict:
    return {k: v for k, v in kw.items() if k in FILTERS and v not in (None, "")}


@tool("sighting_search", "Search the sightings table: one row per reported UAP sighting extracted from the "
      "library, with date, place, objects, witnesses, sensors, outcome and a located quote. Filter by any field; "
      "results are in date order with their source document and page.",
      {**FILTERS, "limit": {"type": "integer", "description": "Rows to show (default 25, max 200)"}},
      summary_keys=("collection", "country", "year_from", "year_to", "sensor", "outcome", "text"))
async def sighting_search(ctx: ToolContext, limit: int = 25, **kw) -> str:
    rows = await sg.query_sightings(ctx.repo.db, _filters(kw), min(max(1, limit), 200))
    if not rows:
        return "no sightings match (has the collection been run through `dixie sightings`?)"
    total = rows[0]["_total"]
    head = f"{total} sighting(s) match" + (f"; showing the first {len(rows)}" if total > len(rows) else "")
    return truncate(head + "\n\n" + "\n\n".join(sg.format_row(r) for r in rows))


@tool("sighting_stats", "Count sightings grouped by year, decade, country, region, shape, color, witness_kind, "
      "sensor, outcome, explanation, collection or document, with the same filters as sighting_search. Use it "
      "for patterns: by decade, where, what sensors, how many were resolved and as what.",
      {"group_by": {"type": "string", "enum": list(sg.GROUPABLE)}, **FILTERS,
       "limit": {"type": "integer", "description": "Groups to show (default 40)"}},
      ["group_by"], summary_keys=("group_by", "collection", "country", "outcome"))
async def sighting_stats(ctx: ToolContext, group_by: str, limit: int = 40, **kw) -> str:
    try:
        total, groups = await sg.sighting_stats(ctx.repo.db, group_by, _filters(kw), min(max(1, limit), 200))
    except ValueError as exc:
        raise ToolError(str(exc))
    if not total:
        return "no sightings match"
    width = max(len(str(k)) for k, _ in groups)
    lines = [f"{str(k):<{width}}  {n:>5}  {100 * n / total:5.1f}%" for k, n in groups]
    note = " (a sighting with several sensors counts once per sensor)" if group_by == "sensor" else ""
    return f"{total} sighting(s) by {group_by}{note}:\n" + "\n".join(lines)


@tool("graph_cleanup", "Clean the research graph: delete junk entities (classification markings, FOIA codes, "
      "archive stamps), merge names that differ only in punctuation, and merge likely duplicates after a model "
      "confirms each pair. apply=false (default) only reports what would change.",
      {"apply": {"type": "boolean"}, "review": {"type": "boolean", "description": "Model-checked fuzzy merges "
                                                                                    "(default true)"}},
      approval=True, summary_keys=("apply",))
async def graph_cleanup(ctx: ToolContext, apply: bool = False, review: bool = True) -> str:
    from .graph_clean import clean_graph
    r = await clean_graph(ctx.repo, ctx.workspace, apply=apply, review=review)
    verb = "Deleted" if apply else "Would delete"
    return (f"{verb} {r['junk']} junk entities ({r['junk_relations']} relations); "
            f"{'merged' if apply else 'would merge'} {r['exact_merged']} exact and {r['review_merged']} reviewed "
            f"duplicates ({r['confirmed']} of {r['candidates']} candidate pairs confirmed). "
            f"Entities {r['entities_before']} → {r['entities_after'] if apply else '…'}.\nLog: {r['log']}"
            + (f"\nBackup: {r['backup']}" if r["backup"] else ""))


@tool("sighting_reprocess", "Redo a sighting that looks wrong (garbled fields, a quote not found on its page): "
      "extract sightings again from its page and the pages either side, replacing only those rows. "
      "reread=true first transcribes the page again from the source file with the vision model (for bad OCR); "
      "the old page text is kept in the document's history.",
      {"sighting_id": {"type": "integer"}, "reread": {"type": "boolean", "description": "Re-read the page first"}},
      ["sighting_id"], approval=True, summary_keys=("sighting_id", "reread"))
async def sighting_reprocess(ctx: ToolContext, sighting_id: int, reread: bool = False) -> str:
    try:
        r = await sg.reprocess_sighting(ctx.repo, sighting_id, reread=reread)
    except ValueError as exc:
        raise ToolError(str(exc))
    rr = "; ".join(f"page {p} re-read by {x['method']} ({x['old_chars']} → {x['new_chars']} chars)"
                   if "method" in x else f"page {p}: {x['skipped']}" for p, x in r["reread"].items())
    return (f"doc {r['document_id']} pages {r['pages'][0]}–{r['pages'][-1]}: {r['rows_before']} → {r['rows_after']} "
            f"sighting(s)" + (f"; {rr}" if rr else "") + (f"; errors: {'; '.join(r['errors'])}" if r["errors"] else ""))


@tool("event_search", "Search events: sightings grouped across documents and collections when they describe the "
      "same incident (same case reference, or same date and place). Events reported in several independent "
      "documents come first. Use it to find corroborated incidents and to trace a story from the record to the "
      "books.",
      {"text": {"type": "string", "description": "Words in the place or summary"},
       "min_documents": {"type": "integer", "description": "Only events in at least this many documents (default 2)"},
       "cross_collection": {"type": "boolean", "description": "Only events found in more than one collection"},
       "year_from": {"type": "integer"}, "year_to": {"type": "integer"},
       "limit": {"type": "integer", "description": "Default 20"}},
      summary_keys=("text", "min_documents", "cross_collection"))
async def event_search(ctx: ToolContext, text: str | None = None, min_documents: int = 2,
                       cross_collection: bool = False, year_from: int | None = None, year_to: int | None = None,
                       limit: int = 20) -> str:
    from . import events as ev
    rows = await ev.query_events(ctx.repo.db, max(1, min_documents), text, year_from, year_to, cross_collection,
                                 min(max(1, limit), 100))
    if not rows:
        return "no events match (has the events table been built with `events`?)"
    lines = [f"{rows[0]['_total']} event(s) match; showing {len(rows)}"]
    for e in rows:
        lines.append(f"- event {e['id']}: {e['date'] or 'undated'} · {e['place'] or '?'} · {e['n_reports']} reports in "
                     f"{e['n_documents']} documents ({e['n_collections']} collections) · "
                     f"{'has a primary record' if e['has_record'] else 'books only'} · outcome {e['outcome'] or '?'} · "
                     f"joined by: {e['match_basis'] or 'single report'}\n  {e['summary'][:240]}")
    return truncate("\n".join(lines))


@tool("event_get", "One event in full: every report of it with its document, page, date, place, outcome, quote "
      "and sky check, oldest first.", {"event_id": {"type": "integer"}}, ["event_id"], summary_keys=("event_id",))
async def event_get(ctx: ToolContext, event_id: int) -> str:
    from . import events as ev
    rows = await ev.event_members(ctx.repo.db, event_id)
    if not rows:
        raise ToolError(f"no event {event_id}")
    out = [f"event {event_id}: {len(rows)} report(s)"]
    for r in rows:
        page = f" p.{r['page_idx'] + 1}" if r.get("page_idx") is not None else ""
        out.append(f"\n[sighting {r['id']}] doc {r['document_id']} {r['document']}{page} ({r['collection']})\n"
                   + sg.format_row(r) + (f"\n  sky: {r['sky']}" if r.get("sky") else ""))
    return truncate("\n".join(out))


@tool("sky_check", "What was in the sky for a sighting: Sun (day/twilight/night), Moon, bright planets and stars "
      "with bearing and altitude, active meteor showers, and rocket launches within a day with their distance. "
      "Needs the sighting's full date and coordinates; says which time was assumed.",
      {"sighting_id": {"type": "integer"}}, ["sighting_id"], summary_keys=("sighting_id",))
async def sky_check(ctx: ToolContext, sighting_id: int) -> str:
    import asyncio
    import json as _json
    from . import skycheck
    async with ctx.repo.db.acquire() as c:
        r = await c.fetchrow("SELECT id, date, time_of_day, lat, lon, geo_precision, geo_label FROM sightings "
                             "WHERE id=$1", sighting_id)
        k = await c.fetchrow("SELECT time_basis, summary, data::text AS data FROM sky_checks WHERE sighting_id=$1",
                             sighting_id)
    if r is None:
        raise ToolError(f"no sighting {sighting_id}")
    if k is None:
        res = await asyncio.to_thread(skycheck.check, dict(r))
        if res is None:
            raise ToolError("a sky check needs a full date (YYYY-MM-DD) and coordinates; run `geocode` first, "
                            f"or the date is '{r['date']}'")
        basis, summary, data = res["time_basis"], res["summary"], res["data"]
    else:
        basis, summary, data = k["time_basis"], k["summary"], _json.loads(k["data"])
    launches = "; ".join(f"{x['vehicle']} ({x['payload']}) from {x['site']}, {x['km']} km, "
                         f"{x['hours_before']} h before" for x in data.get("launches", [])[:5])
    return (f"sighting {sighting_id} at {r['geo_label'] or '?'} ({r['geo_precision']}); time: {basis}\n{summary}"
            + (f"\nlaunches within a day: {launches}" if launches else ""))
