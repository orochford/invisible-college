"""Sightings table: one structured row per reported UAP/UFO sighting or incident, extracted from documents.

extract_sightings() reads a collection page by page (two pages per model call) and stores each reported
sighting with its date, place, duration, objects, witnesses, sensors, behaviour and outcome, plus a verbatim
quote that is located on the page. Documents are marked done (meta.sightings.at) so a re-run continues where
it stopped. query_sightings() / sighting_stats() filter and count; export_csv() writes a spreadsheet.
"""
from __future__ import annotations

import asyncio
import csv
import json
import re
import time
from collections.abc import Awaitable, Callable
from datetime import datetime, timezone
from pathlib import Path

Progress = Callable[[str], Awaitable[None]] | None

FIELDS = ["case_ref", "date", "year", "time_of_day", "location", "region", "country", "duration", "object_count",
          "shape", "color", "witnesses", "witness_kind", "sensors", "behavior", "outcome", "explanation", "summary",
          "quote"]
OUTCOMES = ("unresolved", "resolved", "insufficient data", "under analysis", "hoax", "unknown")
SENSORS = ("visual", "radar", "flir", "infrared", "camera", "video", "satellite", "sonar", "ground sensor",
           "electronic", "photo")
WITNESS_KINDS = ("military pilot", "military aircrew", "military ground", "police", "civilian pilot", "airline crew",
                 "civilian", "scientist", "government official", "intelligence officer", "astronaut", "sensor only",
                 "unknown")
GROUPABLE = ("year", "decade", "country", "region", "shape", "color", "witness_kind", "sensor", "outcome",
             "explanation", "collection", "document", "source_class", "geo_precision", "light")

PROMPT = """You are building a database of UAP/UFO sightings from source documents (government records and books).

List every DISTINCT sighting or incident that the text REPORTS: someone saw, detected or recorded something
at a time and place. Skip general discussion, policy, theories, and passing references with no details.
If the same incident appears on several pages here, list it once.

For each sighting return these keys (null when the text does not say; never guess, never use outside knowledge):
- case_ref: case/report/serial number if given
- date: as precise as the text allows, ISO style (YYYY, YYYY-MM or YYYY-MM-DD)
- time_of_day: e.g. "21:30", "dusk", "night"
- location: the place as written (base, town, sea area, coordinates)
- region: state/province or sea/ocean region
- country: modern country name in English ("United States", "Iraq"); for open sea use the nearest sea name
- duration: as written
- object_count: number of objects
- shape, color: as described
- witnesses: who saw it, briefly ("two F-16 pilots", "farmer and his wife")
- witness_kind: one of {kinds}
- sensors: list from {sensors}
- behavior: what it did, briefly (hovered, accelerated, split, followed the aircraft)
- outcome: one of {outcomes} (resolved = an explanation was found)
- explanation: if resolved or explained: balloon, birds, aircraft, satellite, starlink, planet, star, meteor,
  drone, debris, lantern, reflection, sensor artifact, other (say what)
- summary: one sentence
- page: the [page N] label it is on
- quote: 10-40 words copied EXACTLY from the text that describe it. For a table, form or index card, copy the
  cells of its row in reading order, separated by " … ", and never add words of your own

Return ONLY JSON: {{"sightings": [ ... ]}}  (an empty list when there are none)

TEXT:
{text}"""


def _year(date: str | None) -> int | None:
    m = re.search(r"\b(1[6-9]\d\d|20\d\d)\b", date or "")
    return int(m.group(1)) if m else None


def _clean(v) -> str | None:
    if v is None:
        return None
    if isinstance(v, (list, tuple)):
        v = ", ".join(str(x) for x in v if x)
    s = " ".join(str(v).split()).strip(" .;")
    return None if not s or s.lower() in ("null", "none", "n/a", "unknown", "not stated", "not given") else s[:400]


def _sensors(v) -> list[str]:
    items = v if isinstance(v, list) else re.split(r"[,/;]| and ", str(v or ""))
    out = []
    for x in items:
        x = str(x).strip().lower()
        if not x:
            continue
        x = {"flir": "flir", "ir": "infrared", "eo/ir": "infrared", "eyes": "visual", "eye": "visual",
             "naked eye": "visual", "photograph": "photo", "photos": "photo", "film": "camera"}.get(x, x)
        if x not in out:
            out.append(x)
    return out[:6]


def _outcome(v) -> str | None:
    s = (_clean(v) or "").lower()
    if not s:
        return None
    for o in OUTCOMES:
        if s.startswith(o) or o in s:
            return o
    if s.startswith(("explained", "identified", "solved")):
        return "resolved"
    return s[:40]


GLM_FAST = "huggingface/baseten/zai-org/GLM-5.3-Flash"    # the `small` model on its fast provider
GLM_SLOW = "huggingface/novita/zai-org/GLM-5.3-Flash"     # same model, the default (congested) provider


async def reprocess_sighting(repo, sighting_id: int, reread: bool = False, model: str = GLM_FAST,
                             fallback: str | None = GLM_SLOW, context: int = 1) -> dict:
    """Redo one sighting: optionally re-read its page from the source file, then extract sightings again from
    that page and `context` pages either side, replacing only the rows from those pages."""
    async with repo.db.acquire() as c:
        r = await c.fetchrow("SELECT document_id, page_idx FROM sightings WHERE id=$1", sighting_id)
    if r is None:
        raise ValueError(f"no sighting {sighting_id}")
    doc_id, idx = r["document_id"], r["page_idx"]
    pages = await repo.get_pages(doc_id)
    if idx is None:
        raise ValueError(f"sighting {sighting_id} has no page recorded; redo the whole document with "
                         f"`sightings --redo` instead")
    return await reprocess_pages(repo, doc_id, {idx}, reread=reread, model=model, fallback=fallback,
                                 context=context, n_pages=len(pages))


async def reprocess_document(repo, doc_id: int, model: str = GLM_FAST, fallback: str | None = GLM_SLOW,
                             concurrency: int = 6) -> dict:
    """Extract a whole document again (for rows with no page recorded), keeping every earlier row the new pass
    doesn't find again."""
    async with repo.db.acquire() as c:
        earlier = [dict(r) for r in await c.fetch("SELECT * FROM sightings WHERE document_id=$1", doc_id)]
    rows, calls, errors = await extract_document(repo, doc_id, model, per_call=2, fallback=fallback,
                                                 calls=asyncio.Semaphore(concurrency))
    kept = await keep_unmatched(repo, doc_id, earlier, whole=True)
    n = len(await repo.get_pages(doc_id))
    return {"document_id": doc_id, "pages": [1, n], "rows_before": len(earlier), "rows_after": rows + kept,
            "new_pass": rows, "kept_earlier": kept, "calls": calls, "errors": errors, "reread": {}}


async def reprocess_pages(repo, doc_id: int, page_idxs: set[int], reread: bool = False, model: str = GLM_FAST,
                          fallback: str | None = GLM_SLOW, context: int = 1, n_pages: int | None = None) -> dict:
    from .pagefix import PageFixError, reread_page
    if n_pages is None:
        n_pages = len(await repo.get_pages(doc_id))
    window = {j for i in page_idxs for j in range(i - context, i + context + 1) if 0 <= j < n_pages}
    async with repo.db.acquire() as c:
        earlier = [dict(r) for r in await c.fetch("SELECT * FROM sightings WHERE document_id=$1 AND "
                                                  "page_idx = ANY($2::int[])", doc_id, sorted(window))]
    before = len(earlier)
    reread_report = {}
    if reread:
        # Only pages whose text came from OCR or an image description at import: a PDF's own text layer is
        # what the document says, and a vision transcription would not be more faithful.
        async with repo.db.acquire() as c:
            meta = json.loads(await c.fetchval("SELECT meta::text FROM documents WHERE id=$1", doc_id) or "{}")
        scanned = {int(x) - 1 for x in (meta.get("ocr_pages") or []) + (meta.get("described_pages") or [])}
        for i in sorted(page_idxs):
            if i in scanned or str(i) in (meta.get("page_history") or {}):
                try:
                    reread_report[i + 1] = await reread_page(repo, doc_id, i)
                except PageFixError as exc:
                    reread_report[i + 1] = {"skipped": str(exc)}
            else:
                reread_report[i + 1] = {"skipped": "text layer kept (not a scanned page)"}
    rows, calls, errors = await extract_document(repo, doc_id, model, per_call=2, fallback=fallback,
                                                 only_pages=window, calls=asyncio.Semaphore(6))
    kept = await keep_unmatched(repo, doc_id, earlier)
    return {"document_id": doc_id, "pages": [i + 1 for i in sorted(window)], "rows_before": before,
            "rows_after": rows + kept, "new_pass": rows, "kept_earlier": kept, "calls": calls, "errors": errors,
            "reread": reread_report}


async def insert_row(c, doc_id: int, r: dict) -> None:
    prev = r.get("review_prev")
    await c.execute(
        "INSERT INTO sightings(document_id,page_idx,case_ref,date,year,time_of_day,location,region,country,"
        "duration,object_count,shape,color,witnesses,witness_kind,sensors,behavior,outcome,explanation,"
        "summary,quote,quote_located,model,review,reviewed_at,review_prev) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,"
        "$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26::jsonb)",
        doc_id, r.get("page_idx"), r.get("case_ref"), r.get("date"), r.get("year"), r.get("time_of_day"),
        r.get("location"), r.get("region"), r.get("country"), r.get("duration"), r.get("object_count"),
        r.get("shape"), r.get("color"), r.get("witnesses"), r.get("witness_kind"), list(r.get("sensors") or []),
        r.get("behavior"), r.get("outcome"), r.get("explanation"), r.get("summary") or "",
        r.get("quote") or "", bool(r.get("quote_located")), r.get("model"), r.get("review"), r.get("reviewed_at"),
        prev if isinstance(prev, str) or prev is None else json.dumps(prev))


def _place8(r: dict) -> str:
    return re.sub(r"[^a-z0-9]", "", (r.get("location") or "").lower())[:8]


def same_sighting(a: dict, b: dict) -> bool:
    """Two rows from one document describe the same sighting: same page, and the same place or a closely
    similar summary."""
    import difflib
    if a.get("page_idx") is not None and b.get("page_idx") is not None and a["page_idx"] != b["page_idx"]:
        return False
    pa, pb = _place8(a), _place8(b)
    if pa and pb and min(len(pa), len(pb)) >= 5 and (pa.startswith(pb) or pb.startswith(pa)):
        return True
    sa, sb = (a.get("summary") or "").lower(), (b.get("summary") or "").lower()
    return bool(sa and sb) and difflib.SequenceMatcher(None, sa, sb).ratio() >= 0.55


async def keep_unmatched(repo, doc_id: int, earlier: list[dict], whole: bool = False) -> int:
    """Put back earlier rows that a fresh extraction of the same pages did not find again, so a reprocess
    only adds or improves rows and never loses one. Returns how many were kept."""
    pages = sorted({r["page_idx"] for r in earlier if r.get("page_idx") is not None})
    async with repo.db.acquire() as c:
        if whole:
            now = [dict(r) for r in await c.fetch("SELECT * FROM sightings WHERE document_id=$1", doc_id)]
        else:
            now = [dict(r) for r in await c.fetch("SELECT * FROM sightings WHERE document_id=$1 AND "
                                                  "page_idx = ANY($2::int[])", doc_id, pages)]
        missing = [r for r in earlier if not any(same_sighting(r, n) for n in now)]
        async with c.transaction():
            for r in missing:
                await insert_row(c, doc_id, r)
            # A hand review outlives the reprocess: carry it to the new row that replaced the reviewed one.
            for r in earlier:
                if not r.get("review"):
                    continue
                twin = next((n for n in now if same_sighting(r, n) and not n.get("review")), None)
                if twin:
                    twin["review"] = r["review"]
                    prev = r.get("review_prev")
                    await c.execute("UPDATE sightings SET review=$2, reviewed_at=$3, review_prev=$4::jsonb "
                                    "WHERE id=$1", twin["id"], r["review"], r.get("reviewed_at"),
                                    prev if isinstance(prev, str) or prev is None else json.dumps(prev))
    return len(missing)


def _units(pages: list[tuple[int, str, str]], per_call: int = 2, max_chars: int = 7000):
    """Groups of up to per_call pages (and max_chars), skipping near-empty pages."""
    group, size = [], 0
    for idx, label, text in pages:
        t = text.strip()
        if len(t) < 120:
            continue
        piece = f"[page {label or idx + 1}]\n{t[:max_chars]}"
        if group and (len(group) >= per_call or size + len(piece) > max_chars):
            yield group
            group, size = [], 0
        group.append((idx, label, piece))
        size += len(piece)
    if group:
        yield group


def _page_for(label, group) -> int | None:
    s = str(label or "").strip()
    for idx, lab, _ in group:
        if s and (s == str(lab) or s == str(idx + 1)):
            return idx
    return group[0][0] if len(group) == 1 else None


async def extract_document(repo, doc_id: int, model: str = "small", per_call: int = 2,
                           calls: asyncio.Semaphore | None = None, fallback: str | None = None,
                           only_pages: set[int] | None = None) -> tuple[int, int, list[str]]:
    """Extract and store one document's sightings, replacing any earlier ones. Returns (rows, calls, errors).
    With only_pages, read just those pages and replace just the rows that came from them."""
    from . import llm
    from .graph_tools import _json_object
    from .tools import locate_quote
    pages = await repo.get_pages(doc_id)
    ref = await llm.resolve(repo, model)
    try:
        fallback_ref = await llm.resolve(repo, fallback) if fallback and fallback != model else None
    except Exception:
        fallback_ref = None
    calls = calls or asyncio.Semaphore(1)
    found: list[dict] = []
    errors: list[str] = []
    n_calls = 0

    async def ask(group, attempt_split: bool = True) -> list | None:
        """The model's sightings for a page group: retries transient errors, keeps the complete rows of a
        cut-off reply, and splits the group in half when a reply still cannot be read."""
        nonlocal n_calls
        text = "\n\n".join(p for _, _, p in group)
        prompt = PROMPT.format(kinds=", ".join(WITNESS_KINDS), sensors=", ".join(SENSORS),
                               outcomes=", ".join(OUTCOMES), text=text)
        last = None
        for attempt in range(3):
            started = time.monotonic()
            async with calls:
                try:
                    raw = await llm.complete(ref, [{"role": "user", "content": prompt}], temperature=0.1,
                                             max_tokens=12000, usage_meta=("sightings", None, None))
                    n_calls += 1
                except Exception as exc:          # 502/504/429 from the router, timeouts
                    last = f"{type(exc).__name__}"
                    raw = None
            if raw is None:
                if time.monotonic() - started > 90 and len(group) > 1:
                    break                         # the router's 120 s limit: a smaller piece will fit
                await asyncio.sleep(5 * 2 ** attempt)
                continue
            try:
                return _json_object(raw).get("sightings") or []
            except Exception:
                rows = salvage_rows(raw)
                if rows:
                    return rows
                last = "unreadable reply"
                break
        if attempt_split and len(group) > 1:
            half = len(group) // 2
            a, b = await ask(group[:half], len(group) > 2), await ask(group[half:], len(group) > 2)
            if a is not None or b is not None:
                return (a or []) + (b or [])
        if fallback_ref is not None and len(group) == 1:
            # the main model keeps timing out on this page (the router stops at 120 s): ask the fast one
            async with calls:
                try:
                    raw = await llm.complete(fallback_ref, [{"role": "user", "content": prompt}], temperature=0.1,
                                             max_tokens=6000, usage_meta=("sightings", None, None))
                    n_calls += 1
                    try:
                        rows = _json_object(raw).get("sightings") or []
                    except Exception:
                        rows = salvage_rows(raw)
                    for r in rows:
                        if isinstance(r, dict):
                            r["_model"] = fallback_ref.label
                    return rows
                except Exception as exc:
                    last = f"{last}; fallback {type(exc).__name__}"
        errors.append(f"pages {group[0][1]}-{group[-1][1]}: {last}")
        return None

    async def one(group):
        rows = await ask(group)
        if rows is None:
            return []
        out = []
        for s in rows:
            if not isinstance(s, dict):
                continue
            row = {k: _clean(s.get(k)) for k in FIELDS if k not in ("sensors", "year")}
            row["sensors"] = _sensors(s.get("sensors"))
            row["model"] = s.get("_model") or ref.label
            row["outcome"] = _outcome(s.get("outcome"))
            row["year"] = _year(row.get("date"))
            page_idx = _page_for(s.get("page"), group)
            quote = row.get("quote") or ""
            sub = [p for p in pages if p[0] in {g[0] for g in group}]
            loc = (locate_quote(sub, quote, page_idx) or fuzzy_locate(sub, quote)) if quote else None
            if loc:
                page_idx, a, b = loc
                row["quote"] = next(p[2] for p in sub if p[0] == page_idx)[a:b]
            if page_idx is None and only_pages is not None:
                page_idx = group[0][0]            # so a later reprocess of these pages replaces it
            row["page_idx"] = page_idx
            row["quote_located"] = bool(loc)
            if row.get("summary") or row.get("location") or row.get("date"):
                out.append(row)
        return out

    groups = list(_units([p for p in pages if only_pages is None or p[0] in only_pages], per_call))
    for rows in await asyncio.gather(*(one(g) for g in groups)):
        found.extend(rows)
    found = _dedupe(found)
    async with repo.db.acquire() as c:
        async with c.transaction():
            if only_pages is None:
                await c.execute("DELETE FROM sightings WHERE document_id=$1", doc_id)
            else:
                await c.execute("DELETE FROM sightings WHERE document_id=$1 AND page_idx = ANY($2::int[])",
                                doc_id, sorted(only_pages))
                found = [r for r in found if r["page_idx"] is None or r["page_idx"] in only_pages]
            for r in found:
                await insert_row(c, doc_id, r)
            now = datetime.now(timezone.utc).isoformat(timespec="seconds")
            if only_pages is None:
                mark = {"sightings": {"at": now, "rows": len(found), "calls": n_calls, "model": ref.label,
                                      "errors": len(errors)}}
            else:
                prev = json.loads(await c.fetchval("SELECT coalesce(meta->'sightings','{}')::text FROM documents "
                                                   "WHERE id=$1", doc_id) or "{}")
                prev["rows"] = await c.fetchval("SELECT count(*) FROM sightings WHERE document_id=$1", doc_id)
                prev.setdefault("reprocessed", []).append({"at": now, "pages": [i + 1 for i in sorted(only_pages)],
                                                          "rows": len(found), "model": ref.label,
                                                          "errors": len(errors)})
                mark = {"sightings": prev}
            await c.execute("UPDATE documents SET meta = meta || $2::jsonb WHERE id=$1", doc_id, json.dumps(mark))
    return len(found), n_calls, errors


def salvage_rows(raw: str) -> list[dict]:
    """Complete {...} objects from a reply that was cut off mid-list."""
    i = raw.find("[")
    out, depth, start, in_str, esc = [], 0, None, False, False
    for j in range(i + 1 if i >= 0 else 0, len(raw)):
        ch = raw[j]
        if in_str:
            esc = (ch == "\\") and not esc
            if ch == '"' and not esc:
                in_str = False
            continue
        if ch == '"':
            in_str, esc = True, False
        elif ch == "{":
            depth += 1
            start = j if depth == 1 else start
        elif ch == "}" and depth:
            depth -= 1
            if depth == 0 and start is not None:
                try:
                    out.append(json.loads(raw[start:j + 1]))
                except ValueError:
                    pass
    return [o for o in out if isinstance(o, dict)]


def fuzzy_locate(pages: list[tuple[int, str, str]], quote: str, min_share: float = 0.6):
    """OCR text and the model's copy of it rarely match exactly. Find the page window that best matches the
    quote (longest common run, then the window around it) and return (page_idx, start, end) if it is close."""
    import difflib
    q = " ".join(quote.split()).lower()
    if len(q) < 20:
        return None
    best = None
    for idx, _, text in pages:
        low = text.lower()
        m = difflib.SequenceMatcher(None, low, q, autojunk=False).find_longest_match(0, len(low), 0, len(q))
        if m.size < 12:
            continue
        start = max(0, m.a - m.b)
        end = min(len(text), start + int(len(q) * 1.15))
        window = " ".join(low[start:end].split())
        ratio = difflib.SequenceMatcher(None, window, q, autojunk=False).ratio()
        if ratio >= min_share and (best is None or ratio > best[0]):
            best = (ratio, idx, start, end)
    return best[1:] if best else None


def _dedupe(rows: list[dict]) -> list[dict]:
    """One row per incident within a document: same date and place (or same case number) merge, filling gaps."""
    out: list[dict] = []
    for r in rows:
        key_place = re.sub(r"[^a-z0-9]", "", (r.get("location") or "").lower())[:30]
        twin = None
        for o in out:
            if r.get("case_ref") and r.get("case_ref") == o.get("case_ref"):
                twin = o
            elif r.get("date") and r.get("date") == o.get("date") and key_place and \
                    key_place[:8] == re.sub(r"[^a-z0-9]", "", (o.get("location") or "").lower())[:8]:
                twin = o
            if twin:
                break
        if twin is None:
            out.append(r)
            continue
        for k, v in r.items():
            if k == "sensors":
                twin["sensors"] = list(dict.fromkeys(twin["sensors"] + v))
            elif twin.get(k) in (None, "", False) and v not in (None, ""):
                twin[k] = v
    return out


async def extract_sightings(repo, collection, model: str = "small", concurrency: int = 6, redo: bool = False,
                            max_pages: int | None = None, progress: Progress = None, fallback: str | None = None,
                            stop: Callable[[], bool] | None = None) -> dict:
    """Extract sightings for every document in a collection (skipping finished ones unless redo)."""
    docs = await repo.list_documents(collection_id=collection.id, limit=100000, order="title")
    todo = [d for d in docs if redo or not (d.meta.get("sightings") or {}).get("at")
            or (d.meta.get("sightings") or {}).get("errors")]          # documents with failed calls are redone
    calls = asyncio.Semaphore(max(1, concurrency))
    docsem = asyncio.Semaphore(max(2, concurrency // 2))
    counts = {"documents": len(todo), "skipped": len(docs) - len(todo), "rows": 0, "calls": 0, "errors": 0, "done": 0}

    async def one(d):
        if stop and stop():
            return
        async with docsem:
            try:
                n, k, errs = await extract_document(repo, d.id, model, calls=calls, fallback=fallback)
            except Exception as exc:
                counts["errors"] += 1
                if progress:
                    await progress(f"doc {d.id} {d.title[:50]}: failed: {type(exc).__name__}: {exc}")
                return
        counts["rows"] += n
        counts["calls"] += k
        counts["errors"] += len(errs)
        counts["done"] += 1
        if progress:
            await progress(f"[{counts['done']}/{len(todo)}] doc {d.id} {d.title[:50]}: {n} sighting(s)"
                           + (f", {len(errs)} call(s) failed" if errs else ""))

    await asyncio.gather(*(one(d) for d in todo))
    return counts


# ── queries ───────────────────────────────────────────────────────────────────

REVIEW_STATES = ("ok", "fixed", "dropped")
NOT_DROPPED = "s.review IS DISTINCT FROM 'dropped'"
REVIEW_FIELDS = ("date", "year", "time_of_day", "location", "region", "country", "summary", "quote", "page_idx",
                 "shape", "outcome", "explanation")


def _where(f: dict) -> tuple[str, list]:
    cond, args = ["true"], []

    def add(sql: str, v) -> None:
        args.append(v)
        cond.append(sql.replace("?", f"${len(args)}"))

    if f.get("collection"):
        add("c.name ILIKE ?", f["collection"])
    if f.get("document_id"):
        add("s.document_id = ?", int(f["document_id"]))
    if f.get("year_from"):
        add("s.year >= ?", int(f["year_from"]))
    if f.get("year_to"):
        add("s.year <= ?", int(f["year_to"]))
    for k in ("country", "region", "shape", "color", "witness_kind", "explanation", "location"):
        if f.get(k):
            add(f"s.{k} ILIKE ?", f"%{f[k]}%")
    if f.get("outcome"):
        add("s.outcome ILIKE ?", f"{f['outcome']}%")
    if str(f.get("located", "")).lower() in ("no", "false", "0", "n"):
        cond.append("NOT s.quote_located")
    elif str(f.get("located", "")).lower() in ("yes", "true", "1", "y"):
        cond.append("s.quote_located")
    if f.get("event_id"):
        add("EXISTS (SELECT 1 FROM event_sightings es2 WHERE es2.sighting_id=s.id AND es2.event_id = ?)",
            int(f["event_id"]))
    if f.get("source_class"):
        add("s.source_class ILIKE ?", f"{f['source_class']}%")
    if f.get("corroborated"):
        add("EXISTS (SELECT 1 FROM event_sightings es JOIN events e ON e.id=es.event_id WHERE es.sighting_id=s.id "
            "AND e.n_documents >= ?)", int(f["corroborated"]))
    if f.get("sensor"):
        add("EXISTS (SELECT 1 FROM unnest(s.sensors) x WHERE x ILIKE ?)", f"%{f['sensor']}%")
    if f.get("text"):
        add("(s.summary || ' ' || coalesce(s.behavior,'') || ' ' || coalesce(s.location,'') || ' ' || "
            "coalesce(s.witnesses,'') || ' ' || s.quote) ILIKE ?", f"%{f['text']}%")
    # Rows dropped in review are kept but left out unless asked for: review=dropped | all | ok | fixed | none
    rv = str(f.get("review") or "").lower()
    if rv == "all":
        pass
    elif rv in ("none", "unreviewed"):
        cond.append("s.review IS NULL")
    elif rv in REVIEW_STATES:
        add("s.review = ?", rv)
    else:
        cond.append(NOT_DROPPED)
    return " AND ".join(cond), args


BASE = ("FROM sightings s JOIN documents d ON d.id = s.document_id "
        "LEFT JOIN collections c ON c.id = d.collection_id")


async def query_sightings(db, filters: dict, limit: int = 50, newest_first: bool = False) -> list[dict]:
    where, args = _where(filters)
    async with db.acquire() as c:
        rows = await c.fetch(
            f"SELECT s.*, d.title AS document, c.name AS collection, k.summary AS sky, k.time_basis AS sky_basis, "
            f"es.event_id, e.n_reports AS event_reports, e.n_documents AS event_documents, "
            f"e.n_collections AS event_collections, e.match_basis AS event_basis {BASE} "
            f"LEFT JOIN sky_checks k ON k.sighting_id = s.id LEFT JOIN event_sightings es ON es.sighting_id = s.id "
            f"LEFT JOIN events e ON e.id = es.event_id WHERE {where} "
            + ("ORDER BY s.year DESC NULLS LAST, s.date DESC NULLS LAST, s.id DESC " if newest_first else
               "ORDER BY s.year NULLS LAST, s.date NULLS LAST, s.id ") + f"LIMIT {int(limit)}", *args)
        total = await c.fetchval(f"SELECT count(*) {BASE} WHERE {where}", *args)
    out = [dict(r) for r in rows]
    for r in out:
        r["_total"] = total
    return out


async def sighting_stats(db, group_by: str, filters: dict, limit: int = 40) -> tuple[int, list[tuple[str, int]]]:
    if group_by not in GROUPABLE:
        raise ValueError(f"group_by must be one of {', '.join(GROUPABLE)}")
    expr = {"decade": "(s.year / 10 * 10)::text || 's'", "year": "s.year::text", "collection": "c.name",
            "document": "d.title", "sensor": "x", "source_class": "s.source_class",
            "light": "(SELECT k.data->>'light' FROM sky_checks k WHERE k.sighting_id = s.id)"}.get(
        group_by, f"lower(s.{group_by})")
    src = BASE + (" CROSS JOIN LATERAL unnest(CASE WHEN cardinality(s.sensors)=0 THEN ARRAY['(none)'] "
                  "ELSE s.sensors END) x" if group_by == "sensor" else "")
    where, args = _where(filters)
    order = "1" if group_by in ("year", "decade") else "2 DESC, 1"
    async with db.acquire() as c:
        rows = await c.fetch(f"SELECT coalesce({expr}, '(not stated)') k, count(*) n {src} WHERE {where} "
                             f"GROUP BY 1 ORDER BY {order} LIMIT {int(limit)}", *args)
        total = await c.fetchval(f"SELECT count(*) {BASE} WHERE {where}", *_where(filters)[1])
    return total, [(r["k"], r["n"]) for r in rows]


COLUMNS = ["id", "collection", "document_id", "document", "page", "case_ref", "date", "year", "time_of_day",
           "location", "region", "country", "duration", "object_count", "shape", "color", "witnesses", "witness_kind",
           "sensors", "behavior", "outcome", "explanation", "summary", "quote", "quote_located"]


async def export_csv(db, path: Path, filters: dict) -> int:
    rows = await query_sightings(db, filters, limit=1_000_000)
    path.parent.mkdir(parents=True, exist_ok=True)
    with path.open("w", newline="") as f:
        w = csv.writer(f)
        w.writerow(COLUMNS)
        for r in rows:
            r["page"] = (r["page_idx"] + 1) if r.get("page_idx") is not None else ""
            r["sensors"] = "; ".join(r.get("sensors") or [])
            w.writerow([r.get(k, "") if r.get(k) is not None else "" for k in COLUMNS])
    return len(rows)


def format_row(r: dict) -> str:
    bits = [r.get("date") or "undated", r.get("location") or "", r.get("country") or ""]
    head = " · ".join(b for b in bits if b)
    detail = "; ".join(x for x in (
        r.get("shape") and f"shape {r['shape']}", r.get("object_count") and f"{r['object_count']} object(s)",
        r.get("duration") and f"duration {r['duration']}", r.get("witnesses"),
        r.get("sensors") and "sensors " + ", ".join(r["sensors"]),
        r.get("outcome") and (r["outcome"] + (f" ({r['explanation']})" if r.get("explanation") else ""))) if x)
    page = f" p.{r['page_idx'] + 1}" if r.get("page_idx") is not None else ""
    if r.get("source_class"):
        import re as _re
        cls = r["source_class"]
        detail += f"; GEIPAN class {cls}" if _re.fullmatch(r"D[12]|[ABCD]", cls) else f"; {cls}"
    return (f"#{r['id']} {head}\n  {r.get('summary') or ''}\n  {detail}\n"
            f"  source: doc {r['document_id']} {r.get('document') or ''}{page}"
            + (f"\n  \"{r['quote'][:220]}\"" if r.get("quote") else ""))


# ------------------------------------------------------------------ hand review
async def review_queue(db, scope: str = "unlocated", include_reviewed: bool = False, limit: int = 2000) -> list[dict]:
    """Sightings to check by hand. scope: unlocated (quote not found on its page), unplaced (no coordinates),
    or both. PURSUE releases first, then by collection, document and page."""
    cond = {"unlocated": "NOT s.quote_located", "unplaced": "s.lat IS NULL",
            "both": "(NOT s.quote_located OR s.lat IS NULL)"}.get(scope)
    if cond is None:
        raise ValueError("scope must be unlocated, unplaced or both")
    if not include_reviewed:
        cond += " AND s.review IS NULL"
    async with db.acquire() as c:
        rows = await c.fetch(
            f"SELECT s.id, s.document_id, s.page_idx, s.review, c.name AS collection {BASE} WHERE {cond} "
            "ORDER BY (c.name ILIKE 'PURSUE%') DESC, c.name NULLS LAST, s.document_id, s.page_idx NULLS LAST, s.id "
            f"LIMIT {int(limit)}")
    return [dict(r) for r in rows]


async def review_counts(db, scope: str = "unlocated") -> dict:
    cond = {"unlocated": "NOT s.quote_located", "unplaced": "s.lat IS NULL",
            "both": "(NOT s.quote_located OR s.lat IS NULL)"}[scope]
    async with db.acquire() as c:
        rows = await c.fetch(f"SELECT coalesce(s.review, 'open') AS k, count(*) AS n FROM sightings s WHERE {cond} "
                             "GROUP BY 1")
    return {r["k"]: r["n"] for r in rows}


async def get_sighting(db, sighting_id: int) -> dict | None:
    async with db.acquire() as c:
        r = await c.fetchrow(f"SELECT s.*, d.title AS document, c.name AS collection {BASE} WHERE s.id=$1",
                             sighting_id)
    if r is None:
        return None
    out = dict(r)
    if isinstance(out.get("review_prev"), str):
        out["review_prev"] = json.loads(out["review_prev"])
    return out


def _clean_fix(fields: dict) -> dict:
    out = {}
    for k, v in fields.items():
        if k not in REVIEW_FIELDS:
            continue
        if isinstance(v, str):
            v = v.strip() or None
        if k in ("year", "page_idx") and v is not None:
            v = int(v)
        if k in ("summary", "quote") and v is None:
            v = ""
        out[k] = v
    if "date" in out and "year" not in out:
        m = re.search(r"\b(1[5-9]\d\d|20\d\d)\b", out["date"] or "")
        if m:
            out["year"] = int(m.group(1))
    return out


async def review_sighting(repo, sighting_id: int, action: str, fields: dict | None = None) -> dict:
    """Record a hand review. action: ok (keep as it is), fix (change fields; the old values are kept in
    review_prev), drop (keep the row but leave it out of results), reopen (clear the review), undo (put back
    the values the last fix replaced). Returns {sighting, changed, rerun}."""
    from .tools import locate_quote
    s = await get_sighting(repo.db, sighting_id)
    if s is None:
        raise ValueError(f"no sighting {sighting_id}")
    now = datetime.now(timezone.utc)
    prev = list(s.get("review_prev") or [])
    changed: list[str] = []
    async with repo.db.acquire() as c:
        if action in ("ok", "drop", "reopen"):
            state = {"ok": "ok", "drop": "dropped", "reopen": None}[action]
            await c.execute("UPDATE sightings SET review=$2, reviewed_at=$3 WHERE id=$1", sighting_id, state,
                            now if state else None)
        elif action == "fix":
            fix = {k: v for k, v in _clean_fix(fields or {}).items() if v != s.get(k)}
            if not fix:
                await c.execute("UPDATE sightings SET review='ok', reviewed_at=$2 WHERE id=$1", sighting_id, now)
            else:
                user_cols = list(fix)
                if "quote" in fix or "page_idx" in fix:
                    page = fix.get("page_idx", s.get("page_idx"))
                    quote = fix.get("quote", s.get("quote")) or ""
                    pages = await repo.get_pages(s["document_id"])
                    fix["quote_located"] = bool(quote and locate_quote(pages, quote, page))
                if {"location", "region", "country"} & fix.keys():
                    fix.update(lat=None, lon=None, geo_label=None, geo_precision=None, geo_source=None)
                cols = list(fix)            # what was typed, plus what follows from it (quote found, map position)
                prev.append({"at": now.isoformat(timespec="seconds"), "review": s.get("review"),
                             "values": {k: s.get(k) for k in cols}, "fields": user_cols})
                sets = ", ".join(f"{k}=${i + 2}" for i, k in enumerate(cols))
                await c.execute(f"UPDATE sightings SET {sets}, review='fixed', reviewed_at=${len(cols) + 2}, "
                                f"review_prev=${len(cols) + 3}::jsonb WHERE id=$1",
                                sighting_id, *[fix[k] for k in cols], now, json.dumps(prev, default=str))
                changed = user_cols
        elif action == "undo":
            if not prev:
                raise ValueError(f"sighting {sighting_id} has no fix to undo")
            last = prev.pop()
            vals = dict(last["values"])
            cols = list(vals)
            sets = ", ".join(f"{k}=${i + 2}" for i, k in enumerate(cols))
            await c.execute(f"UPDATE sightings SET {sets}, review=${len(cols) + 2}, review_prev=${len(cols) + 3}::jsonb "
                            "WHERE id=$1", sighting_id, *[vals[k] for k in cols], last.get("review"),
                            json.dumps(prev, default=str) if prev else None)
            changed = last.get("fields") or cols
        else:
            raise ValueError("action must be ok, fix, drop, reopen or undo")
    rerun = []
    if {"location", "region", "country"} & set(changed):
        rerun.append("geocode")
    if {"date", "time_of_day", "location", "region", "country", "year"} & set(changed):
        rerun += ["skycheck", "events"]
    if action in ("drop", "reopen"):
        rerun.append("events")
    return {"sighting": await get_sighting(repo.db, sighting_id), "changed": changed,
            "rerun": list(dict.fromkeys(rerun))}
