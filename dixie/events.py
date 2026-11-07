"""Events: sightings that describe the same incident, grouped across documents and collections.

Two sightings are put in the same event when any one of these holds:
  1. the same case reference (Blue Book or AARO case number, GEIPAN id), after normalising spaces and dashes;
  2. the same full date (YYYY-MM-DD), and both placed precisely (a town, grid reference or coordinates) within
     75 km of each other;
  3. the same full date and the same specific place name (first words of the place, same country, ignoring
     the region and country themselves), for rows that couldn't be geocoded precisely;
Case references only count when they look like real case ids: numbering local to one document ("Incident 4",
"Case 17") is ignored, and the same reference on dates more than a day apart doesn't join. Sightings without a
full date are grouped only by case reference; otherwise each is its own event. An event can be one incident or
a local wave on one day (several witnesses around Portland on 4 July 1947); its reports say which. The
rules are conservative: two reports of one incident with different dates or vague places stay apart,
rather than two incidents being merged. Every event records which rule joined it (match_basis).
Rebuilding replaces the table, so event ids change between builds; sightings keep theirs.
"""
from __future__ import annotations

import math
import re
from collections import Counter, defaultdict
from datetime import date, timedelta

from .geocode import clean_place

PRECISE = {"place", "grid", "coordinates"}


class _UF:
    def __init__(self) -> None:
        self.p: dict[int, int] = {}
        self.why: dict[int, set[str]] = defaultdict(set)

    def find(self, x: int) -> int:
        self.p.setdefault(x, x)
        while self.p[x] != x:
            self.p[x] = self.p[self.p[x]]
            x = self.p[x]
        return x

    def union(self, a: int, b: int, why: str) -> None:
        ra, rb = self.find(a), self.find(b)
        if ra != rb:
            self.p[rb] = ra
            self.why[ra] |= self.why.pop(rb, set())
        self.why[ra].add(why)


def _km(a: dict, b: dict) -> float:
    p1, p2 = math.radians(a["lat"]), math.radians(b["lat"])
    dp, dl = p2 - p1, math.radians(b["lon"] - a["lon"])
    h = math.sin(dp / 2) ** 2 + math.cos(p1) * math.cos(p2) * math.sin(dl / 2) ** 2
    return 6371 * 2 * math.asin(math.sqrt(h))


_LOCAL_REF = re.compile(r"^(?:case|caseno|incident|item|sighting|report|no|number|ref|serial|enclosure|tab|"
                        r"annex|exhibit|page|para|paragraph|attachment|appendix)?\d{1,4}[a-z]?$")


def case_key(ref: str | None) -> str | None:
    """A case reference that means the same case in any document (GEIPAN 1979-03-12345, a Blue Book case
    number with its prefix, an AARO case id). None for numbering local to one document ("Incident 4",
    "Case 17", "item 3"), which would otherwise join unrelated reports."""
    if not ref:
        return None
    k = re.sub(r"[\s\-_./#:]+", "", ref.lower())
    if _LOCAL_REF.match(k):
        return None
    k = re.sub(r"^(case|caseno|no|number|ref)", "", k)
    return k if len(k) >= 5 and re.search(r"\d", k) and re.search(r"[a-z]|\d{5,}", k) else None


def place_key(r: dict) -> str | None:
    """First words of a specific place name. None when the place is only a region or country ("New Mexico",
    "France"): two reports on one day in the same state are not the same incident on that basis alone."""
    p = clean_place(r.get("location")).lower()
    broad = set(re.findall(r"[a-z]{3,}", f"{r.get('region') or ''} {r.get('country') or ''}".lower()))
    broad |= {"area", "state", "county", "province", "region", "country", "the", "and", "near", "over", "sky", "unknown"}
    words = [w for w in re.findall(r"[a-z]{3,}", p) if w not in broad]
    if not words:
        return None
    return " ".join(words[:2]) + "|" + (r.get("country") or "").lower()


def _compatible(a: str | None, b: str | None) -> bool:
    """'1955' and '1955-11' agree; '1955-11' and '1955-12' don't; a missing date agrees with anything."""
    a, b = (a or "").strip(), (b or "").strip()
    return not a or not b or a.startswith(b) or b.startswith(a)


def _full_date(s: str | None) -> date | None:
    m = re.match(r"^(\d{4})-(\d{2})-(\d{2})$", (s or "").strip())
    if not m:
        return None
    try:
        return date(int(m.group(1)), int(m.group(2)), int(m.group(3)))
    except ValueError:
        return None


def group(rows: list[dict], joins: list[tuple[int, int]] | None = None) -> list[tuple[list[dict], set[str]]]:
    """Cluster sighting rows into events. Returns [(members, match reasons)]. joins: sighting-id pairs a
    model confirmed as the same incident."""
    uf = _UF()
    for r in rows:
        uf.find(r["id"])
    have = {r["id"] for r in rows}
    for a, b in joins or []:
        if a in have and b in have:
            uf.union(a, b, "model-confirmed same incident")
    by_case: dict[str, list[dict]] = defaultdict(list)
    by_day: dict[date, list[dict]] = defaultdict(list)
    for r in rows:
        if (k := case_key(r.get("case_ref"))):
            by_case[k].append(r)
        if (d := _full_date(r.get("date"))):
            r["_day"] = d
            by_day[d].append(r)
    for k, rs in by_case.items():
        # Under one reference, reports join per date. A file number can cover many incidents
        # ("4AF-1208-I"), so rows with only a year or month join only if the reference has a single date.
        dated: dict[date, list[dict]] = defaultdict(list)
        vague = []
        for r in rs:
            (dated[d].append(r) if (d := _full_date(r.get("date"))) else vague.append(r))
        for d, group_ in dated.items():
            for r in group_[1:]:
                uf.union(group_[0]["id"], r["id"], "same case reference")
        if len(dated) <= 1:
            anchor = next(iter(dated.values()), [None])[0] or (vague[0] if vague else None)
            for r in vague:
                if anchor is not None and r is not anchor and _compatible(anchor.get("date"), r.get("date")):
                    uf.union(anchor["id"], r["id"], "same case reference")
    for d, rs in by_day.items():
        for i, a in enumerate(rs):
            for b in rs[i + 1:]:
                if None not in (a.get("lat"), a.get("lon"), b.get("lat"), b.get("lon")) and \
                        a.get("geo_precision") in PRECISE and b.get("geo_precision") in PRECISE:
                    km = _km(a, b)
                    if km <= 75:
                        uf.union(a["id"], b["id"], "same date, within 75 km")
                elif (pa := place_key(a)) and pa == place_key(b):
                    uf.union(a["id"], b["id"], "same date and place name")
    clusters: dict[int, list[dict]] = defaultdict(list)
    for r in rows:
        clusters[uf.find(r["id"])].append(r)
    return [(members, uf.why.get(root, set())) for root, members in clusters.items()]


def _summarise(members: list[dict]) -> dict:
    records = [m for m in members if m.get("collection_kind") != "books"]
    lead = max(records or members, key=lambda m: (m.get("geo_precision") in PRECISE, len(m.get("summary") or "")))
    dates = Counter(m["date"] for m in members if m.get("date"))
    placed = [m for m in members if m.get("lat") is not None and m.get("lon") is not None]
    precise = [m for m in placed if m.get("geo_precision") in PRECISE]
    pool = precise or placed
    outcomes = Counter(m["outcome"] for m in members if m.get("outcome"))
    if len(outcomes) > 1:
        outcome = "mixed: " + ", ".join(f"{k} {n}" for k, n in outcomes.most_common())
    else:
        outcome = next(iter(outcomes), None)
    if records:
        earliest = min(records, key=lambda m: (m.get("year") or 9999, m["document_id"]))
    else:
        earliest = min(members, key=lambda m: (_pub(m.get("published")) or 9999, m["document_id"]))
    return {"date": dates.most_common(1)[0][0] if dates else None,
            "year": next((m["year"] for m in members if m.get("year")), None),
            "place": lead.get("location") or lead.get("region") or lead.get("country"),
            "country": lead.get("country"),
            "lat": sum(m["lat"] for m in pool) / len(pool) if pool else None,
            "lon": sum(m["lon"] for m in pool) / len(pool) if pool else None,
            "n_reports": len(members), "n_documents": len({m["document_id"] for m in members}),
            "n_collections": len({m.get("collection") for m in members}),
            "has_record": bool(records), "earliest_document_id": earliest["document_id"],
            "outcome": outcome, "summary": lead.get("summary") or ""}


def _pub(p: str | None) -> int | None:
    m = re.search(r"\b(1[6-9]\d\d|20\d\d)\b", p or "")
    return int(m.group(1)) if m else None


async def build_events(repo, progress=None) -> dict:
    async with repo.db.acquire() as c:
        rows = [dict(r) for r in await c.fetch(
            "SELECT s.id, s.document_id, s.case_ref, s.date, s.year, s.location, s.region, s.country, s.lat, s.lon, "
            "s.geo_precision, s.summary, s.outcome, c.name AS collection, c.kind AS collection_kind, d.published "
            "FROM sightings s JOIN documents d ON d.id=s.document_id LEFT JOIN collections c ON c.id=d.collection_id "
            "WHERE s.review IS DISTINCT FROM 'dropped'")]
    async with repo.db.acquire() as c:
        joins = [(r["a"], r["b"]) for r in await c.fetch("SELECT a, b FROM event_reviews WHERE same")]
    clusters = group(rows, joins)
    async with repo.db.acquire() as c:
        async with c.transaction():
            await c.execute("DELETE FROM events")
            for members, why in clusters:
                e = _summarise(members)
                eid = await c.fetchval(
                    "INSERT INTO events(date,year,place,country,lat,lon,n_reports,n_documents,n_collections,"
                    "has_record,earliest_document_id,outcome,summary,match_basis) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,"
                    "$10,$11,$12,$13,$14) RETURNING id",
                    e["date"], e["year"], e["place"], e["country"], e["lat"], e["lon"], e["n_reports"],
                    e["n_documents"], e["n_collections"], e["has_record"], e["earliest_document_id"], e["outcome"],
                    e["summary"], "; ".join(sorted(why)))
                await c.executemany("INSERT INTO event_sightings(event_id, sighting_id) VALUES($1,$2)",
                                    [(eid, m["id"]) for m in members])
    multi = [m for m, _ in clusters if len({x["document_id"] for x in m}) > 1]
    res = {"sightings": len(rows), "events": len(clusters), "multi_document": len(multi),
           "cross_collection": sum(1 for m in multi if len({x.get("collection") for x in m}) > 1)}
    if progress:
        await progress(f"{res['events']} events from {res['sightings']} sightings; {res['multi_document']} reported "
                       f"in more than one document, {res['cross_collection']} across collections")
    return res


async def query_events(db, min_documents: int = 1, text: str | None = None, year_from: int | None = None,
                       year_to: int | None = None, cross_collection: bool = False, limit: int = 50) -> list[dict]:
    cond, args = ["n_documents >= $1"], [min_documents]
    if text:
        args.append(f"%{text}%")
        cond.append(f"(e.summary || ' ' || coalesce(e.place,'')) ILIKE ${len(args)}")
    if year_from:
        args.append(year_from)
        cond.append(f"e.year >= ${len(args)}")
    if year_to:
        args.append(year_to)
        cond.append(f"e.year <= ${len(args)}")
    if cross_collection:
        cond.append("e.n_collections > 1")
    async with db.acquire() as c:
        rows = await c.fetch(f"SELECT e.*, d.title AS earliest_document FROM events e LEFT JOIN documents d "
                             f"ON d.id=e.earliest_document_id WHERE {' AND '.join(cond)} "
                             f"ORDER BY e.n_documents DESC, e.year NULLS LAST, e.id LIMIT {int(limit)}", *args)
        total = await c.fetchval(f"SELECT count(*) FROM events e WHERE {' AND '.join(cond)}", *args)
    out = [dict(r) for r in rows]
    for r in out:
        r["_total"] = total
    return out


async def event_members(db, event_id: int) -> list[dict]:
    async with db.acquire() as c:
        return [dict(r) for r in await c.fetch(
            "SELECT s.*, d.title AS document, c.name AS collection, k.summary AS sky FROM event_sightings es "
            "JOIN sightings s ON s.id=es.sighting_id JOIN documents d ON d.id=s.document_id "
            "LEFT JOIN collections c ON c.id=d.collection_id LEFT JOIN sky_checks k ON k.sighting_id=s.id "
            "WHERE es.event_id=$1 ORDER BY s.year NULLS LAST, s.document_id", event_id)]


# ------------------------------------------------------------------ near-miss review
GENERIC = {"near", "over", "from", "miles", "mile", "north", "south", "east", "west", "northeast", "northwest",
           "southeast", "southwest", "county", "city", "town", "lake", "river", "mountain", "mountains", "area",
           "state", "states", "united", "field", "base", "force", "army", "naval", "station", "airport", "park",
           "road", "highway", "route", "valley", "beach", "island", "point", "home", "farm", "ranch", "vicinity",
           "about", "approximately", "outside", "between", "along", "above", "unknown", "unnamed", "several"}

REVIEW_PROMPT = """Each numbered item is a pair of UFO/UAP sighting reports from different documents, on the same date.
Decide for each pair whether both describe THE SAME INCIDENT: the same observation by the same witness(es), or one
event seen from nearby places at the same time (for example one fireball seen across a region).

Answer SAME only when the places and descriptions clearly match one incident. Answer different when they are:
- separate sightings in the same wave or the same city on that day (different witnesses, times or objects);
- the same place but clearly different times or different objects;
- too vague to tell.

{pairs}

Reply with JSON only: {{"same": [numbers of the pairs that are the same incident]}}"""


def _tokens(place: str | None) -> set[str]:
    return {w for w in re.findall(r"[a-z]{4,}", clean_place(place).lower()) if w not in GENERIC}


async def near_miss_pairs(repo, max_pairs: int = 1500) -> list[tuple[dict, dict, str]]:
    """Event pairs on the same full date, not joined, that look related: within 150 km, or sharing a
    distinctive place word. Skips pairs already reviewed. Closest first."""
    async with repo.db.acquire() as c:
        evs = [dict(r) for r in await c.fetch(
            "SELECT e.id, e.date, e.lat, e.lon, e.country, min(s.id) AS rep, array_agg(DISTINCT s.document_id) docs, "
            "array_agg(s.location) places, array_agg(left(s.summary, 220)) sums, array_agg(s.id) ids "
            "FROM events e JOIN event_sightings es ON es.event_id=e.id JOIN sightings s ON s.id=es.sighting_id "
            "WHERE e.date ~ '^\\d{4}-\\d{2}-\\d{2}$' GROUP BY e.id")]
        done = {(r["a"], r["b"]) for r in await c.fetch("SELECT a, b FROM event_reviews")}
    by_day: dict[str, list[dict]] = defaultdict(list)
    for e in evs:
        e["tok"] = set().union(*[_tokens(p) for p in e["places"]]) if e["places"] else set()
        by_day[e["date"]].append(e)
    out = []
    for day, es in by_day.items():
        for i, a in enumerate(es):
            for b in es[i + 1:]:
                if set(a["docs"]) == set(b["docs"]) and len(a["docs"]) == 1:
                    continue                 # two rows of one document were already kept apart by extraction
                if a["country"] and b["country"] and a["country"].lower() != b["country"].lower():
                    continue
                key = (min(a["rep"], b["rep"]), max(a["rep"], b["rep"]))
                if key in done:
                    continue
                km = _km(a, b) if a["lat"] is not None and b["lat"] is not None else None
                shared = a["tok"] & b["tok"]
                if (km is not None and km <= 150) or shared:
                    why = (f"{km:.0f} km apart" if km is not None else "") + \
                          (("; " if km is not None else "") + "both mention " + ", ".join(sorted(shared)[:3])
                           if shared else "")
                    out.append((a, b, why, km if km is not None else 999))
    out.sort(key=lambda x: x[3])
    return [(a, b, why) for a, b, why, _ in out[:max_pairs]]


def _describe(e: dict) -> str:
    places = "; ".join(dict.fromkeys(p for p in e["places"] if p))[:200] or "place not stated"
    sums = " / ".join(dict.fromkeys(s for s in e["sums"] if s))[:420]
    return f"{places} — {sums}"


async def review_near_misses(repo, model: str = "small", max_pairs: int = 1500, batch: int = 15,
                             concurrency: int = 6, progress=None) -> dict:
    """Ask a model about near-miss pairs, record its decisions, and rebuild events with the confirmed joins."""
    import asyncio
    import json as _json
    from . import llm
    pairs = await near_miss_pairs(repo, max_pairs)
    if not pairs:
        if progress:
            await progress("no near-miss pairs left to review")
        return {"pairs": 0, "same": 0}
    ref = await llm.resolve(repo, model)
    sem = asyncio.Semaphore(concurrency)
    decided: list[tuple[int, int, bool]] = []
    errors = 0

    async def ask(chunk):
        nonlocal errors
        text = "\n".join(f"{i + 1}. {a['date']}\n   A: {_describe(a)}\n   B: {_describe(b)}"
                         for i, (a, b, _) in enumerate(chunk))
        async with sem:
            try:
                raw = await llm._retry(lambda: llm.complete(ref, [{"role": "user", "content":
                                                                   REVIEW_PROMPT.format(pairs=text)}],
                                                            temperature=0, max_tokens=6000,
                                                            usage_meta=("events_review", None, None)),
                                       attempts=4, base=15.0)
                m = re.search(r"\{[\s\S]*\}", re.sub(r"<think>[\s\S]*?</think>", "", raw or ""))
                same = {int(x) for x in (_json.loads(m.group(0)).get("same") or [])} if m else None
            except Exception:
                same = None
        if same is None:
            errors += 1
            return
        for i, (a, b, _) in enumerate(chunk):
            decided.append((min(a["rep"], b["rep"]), max(a["rep"], b["rep"]), (i + 1) in same))

    chunks = [pairs[i:i + batch] for i in range(0, len(pairs), batch)]
    for n in range(0, len(chunks), concurrency * 4):
        await asyncio.gather(*(ask(ch) for ch in chunks[n:n + concurrency * 4]))
        if progress:
            await progress(f"reviewed {min(len(pairs), (n + concurrency * 4) * batch)}/{len(pairs)} pairs, "
                           f"{sum(1 for d in decided if d[2])} the same incident")
    async with repo.db.acquire() as c:
        await c.executemany("INSERT INTO event_reviews(a, b, same, model) VALUES($1,$2,$3,$4) "
                            "ON CONFLICT (a, b) DO UPDATE SET same=EXCLUDED.same, model=EXCLUDED.model, at=now()",
                            [(a, b, same, ref.label) for a, b, same in decided])
    built = await build_events(repo, progress=progress)
    return {"pairs": len(pairs), "reviewed": len(decided), "same": sum(1 for d in decided if d[2]),
            "failed_batches": errors, **built}
