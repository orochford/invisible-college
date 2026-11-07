"""More context for a report's time and place: fireballs, weather balloons and the weather.

Added to each sky check (sky_checks.data) under three keys, each with its own source, window and status. A
source that couldn't be read is recorded as "not checked", never as "nothing found".

fireballs  NASA/JPL CNEOS fireball database (US government sensors, bolides since 15 April 1988; public).
           Kept: fireballs within 24 h and 1,500 km, for context. Flagged ("match") only when the report gives a
           clock time: within 60 minutes of it and closer than the fireball's horizon distance (sqrt(2·R·h) for
           its altitude h, 30 km when unknown: about 620 km). Only the largest bolides are in it, so "none" means
           no large recorded fireball, not no meteor. Reports before 1988 are "not covered".
radiosondes  NOAA IGRA v2 station list (public domain): stations within 200 km that were active that year. Actual
           launch times are only in very large per-station files, so times come from the standard synoptic
           schedule: releases about an hour before 00 and 12 UTC (and 06/18 UTC at stations averaging four a
           day), from 1957 on. A balloon climbs for 90-120 minutes, bursts at 25-35 km and its remains fall for
           about 40 more, so a report from 1 h before to 2 h after a nominal hour, within 200 km (stratospheric
           winds carry balloons 100-250 km while they are aloft), is flagged as "scheduled launch in window".
           Before 1957, or at stations with fewer than ~1.5 soundings a day, launch hours are unknown and nothing
           is flagged.
weather    NOAA ISD-Lite hourly surface observations (public domain; NOAA Open Data on AWS): the nearest station
           within 100 km with an observation within 2 h of the report's clock time. Cloud cover (oktas or
           cover codes), sky obscured, temperature and dew point (spread of 1 °C or less: fog or mist likely),
           precipitation, wind. ISD-Lite has no visibility field. Coverage before the 1970s is thin.
Hour-sensitive results (fireball match, balloon window, weather) are only computed for reports with a clock time;
date-only and approximate-time reports get status "no clock time".
"""
from __future__ import annotations

import bisect
import csv
import gzip
import io
import json
import math
import time
from datetime import datetime, timedelta, timezone
from functools import lru_cache
from pathlib import Path

import httpx

from .skycheck import _km, data_dir

UA = {"User-Agent": "dixie-research-tool/1.0 (UAP literature research; non-commercial)"}
CNEOS = "https://ssd-api.jpl.nasa.gov/fireball.api?req-loc=true&req-alt=true"
IGRA_LIST = "https://www.ncei.noaa.gov/pub/data/igra/igra2-station-list.txt"
ISD_HISTORY = "https://www.ncei.noaa.gov/pub/data/noaa/isd-history.csv"
ISD_LITE = "https://noaa-isd-pds.s3.amazonaws.com/isd-lite/data/{year}/{usaf}-{wban}-{year}.gz"

FIREBALL_START = datetime(1988, 4, 15, tzinfo=timezone.utc)
FIREBALL_MINUTES = 60
FIREBALL_CONTEXT_KM, FIREBALL_CONTEXT_H = 1500, 24
BALLOON_KM = 200
BALLOON_BEFORE_H, BALLOON_AFTER_H = 1.0, 2.0      # around the nominal synoptic hour
WEATHER_KM, WEATHER_MAX_MIN = 100, 120
FOG_SPREAD_C = 1.0
CLOUDY = {7, 8, 15, 16, 17, 18, 19}
OBSCURED = {9, 10}
COVER_TEXT = {0: "clear", 1: "1 okta", 2: "2 oktas", 3: "3 oktas", 4: "4 oktas", 5: "5 oktas", 6: "6 oktas",
              7: "7 oktas (broken)", 8: "overcast", 9: "sky obscured", 10: "partly obscured", 11: "thin scattered",
              12: "scattered", 13: "dark scattered", 14: "thin broken", 15: "broken", 16: "dark broken",
              17: "thin overcast", 18: "overcast", 19: "dark overcast"}
CHECKS = ("fireball", "balloon", "weather")
VERSION = 1


def _get(url: str, timeout: float = 120) -> bytes | None:
    """GET politely; None on 404 (no such file), raises on anything else."""
    r = httpx.get(url, timeout=timeout, follow_redirects=True, headers=UA)
    if r.status_code == 404:
        return None
    r.raise_for_status()
    return r.content


def _cached(name: str, url: str, max_age_days: float = 30) -> Path:
    f = data_dir() / name
    if not f.exists() or time.time() - f.stat().st_mtime > max_age_days * 86400:
        body = _get(url)
        if body is None:
            raise FileNotFoundError(url)
        f.write_bytes(body)
    return f


def clock_time(basis: str | None) -> bool:
    """Was the check made at a time the report states (not a part of the day, not the 22:00 default)?"""
    b = basis or ""
    return bool(b) and "date only" not in b and not b.startswith("approximate") and "no sunrise or sunset" not in b


# ------------------------------------------------------------------ fireballs
@lru_cache(maxsize=1)
def fireballs() -> list[dict]:
    f = _cached("cneos-fireballs.json", CNEOS, max_age_days=7)
    raw = json.loads(f.read_text())
    idx = {k: i for i, k in enumerate(raw["fields"])}
    out = []
    for row in raw.get("data") or []:
        g = lambda k: row[idx[k]] if k in idx else None
        if g("lat") is None or g("lon") is None:
            continue
        lat = float(g("lat")) * (1 if g("lat-dir") == "N" else -1)
        lon = float(g("lon")) * (1 if g("lon-dir") == "E" else -1)
        when = datetime.strptime(g("date"), "%Y-%m-%d %H:%M:%S").replace(tzinfo=timezone.utc)
        out.append({"utc": when, "lat": lat, "lon": lon, "alt": float(g("alt")) if g("alt") else None,
                    "energy": float(g("energy")) if g("energy") else None,
                    "impact_kt": float(g("impact-e")) if g("impact-e") else None})
    out.sort(key=lambda x: x["utc"])
    return out


def horizon_km(alt_km: float | None) -> float:
    h = alt_km if alt_km and alt_km > 0 else 30.0
    return math.sqrt(2 * 6371 * h)


def fireball_check(utc: datetime, lat: float, lon: float, clock: bool) -> dict:
    out: dict = {"source": "NASA/JPL CNEOS fireball database", "window": f"±{FIREBALL_MINUTES} min, within the "
                 "fireball's horizon distance", "covered": utc >= FIREBALL_START}
    if not out["covered"]:
        out["status"] = "not covered (database starts 1988-04-15)"
        return out
    try:
        fb = fireballs()
    except Exception as exc:
        return {**out, "status": f"not checked: {type(exc).__name__}"}
    times = [f["utc"] for f in fb]
    lo = bisect.bisect_left(times, utc - timedelta(hours=FIREBALL_CONTEXT_H))
    hi = bisect.bisect_right(times, utc + timedelta(hours=FIREBALL_CONTEXT_H))
    near = []
    for f in fb[lo:hi]:
        km = _km(lat, lon, f["lat"], f["lon"])
        if km <= FIREBALL_CONTEXT_KM:
            near.append({"utc": f["utc"].isoformat(timespec="minutes"), "km": round(km),
                         "minutes": round((utc - f["utc"]).total_seconds() / 60), "alt_km": f["alt"],
                         "horizon_km": round(horizon_km(f["alt"])), "energy_1e10J": f["energy"],
                         "impact_kt": f["impact_kt"]})
    near.sort(key=lambda x: abs(x["minutes"]))
    out["near"] = near
    if not clock:
        out["status"] = "no clock time"
        out["match"] = None
    else:
        out["status"] = "checked"
        out["match"] = any(abs(x["minutes"]) <= FIREBALL_MINUTES and x["km"] <= x["horizon_km"] for x in near)
    return out


# ------------------------------------------------------------------ radiosondes
@lru_cache(maxsize=1)
def igra_stations() -> list[dict]:
    f = _cached("igra2-station-list.txt", IGRA_LIST)
    out = []
    for line in f.read_text(errors="replace").splitlines():
        if len(line) < 88:
            continue
        try:
            first, last, nobs = int(line[72:76]), int(line[77:81]), int(line[82:88])
            out.append({"id": line[0:11], "lat": float(line[12:20]), "lon": float(line[21:30]),
                        "name": line[41:71].strip(), "first": first, "last": last,
                        "per_day": nobs / (max(1, last - first + 1) * 365.25)})
        except ValueError:
            continue
    return [s for s in out if abs(s["lat"]) <= 90 and abs(s["lon"]) <= 180 and not (s["lat"] == 0 and s["lon"] == 0)]


def nominal_hours(per_day: float) -> list[int] | None:
    if per_day >= 3.0:
        return [0, 6, 12, 18]
    if per_day >= 1.5:
        return [0, 12]
    return None


def balloon_check(utc: datetime, lat: float, lon: float, clock: bool) -> dict:
    out: dict = {"source": "NOAA IGRA v2 station list; WMO synoptic schedule (scheduled, not confirmed launches)",
                 "window": f"within {BALLOON_KM} km, {BALLOON_BEFORE_H:g} h before to {BALLOON_AFTER_H:g} h after "
                           "a nominal 00/12 UTC sounding"}
    try:
        st = igra_stations()
    except Exception as exc:
        return {**out, "status": f"not checked: {type(exc).__name__}"}
    near = []
    for s in st:
        if not s["first"] <= utc.year <= s["last"] or abs(s["lat"] - lat) > 2.5:
            continue
        km = _km(lat, lon, s["lat"], s["lon"])
        if km <= BALLOON_KM:
            near.append({"id": s["id"], "name": s["name"], "km": round(km), "per_day": round(s["per_day"], 1)})
    near.sort(key=lambda x: x["km"])
    out["stations"] = near[:5]
    if not clock:
        return {**out, "status": "no clock time", "match": None}
    if utc.year < 1957:
        return {**out, "status": "launch hours unknown before 1957", "match": None}
    best = None
    for s in near:
        hours = nominal_hours(s["per_day"])
        if not hours:
            continue
        for day in (utc.date() - timedelta(days=1), utc.date(), utc.date() + timedelta(days=1)):
            for h in hours:
                nom = datetime(day.year, day.month, day.day, h, tzinfo=timezone.utc)
                d = (utc - nom).total_seconds() / 3600
                if -BALLOON_BEFORE_H <= d <= BALLOON_AFTER_H and (best is None or s["km"] < best["km"]):
                    best = {**s, "nominal_utc": nom.isoformat(timespec="minutes"), "hours_after": round(d, 1)}
    timed = [s for s in near if nominal_hours(s["per_day"])]
    out["status"] = "checked" if timed else ("no station within range" if not near else "launch hours unknown")
    out["match"] = bool(best) if timed else None
    if best:
        out["launch"] = best
    return out


# ------------------------------------------------------------------ weather
@lru_cache(maxsize=1)
def isd_stations() -> list[dict]:
    f = _cached("isd-history.csv", ISD_HISTORY)
    out = []
    with open(f, newline="", encoding="utf-8", errors="replace") as fh:
        for row in csv.DictReader(fh):
            try:
                lat, lon = float(row["LAT"]), float(row["LON"])
                if lat == 0 and lon == 0:
                    continue
                out.append({"usaf": row["USAF"], "wban": row["WBAN"], "name": row["STATION NAME"].strip(),
                            "lat": lat, "lon": lon, "begin": row["BEGIN"], "end": row["END"]})
            except (ValueError, KeyError):
                continue
    return out


def _isd_dir() -> Path:
    d = data_dir() / "isd-lite"
    d.mkdir(parents=True, exist_ok=True)
    return d


def isd_year(usaf: str, wban: str, year: int) -> list[tuple] | None:
    """The station-year's observations [(utc, temp, dew, cover, p1, p6, wind)], cached; None if NOAA has no file."""
    f = _isd_dir() / f"{usaf}-{wban}-{year}.gz"
    miss = f.with_suffix(".missing")
    if miss.exists():
        return None
    if not f.exists():
        body = _get(ISD_LITE.format(usaf=usaf, wban=wban, year=year), timeout=60)
        time.sleep(0.2)                                   # be polite to the bucket
        if body is None:
            miss.write_text("")
            return None
        f.write_bytes(body)
    rows = []
    with gzip.open(io.BytesIO(f.read_bytes()), "rt", errors="replace") as fh:
        for line in fh:
            p = line.split()
            if len(p) < 12:
                continue
            try:
                v = [int(x) for x in p[:12]]
            except ValueError:
                continue
            when = datetime(v[0], v[1], v[2], v[3], tzinfo=timezone.utc)
            m = lambda x, s=10: None if x == -9999 else x / s
            rows.append((when, m(v[4]), m(v[5]), None if v[9] == -9999 else v[9], m(v[10]), m(v[11]),
                         m(v[8])))
    return rows


def weather_check(utc: datetime, lat: float, lon: float, clock: bool) -> dict:
    out: dict = {"source": "NOAA ISD-Lite hourly surface observations",
                 "window": f"nearest station within {WEATHER_KM} km, observation within {WEATHER_MAX_MIN} min"}
    if not clock:
        return {**out, "status": "no clock time"}
    try:
        st = isd_stations()
    except Exception as exc:
        return {**out, "status": f"not checked: {type(exc).__name__}"}
    ymd = utc.strftime("%Y%m%d")
    cands = []
    for s in st:
        if abs(s["lat"] - lat) > 1.0 or not (s["begin"] <= ymd <= s["end"]):
            continue
        km = _km(lat, lon, s["lat"], s["lon"])
        if km <= WEATHER_KM:
            cands.append((km, s))
    if not cands:
        return {**out, "status": "no station within range"}
    cands.sort(key=lambda x: x[0])
    errors = 0
    for km, s in cands[:3]:
        try:
            rows = isd_year(s["usaf"], s["wban"], utc.year)
        except Exception:
            errors += 1
            continue
        if not rows:
            continue
        times = [r[0] for r in rows]
        i = bisect.bisect_left(times, utc)
        best = min((rows[j] for j in (i - 1, i) if 0 <= j < len(rows)), key=lambda r: abs((r[0] - utc).total_seconds()),
                   default=None)
        if best is None or abs((best[0] - utc).total_seconds()) > WEATHER_MAX_MIN * 60:
            continue
        when, temp, dew, cover, p1, p6, wind = best
        out.update(status="checked", station=f"{s['name']} ({s['usaf']}-{s['wban']})", km=round(km),
                   obs_utc=when.isoformat(timespec="minutes"), minutes=round((utc - when).total_seconds() / 60),
                   temp_c=temp, dewpoint_c=dew, cover_code=cover, cover=COVER_TEXT.get(cover) if cover is not None else None,
                   precip_1h_mm=p1, precip_6h_mm=p6, wind_ms=wind)
        out["cloudy"] = None if cover is None else cover in CLOUDY
        out["obscured"] = None if cover is None else cover in OBSCURED
        out["fog_likely"] = None if temp is None or dew is None else (temp - dew) <= FOG_SPREAD_C
        out["precip"] = None if p1 is None and p6 is None else ((p1 or 0) != 0 or (p6 or 0) != 0)
        return out
    if errors and errors == len(cands[:3]):
        return {**out, "status": "not checked: download failed"}
    return {**out, "status": "no observation near that time"}


# ------------------------------------------------------------------ run
def context(utc: datetime, lat: float, lon: float, basis: str, only: tuple[str, ...] = CHECKS) -> dict:
    clock = clock_time(basis)
    out: dict = {}
    if "fireball" in only:
        out["fireballs"] = fireball_check(utc, lat, lon, clock)
    if "balloon" in only:
        out["radiosondes"] = balloon_check(utc, lat, lon, clock)
    if "weather" in only:
        out["weather"] = weather_check(utc, lat, lon, clock)
    out["context_version"] = VERSION
    return out


def summarize(d: dict) -> str:
    """Extra sentences for the sky check summary."""
    parts = []
    f = d.get("fireballs") or {}
    if f.get("match"):
        x = next(x for x in f["near"] if abs(x["minutes"]) <= FIREBALL_MINUTES)
        parts.append(f"fireball (CNEOS) {x['km']} km away, {abs(x['minutes'])} min "
                     f"{'before' if x['minutes'] >= 0 else 'after'}")
    b = d.get("radiosondes") or {}
    if b.get("match"):
        L = b["launch"]
        parts.append(f"scheduled weather-balloon launch at {L['name'].title()} ({L['km']} km), {L['nominal_utc'][11:16]} UTC")
    w = d.get("weather") or {}
    if w.get("status") == "checked":
        bits = [w["cover"]] if w.get("cover") else []
        if w.get("fog_likely"):
            bits.append("fog or mist likely")
        if w.get("precip"):
            bits.append("precipitation")
        if bits:
            parts.append(f"weather at {w['station'].split(' (')[0].title()} ({w['km']} km): " + ", ".join(bits))
    return ". ".join(parts)


async def run_context(repo, only: tuple[str, ...] = CHECKS, redo: bool = False, collection: str | None = None,
                      progress=None, stop=None) -> dict:
    """Add the context checks to existing sky checks (run skycheck first for new reports)."""
    import asyncio
    from . import skycheck
    where = ["k.utc IS NOT NULL", "s.lat IS NOT NULL"]
    if not redo:
        where.append("NOT (k.data ? 'context_version') OR " +
                     " OR ".join(f"NOT (k.data ? '{key}')" for key in
                                 [{"fireball": "fireballs", "balloon": "radiosondes", "weather": "weather"}[o] for o in only]))
    args: list = []
    if collection:
        args.append(collection)
        where.append(f"c.name ILIKE ${len(args)}")
    async with repo.db.acquire() as c:
        rows = [dict(r) for r in await c.fetch(
            "SELECT k.sighting_id, k.utc, k.time_basis, k.data, s.lat, s.lon FROM sky_checks k "
            "JOIN sightings s ON s.id=k.sighting_id JOIN documents d ON d.id=s.document_id "
            "LEFT JOIN collections c ON c.id=d.collection_id "
            f"WHERE {' AND '.join('(' + w + ')' for w in where)} ORDER BY k.sighting_id", *args)]
    done = 0
    counts: dict = {}
    for i, r in enumerate(rows):
        if stop and stop():
            break
        data = r["data"] if isinstance(r["data"], dict) else json.loads(r["data"] or "{}")
        ctx = await asyncio.to_thread(context, r["utc"], float(r["lat"]), float(r["lon"]), r["time_basis"], only)
        data.update(ctx)
        extra = summarize(data)
        base = skycheck.summarize(data) if "light" in data else ""
        summary = base + (" " + extra + "." if extra else "")
        async with repo.db.acquire() as c:
            await c.execute("UPDATE sky_checks SET data=$2::jsonb, summary=$3 WHERE sighting_id=$1",
                            r["sighting_id"], json.dumps(data, default=str), summary)
        for key in ("fireballs", "radiosondes", "weather"):
            if key in ctx:
                tally = counts.setdefault(key, {})
                st = ctx[key].get("status", "?").split(":")[0]
                tally[st] = tally.get(st, 0) + 1
                if ctx[key].get("match"):
                    tally["match"] = tally.get("match", 0) + 1
                for flag in ("cloudy", "obscured", "fog_likely", "precip"):
                    if ctx[key].get(flag):
                        tally[flag] = tally.get(flag, 0) + 1
        done += 1
        if progress and (i % 100 == 0 or i == len(rows) - 1):
            await progress(f"[{i + 1}/{len(rows)}] context checks done")
    return {"rows": len(rows), "done": done, "counts": counts}
