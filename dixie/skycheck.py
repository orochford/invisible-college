"""Sky check: what was in the sky at a sighting's date, time and place.

For each geocoded sighting with a full date it computes, with skyfield and the JPL DE421 ephemeris:
  - the Sun's altitude (day, twilight or night);
  - the Moon: altitude, bearing and how much is lit;
  - bright planets (Venus, Jupiter, Mars, Saturn, Mercury) and the six brightest stars above the horizon,
    with altitude, bearing and magnitude;
  - meteor showers active that night (the IMO's major showers, approximate dates);
  - rocket launches from 24 hours before to 2 hours after, with the distance to the launch site
    (Jonathan McDowell's GCAT launch log, CC-BY).
The time used is stated with every result: an exact local or UTC time from the record, an approximate
time for words like "evening", or 22:00 local when only the date is known. Local times are converted with
the time zone at the place (historical offsets from the tz database).
"""
from __future__ import annotations

import csv
import math
import re
from datetime import date, datetime, timedelta, timezone
from functools import lru_cache
from pathlib import Path
from zoneinfo import ZoneInfo

import httpx


GCAT = "https://planet4589.org/space/gcat/tsv/derived/launchlog.tsv"
GCAT_SITES = "https://planet4589.org/space/gcat/tsv/tables/sites.tsv"
PLANETS = [("Venus", "venus"), ("Jupiter", "jupiter barycenter"), ("Mars", "mars"), ("Saturn", "saturn barycenter"),
           ("Mercury", "mercury")]
STARS = [("Sirius", 6.7525, -16.7161, -1.46), ("Canopus", 6.3992, -52.6957, -0.74), ("Arcturus", 14.2610, 19.1824, -0.05),
         ("Alpha Centauri", 14.6600, -60.8340, -0.27), ("Vega", 18.6156, 38.7837, 0.03),
         ("Capella", 5.2782, 45.9980, 0.08)]
# IMO major showers: (name, start MM-DD, peak MM-DD, end MM-DD, ZHR at peak). Dates shift by a day or so a year.
SHOWERS = [("Quadrantids", "12-28", "01-03", "01-12", 110), ("Lyrids", "04-14", "04-22", "04-30", 18),
           ("Eta Aquariids", "04-19", "05-06", "05-28", 50), ("Southern Delta Aquariids", "07-12", "07-30", "08-23", 25),
           ("Alpha Capricornids (bright fireballs)", "07-03", "07-30", "08-15", 5),
           ("Perseids", "07-17", "08-12", "08-24", 100), ("Draconids", "10-06", "10-08", "10-10", 10),
           ("Southern Taurids (fireballs)", "09-10", "10-10", "11-20", 5), ("Orionids", "10-02", "10-21", "11-07", 20),
           ("Northern Taurids (fireballs)", "10-20", "11-12", "12-10", 5), ("Leonids", "11-06", "11-17", "11-30", 15),
           ("Geminids", "12-04", "12-14", "12-20", 150), ("Ursids", "12-17", "12-22", "12-26", 10)]
ZONES = {"Z": 0, "ZULU": 0, "UTC": 0, "GMT": 0, "UT": 0, "EST": -5, "EDT": -4, "CST": -6, "CDT": -5, "MST": -7,
         "MDT": -6, "PST": -8, "PDT": -7, "AKST": -9, "HST": -10, "BST": 1, "CET": 1, "CEST": 2}
APPROX = [(r"\bdawn|daybreak|sunrise|first light\b", "dawn"), (r"\bdusk|sunset|twilight\b", "dusk"),
          (r"\bmidnight\b", 0.0), (r"\bnoon|midday|lunch", 12.5), (r"\bearly morning\b", 6.0),
          (r"\blate afternoon\b", 17.0), (r"\bafternoon\b", 15.0), (r"\bmorning\b", 9.0),
          (r"\bevening\b", 20.5), (r"\blate night|small hours\b", 2.0), (r"\bnight|nighttime|after dark\b", 22.0),
          (r"\bdaytime|daylight|day\b", 13.0)]
COMPASS = ["N", "NNE", "NE", "ENE", "E", "ESE", "SE", "SSE", "S", "SSW", "SW", "WSW", "W", "WNW", "NW", "NNW"]


def data_dir() -> Path:
    """Ephemeris and launch log, shared by every profile."""
    d = Path.home() / ".cache" / "dixie" / "sky"
    d.mkdir(parents=True, exist_ok=True)
    return d


@lru_cache(maxsize=1)
def _sky():
    from skyfield.api import Loader
    load = Loader(str(data_dir()), verbose=False)
    return load.timescale(), load("de421.bsp")


def compass(az: float) -> str:
    return COMPASS[int((az % 360) / 22.5 + 0.5) % 16]


# ------------------------------------------------------------------ time
def parse_time(text: str | None) -> tuple[float | None, int | None, str]:
    """'2130', '10:30 p.m.', '1500 MST', 'evening' -> (hours, utc offset or None for local, how it was read).
    hours None means no usable time; the basis string says which reading was used."""
    t = (text or "").strip()
    if not t:
        return None, None, "time not stated"
    low = t.lower()
    zone = None
    m = re.search(r"\b(\d{1,2})(\d{2})\s*Z\b", t) or re.search(r"\b(\d{1,2}):?(\d{2})\s*(?:Z|ZULU|UTC|GMT)\b", t, re.I)
    if m:
        return int(m.group(1)) + int(m.group(2)) / 60, 0, f"{t} (UTC)"
    for name, off in ZONES.items():
        if re.search(rf"\b{name}\b", t):
            zone = off
            break
    if "eastern daylight" in low:
        zone = -4
    elif "eastern standard" in low:
        zone = -5
    elif "central standard" in low:
        zone = -6
    elif "mountain standard" in low:
        zone = -7
    elif "pacific standard" in low:
        zone = -8
    m = re.search(r"\b(\d{1,2})(?::(\d{2}))?\s*([ap])\.?\s*m\b", low)
    if m:
        h = int(m.group(1)) % 12 + (12 if m.group(3) == "p" else 0)
        return h + int(m.group(2) or 0) / 60, zone, t
    m = re.search(r"\b([01]?\d|2[0-3])[:.h]([0-5]\d)\b", t) or re.search(r"\b([01]\d|2[0-3])([0-5]\d)\b", t)
    if m:
        return int(m.group(1)) + int(m.group(2)) / 60, zone, t
    m = re.search(r"\b(\d{1,2})\s*o'?clock\b", low)
    if m:
        h = int(m.group(1)) % 12
        if re.search(r"evening|night|p\.?m", low) or (1 <= h <= 6 and "morning" not in low):
            h += 12
        return float(h), zone, t
    for pat, val in APPROX:
        if re.search(pat, low):
            return (val if isinstance(val, float) else None), zone, f"approximate: '{t}'" + (
                f" (taken as {_fmt_h(val)} local)" if isinstance(val, float) else f" ({val})")
    return None, None, f"time not read: '{t}'"


def _fmt_h(h: float) -> str:
    return f"{int(h):02d}:{int(round((h % 1) * 60)):02d}"


def _tz_name(lat: float, lon: float) -> str | None:
    from timezonefinder import TimezoneFinder
    global _TF
    try:
        _TF
    except NameError:
        _TF = TimezoneFinder()
    return _TF.timezone_at(lat=lat, lng=lon)


def to_utc(day: date, hours: float, offset: int | None, lat: float, lon: float) -> tuple[datetime, str]:
    local = datetime(day.year, day.month, day.day) + timedelta(hours=hours)
    if offset is not None:
        return (local - timedelta(hours=offset)).replace(tzinfo=timezone.utc), f"UTC{offset:+d}"
    name = _tz_name(lat, lon)
    if name:
        return local.replace(tzinfo=ZoneInfo(name)).astimezone(timezone.utc), name
    off = round(lon / 15)                         # at sea: nautical time zone
    return (local - timedelta(hours=off)).replace(tzinfo=timezone.utc), f"nautical UTC{off:+d}"


def _sun_event(day: date, lat: float, lon: float, kind: str) -> datetime | None:
    """UTC time of local sunrise ('dawn') or sunset ('dusk') on that date."""
    from skyfield import almanac
    from skyfield.api import wgs84
    ts, eph = _sky()
    name = _tz_name(lat, lon)
    tz = ZoneInfo(name) if name else timezone.utc
    start = datetime(day.year, day.month, day.day, tzinfo=tz)
    t0, t1 = ts.from_datetime(start), ts.from_datetime(start + timedelta(days=1))
    times, ups = almanac.find_discrete(t0, t1, almanac.sunrise_sunset(eph, wgs84.latlon(lat, lon)))
    for t, up in zip(times, ups):
        if bool(up) == (kind == "dawn"):
            return t.utc_datetime()
    return None


# ------------------------------------------------------------------ sky
def sky_at(utc: datetime, lat: float, lon: float) -> dict:
    from skyfield.api import Star, wgs84
    from skyfield.magnitudelib import planetary_magnitude
    ts, eph = _sky()
    t = ts.from_datetime(utc)
    here = eph["earth"] + wgs84.latlon(lat, lon)
    out: dict = {"utc": utc.isoformat(timespec="minutes")}
    sun_alt = here.at(t).observe(eph["sun"]).apparent().altaz()[0].degrees
    out["sun_alt"] = round(sun_alt, 1)
    out["light"] = ("day" if sun_alt > 0 else "civil twilight" if sun_alt > -6 else "nautical twilight"
                    if sun_alt > -12 else "astronomical twilight" if sun_alt > -18 else "night")
    moon = here.at(t).observe(eph["moon"]).apparent()
    alt, az, _ = moon.altaz()
    from skyfield import almanac
    out["moon"] = {"alt": round(alt.degrees, 1), "az": round(az.degrees), "dir": compass(az.degrees),
                   "lit": round(100 * almanac.fraction_illuminated(eph, "moon", t))}
    bodies = []
    for label, key in PLANETS:
        ap = here.at(t).observe(eph[key]).apparent()
        alt, az, _ = ap.altaz()
        if alt.degrees > 0:
            try:
                mag = float(planetary_magnitude(eph["earth"].at(t).observe(eph[key])))
            except Exception:
                mag = None
            bodies.append({"name": label, "alt": round(alt.degrees, 1), "az": round(az.degrees),
                           "dir": compass(az.degrees), "mag": None if mag is None or math.isnan(mag) else round(mag, 1)})
    for label, ra, dec, mag in STARS:
        alt, az, _ = here.at(t).observe(Star(ra_hours=ra, dec_degrees=dec)).apparent().altaz()
        if alt.degrees > 0:
            bodies.append({"name": label, "alt": round(alt.degrees, 1), "az": round(az.degrees),
                           "dir": compass(az.degrees), "mag": mag, "star": True})
    out["bodies"] = sorted(bodies, key=lambda b: b["mag"] if b["mag"] is not None else 9)
    return out


def showers_on(day: date) -> list[dict]:
    out = []
    for name, start, peak, end, zhr in SHOWERS:
        def d(mmdd: str, year: int) -> date:
            return date(year, int(mmdd[:2]), int(mmdd[3:]))
        for y in (day.year - 1, day.year):
            s = d(start, y)
            e = d(end, y + 1 if end < start else y)
            if s <= day <= e:
                p = d(peak, y + 1 if peak < start else y)
                out.append({"name": name, "peak": p.isoformat(), "days_from_peak": (day - p).days, "zhr": zhr})
                break
    return out


# ------------------------------------------------------------------ launches
@lru_cache(maxsize=1)
def _launches() -> tuple[list[tuple[datetime, str, str, str]], dict[str, tuple[float, float]]]:
    d = data_dir()
    for url, name in ((GCAT, "launchlog.tsv"), (GCAT_SITES, "sites.tsv")):
        f = d / name
        if not f.exists():
            r = httpx.get(url, timeout=60, follow_redirects=True)
            r.raise_for_status()
            f.write_bytes(r.content)
    sites: dict[str, tuple[float, float]] = {}
    with open(d / "sites.tsv", encoding="utf-8", errors="replace") as fh:
        for row in csv.reader(fh, delimiter="\t"):
            if not row or row[0].startswith("#") or len(row) < 12:
                continue
            try:
                sites[row[0].strip()] = (float(row[11]), float(row[10]))
            except ValueError:
                pass
    launches = []
    months = {m: i for i, m in enumerate(["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct",
                                          "Nov", "Dec"], 1)}
    with open(d / "launchlog.tsv", encoding="utf-8", errors="replace") as fh:
        seen = set()
        for row in csv.reader(fh, delimiter="\t"):
            if not row or row[0].startswith("#") or len(row) < 13:
                continue
            tag = row[0].strip()
            if tag in seen:
                continue                        # one row per payload; keep one per launch
            m = re.match(r"(\d{4})\s+(\w{3})\s+(\d{1,2})(?:\s+(\d{2})(\d{2}))?", row[1].strip())
            if not m or m.group(2) not in months:
                continue
            seen.add(tag)
            when = datetime(int(m.group(1)), months[m.group(2)], int(m.group(3)), int(m.group(4) or 12),
                            int(m.group(5) or 0), tzinfo=timezone.utc)
            launches.append((when, row[9].strip(), row[4].strip() or row[5].strip(), row[12].strip()))
    launches.sort()
    return launches, sites


def _km(lat1, lon1, lat2, lon2) -> float:
    p1, p2 = math.radians(lat1), math.radians(lat2)
    dp, dl = p2 - p1, math.radians(lon2 - lon1)
    a = math.sin(dp / 2) ** 2 + math.cos(p1) * math.cos(p2) * math.sin(dl / 2) ** 2
    return 6371 * 2 * math.asin(math.sqrt(a))


def launches_near(utc: datetime, lat: float, lon: float) -> list[dict]:
    import bisect
    launches, sites = _launches()
    lo = bisect.bisect_left(launches, (utc - timedelta(hours=24),))
    hi = bisect.bisect_right(launches, (utc + timedelta(hours=2), "~"))
    out = []
    for when, vehicle, payload, site in launches[lo:hi]:
        pos = sites.get(site)
        out.append({"utc": when.isoformat(timespec="minutes"), "vehicle": vehicle, "payload": payload, "site": site,
                    "hours_before": round((utc - when).total_seconds() / 3600, 1),
                    "km": round(_km(lat, lon, *pos)) if pos else None})
    return sorted(out, key=lambda x: x["km"] if x["km"] is not None else 1e9)


# ------------------------------------------------------------------ one sighting
def check(row: dict) -> dict | None:
    """The sky check for one sighting row (needs a full date and coordinates); None if it can't be done."""
    m = re.match(r"^(\d{4})-(\d{2})-(\d{2})$", (row.get("date") or "").strip())
    if not m or row.get("lat") is None or row.get("lon") is None:
        return None
    day = date(int(m.group(1)), int(m.group(2)), int(m.group(3)))
    if not 1900 <= day.year <= 2052:
        return None
    lat, lon = float(row["lat"]), float(row["lon"])
    hours, offset, basis = parse_time(row.get("time_of_day"))
    utc = None
    if hours is None and ("(dawn)" in basis or "(dusk)" in basis):
        dawn = "(dawn)" in basis
        ev = _sun_event(day, lat, lon, "dawn" if dawn else "dusk")
        if ev:
            utc = ev + (timedelta(minutes=-20) if dawn else timedelta(minutes=30))
            basis += f": {'20 min before sunrise' if dawn else '30 min after sunset'}"
        else:
            hours, basis = 22.0, basis + ": no sunrise or sunset that day; 22:00 local"
    if utc is None and hours is None:
        hours = 22.0
        basis = (basis + "; " if basis != "time not stated" else "") + "date only: checked at 22:00 local"
    if utc is None:
        utc, zone = to_utc(day, hours, offset, lat, lon)
        basis += f" [{zone}]"
    data = sky_at(utc, lat, lon)
    data["showers"] = showers_on(day)
    try:
        data["launches"] = launches_near(utc, lat, lon)
    except Exception as exc:
        data["launches_error"] = f"{type(exc).__name__}"
        data["launches"] = []
    data["basis"] = basis
    data["precision"] = row.get("geo_precision")
    return {"utc": utc, "time_basis": basis, "summary": summarize(data), "data": data}


def summarize(d: dict) -> str:
    parts = [f"{d['light'].capitalize()} (Sun {d['sun_alt']:+.0f}°)"]
    shown = [b for b in d["bodies"] if b["mag"] is not None and b["mag"] <= 1.0 and b["alt"] > 2]
    if d["light"] != "day" or any(b["name"] == "Venus" and b["mag"] <= -4 for b in shown):
        if shown:
            parts.append("; ".join(f"{b['name']} {b['alt']:.0f}° {b['dir']} (mag {b['mag']:+.1f})" for b in shown[:5]))
        else:
            parts.append("no bright planet or star above 2°")
    mo = d["moon"]
    parts.append(f"Moon {mo['lit']}% lit, " + (f"{mo['alt']:.0f}° {mo['dir']}" if mo["alt"] > 0 else "below the horizon"))
    near_peak = [sh for sh in d["showers"] if abs(sh["days_from_peak"]) <= 7]
    if near_peak:
        def when(sh: dict) -> str:
            n = sh["days_from_peak"]
            return "peak night" if n == 0 else f"{n:+d} d from peak"
        parts.append("meteor showers: " + ", ".join(f"{sh['name']} ({when(sh)})" for sh in near_peak))
    near = [x for x in d["launches"] if x["km"] is not None and x["km"] <= 1500]
    if near:
        parts.append("launches: " + "; ".join(f"{x['vehicle']} from {x['site']} {x['km']} km away, "
                                               f"{abs(x['hours_before']):.1f} h {'before' if x['hours_before'] >= 0 else 'after'}"
                                               for x in near[:3]))
    elif d["launches"]:
        parts.append(f"{len(d['launches'])} launch(es) worldwide within a day, none within 1,500 km")
    if d.get("precision") in ("region", "country"):
        parts.append(f"place known only to the {d['precision']}")
    return ". ".join(parts) + "."


async def run_sky_checks(repo, collection: str | None = None, redo: bool = False, progress=None, stop=None) -> dict:
    import asyncio
    import json
    where = ["s.lat IS NOT NULL", "s.date ~ '^\\d{4}-\\d{2}-\\d{2}$'"]
    if not redo:
        where.append("NOT EXISTS (SELECT 1 FROM sky_checks k WHERE k.sighting_id = s.id)")
    args: list = []
    if collection:
        args.append(collection)
        where.append(f"c.name ILIKE ${len(args)}")
    async with repo.db.acquire() as c:
        rows = [dict(r) for r in await c.fetch(
            "SELECT s.id, s.date, s.time_of_day, s.lat, s.lon, s.geo_precision FROM sightings s "
            "JOIN documents d ON d.id=s.document_id LEFT JOIN collections c ON c.id=d.collection_id "
            f"WHERE {' AND '.join(where)} ORDER BY s.id", *args)]
    done = skipped = 0
    for i, r in enumerate(rows):
        if stop and stop():
            break
        try:
            res = await asyncio.to_thread(check, r)
        except Exception as exc:
            res = None
            if progress:
                await progress(f"sighting {r['id']}: {type(exc).__name__}: {exc}")
        if not res:
            skipped += 1
            continue
        async with repo.db.acquire() as c:
            await c.execute("INSERT INTO sky_checks(sighting_id,utc,time_basis,summary,data) VALUES($1,$2,$3,$4,$5) "
                            "ON CONFLICT(sighting_id) DO UPDATE SET at=now(), utc=EXCLUDED.utc, "
                            "time_basis=EXCLUDED.time_basis, summary=EXCLUDED.summary, data=EXCLUDED.data",
                            r["id"], res["utc"], res["time_basis"], res["summary"], json.dumps(res["data"]))
        done += 1
        if progress and (i % 100 == 0 or i == len(rows) - 1):
            await progress(f"[{i + 1}/{len(rows)}] sky checks: {done} done, {skipped} skipped")
    return {"rows": len(rows), "done": done, "skipped": skipped}
