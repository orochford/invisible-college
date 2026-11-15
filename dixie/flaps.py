"""Flaps: bursts of reports close in place and time, found from the sightings table.

Method (a grid scan against a local baseline, so dense places and busy sources don't pass for flaps):
1. Reports with a full date and a precise place (town, site, grid or coordinates) are put in grid cells about
   eps_km across and in days.
2. For every occupied cell-day, the local count is the reports in the 3×3 block of cells around it within
   ±eps_days.
3. The baseline is the same block's reporting rate over ±BASE_YEARS years, leaving out ±GAP_DAYS around the day,
   counting only the sources present in the local window and only the days those sources cover. Comparing a
   place with itself handles population and each source's intake; it does not handle a source whose intake
   jumps everywhere at once, which is flagged separately ("source-wide spike").
4. A cell-day is significant when the local count is at least MIN_REPORTS, at least RATIO× the expected count,
   and its Poisson tail probability is below ALPHA. Significant cell-days that touch (neighbouring cells, within
   eps_days) form one flap; its reports are those counted in its windows.
Each flap records its sources, how many of its reports retell the same incident (events table), shapes,
outcomes and what it coincides with (rocket launches, Starlink launches, CNEOS fireballs, meteor-shower peaks,
4 July / New Year in the US). Coincidence is not explanation; the page says so.
"""
from __future__ import annotations

import asyncio
import bisect
import json
import math
import re
import time
from collections import Counter, defaultdict
from datetime import date, datetime, timedelta, timezone

EPS_KM = 50.0
EPS_DAYS = 3
MIN_REPORTS = 5
RATIO = 4.0
ALPHA = 1e-5
BASE_YEARS = 3
GAP_DAYS = 30
PRECISE = ("place", "coordinates", "grid")

TABLES = """
CREATE TABLE IF NOT EXISTS flap_runs (
    id SERIAL PRIMARY KEY, created_at TIMESTAMPTZ NOT NULL DEFAULT now(), params JSONB NOT NULL DEFAULT '{}',
    n_points INTEGER NOT NULL, n_flaps INTEGER NOT NULL, seconds REAL, notes JSONB NOT NULL DEFAULT '{}');
CREATE TABLE IF NOT EXISTS flaps (
    id SERIAL PRIMARY KEY, run_id INTEGER NOT NULL REFERENCES flap_runs(id) ON DELETE CASCADE,
    name TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '', named_by TEXT NOT NULL DEFAULT '',
    start_date TEXT NOT NULL, end_date TEXT NOT NULL, days INTEGER NOT NULL,
    lat DOUBLE PRECISION, lon DOUBLE PRECISION, radius_km REAL, place TEXT NOT NULL DEFAULT '',
    country TEXT, n_reports INTEGER NOT NULL, n_incidents INTEGER NOT NULL, n_documents INTEGER NOT NULL,
    n_sources INTEGER NOT NULL, kind TEXT NOT NULL, expected REAL, ratio REAL, p REAL, source_wide REAL,
    stats JSONB NOT NULL DEFAULT '{}', created_at TIMESTAMPTZ NOT NULL DEFAULT now());
CREATE TABLE IF NOT EXISTS flap_reports (
    flap_id INTEGER NOT NULL REFERENCES flaps(id) ON DELETE CASCADE,
    sighting_id INTEGER NOT NULL REFERENCES sightings(id) ON DELETE CASCADE,
    typicality REAL NOT NULL DEFAULT 0, PRIMARY KEY (flap_id, sighting_id));
CREATE INDEX IF NOT EXISTS flap_reports_sighting ON flap_reports(sighting_id);
"""

SQL = """
SELECT s.id, s.date, s.lat, s.lon, s.location, s.region, s.country, s.shape, s.outcome, s.explanation,
       s.summary, s.document_id, coalesce(c.name, '(no collection)') AS coll,
       (d.source LIKE 'catalog://%' OR d.source LIKE 'geipan://%') AS catalogue,
       (SELECT min(es.event_id) FROM event_sightings es WHERE es.sighting_id = s.id) AS event_id
FROM sightings s JOIN documents d ON d.id = s.document_id LEFT JOIN collections c ON c.id = d.collection_id
WHERE s.review IS DISTINCT FROM 'dropped' AND s.lat IS NOT NULL AND s.lon IS NOT NULL
  AND s.date ~ '^\\d{4}-\\d{2}-\\d{2}$' AND s.geo_precision = ANY($1::text[])"""

US = {"usa", "us", "united states", "united states of america", "u.s.", "u.s.a."}


async def ensure_tables(repo) -> None:
    async with repo.db.acquire() as c:
        await c.execute(TABLES)


async def load(repo) -> list[dict]:
    async with repo.db.acquire() as c:
        rows = [dict(r) for r in await c.fetch(SQL, list(PRECISE))]
    out = []
    for r in rows:
        try:
            r["day"] = date.fromisoformat(r["date"]).toordinal()
        except ValueError:
            continue
        if -90 <= r["lat"] <= 90 and -180 <= r["lon"] <= 180:
            out.append(r)
    return out


def _cell(lat: float, lon: float, size_deg: float) -> tuple[int, int]:
    i = math.floor(lat / size_deg)
    row_lat = (i + 0.5) * size_deg
    width = size_deg / max(0.1, math.cos(math.radians(row_lat)))     # cells keep roughly the same width in km
    return i, math.floor(lon / width)


def _neighbours(cell: tuple[int, int]):
    i, j = cell
    for di in (-1, 0, 1):
        for dj in (-1, 0, 1):
            yield i + di, j + dj


def _poisson_sf(k: int, mu: float) -> float:
    """P(X >= k) for X ~ Poisson(mu)."""
    if k <= 0:
        return 1.0
    if mu <= 0:
        return 0.0
    try:
        from scipy.stats import poisson
        return float(poisson.sf(k - 1, mu))
    except Exception:          # scipy missing: sum the head of the distribution
        term, total = math.exp(-mu), 0.0
        for x in range(k):
            total += term
            term *= mu / (x + 1)
        return max(0.0, 1.0 - total)


def km(lat1, lon1, lat2, lon2) -> float:
    p1, p2 = math.radians(lat1), math.radians(lat2)
    a = math.sin((p2 - p1) / 2) ** 2 + math.cos(p1) * math.cos(p2) * math.sin(math.radians(lon2 - lon1) / 2) ** 2
    return 6371 * 2 * math.asin(min(1.0, math.sqrt(a)))


def scan(rows: list[dict], eps_km: float = EPS_KM, eps_days: int = EPS_DAYS, min_reports: int = MIN_REPORTS,
         ratio: float = RATIO, alpha: float = ALPHA) -> dict:
    """Find flaps. Returns {"flaps": [{members, core, expected, ...}], "params": ..., "n_points": ...}."""
    size = eps_km / 111.0
    span = {}                                           # collection -> (first day, last day)
    for r in rows:
        a, b = span.get(r["coll"], (r["day"], r["day"]))
        span[r["coll"]] = (min(a, r["day"]), max(b, r["day"]))
    by_cell: dict = defaultdict(lambda: defaultdict(list))       # cell -> coll -> sorted days
    members: dict = defaultdict(list)                   # (cell, day) -> row indexes
    for k, r in enumerate(rows):
        r["cell"] = _cell(r["lat"], r["lon"], size)
        by_cell[r["cell"]][r["coll"]].append(r["day"])
        members[(r["cell"], r["day"])].append(k)
    for cells in by_cell.values():
        for days in cells.values():
            days.sort()

    def count(cell, coll, lo, hi) -> int:
        days = by_cell.get(cell, {}).get(coll)
        return bisect.bisect_right(days, hi) - bisect.bisect_left(days, lo) if days else 0

    base_days = BASE_YEARS * 365
    sig: dict = {}
    for (cell, day), idx in members.items():
        block = list(_neighbours(cell))
        colls = {c for nb in block for c in by_cell.get(nb, {})}
        local_by = {c: sum(count(nb, c, day - eps_days, day + eps_days) for nb in block) for c in colls}
        local = sum(local_by.values())
        if local < min_reports:
            continue
        present = [c for c, n in local_by.items() if n]
        # baseline: same block, same sources, ±BASE_YEARS minus ±GAP_DAYS, clipped to the sources' coverage
        lo, hi = day - base_days, day + base_days
        cov_lo = max(lo, min(span[c][0] for c in present))
        cov_hi = min(hi, max(span[c][1] for c in present))
        n_days = max(0, cov_hi - cov_lo + 1) - max(0, min(cov_hi, day + GAP_DAYS) - max(cov_lo, day - GAP_DAYS) + 1)
        if n_days < 365:                               # too little history to judge against
            continue
        base = sum(count(nb, c, cov_lo, cov_hi) - count(nb, c, max(cov_lo, day - GAP_DAYS), min(cov_hi, day + GAP_DAYS))
                   for nb in block for c in present)
        expected = base / n_days * (2 * eps_days + 1)
        p = _poisson_sf(local, expected)
        if local >= ratio * max(expected, 0.25) and p < alpha:
            sig[(cell, day)] = {"local": local, "expected": expected, "p": p}

    # join significant cell-days that touch (neighbouring cells, within eps_days)
    keys = sorted(sig, key=lambda k: (k[1], k[0]))
    parent = {k: k for k in keys}

    def find(k):
        while parent[k] != k:
            parent[k] = parent[parent[k]]
            k = parent[k]
        return k
    by_day: dict = defaultdict(list)
    for k in keys:
        by_day[k[1]].append(k)
    for k in keys:
        cell, day = k
        for d in range(day - eps_days, day + 1):
            for other in by_day.get(d, ()):
                if other != k and abs(other[0][0] - cell[0]) <= 1 and abs(other[0][1] - cell[1]) <= 1:
                    parent[find(other)] = find(k)
    groups: dict = defaultdict(list)
    for k in keys:
        groups[find(k)].append(k)

    flaps = []
    for core in groups.values():
        idx = set()
        for cell, day in core:
            for nb in _neighbours(cell):
                for d in range(day - eps_days, day + eps_days + 1):
                    idx.update(members.get((nb, d), ()))
        mem = [rows[i] for i in sorted(idx)]
        if len(mem) < min_reports:
            continue
        exp = 0.0
        cells = {nb for cell, _ in core for nb in _neighbours(cell)}
        d0, d1 = min(r["day"] for r in mem), max(r["day"] for r in mem)
        colls = {r["coll"] for r in mem}
        lo, hi = d0 - base_days, d1 + base_days
        cov_lo = max(lo, min(span[c][0] for c in colls))
        cov_hi = min(hi, max(span[c][1] for c in colls))
        n_days = max(1, (cov_hi - cov_lo + 1) - (min(cov_hi, d1 + GAP_DAYS) - max(cov_lo, d0 - GAP_DAYS) + 1))
        base = sum(count(nb, c, cov_lo, cov_hi) - count(nb, c, max(cov_lo, d0 - GAP_DAYS), min(cov_hi, d1 + GAP_DAYS))
                   for nb in cells for c in colls)
        exp = base / n_days * (d1 - d0 + 1)
        flaps.append({"members": mem, "core": core, "expected": exp, "ratio": len(mem) / max(exp, 0.25),
                      "p": _poisson_sf(len(mem), exp), "d0": d0, "d1": d1})
    flaps.sort(key=lambda f: -len(f["members"]))
    return {"flaps": flaps, "n_points": len(rows), "n_cell_days": len(members), "n_significant": len(sig),
            "params": {"eps_km": eps_km, "eps_days": eps_days, "min_reports": min_reports, "ratio": ratio,
                       "alpha": alpha, "base_years": BASE_YEARS, "gap_days": GAP_DAYS, "precision": list(PRECISE)},
            "source_days": _source_days(rows)}


def _source_days(rows: list[dict]) -> dict:
    out: dict = defaultdict(Counter)
    for r in rows:
        out[r["coll"]][r["day"]] += 1
    return out


def source_wide(source_days: dict, coll: str, d0: int, d1: int) -> float | None:
    """How unusual the source's own total was over these days, anywhere: ratio to its ±1-year rate."""
    days = source_days.get(coll) or {}
    inside = sum(days.get(d, 0) for d in range(d0, d1 + 1))
    around = sum(n for d, n in days.items() if d0 - 365 <= d <= d1 + 365 and not d0 - GAP_DAYS <= d <= d1 + GAP_DAYS)
    n_days = 730 + (d1 - d0 + 1) - (d1 - d0 + 1 + 2 * GAP_DAYS)
    if around == 0 or n_days <= 0:
        return None
    return inside / (around / n_days * (d1 - d0 + 1))


# ------------------------------------------------------------------ what a flap coincides with
def coincidences(lat: float, lon: float, d0: int, d1: int, country: str | None) -> list[dict]:
    out: list[dict] = []
    start, end = date.fromordinal(d0), date.fromordinal(d1)
    try:
        from .skycheck import _launches
        launches, sites = _launches()
        t0 = datetime(start.year, start.month, start.day, tzinfo=timezone.utc) - timedelta(days=1)
        t1 = datetime(end.year, end.month, end.day, 23, 59, tzinfo=timezone.utc)
        lo = bisect.bisect_left(launches, (t0 - timedelta(days=2),))
        hi = bisect.bisect_right(launches, (t1, "~"))
        for when, vehicle, name, site in launches[lo:hi]:
            starlink = "starlink" in f"{name} {vehicle}".lower()
            loc = sites.get(site)
            dist = km(lat, lon, *loc) if loc else None
            if when >= t0 and dist is not None and dist <= 1500:
                out.append({"kind": "rocket launch", "what": f"{vehicle or name} from {site}", "km": round(dist),
                            "when": when.isoformat()[:16]})
            elif starlink:
                out.append({"kind": "Starlink launch", "what": f"{name} ({vehicle})", "km": round(dist) if dist else None,
                            "when": when.isoformat()[:16], "note": "satellite trains are visible widely for days"})
    except Exception as exc:
        out.append({"kind": "not checked", "what": f"launch log unavailable: {type(exc).__name__}"})
    if start >= date(1988, 4, 15):
        try:
            from .skycontext import fireballs
            for f in fireballs():
                if start - timedelta(days=1) <= f["utc"].date() <= end and km(lat, lon, f["lat"], f["lon"]) <= 1000:
                    out.append({"kind": "fireball", "what": f"CNEOS bolide, {f['energy'] or '?'}×10¹⁰ J radiated",
                                "km": round(km(lat, lon, f["lat"], f["lon"])), "when": f["utc"].isoformat()[:16]})
        except Exception as exc:
            out.append({"kind": "not checked", "what": f"fireball data unavailable: {type(exc).__name__}"})
    try:
        from .skycheck import showers_on
        seen = set()
        for d in range(d0, d1 + 1):
            for s in showers_on(date.fromordinal(d)):
                if abs(s["days_from_peak"]) <= 2 and s["zhr"] >= 20 and s["name"] not in seen:
                    seen.add(s["name"])
                    out.append({"kind": "meteor shower peak", "what": f"{s['name']} (ZHR {s['zhr']})",
                                "when": s["peak"]})
    except Exception:
        pass
    if (country or "").strip().lower() in US or (country or "").strip().upper() == "USA":
        for d in range(d0, d1 + 1):
            dd = date.fromordinal(d)
            if (dd.month, dd.day) in ((7, 3), (7, 4), (7, 5)):
                out.append({"kind": "holiday", "what": "4 July (fireworks, sky lanterns)", "when": dd.isoformat()})
                break
            if (dd.month, dd.day) in ((12, 31), (1, 1)):
                out.append({"kind": "holiday", "what": "New Year (fireworks, sky lanterns)", "when": dd.isoformat()})
                break
    return out[:30]


# ------------------------------------------------------------------ describing a flap
def describe(f: dict, source_days: dict) -> dict:
    mem = f["members"]
    lat = sum(r["lat"] for r in mem) / len(mem)
    lon = sum(r["lon"] for r in mem) / len(mem)
    mid = (f["d0"] + f["d1"]) / 2
    dists = sorted(km(lat, lon, r["lat"], r["lon"]) for r in mem)
    radius = dists[int(0.9 * (len(dists) - 1))]
    srcs = Counter(r["coll"] for r in mem)
    docs = {r["document_id"] for r in mem}
    incidents = {("e", r["event_id"]) if r["event_id"] else ("s", r["id"]) for r in mem}
    places = Counter(", ".join(x for x in (r["location"], r["region"]) if x) for r in mem if r["location"])
    country = Counter(r["country"] for r in mem if r["country"]).most_common(1)
    country = country[0][0] if country else None
    # catalogues (NUFORC, GEIPAN, Blue Book) file separate reports, even when one document holds many of them
    catalogue = all(r.get("catalogue") for r in mem)
    if len(srcs) > 1:
        kind = "multi-source"
    elif len(docs) == 1 and not catalogue:
        kind = "one document"            # a single list or account in one book or file
    else:
        kind = "single source"
    wide = None
    if len(srcs) == 1:
        wide = source_wide(source_days, next(iter(srcs)), f["d0"], f["d1"])

    def typ(r):     # closeness to the flap's centre in space (eps_km units) and time (eps_days units)
        return math.hypot(km(lat, lon, r["lat"], r["lon"]) / EPS_KM, (r["day"] - mid) / max(1, EPS_DAYS))
    ranked = sorted(mem, key=typ)
    outcomes = Counter((r["outcome"] or "not stated") for r in mem)
    return {"lat": lat, "lon": lon, "radius_km": radius, "start": date.fromordinal(f["d0"]).isoformat(),
            "end": date.fromordinal(f["d1"]).isoformat(), "days": f["d1"] - f["d0"] + 1,
            "place": places.most_common(1)[0][0] if places else "", "places": places.most_common(5),
            "country": country, "n_reports": len(mem), "n_incidents": len(incidents), "n_documents": len(docs),
            "sources": srcs.most_common(), "kind": kind, "source_wide": wide,
            "shapes": Counter((r["shape"] or "").lower() for r in mem if r["shape"]).most_common(6),
            "outcomes": outcomes.most_common(), "explanations": Counter(r["explanation"] for r in mem
                                                                          if r["explanation"]).most_common(5),
            "typical": [r["id"] for r in ranked[:10]],
            "typicality": {r["id"]: round(1 / (1 + typ(r)), 4) for r in mem},
            "examples": [re.sub(r"\s+", " ", r["summary"] or "")[:220] for r in ranked[:6]],
            "coincidences": coincidences(lat, lon, f["d0"], f["d1"], country)}


NAME_PROMPT = """Name this burst of UFO/UAP reports (a "flap") by place and date, in at most 9 plain words, \
e.g. "Lights over Phoenix, Arizona, 13 March 1997" or "Belgian triangle reports, Eupen, November 1989". Use \
the most common place; mention what was described only if the reports agree. Don't speculate about causes. Then \
one neutral sentence on what the reports describe.

Dates: {start} to {end} ({n} reports, {sources})
Places: {places}
Shapes: {shapes}
Example reports:
{examples}

Reply with JSON only: {{"name": "...", "description": "..."}}"""


async def name_flaps(repo, described: list[dict], model: str = "small", concurrency: int = 4) -> None:
    from . import llm
    from .graph_tools import _json_object
    ref = await llm.resolve(repo, model)
    sem = asyncio.Semaphore(concurrency)

    async def one(d: dict) -> None:
        prompt = NAME_PROMPT.format(start=d["start"], end=d["end"], n=d["n_reports"],
                                    sources=", ".join(f"{c} {n}" for c, n in d["sources"]),
                                    places="; ".join(f"{p} ({n})" for p, n in d["places"]) or "?",
                                    shapes=", ".join(f"{s} ({n})" for s, n in d["shapes"]) or "not stated",
                                    examples="\n".join(f"- {e}" for e in d["examples"]))
        async with sem:
            try:
                raw = await llm._retry(lambda: llm.complete(ref, [{"role": "user", "content": prompt}], temperature=0,
                                                            max_tokens=4000, usage_meta=("flaps", None, None)),
                                       attempts=3, base=10)
                ans = _json_object(raw) if raw.strip() else {}
            except Exception as exc:
                ans = {"_error": f"{type(exc).__name__}: {exc}"}
        name = " ".join(str(ans.get("name") or "").split())[:100]
        if name:
            d.update(name=name, description=" ".join(str(ans.get("description") or "").split())[:400],
                     named_by=f"model ({ref.label})")
        else:
            d.update(name=f"{d['place'] or 'unplaced'}, {d['start']}", description="",
                     named_by="place and date (the model gave no name"
                              + (f": {ans['_error']}" if ans.get("_error") else "") + ")")
    await asyncio.gather(*(one(d) for d in described))


async def store(repo, res: dict, described: list[dict], seconds: float) -> int:
    async with repo.db.acquire() as c:
        async with c.transaction():
            run = await c.fetchval(
                "INSERT INTO flap_runs(params, n_points, n_flaps, seconds, notes) VALUES($1::jsonb,$2,$3,$4,$5::jsonb) "
                "RETURNING id", json.dumps(res["params"]), res["n_points"], len(described), seconds,
                json.dumps({"cell_days": res["n_cell_days"], "significant_cell_days": res["n_significant"],
                            "sensitivity": res.get("sensitivity")}))
            for d, f in zip(described, res["flaps"]):
                fid = await c.fetchval(
                    "INSERT INTO flaps(run_id,name,description,named_by,start_date,end_date,days,lat,lon,radius_km,"
                    "place,country,n_reports,n_incidents,n_documents,n_sources,kind,expected,ratio,p,source_wide,stats) "
                    "VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22::jsonb) "
                    "RETURNING id", run, d.get("name", ""), d.get("description", ""), d.get("named_by", ""),
                    d["start"], d["end"], d["days"], d["lat"], d["lon"], d["radius_km"], d["place"], d["country"],
                    d["n_reports"], d["n_incidents"], d["n_documents"], len(d["sources"]), d["kind"], f["expected"],
                    f["ratio"], f["p"], d["source_wide"],
                    json.dumps({k: d[k] for k in ("sources", "shapes", "outcomes", "explanations", "typical",
                                                  "coincidences", "places")}, default=str))
                await c.executemany("INSERT INTO flap_reports(flap_id, sighting_id, typicality) VALUES($1,$2,$3)",
                                    [(fid, sid, t) for sid, t in d["typicality"].items()])
            # keep the newest three runs
            await c.execute("DELETE FROM flap_runs WHERE id NOT IN (SELECT id FROM flap_runs ORDER BY id DESC LIMIT 3)")
    return run


async def build(repo, eps_km: float = EPS_KM, eps_days: int = EPS_DAYS, model: str = "small",
                sensitivity: bool = True, name: bool = True, progress=None) -> dict:
    async def say(m):
        if progress:
            await progress(m)
    t = time.monotonic()
    await ensure_tables(repo)
    rows = await load(repo)
    await say(f"{len(rows)} report(s) with a full date and a precise place")
    res = scan(rows, eps_km, eps_days)
    await say(f"{res['n_significant']} significant cell-day(s) of {res['n_cell_days']} → {len(res['flaps'])} flap(s)")
    if sensitivity:
        sens = {}
        for ek, ed in ((25, 1), (eps_km, eps_days), (100, 7)):
            if (ek, ed) == (eps_km, eps_days):
                sens[f"{ek:g} km / {ed} d"] = len(res["flaps"])
                continue
            sens[f"{ek:g} km / {ed} d"] = len(scan(rows, ek, ed)["flaps"])
        res["sensitivity"] = sens
        await say("sensitivity: " + ", ".join(f"{k}: {v}" for k, v in sens.items()))
    described = [describe(f, res["source_days"]) for f in res["flaps"]]
    if name and described:
        await say(f"naming {len(described)} flap(s)…")
        await name_flaps(repo, described, model)
    run = await store(repo, res, described, time.monotonic() - t)
    return {"run": run, "flaps": len(described), "points": len(rows), "seconds": round(time.monotonic() - t, 1),
            "sensitivity": res.get("sensitivity"), "top": described[:10]}


# ------------------------------------------------------------------ reading
async def latest(repo) -> tuple[dict | None, list[dict]]:
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        run = await c.fetchrow("SELECT * FROM flap_runs ORDER BY id DESC LIMIT 1")
        if run is None:
            return None, []
        rows = await c.fetch("SELECT * FROM flaps WHERE run_id=$1 ORDER BY n_reports DESC", run["id"])
    return dict(run), [dict(r) for r in rows]


async def flap_ids(repo, flap: int) -> list[int]:
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        return [r["sighting_id"] for r in await c.fetch("SELECT sighting_id FROM flap_reports WHERE flap_id=$1", flap)]
