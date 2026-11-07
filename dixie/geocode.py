"""Geocode sightings: place text -> latitude/longitude, with the precision and source recorded on each row.

Order of attempts for a row:
  1. a military grid reference (MGRS, e.g. "37SFU 271 345") or coordinates written in the text: converted
     locally, no lookup;
  2. OpenStreetMap Nominatim for "place, region, country", then "region, country", then "country". Nominatim's
     usage policy: at most one request a second, an identifying User-Agent, results cached. Every query is
     cached in the geocache table, so a place is looked up once.
Precision is 'grid', 'coordinates', 'place', 'region' or 'country'; rows that can't be placed (in orbit, "a road
near a base") get precision 'none' and no coordinates.
"""
from __future__ import annotations

import asyncio
import re
import time

import httpx

NOMINATIM = "https://nominatim.openstreetmap.org/search"
_last_call = 0.0

_MGRS = re.compile(r"\b(\d{1,2}[C-HJ-NP-X])\s?([A-HJ-NP-Z]{2})\s?(\d{2,10})(?:\s?(\d{1,5}))?\b")
_DEG = re.compile(r"(\d{1,2}(?:\.\d+)?)\s*°?\s*(?:(\d{1,2})\s*['′]\s*)?([NS])[\s,/]+(\d{1,3}(?:\.\d+)?)\s*°?\s*"
                  r"(?:(\d{1,2})\s*['′]\s*)?([EW])\b")
_NOWHERE = re.compile(r"\b(in orbit|orbit|spaceship|spacecraft|capsule|unknown|not stated|unspecified)\b", re.I)
_LEAD = re.compile(r"^(?:near|over|above|from|at|off|in|on|around|outside|vicinity of|ivo|the area of|"
                   r"approximately|about|some)\s+", re.I)


US_STATES = {"alabama", "alaska", "arizona", "arkansas", "california", "colorado", "connecticut", "delaware",
             "florida", "georgia", "hawaii", "idaho", "illinois", "indiana", "iowa", "kansas", "kentucky",
             "louisiana", "maine", "maryland", "massachusetts", "michigan", "minnesota", "mississippi", "missouri",
             "montana", "nebraska", "nevada", "new hampshire", "new jersey", "new mexico", "new york",
             "north carolina", "north dakota", "ohio", "oklahoma", "oregon", "pennsylvania", "rhode island",
             "south carolina", "south dakota", "tennessee", "texas", "utah", "vermont", "virginia", "washington",
             "west virginia", "wisconsin", "wyoming"}
COUNTRY_ALIASES = {"usa": "united states", "us": "united states", "u.s.": "united states", "u.s.a.": "united states",
                   "america": "united states", "united states of america": "united states",
                   "uk": "united kingdom", "u.k.": "united kingdom", "england": "united kingdom",
                   "scotland": "united kingdom", "wales": "united kingdom", "great britain": "united kingdom",
                   "britain": "united kingdom", "ussr": "russia", "soviet union": "russia"}
# Map features that are only a right match when the source gives an address (a number or a street word).
ADDRESS_ONLY = {"highway", "building", "amenity", "shop", "office", "tourism", "leisure", "craft", "healthcare",
                "club", "emergency"}
_ADDRESSY = re.compile(r"\d|\b(street|st\.|avenue|ave\.?|road|rd\.|boulevard|blvd|drive|dr\.|lane|ln\.|"
                       r"court|place|way|highway|route|hwy)\b", re.I)
_POI_LABEL = re.compile(r"^[^,]*\b(street|avenue|road|drive|lane|way|court|boulevard|embassy|lodge|hotel|motel|"
                        r"restaurant|school|church|store|shop|bar|cafe|clinic|hospital|apartments?|office)\b", re.I)


def same_country(label: str, country: str | None) -> bool:
    """A match is in the sighting's country (when that's known)."""
    c = (country or "").strip().lower().rstrip(".")
    if not c or c in ("unknown", "not stated", "international waters") or "ocean" in c or "sea" in c:
        return True
    c = COUNTRY_ALIASES.get(c, c)
    return c in label.lower()


def acceptable(hit: dict, q: str, country: str | None) -> bool:
    """Reject matches in another country, and streets, buildings or businesses found for a place name that isn't
    an address (the French embassy in Canberra for "South of France", a street named after the Cascades)."""
    if not same_country(hit.get("label") or hit.get("display_name") or "", country):
        return False
    cat = (hit.get("category") or "").lower()
    if cat in ADDRESS_ONLY and not _ADDRESSY.search(q.split(",")[0]):
        return False
    return True


def user_agent() -> str:
    import os
    contact = os.environ.get("DIXIE_CONTACT", "").strip()
    return "Dixie-InvisibleCollege/1.0 (research workbench" + (f"; {contact}" if contact else "") + ")"


def from_text(text: str) -> tuple[float, float, str, str] | None:
    """Coordinates written in the text: (lat, lon, label, precision) or None."""
    if not text:
        return None
    m = _MGRS.search(text.upper())
    if m:
        digits = m.group(3) + (m.group(4) or "")
        if len(digits) % 2 == 0 and 2 <= len(digits) <= 10:
            try:
                import mgrs
                lat, lon = mgrs.MGRS().toLatLon(f"{m.group(1)}{m.group(2)}{digits}")
                return float(lat), float(lon), f"MGRS {m.group(1)}{m.group(2)} {digits}", "grid"
            except Exception:
                pass
    m = _DEG.search(text)
    if m:
        lat = float(m.group(1)) + (float(m.group(2)) / 60 if m.group(2) else 0)
        lon = float(m.group(4)) + (float(m.group(5)) / 60 if m.group(5) else 0)
        lat, lon = (-lat if m.group(3) == "S" else lat), (-lon if m.group(6) == "W" else lon)
        if -90 <= lat <= 90 and -180 <= lon <= 180:
            return lat, lon, m.group(0), "coordinates"
    return None


def clean_place(location: str | None) -> str:
    """'near Alice, Texas (the Smith farm)' -> 'Alice, Texas'."""
    t = re.sub(r"\([^()]*\)", " ", location or "")
    t = re.sub(r"\b(?:\d+|one|two|three|four|five|six|seven|eight|nine|ten|twelve|fifteen|twenty|thirty|forty|"
               r"fifty|a few|several)\s*(?:miles?|mi|km|kilometers?|nm|nautical miles?)\s+(?:[NSEW]{1,3}|north|south|east|west|"
               r"north-?east|north-?west|south-?east|south-?west)?\s*(?:of|from)\s+", "", t, flags=re.I)
    t = re.sub(r"\s+", " ", t).strip(" ,;.")
    for _ in range(3):
        t = _LEAD.sub("", t).strip()
    return t


def queries(row: dict) -> list[tuple[str, str]]:
    """(query, precision) to try, most specific first."""
    place, region, country = clean_place(row.get("location")), (row.get("region") or "").strip(), \
        (row.get("country") or "").strip()
    out: list[tuple[str, str]] = []
    if _NOWHERE.search(" ".join([row.get("location") or "", region])):
        return []                        # in orbit, or no place given: never fall back to a country
    if place and len(place) <= 160:
        tail = [x for x in (region, country) if x and x.lower() not in place.lower()]
        segs = [x.strip() for x in place.split(",") if x.strip()]
        # the whole phrase, then without its leading pieces ("3g Kensington Circle, Uniontown" -> "Uniontown")
        for k in range(len(segs)):
            piece = ", ".join(segs[k:])
            head = re.sub(r"[^a-z ]", "", segs[k].lower()).strip()
            if head in US_STATES or (region and head == region.lower()) or (country and head == country.lower()):
                continue                 # just a state or region name: that's the region query below
            if len(piece) >= 3 and not re.fullmatch(r"[\d\W]+", piece):
                out.append((", ".join([piece] + [x for x in tail if x.lower() not in piece.lower()]), "place"))
    if region and not _NOWHERE.search(region):
        out.append((", ".join([region] + ([country] if country and country.lower() not in region.lower() else [])),
                    "region"))
    if country and not _NOWHERE.search(country):
        out.append((country, "country"))
    seen, uniq = set(), []
    for q, p in out:
        if q.lower() not in seen:
            seen.add(q.lower())
            uniq.append((q, p))
    return uniq


async def _nominatim(client: httpx.AsyncClient, q: str) -> dict | None:
    global _last_call
    wait = 1.1 - (time.monotonic() - _last_call)
    if wait > 0:
        await asyncio.sleep(wait)
    for attempt in range(3):
        _last_call = time.monotonic()
        try:
            r = await client.get(NOMINATIM, params={"q": q, "format": "jsonv2", "limit": 1, "accept-language": "en"})
        except httpx.HTTPError:
            await asyncio.sleep(5 * 2 ** attempt)
            continue
        if r.status_code == 200:
            hits = r.json()
            return hits[0] if hits else {}
        if r.status_code in (429, 503):
            await asyncio.sleep(30 * (attempt + 1))
            continue
        return None
    return None


def _rank_precision(hit: dict, wanted: str) -> str:
    rank = int(hit.get("place_rank") or 0)
    got = "place" if rank >= 13 else "region" if rank >= 5 else "country"
    order = ["country", "region", "place"]
    return order[min(order.index(got), order.index(wanted))]


async def lookup(repo, client: httpx.AsyncClient, q: str, precision: str, country: str | None = None) -> dict | None:
    """Cached Nominatim lookup. Returns {lat, lon, label, precision, source} or None (no match, or a match that
    fails the checks in acceptable())."""
    async with repo.db.acquire() as c:
        hit = await c.fetchrow("SELECT lat, lon, label, precision, source, category FROM geocache WHERE query=$1",
                               q.lower())
    if hit:
        row = dict(hit) if hit["lat"] is not None else None
    else:
        res = await _nominatim(client, q)
        if res is None:
            return None                  # a network or server problem: don't cache, try again next run
        row = None
        if res:
            row = {"lat": float(res["lat"]), "lon": float(res["lon"]), "label": res.get("display_name", "")[:300],
                   "precision": _rank_precision(res, precision), "source": "nominatim",
                   "category": res.get("category") or res.get("class")}
        async with repo.db.acquire() as c:
            await c.execute("INSERT INTO geocache(query,lat,lon,label,precision,source,category) VALUES($1,$2,$3,$4,"
                            "$5,$6,$7) ON CONFLICT(query) DO NOTHING", q.lower(), row and row["lat"],
                            row and row["lon"], row and row["label"], row and row["precision"], "nominatim",
                            row and row["category"])
    if row and not acceptable(row, q, country):
        return None
    return row


async def geocode_sightings(repo, collection: str | None = None, redo: bool = False, progress=None,
                            stop=None) -> dict:
    """Fill lat/lon/geo_* for sightings that have none yet (or all of them with redo)."""
    where = ["true"] if redo else ["s.geo_precision IS NULL"]
    args: list = []
    if collection:
        args.append(collection)
        where.append(f"c.name ILIKE ${len(args)}")
    async with repo.db.acquire() as c:
        rows = [dict(r) for r in await c.fetch(
            "SELECT s.id, s.location, s.region, s.country, s.quote FROM sightings s "
            "JOIN documents d ON d.id=s.document_id LEFT JOIN collections c ON c.id=d.collection_id "
            f"WHERE {' AND '.join(where)} ORDER BY s.id", *args)]
    counts = {"rows": len(rows), "grid": 0, "coordinates": 0, "place": 0, "region": 0, "country": 0, "none": 0,
              "lookups": 0, "failed": 0}
    async with httpx.AsyncClient(timeout=30, headers={"User-Agent": user_agent()}) as client:
        for i, r in enumerate(rows):
            if stop and stop():
                break
            got = None
            direct = from_text(r.get("location") or "")
            if direct:
                lat, lon, label, prec = direct
                got = {"lat": lat, "lon": lon, "label": label, "precision": prec, "source": "text"}
            else:
                for q, prec in queries(r):
                    cached = await _cached(repo, q)
                    if not cached:
                        counts["lookups"] += 1
                    hit = await lookup(repo, client, q, prec, r.get("country"))
                    if hit:
                        got = hit
                        break
            async with repo.db.acquire() as c:
                if got:
                    await c.execute("UPDATE sightings SET lat=$2, lon=$3, geo_label=$4, geo_precision=$5, "
                                    "geo_source=$6 WHERE id=$1", r["id"], got["lat"], got["lon"], got["label"],
                                    got["precision"], got["source"])
                else:
                    await c.execute("UPDATE sightings SET lat=NULL, lon=NULL, geo_label=NULL, geo_precision='none', "
                                    "geo_source=NULL WHERE id=$1", r["id"])
            counts[got["precision"] if got else "none"] += 1
            if progress and (i % 50 == 0 or i == len(rows) - 1):
                await progress(f"[{i + 1}/{len(rows)}] {counts['place']} place, {counts['region']} region, "
                               f"{counts['country']} country, {counts['grid'] + counts['coordinates']} from "
                               f"coordinates, {counts['none']} not placed · {counts['lookups']} lookups")
    return counts


async def _cached(repo, q: str) -> bool:
    async with repo.db.acquire() as c:
        return bool(await c.fetchval("SELECT 1 FROM geocache WHERE query=$1", q.lower()))


async def recheck_cache(repo) -> dict:
    """Apply the current checks to places looked up before them: drop cached matches that look like a street or
    business found for a plain place name, so they're looked up again, and reset the sightings placed with them
    or with a bare state name ("Washington" read as Washington, D.C.), so the next geocode run redoes them."""
    async with repo.db.acquire() as c:
        cache = await c.fetch("SELECT query, label FROM geocache WHERE lat IS NOT NULL AND category IS NULL")
        stale = [r["query"] for r in cache
                 if r["label"] and _POI_LABEL.search(r["label"]) and not _ADDRESSY.search(r["query"].split(",")[0])]
        if stale:
            await c.execute("DELETE FROM geocache WHERE query = ANY($1::text[])", stale)
        rows = await c.fetch("SELECT id, location, region, country, geo_label FROM sightings "
                             "WHERE geo_source='nominatim' AND geo_label IS NOT NULL")
        reset = []
        for r in rows:
            label = r["geo_label"]
            first = label.split(",")[0].strip().lower()
            loc = (r["location"] or "").lower()
            if not same_country(label, r["country"]):
                reset.append(r["id"])
            elif _POI_LABEL.search(label) and not _ADDRESSY.search(loc):
                reset.append(r["id"])
            elif first in US_STATES or (first == "washington" and "district of columbia" in label.lower()
                                        and not re.search(r"d\.?\s?c\b|district", loc)):
                reset.append(r["id"])
        if reset:
            await c.execute("UPDATE sightings SET lat=NULL, lon=NULL, geo_label=NULL, geo_precision=NULL, "
                            "geo_source=NULL WHERE id = ANY($1::int[])", reset)
            await c.execute("DELETE FROM sky_checks WHERE sighting_id = ANY($1::int[])", reset)
    return {"cache_dropped": len(stale), "sightings_reset": len(reset)}
