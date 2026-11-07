"""Case dossiers: everything the library holds on one incident, in one cited document.

An incident is an events-table group (reports of the same sighting across documents and catalogues), several of
them, one sighting, or a graph event entity ("Socorro landing"), whose cited pages lead to the reports. Free text
is resolved to one of those, or to a list of choices when it is ambiguous.

Most of a dossier is computed, not written: the reports, the official verdicts, the sky and weather checks, the
people and organisations cited on the same pages, and where the sources disagree. The model writes only the
summary (every sentence cited to a numbered report) and a list of open questions (labelled as suggestions).
Each summary sentence is then checked against the reports it cites, with the source checker's text matcher on
the stored page text: names, numbers and dates in the sentence must appear in the cited reports. Sentences that
fail are left out of the summary and listed with the reason.

Links are relative (/doc/<id>?p=&q=, /atlas?s=, /graph/entity/<id>); the web page adds the access token.
"""
from __future__ import annotations

import html as _html
import json
import math
import re
from collections import Counter, defaultdict
from dataclasses import dataclass, field
from datetime import datetime
from pathlib import Path
from urllib.parse import urlencode

from .tools import ToolContext, ToolError, tool, truncate

MODEL = "small"
MAX_REPORTS = 120                  # reports shown in full; the model sees the first MAX_PROMPT of them
MAX_PROMPT = 40
COLLECTION = "Dossiers"
MONTHS = ["january", "february", "march", "april", "may", "june", "july", "august", "september", "october",
          "november", "december"]
STOP = {"the", "and", "for", "with", "this", "that", "from", "near", "case", "incident", "sighting", "report",
        "reports", "object", "ufo", "uap", "event", "landing", "encounter", "affair"}
CAVEAT = ("These are coincidences in time and place, computed for every report the same way. A bright planet up, "
          "a balloon launch nearby or an overcast sky is context, not an explanation.")


@dataclass
class Subject:
    kind: str                      # event | events | sighting | entity
    label: str
    event_ids: list[int] = field(default_factory=list)
    sighting_ids: list[int] = field(default_factory=list)
    entity_id: int | None = None
    note: str = ""


# ------------------------------------------------------------------ resolving
def _words(text: str) -> list[str]:
    return [w for w in re.findall(r"[a-zà-ÿ0-9][\w'-]+", (text or "").lower()) if len(w) >= 3 and w not in STOP]


async def _event_label(c, eid: int) -> str | None:
    r = await c.fetchrow("SELECT date, place, n_reports FROM events WHERE id=$1", eid)
    if r is None:
        return None
    return f"{r['place'] or 'unknown place'}, {r['date'] or 'undated'}"


async def _sightings_of_events(c, ids: list[int]) -> list[int]:
    return [r["sighting_id"] for r in await c.fetch(
        "SELECT DISTINCT es.sighting_id FROM event_sightings es JOIN sightings s ON s.id=es.sighting_id "
        "WHERE es.event_id = ANY($1::int[]) AND s.review IS DISTINCT FROM 'dropped'", ids)]


async def entity_sightings(c, eid: int) -> tuple[list[int], list[int], str]:
    """Reports on the pages that cite this entity, kept when they name it (a distinctive word of a name), widened
    to the incidents they belong to, and held to the entity's most common year."""
    e = await c.fetchrow("SELECT name, aliases FROM entities WHERE id=$1", eid)
    if e is None:
        return [], [], ""
    names = [e["name"], *(e["aliases"] or [])]
    # proper names only ("Antonio", "Trinity"), not ordinary words such as "crash" or "episode"
    keys = {w.lower() for n in names for w in re.findall(r"\b[A-ZÀ-Þ][\w'-]{3,}", n)
            if w.lower() not in STOP and w.lower() not in MONTHS}
    keys = keys or {w for n in names for w in _words(n) if len(w) >= 4 and not w.isdigit()}
    rows = await c.fetch(
        "WITH pages AS (SELECT DISTINCT v.document_id d, v.page_idx p FROM evidence v LEFT JOIN relations r ON "
        "r.id=v.relation_id WHERE (v.entity_id=$1 OR r.src_id=$1 OR r.dst_id=$1) AND v.page_idx IS NOT NULL) "
        "SELECT s.id, s.year, lower(coalesce(s.location,'') || ' ' || coalesce(s.summary,'') || ' ' || "
        "coalesce(s.quote,'')) AS hay FROM sightings s JOIN pages ON pages.d=s.document_id AND pages.p=s.page_idx "
        "WHERE s.review IS DISTINCT FROM 'dropped'", eid)
    hit = [r for r in rows if any(re.search(rf"(?<!\w){re.escape(k)}(?!\w)", r["hay"]) for k in keys)] if keys else rows
    years = Counter(r["year"] for r in hit if r["year"])
    year = years.most_common(1)[0][0] if years else None
    keep = [r["id"] for r in hit if year is None or r["year"] in (None, year)]
    events = [r["event_id"] for r in await c.fetch(
        "SELECT DISTINCT event_id FROM event_sightings WHERE sighting_id = ANY($1::int[])", keep)]
    note = (f"reports found through the pages citing '{e['name']}'" + (f", held to {year}" if year else "")
            + f": {len(keep)} of {len(rows)} on those pages name it")
    return keep, events, note


async def resolve(repo, query: str) -> dict:
    """{"subject": Subject} or {"choices": [{"query", "label"}]} (or {"error"})."""
    q = (query or "").strip()
    if not q:
        return {"error": "say which incident: an event id (e:123), a sighting (s:456), an entity (entity:789) "
                         "or words such as 'Socorro 1964'"}
    async with repo.db.acquire() as c:
        m = re.fullmatch(r"(?:e|event|events)?\s*[:#]?\s*(\d+(?:\s*,\s*\d+)*)", q, re.I)
        if m and not re.fullmatch(r"(?:19|20)\d\d", q):
            ids = [int(x) for x in re.findall(r"\d+", m.group(1))]
            labels = [await _event_label(c, i) for i in ids]
            if not all(labels):
                return {"error": f"no event {', '.join(str(i) for i, l in zip(ids, labels) if not l)}"}
            return {"subject": Subject("event" if len(ids) == 1 else "events", "; ".join(labels), ids,
                                       await _sightings_of_events(c, ids))}
        m = re.fullmatch(r"(?:s|sighting)\s*[:#]\s*(\d+)", q, re.I)
        if m:
            sid = int(m.group(1))
            s = await c.fetchrow("SELECT id, date, location FROM sightings WHERE id=$1", sid)
            if s is None:
                return {"error": f"no sighting {sid}"}
            ev = await c.fetchval("SELECT event_id FROM event_sightings WHERE sighting_id=$1", sid)
            if ev:
                return {"subject": Subject("event", await _event_label(c, ev), [ev], await _sightings_of_events(c, [ev]),
                                           note=f"the incident that sighting {sid} belongs to")}
            return {"subject": Subject("sighting", f"{s['location'] or 'unknown place'}, {s['date'] or 'undated'}",
                                       [], [sid])}
        m = re.fullmatch(r"(?:entity|ent)\s*[:#]\s*(\d+)", q, re.I)
        if m:
            eid = int(m.group(1))
            name = await c.fetchval("SELECT name FROM entities WHERE id=$1", eid)
            if name is None:
                return {"error": f"no entity {eid}"}
            sids, evs, note = await entity_sightings(c, eid)
            if not sids:
                return {"error": f"no reports found on the pages that cite '{name}'"}
            return {"subject": Subject("entity", name, evs, sids, eid, note)}
        # free text: graph event entities by name, and incidents by place, summary and year
        words = _words(q)
        year = next((int(y) for y in re.findall(r"\b(1[89]\d\d|20\d\d)\b", q)), None)
        names = [w for w in words if not w.isdigit()]
        if not names and year is None:
            return {"error": "give a place, a name or a year"}
        ents = await c.fetch(
            "SELECT e.id, e.name, (SELECT count(*) FROM relations r WHERE r.src_id=e.id OR r.dst_id=e.id) n FROM "
            "entities e WHERE e.type='event' AND (SELECT bool_and(lower(e.name || ' ' || array_to_string(e.aliases,' ')) "
            "LIKE '%' || w || '%') FROM unnest($1::text[]) w) ORDER BY n DESC LIMIT 6", names) if names else []
        evs = await c.fetch(
            "SELECT id, date, place, n_reports FROM events WHERE ($2::int IS NULL OR year=$2) AND "
            "coalesce((SELECT bool_and(lower(coalesce(place,'') || ' ' || coalesce(summary,'')) LIKE '%' || w || '%') "
            "FROM unnest($1::text[]) w), true) ORDER BY n_reports DESC, id LIMIT 8", names, year)
        exact = [e for e in ents if e["name"].lower() == q.lower()]
        if len(exact) == 1 or (len(ents) == 1 and not evs):
            return await resolve(repo, f"entity:{(exact or ents)[0]['id']}")
        if len(evs) == 1 and not ents:
            return await resolve(repo, f"e:{evs[0]['id']}")
        choices = [{"query": f"entity:{e['id']}", "label": f"{e['name']} (graph entity, {e['n']} links)"} for e in ents]
        choices += [{"query": f"e:{r['id']}", "label": f"{r['place'] or 'unknown place'}, {r['date'] or 'undated'} "
                                                       f"(incident {r['id']}, {r['n_reports']} report(s))"} for r in evs]
        if len(evs) > 1:
            choices.append({"query": "e:" + ",".join(str(r["id"]) for r in evs[:6]),
                            "label": "all of these incidents together"})
        return {"choices": choices} if choices else {"error": f"nothing in the library matches '{q}'"}


# ------------------------------------------------------------------ gathering
REPORT_SQL = """
SELECT s.*, d.title AS doc_title, d.author AS doc_author, d.published AS doc_published, d.url AS doc_url,
       c.name AS collection, p.label AS page_label, k.summary AS sky, k.data AS sky_data,
       (SELECT min(es.event_id) FROM event_sightings es WHERE es.sighting_id=s.id) AS event_id
FROM sightings s JOIN documents d ON d.id=s.document_id LEFT JOIN collections c ON c.id=d.collection_id
LEFT JOIN doc_pages p ON p.document_id=s.document_id AND p.idx=s.page_idx
LEFT JOIN sky_checks k ON k.sighting_id=s.id
WHERE s.id = ANY($1::int[]) AND s.review IS DISTINCT FROM 'dropped'
ORDER BY s.date NULLS LAST, d.published NULLS LAST, s.id"""


def source_kind(r: dict) -> str:
    m = r.get("model") or ""
    if m == "catalog: bluebook":
        return "Project Blue Book"
    if m == "geipan csv":
        return "GEIPAN"
    if m == "catalog: nuforc":
        return "NUFORC (self-reported)"
    return "book or document"


def verdict_of(r: dict) -> tuple[str, str]:
    """(verdict as recorded, how it was obtained)."""
    kind = source_kind(r)
    if kind == "Project Blue Book":
        m = re.search(r'Air Force verdict: "([^"]+)"\s*\(([^)]*)\)', r.get("summary") or "")
        return (m.group(1), m.group(2)) if m else ("not read yet", "the case's record card hasn't been read")
    if kind == "GEIPAN":
        grade = r.get("source_class") or "?"
        return (f"class {grade}" + (f": {r['explanation']}" if r.get("explanation") else ""), "GEIPAN case base grade")
    if kind.startswith("NUFORC"):
        return ("none", "NUFORC doesn't adjudicate reports")
    v = r.get("outcome") or "not stated"
    if r.get("explanation"):
        v += f" ({r['explanation']})"
    return v, "as the document states it (extracted by the model, quote located on the page)" \
        if r.get("quote_located") else "as the document states it (extracted by the model)"


def doc_link(r: dict) -> str:
    q = {"p": r["page_idx"]} if r.get("page_idx") is not None else {}
    if r.get("quote"):
        q["q"] = " ".join(r["quote"].split())[:160]
    return f"/doc/{r['document_id']}" + (f"?{urlencode(q)}" if q else "")


def _km(a: dict, b: dict) -> float:
    la1, lo1, la2, lo2 = map(math.radians, (a["lat"], a["lon"], b["lat"], b["lon"]))
    h = math.sin((la2 - la1) / 2) ** 2 + math.cos(la1) * math.cos(la2) * math.sin((lo2 - lo1) / 2) ** 2
    return 6371 * 2 * math.asin(min(1, math.sqrt(h)))


def disagreements(reports: list[dict]) -> list[dict]:
    """Where the reports differ: dates, places, number of objects, verdicts. Computed, nothing written."""
    out = []

    def group(key) -> dict:
        g: dict = defaultdict(list)
        for r in reports:
            v = key(r)
            if v:
                g[v].append(r["n"])
        return g
    for what, key in (("full date", lambda r: r["date"] if r.get("date") and len(r["date"]) == 10 else None),
                      ("year", lambda r: r.get("year")),
                      ("number of objects", lambda r: r.get("object_count")),
                      ("country", lambda r: r.get("country"))):
        g = group(key)
        if len(g) > 1:
            out.append({"what": what, "values": [{"value": str(v), "reports": ns} for v, ns in
                                                 sorted(g.items(), key=lambda kv: -len(kv[1]))]})
    placed = [r for r in reports if r.get("lat") is not None and r.get("lon") is not None
              and r.get("geo_precision") not in ("country", "region")]
    if len(placed) >= 2:
        lat = sorted(r["lat"] for r in placed)[len(placed) // 2]
        lon = sorted(r["lon"] for r in placed)[len(placed) // 2]
        far = [(r, _km(r, {"lat": lat, "lon": lon})) for r in placed]
        far = [(r, d) for r, d in far if d > 50]
        if far:
            out.append({"what": "place (more than 50 km from the middle of the reports)",
                        "values": [{"value": f"{r.get('location') or r.get('geo_label')}: {d:,.0f} km",
                                    "reports": [r["n"]]} for r, d in sorted(far, key=lambda x: -x[1])[:12]]})
    g = group(lambda r: verdict_of(r)[0] if source_kind(r) != "NUFORC (self-reported)" and
              verdict_of(r)[0] not in ("not stated", "not read yet") else None)
    if len(g) > 1:
        out.append({"what": "verdict", "values": [{"value": v, "reports": ns} for v, ns in
                                                  sorted(g.items(), key=lambda kv: -len(kv[1]))]})
    return out


async def people(c, reports: list[dict], limit: int = 30) -> list[dict]:
    """People, organisations and programmes cited on the incident's pages, most pages first."""
    pairs = {(r["document_id"], r["page_idx"]) for r in reports if r.get("page_idx") is not None}
    if not pairs:
        return []
    docs, pages = zip(*pairs)
    rows = await c.fetch(
        "WITH pg AS (SELECT * FROM unnest($1::int[], $2::int[]) AS t(d, p)), "
        "hits AS (SELECT x.eid, v.document_id d, v.page_idx p, r.rel, r.src_id, r.dst_id FROM evidence v "
        "JOIN pg ON pg.d=v.document_id AND pg.p=v.page_idx LEFT JOIN relations r ON r.id=v.relation_id "
        "CROSS JOIN LATERAL unnest(CASE WHEN v.entity_id IS NOT NULL THEN ARRAY[v.entity_id] "
        "ELSE ARRAY[r.src_id, r.dst_id] END) AS x(eid)) "
        "SELECT e.id, e.name, e.type, count(DISTINCT (h.d, h.p)) AS pages, "
        "(array_agg(DISTINCT h.rel) FILTER (WHERE h.rel IS NOT NULL))[1:4] AS rels "
        "FROM hits h JOIN entities e ON e.id=h.eid WHERE e.type IN ('person','org','program') "
        "GROUP BY e.id, e.name, e.type ORDER BY pages DESC, e.name LIMIT $3", list(docs), list(pages), limit)
    return [dict(r) for r in rows]


async def gather(repo, subj: Subject) -> dict:
    async with repo.db.acquire() as c:
        rows = [dict(r) for r in await c.fetch(REPORT_SQL, subj.sighting_ids)]
        rows = rows[:MAX_REPORTS]
        for i, r in enumerate(rows, 1):
            r["n"] = i
            if isinstance(r.get("sky_data"), str):
                r["sky_data"] = json.loads(r["sky_data"])
        who = await people(c, rows)
        page_text = {}
        for r in rows:
            if r.get("page_idx") is not None and (r["document_id"], r["page_idx"]) not in page_text:
                page_text[(r["document_id"], r["page_idx"])] = await c.fetchval(
                    "SELECT text FROM doc_pages WHERE document_id=$1 AND idx=$2", r["document_id"], r["page_idx"]) or ""
    return {"subject": subj, "reports": rows, "people": who, "disagreements": disagreements(rows),
            "pages": page_text, "truncated": len(subj.sighting_ids) > MAX_REPORTS}


# ------------------------------------------------------------------ writing
PROMPT = """You are writing the summary of a case dossier about one UAP incident for a careful researcher.
Below are the numbered reports the library holds about it (from books, government documents and case catalogues).
Write:
1. "summary": 4 to 8 short sentences on what was reported, by whom, when and where, and how sources judged it.
   Every sentence must end with the report number(s) it rests on, like [3] or [2, 5]. Use only facts written in
   the cited reports, with the same names, numbers and dates. Where reports disagree, say so neutrally and cite
   both. No speculation, no outside knowledge, no adjectives such as "famous" or "compelling".
2. "questions": 3 to 6 open questions a researcher could pursue, each with what would settle it (a document,
   a measurement, a witness to find). These are suggestions; do not state new facts in them.

Reports:
{reports}

Reply with JSON only: {{"summary": ["sentence [1]", ...], "questions": ["question — what would settle it", ...]}}"""


def _report_line(r: dict) -> str:
    v, _ = verdict_of(r)
    bits = [f"[{r['n']}] {source_kind(r)}: {r['doc_title']}" + (f" by {r['doc_author']}" if r.get("doc_author") else ""),
            f"date {r.get('date') or 'not given'}" + (f", time {r['time_of_day']}" if r.get("time_of_day") else ""),
            f"place {r.get('location') or '?'}" + (f", {r['country']}" if r.get("country") else ""),
            f"witnesses: {r['witnesses']}" if r.get("witnesses") else "",
            f"objects: {r['object_count']}" if r.get("object_count") else "",
            f"shape: {r['shape']}" if r.get("shape") else "",
            f"duration: {r['duration']}" if r.get("duration") else "",
            f"verdict: {v}",
            f"summary: {' '.join((r.get('summary') or '').split())[:500]}",
            f"quote: \"{' '.join((r.get('quote') or '').split())[:300]}\"" if r.get("quote") else ""]
    return "\n   ".join(b for b in bits if b)


async def write(repo, data: dict, model: str = MODEL) -> dict:
    from . import llm
    from .graph_tools import _json_object
    reports = data["reports"][:MAX_PROMPT]
    if not reports:
        return {"summary": [], "questions": []}
    ref = await llm.resolve(repo, model)
    raw = await llm._retry(lambda: llm.complete(
        ref, [{"role": "user", "content": PROMPT.format(reports="\n\n".join(_report_line(r) for r in reports))}],
        temperature=0, max_tokens=12000, usage_meta=("dossier", None, None)), attempts=3, base=10)
    if not (raw or "").strip():
        raise RuntimeError("the model returned no text for the dossier summary")
    ans = _json_object(raw)
    return {"summary": [str(s).strip() for s in ans.get("summary") or [] if str(s).strip()],
            "questions": [str(s).strip() for s in ans.get("questions") or [] if str(s).strip()]}


# ------------------------------------------------------------------ checking
def _fold(s: str) -> str:
    from .sourcecheck.textmatch import fold
    return fold(s or "")


def specifics(sentence: str) -> list[str]:
    """The checkable parts of a sentence: numbers and names (capitalised words not opening the sentence)."""
    body = re.sub(r"\[[\d,\s]+\]", " ", sentence)
    body = re.sub(r"(\w)['’]s\b", r"\1", body)             # Vallee's -> Vallee
    nums = re.findall(r"\d[\d,.:]*\d|\d", body)
    words = re.findall(r"(?<![.!?]\s)(?<!^)\b([A-ZÀ-Þ][\w'’-]{2,})", body)
    common = {"The", "This", "That", "These", "Those", "Both", "Air", "Force", "Project", "Report", "Reports",
              "Sources", "Some", "Several", "According", "Officer", "Police", "One", "Two", "Three", "Its", "Their",
              "His", "Her", "They", "While", "Although", "However", "Other", "Another"}
    return [n.strip(".,:") for n in nums] + [w for w in words if w not in common]


def check_sentence(sentence: str, reports: dict[int, dict], pages: dict) -> dict:
    """verified: every specific is in the cited reports (and their quotes were found on their pages);
    partial: every specific is on the cited pages but not all in the reports' own fields;
    unsupported: no citation, a citation to no report, or a specific found nowhere cited."""
    from .sourcecheck.textmatch import find_passage
    nums = [int(x) for x in re.findall(r"\d+", " ".join(re.findall(r"\[([\d,\s]+)\]", sentence)))]
    cited = [reports[n] for n in nums if n in reports]
    if not cited:
        return {"verdict": "unsupported", "why": "no citation to a numbered report", "cites": nums}
    fields = " ".join(" ".join(str(r.get(k) or "") for k in (
        "date", "year", "time_of_day", "location", "region", "country", "witnesses", "object_count", "shape", "color",
        "duration", "sensors", "behavior", "outcome", "explanation", "summary", "quote", "doc_title", "doc_author",
        "collection", "case_ref", "source_class")) + " " + verdict_of(r)[0] for r in cited)
    months = {MONTHS[int(r["date"][5:7]) - 1] for r in cited if r.get("date") and len(r["date"]) >= 7
              and r["date"][5:7].isdigit() and 1 <= int(r["date"][5:7]) <= 12}
    near = _fold(fields)
    page = _fold(" ".join(pages.get((r["document_id"], r.get("page_idx")), "") for r in cited))
    missing, on_page = [], []
    for s in specifics(sentence):
        f = _fold(s)
        if s.lower() in months or f in near or (f.isdigit() and len(f) == 2 and any(
                (r.get("date") or "").endswith(f"-{f}") for r in cited)):
            continue
        (on_page if f and f in page else missing).append(s)
    located = all(bool(r.get("quote_located")) or bool(find_passage(pages.get((r["document_id"], r.get("page_idx"))),
                                                                     r.get("quote"))) for r in cited if r.get("quote"))
    if missing:
        return {"verdict": "unsupported", "why": "not in the cited reports or their pages: " + ", ".join(missing[:6]),
                "cites": nums}
    if on_page or not located:
        why = ("found on the cited pages, not in the reports themselves: " + ", ".join(on_page[:6])) if on_page else \
            "a cited report's quote wasn't found on its page"
        return {"verdict": "partial", "why": why, "cites": nums}
    return {"verdict": "verified", "why": "", "cites": nums}


def check(written: dict, data: dict) -> dict:
    by_n = {r["n"]: r for r in data["reports"]}
    kept, dropped = [], []
    for s in written["summary"]:
        res = check_sentence(s, by_n, data["pages"])
        (dropped if res["verdict"] == "unsupported" else kept).append({"text": s, **res})
    counts = Counter(x["verdict"] for x in kept + dropped)
    return {"kept": kept, "dropped": dropped, "counts": dict(counts)}


# ------------------------------------------------------------------ rendering
def _md_cell(s) -> str:
    return " ".join(str(s or "").split()).replace("|", "\\|")


def _cites(text: str) -> str:
    return re.sub(r"\[([\d,\s]+)\]", lambda m: " ".join(f"[[{n.strip()}]](#r{n.strip()})"
                                                        for n in m.group(1).split(",") if n.strip()), text)


def render_markdown(data: dict, written: dict, checked: dict, made: str, model: str) -> str:
    subj: Subject = data["subject"]
    reps = data["reports"]
    kinds = Counter(source_kind(r) for r in reps)
    docs = {r["document_id"]: r for r in reps}
    L = [f"# Dossier: {subj.label}", "",
         f"_Built {made} from the Invisible College library · {len(reps)} report(s) in {len(docs)} source document(s)"
         f" ({', '.join(f'{k} {v}' for k, v in kinds.most_common())})"
         + (" · " + subj.note if subj.note else "")
         + (f" · showing the first {MAX_REPORTS} reports" if data.get("truncated") else "") + "_", ""]
    if subj.event_ids:
        L.append("Incident(s): " + ", ".join(f"[{e}](/atlas?e={e})" for e in subj.event_ids))
        L.append("")
    if subj.entity_id:
        L += [f"Graph entity: [{subj.label}](/graph/entity/{subj.entity_id})", ""]

    L += ["## 1. Summary", "",
          f"_Written by the model ({model}) from the numbered reports below, then checked: each sentence's names, "
          f"numbers and dates must appear in the reports it cites. {checked['counts'].get('verified', 0)} verified, "
          f"{checked['counts'].get('partial', 0)} partly verified (found on the cited page), "
          f"{len(checked['dropped'])} left out._", ""]
    for s in checked["kept"]:
        mark = "" if s["verdict"] == "verified" else " _(partly verified: " + s["why"] + ")_"
        L.append(f"- {_cites(s['text'])}{mark}")
    if not checked["kept"]:
        L.append("- (no sentence passed the check)")
    if checked["dropped"]:
        L += ["", "Left out by the check:"]
        L += [f"- ~~{_md_cell(s['text'])}~~ — {s['why']}" for s in checked["dropped"]]

    L += ["", "## 2. Reports", "",
          "| # | Source | Date · time | Place | Witnesses | Description | Verdict | Links |",
          "|---|---|---|---|---|---|---|---|"]
    for r in reps:
        v, _ = verdict_of(r)
        src = f"{source_kind(r)}: {r['doc_title']}" + (f" ({r['doc_author']})" if r.get("doc_author") else "")
        if r.get("page_label"):
            src += f", p. {r['page_label']}"
        L.append(f"| <a id=\"r{r['n']}\"></a>{r['n']} | {_md_cell(src)} | {_md_cell(r.get('date') or 'undated')}"
                 f"{' · ' + _md_cell(r['time_of_day']) if r.get('time_of_day') else ''} | "
                 f"{_md_cell(', '.join(x for x in (r.get('location'), r.get('country')) if x))} | "
                 f"{_md_cell(r.get('witnesses'))[:160]} | {_md_cell(r.get('summary'))[:300]} | {_md_cell(v)} | "
                 f"[page]({doc_link(r)}) · [atlas](/atlas?s={r['id']}) |")

    L += ["", "## 3. Official verdicts", ""]
    off = [r for r in reps if source_kind(r) in ("Project Blue Book", "GEIPAN")]
    stated = [r for r in reps if source_kind(r) == "book or document" and r.get("outcome")]
    if off:
        L += ["| Source | Case | Verdict | How it was obtained |", "|---|---|---|---|"]
        for r in off:
            v, how = verdict_of(r)
            L.append(f"| {source_kind(r)} | [{_md_cell(r.get('case_ref'))}]({doc_link(r)}) | {_md_cell(v)} | "
                     f"{_md_cell(how)} |")
    else:
        L.append("No case catalogue (Project Blue Book, GEIPAN) holds this incident in the library.")
    if stated:
        g = Counter(verdict_of(r)[0] for r in stated)
        L += ["", "What the documents state: " + "; ".join(f"{v} ({n} report{'s' if n > 1 else ''})"
                                                         for v, n in g.most_common()) + "."]
    nuf = sum(1 for r in reps if source_kind(r).startswith("NUFORC"))
    if nuf:
        L += ["", f"{nuf} NUFORC report(s): self-reported, never adjudicated."]

    L += ["", "## 4. Sky, weather and other context", "", f"_{CAVEAT}_", ""]
    checked_reps = [r for r in reps if r.get("sky")]
    timed = [r for r in checked_reps if not str((r.get("sky_data") or {}).get("basis", "")).startswith(("date only",
                                                                                                       "approximate:"))]
    shown = timed or checked_reps
    skipped = len(checked_reps) - len(shown)
    groups: dict = {}
    for r in shown:                      # reports with the same reading share one line
        groups.setdefault(r["sky"], []).append(r)
    for sky, rs in groups.items():
        d = rs[0].get("sky_data") or {}
        extra = []
        for k, label in (("weather", "weather"), ("radiosondes", "weather balloons"), ("fireballs", "fireballs")):
            st = (d.get(k) or {}).get("status") if isinstance(d.get(k), dict) else None
            if st and st != "checked":
                extra.append(f"{label}: {st}")
        refs = ", ".join(f"[{r['n']}](#r{r['n']})" for r in rs[:12]) + (" …" if len(rs) > 12 else "")
        L.append(f"- Report{'s' if len(rs) > 1 else ''} {refs} ({_md_cell(rs[0].get('date'))}; time basis: "
                 f"{_md_cell(d.get('basis') or '?')}): {_md_cell(sky)}" + (f" _({'; '.join(extra)})_" if extra else ""))
    if skipped:
        L.append(f"- _{skipped} more report(s) give no clock time; their checks used an assumed hour and are left "
                 f"out here because reports with a stated time exist._")
    if not checked_reps:
        L.append("No report of this incident has a sky check (they need a full date and a place on the map).")

    L += ["", "## 5. People, organisations and programmes", ""]
    if data["people"]:
        L += ["Cited on the same pages as the reports (most pages first). Being cited on a page doesn't make "
              "someone a witness; follow the link for their links and quotes.", ""]
        for p in data["people"]:
            rels = ", ".join(x for x in (p.get("rels") or []) if x)
            L.append(f"- [{_md_cell(p['name'])}](/graph/entity/{p['id']}) ({p['type']}) · {p['pages']} page(s)"
                     + (f" · e.g. {rels}" if rels else ""))
    else:
        L.append("No people or organisations from the graph are cited on these pages.")

    L += ["", "## 6. Where the sources disagree", ""]
    if data["disagreements"]:
        for d in data["disagreements"]:
            vals = "; ".join(f"{_md_cell(v['value'])} (report{'s' if len(v['reports']) > 1 else ''} "
                             + ", ".join(f"[{n}](#r{n})" for n in v["reports"][:12])
                             + (" …" if len(v["reports"]) > 12 else "") + ")" for v in d["values"][:10])
            L.append(f"- **{d['what']}**: {vals}")
    else:
        L.append("No differences in date, place, number of objects or verdict among the reports.")

    L += ["", "## 7. Open questions", "", "_Suggestions from the model, not findings._", ""]
    L += [f"- {_md_cell(q)}" for q in written["questions"]] or ["- (none suggested)"]

    L += ["", "## 8. Sources", ""]
    for d in sorted(docs.values(), key=lambda r: (r.get("doc_published") or "9999", r["doc_title"])):
        L.append(f"- [{_md_cell(d['doc_title'])}](/doc/{d['document_id']})"
                 + (f", {_md_cell(d['doc_author'])}" if d.get("doc_author") else "")
                 + (f", {_md_cell(d['doc_published'])}" if d.get("doc_published") else "")
                 + (f" · collection: {_md_cell(d['collection'])}" if d.get("collection") else "")
                 + (f" · <{d['doc_url']}>" if d.get("doc_url") else ""))
    return "\n".join(L) + "\n"


def _inline(s: str) -> str:
    s = _html.escape(s, quote=False)
    s = re.sub(r"&lt;a id=&quot;(r\d+)&quot;&gt;&lt;/a&gt;|&lt;a id=\"(r\d+)\"&gt;&lt;/a&gt;",
               lambda m: f'<a id="{m.group(1) or m.group(2)}"></a>', s)
    s = re.sub(r"&lt;(https?://[^&\s]+)&gt;", lambda m: f'<a href="{m.group(1)}" rel="noreferrer">{m.group(1)}</a>', s)
    s = re.sub(r"\[\[(\d+)\]\]\((#r\d+)\)", r'<a class="cite" href="\2">[\1]</a>', s)
    s = re.sub(r"\[([^\]]+)\]\(((?:/|#|https?://)[^)\s]*)\)",
               lambda m: f'<a href="{m.group(2).replace(chr(34), "%22")}">{m.group(1)}</a>', s)
    s = re.sub(r"~~(.+?)~~", r"<del>\1</del>", s)
    s = re.sub(r"\*\*(.+?)\*\*", r"<b>\1</b>", s)
    s = re.sub(r"(?<![\w*])_(.+?)_(?![\w*])", r"<i>\1</i>", s)
    return s


def markdown_to_html(md: str) -> str:
    """The small Markdown subset render_markdown writes: headings, paragraphs, lists, tables, links, emphasis."""
    out, table, in_list = [], None, False
    for line in md.splitlines() + [""]:
        if line.startswith("|"):
            cells = [c.strip().replace("\\|", "|") for c in re.split(r"(?<!\\)\|", line.strip())[1:-1]]
            if table is None:
                table = [cells]
            elif not all(re.fullmatch(r":?-+:?", c) for c in cells):
                table.append(cells)
            continue
        if table is not None:
            out.append("<table><thead><tr>" + "".join(f"<th>{_inline(c)}</th>" for c in table[0]) + "</tr></thead><tbody>"
                       + "".join("<tr>" + "".join(f"<td>{_inline(c)}</td>" for c in row) + "</tr>" for row in table[1:])
                       + "</tbody></table>")
            table = None
        if line.startswith("- "):
            if not in_list:
                out.append("<ul>")
                in_list = True
            out.append(f"<li>{_inline(line[2:])}</li>")
            continue
        if in_list:
            out.append("</ul>")
            in_list = False
        if m := re.match(r"(#{1,3}) (.*)", line):
            n = len(m.group(1))
            out.append(f"<h{n}>{_inline(m.group(2))}</h{n}>")
        elif line.strip():
            out.append(f"<p>{_inline(line)}</p>")
    return "\n".join(out)


HTML_PAGE = """<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{title}</title><style>
body {{ font: 15px/1.55 Georgia, "Times New Roman", serif; max-width: 980px; margin: 0 auto; padding: 24px 16px 60px;
  color: #1d1d1b; background: #fbfaf7 }}
h1 {{ font: 700 26px/1.2 "Helvetica Neue", Arial, sans-serif }} h2 {{ font: 700 17px "Helvetica Neue", Arial, sans-serif;
  margin-top: 28px; border-bottom: 1px solid #ddd; padding-bottom: 4px }}
table {{ border-collapse: collapse; width: 100%; font-size: 13px }} th, td {{ border-bottom: 1px solid #e3e1da;
  padding: 4px 6px; text-align: left; vertical-align: top }} a {{ color: #1f5f8f }} del {{ color: #8a8a85 }}
a.cite {{ font-size: 12px; text-decoration: none }}
@media (prefers-color-scheme: dark) {{ body {{ background: #161615; color: #e8e6e0 }} a {{ color: #8cbce6 }}
  th, td {{ border-color: #333 }} }}
</style>{body}"""


def slugify(s: str) -> str:
    return re.sub(r"-+", "-", re.sub(r"[^a-z0-9]+", "-", s.lower())).strip("-")[:60] or "dossier"


# ------------------------------------------------------------------ building
async def build(repo, rag, workspace: Path, query: str, model: str = MODEL, created_by: str = "dossier",
                progress=None) -> dict:
    """Resolve, gather, write, check, render and keep one dossier. Returns {"choices"} when the query is ambiguous."""
    async def say(m):
        if progress:
            await progress(m)
    r = await resolve(repo, query)
    if "subject" not in r:
        return r
    subj: Subject = r["subject"]
    await say(f"gathering the reports for {subj.label}…")
    data = await gather(repo, subj)
    if not data["reports"]:
        return {"error": f"no reports found for {subj.label}"}
    await say(f"{len(data['reports'])} report(s); writing the summary with {model}…")
    written = await write(repo, data, model)
    checked = check(written, data)
    made = datetime.now().strftime("%Y-%m-%d %H:%M")
    md = render_markdown(data, written, checked, made, model)
    slug = slugify(subj.label.split(";")[0])
    out = workspace / "dossiers"
    out.mkdir(parents=True, exist_ok=True)
    (out / f"{slug}.md").write_text(md)
    (out / f"{slug}.html").write_text(HTML_PAGE.format(title=_html.escape(f"Dossier: {subj.label}"),
                                                       body=markdown_to_html(md)))
    (out / f"{slug}.json").write_text(json.dumps({
        "query": query, "label": subj.label, "kind": subj.kind, "event_ids": subj.event_ids,
        "entity_id": subj.entity_id, "reports": len(data["reports"]), "made": made, "model": model,
        "check": checked["counts"], "dropped": len(checked["dropped"])}, indent=1))
    doc_id = None
    if rag is not None:
        from .sources import Page, Source
        coll = await repo.ensure_collection(COLLECTION, "reports", description="Case dossiers: everything the library "
                                            "holds on one incident, cited and checked.")
        doc_id, _ = await rag.ingest_source(
            Source(title=f"Dossier: {subj.label}", kind="report", pages=[Page("dossier", md)],
                   published=datetime.now().date().isoformat(),
                   meta={"dossier": slug, "query": query, "event_ids": subj.event_ids, "check": checked["counts"]}),
            f"dossier:{slug}", ["dossier"], created_by, coll.id)
    await say(f"dossier saved: {out / (slug + '.md')}")
    return {"slug": slug, "label": subj.label, "path": str(out / f"{slug}.md"), "html": str(out / f"{slug}.html"),
            "doc_id": doc_id, "reports": len(data["reports"]), "check": checked["counts"],
            "dropped": [d["text"] for d in checked["dropped"]], "markdown": md}


def list_dossiers(workspace: Path) -> list[dict]:
    out = []
    for f in sorted((workspace / "dossiers").glob("*.json"), key=lambda p: p.stat().st_mtime, reverse=True):
        try:
            out.append({"slug": f.stem, **json.loads(f.read_text())})
        except (OSError, ValueError):
            continue
    return out


# ------------------------------------------------------------------ agent tool
@tool("case_dossier", "Build a case dossier on one incident: every report across books, government documents and "
      "case catalogues (Blue Book, GEIPAN, NUFORC), the official verdicts side by side, sky and weather checks, "
      "people cited on the same pages, where sources disagree, and open questions. The summary is cited to the "
      "numbered reports and checked; failing sentences are left out. Saved as a library document in 'Dossiers'. "
      "Give an incident id (e:123), several (e:1,2), a sighting (s:456), a graph entity (entity:789) or words "
      "such as 'Socorro 1964'; ambiguous words return choices to pick from.",
      {"incident": {"type": "string", "description": "e:<id>, e:<id>,<id>, s:<sighting id>, entity:<id>, or words"},
       "model": {"type": "string", "description": "Model for the summary (default small)"}},
      required=["incident"], summary_keys=("incident",))
async def case_dossier(ctx: ToolContext, incident: str, model: str = MODEL) -> str:
    res = await build(ctx.repo, ctx.rag, ctx.workspace, incident, model, created_by=ctx.agent.name if ctx.agent else
                      "dossier")
    if "choices" in res:
        return "Several incidents match; call again with one of these:\n" + "\n".join(
            f"- {c['query']}: {c['label']}" for c in res["choices"])
    if "error" in res:
        raise ToolError(res["error"])
    c = res["check"]
    return truncate(f"Dossier on {res['label']}: {res['reports']} report(s), saved as library doc {res['doc_id']} "
                    f"({res['path']}). Summary check: {c.get('verified', 0)} verified, {c.get('partial', 0)} partly, "
                    f"{len(res['dropped'])} left out.\n\n" + res["markdown"])
