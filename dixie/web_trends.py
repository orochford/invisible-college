"""Trends page for the web UI: patterns in the sightings table (reports) — when they are dated, what they
describe, and how "unresolved" rates vary — with a deduplicated incident view from the events table.

Everything is counted server-side from the sightings table (plus events and sky checks); the page asks
/trends/data for a filtered slice and draws plain SVG. Values are normalised into families (disc, sphere,
light…; visual only, radar, video/IR…) because the extracted fields are free text. Rates come with a 95% Wilson
interval and their counts, so small groups are visibly uncertain.
"""
from __future__ import annotations

import math
import functools
import re
import time

from .pageview import STYLE, _h

PAGE = ("trends", "Trends", "When reports are dated, what they describe, and how unresolved rates vary.")

CACHE_SECONDS = 300    # after this the next request triggers a background recount (about a minute)
DECADES_FROM = 1940

# ------------------------------------------------------------- normalising
SHAPES = [   # (family, words) — first match wins
    ("triangle", ("triang", "delta", "boomerang", "chevron", "v-shape", "v shape", "wedge")),
    ("cigar / cylinder", ("cigar", "cylind", "tube", "rocket", "torpedo", "pencil")),
    ("disc", ("disc", "disk", "saucer", "plate", "dome", "hat", "round", "circular", "circle")),
    ("sphere / orb", ("sphere", "spher", "orb", "ball", "globe")),
    ("oval / egg", ("oval", "egg", "ellip")),
    ("light", ("light", "fireball", "star", "flash", "glow", "point")),
    ("rectangle / box", ("rectang", "square", "box", "cube", "block")),
]
SHAPE_ORDER = [f for f, _ in SHAPES] + ["other"]

SENSOR_FAMILIES = [
    ("radar", ("radar",)),
    ("video / infrared", ("video", "fmv", "flir", "infrared", "thermal", "night vision", "nods", "ir ")),
    ("photo", ("photo", "camera", "film")),
    ("other instrument", ("electronic", "radio", "ground sensor", "satellite", "sonar", "seismic", "magnet",
                          "spectro", "instrument", "geiger")),
]
VISUAL_AIDS = ("visual", "binocular", "telescope", "monocular", "theodolite", "eye")
EVIDENCE_ORDER = ["visual only", "visual + 1 instrument type", "instrument only", "2+ instrument types"]

OUTCOME_ORDER = ["unresolved", "insufficient data", "resolved", "hoax", "under analysis"]

WITNESS_ORDER = ["one", "two or three", "four or more", "several (not counted)"]
_NUM_WORDS = {"one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8, "nine": 9,
              "ten": 10, "eleven": 11, "twelve": 12, "dozen": 12, "a couple": 2, "couple": 2, "both": 2, "pair": 2}
_MANY = ("hundreds", "thousands", "dozens", "scores of", "crowd", "garrison", "many", "numerous", "entire",
         "whole town", "multitude", "townspeople", "population")
_PLURAL = ("witnesses", "people", "persons", "observers", "residents", "crews", "crew", "personnel", "pilots",
           "students", "fishermen", "children", "operators", "aircrews", "family", "men", "women", "officers",
           "soldiers", "troops", "sailors", "farmers", "workers", "employees", "passengers", "villagers",
           "police", "astronauts", "boys", "girls", "guards", "several", "various", "others", "multiple",
           "group", "members", "couple", "neighbors", "neighbours", "friends", "staff", "team", "scientists",
           "engineers", "gunners", "airmen", "marines", "citizens", "locals", "inhabitants", "spectators")
_UNKNOWN = ("unspecified", "not specified", "unknown", "not named", "not stated", "unidentified observer",
            "unnamed", "none", "n/a")

LIGHT_ORDER = ["day", "civil twilight", "nautical twilight", "astronomical twilight", "night"]


@functools.lru_cache(maxsize=200_000)
def shape_family(v: str | None) -> str | None:
    s = (v or "").strip().lower()
    if not s or s in ("unknown", "unspecified", "none", "n/a", "not stated"):
        return None
    for fam, words in SHAPES:
        if any(w in s for w in words):
            return fam
    return "other"


def sensor_families(sensors) -> tuple[bool, set[str]]:
    """(visual?, instrument families) from the sensors array."""
    visual, fams = False, set()
    for raw in sensors or []:
        s = f"{raw.lower()} "
        hit = False
        for fam, words in SENSOR_FAMILIES:
            if any(w in s for w in words):
                fams.add(fam)
                hit = True
                break
        if not hit and any(w in s for w in VISUAL_AIDS):
            visual = True
    return visual, fams


def evidence_bucket(sensors) -> str | None:
    visual, fams = sensor_families(sensors)
    if not fams:
        return "visual only" if visual else None
    if len(fams) >= 2:
        return "2+ instrument types"
    return "visual + 1 instrument type" if visual else "instrument only"


@functools.lru_cache(maxsize=200_000)
def outcome_norm(v: str | None) -> str | None:
    s = (v or "").strip().lower().replace("_", " ")
    if not s:
        return None
    for o in OUTCOME_ORDER:
        if s.startswith(o):
            return o
    return s


_NUM_RE = re.compile(r"\b(\d{1,4})\s+(?!th\b|st\b|nd\b|rd\b)([a-z][a-z.\-]*)")
_ID_BEFORE = re.compile(r"(\bno\.?|#|\bnumber)\s*$")
_WORD_RES = None
_PLURAL_RE = None


@functools.lru_cache(maxsize=200_000)
def witness_bucket(text: str | None) -> str | None:
    """An estimate of how many people saw it, from the free-text witness field."""
    global _WORD_RES, _PLURAL_RE
    if _WORD_RES is None:                    # compiled once (the word lists are defined below this function)
        _WORD_RES = [(re.compile(rf"\b{w}\b"), val) for w, val in _NUM_WORDS.items()]
        _PLURAL_RE = re.compile(r"\b(" + "|".join(re.escape(p) for p in _PLURAL) + r")\b")
    t = " ".join((text or "").lower().split())
    if not t or any(t.startswith(u) or t == u for u in _UNKNOWN):
        return None
    n = None
    for m in _NUM_RE.finditer(t):
        val = int(m.group(1))
        before = t[max(0, m.start() - 5):m.start()]
        if _ID_BEFORE.search(before):      # "No. 7", "#3": an identifier, not a count
            continue
        if 1 <= val <= 5000 and not (1900 <= val <= 2100) and not m.group(2).startswith(("no", "sq", "group",
                                                                                          "squadron", "wing")):
            n = val
            break
    if n is None:
        for rx, val in _WORD_RES:
            if rx.search(t):
                n = val if n is None else max(n, val)
    if n is None and any(w in t for w in _MANY):
        n = 100
    if n is not None:
        return "one" if n == 1 else "two or three" if n <= 3 else "four or more"
    if _PLURAL_RE.search(t) or " and " in t or "&" in t:
        return "several (not counted)"
    return "one"


def decade(year: int | None) -> str | None:
    if year is None:
        return None
    if year < DECADES_FROM:
        return f"before {DECADES_FROM}"
    return f"{year // 10 * 10}s"


def decade_order(labels: set[str]) -> list[str]:
    pre = [x for x in labels if x.startswith("before")]
    rest = sorted(x for x in labels if not x.startswith("before"))
    return pre + rest


def wilson(k: int, n: int, z: float = 1.96) -> tuple[float, float]:
    """95% Wilson score interval for k successes in n."""
    if n <= 0:
        return 0.0, 0.0
    p = k / n
    den = 1 + z * z / n
    mid = (p + z * z / (2 * n)) / den
    half = z * math.sqrt(p * (1 - p) / n + z * z / (4 * n * n)) / den
    return max(0.0, mid - half), min(1.0, mid + half)


# ------------------------------------------------------------- more normalising (EDA)
MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"]
PART_WORDS = [   # (part of day, words) — first match wins; clock times are bucketed by hour
    ("night", ("midnight", "late night", "night", "small hours", "pre-dawn", "predawn")),
    ("evening", ("evening", "dusk", "sunset", "twilight", "nightfall")),
    ("morning", ("morning", "dawn", "sunrise", "daybreak", "a.m.", "am ")),
    ("afternoon", ("afternoon", "noon", "midday", "p.m.", "pm ")),
    ("daytime (no hour)", ("daylight", "daytime", "day")),
]
PART_ORDER = ["morning", "afternoon", "evening", "night", "daytime (no hour)"]

EXPLANATIONS = [   # (family, words) — first match wins
    ("hoax", ("hoax", "fabricat", "con artist", "forgery", "fake", "prank", "nonauthentic")),
    ("meteor / comet", ("meteor", "fireball", "bolide", "comet")),
    ("balloon / lantern", ("balloon", "lantern")),
    ("satellite / rocket / debris", ("satellite", "rocket", "missile", "launch", "re-entry", "reentry", "debris",
                                     "spacecraft", "starlink", "space station")),
    ("star / planet / moon", ("star", "planet", "venus", "mars", "jupiter", "moon", "sirius", "astronomical")),
    ("aircraft / drone", ("aircraft", "airplane", "plane", "jet", "helicopter", "drone", "b-29", "b-52", "blimp",
                          "airship", "vapor trail", "contrail", "refuel")),
    ("flares / searchlights", ("flare", "searchlight", "spotlight", "beacon")),
    ("birds / animals", ("bird", "insect", "spider", "geese", "animal")),
    ("reflection / optical / sensor", ("reflection", "mirage", "parhelia", "sun dog", "inversion", "optical",
                                       "artifact", "artefact", "lens", "glare", "sensor")),
    ("atmospheric / natural light", ("lightning", "aurora", "marsh gas", "atmospheric", "cloud", "plasma",
                                     "zodiacal", "earthquake light", "st. elmo")),
]
EXPLANATION_ORDER = [f for f, _ in EXPLANATIONS] + ["other"]

COUNTRY_ALIASES = {"usa": "United States", "us": "United States", "u.s.": "United States", "u.s.a.": "United States",
                   "united states of america": "United States", "america": "United States", "uk": "United Kingdom",
                   "u.k.": "United Kingdom", "great britain": "United Kingdom", "england": "United Kingdom",
                   "scotland": "United Kingdom", "wales": "United Kingdom", "ussr": "Russia", "soviet union": "Russia"}

SMALL_N = 30          # rates from fewer reports than this are flagged and greyed
FADE_N = 20           # composition columns with fewer reports are faded


@functools.lru_cache(maxsize=200_000)
def part_of_day(v: str | None) -> tuple[str | None, int | None]:
    """(part of day, hour or None) from the free-text time of day."""
    s = f" {(v or '').strip().lower()} "
    if not s.strip() or any(u in s for u in (" unknown", " unspecified", " not stated", " n/a")):
        return None, None
    m = re.search(r"\b([01]?\d|2[0-3])[:.h]([0-5]\d)\b", s) or re.search(r"\b([01]?\d|2[0-3])([0-5]\d)\s*(?:hrs|hours|h)\b", s)
    hour = None
    if m:
        hour = int(m.group(1))
        if re.search(r"p\.?m\b", s) and hour < 12:
            hour += 12
        elif re.search(r"a\.?m\b", s) and hour == 12:
            hour = 0
    else:
        m = re.search(r"\b(1[0-2]|[1-9])\s*(a\.?m|p\.?m)\b", s)
        if m:
            hour = int(m.group(1)) % 12 + (12 if m.group(2).startswith("p") else 0)
    if hour is not None:
        part = ("night" if hour >= 21 or hour < 5 else "morning" if hour < 12 else
                "afternoon" if hour < 17 else "evening")
        return part, hour
    for part, words in PART_WORDS:
        if any(re.search(rf"(?<![a-z]){re.escape(w.strip())}(?![a-z])", s) for w in words):
            return part, None
    return None, None


@functools.lru_cache(maxsize=200_000)
def month_of(date: str | None) -> int | None:
    m = re.match(r"\s*\d{3,4}-(\d{2})", date or "")
    return int(m.group(1)) if m and 1 <= int(m.group(1)) <= 12 else None


@functools.lru_cache(maxsize=200_000)
def explanation_family(v: str | None) -> str | None:
    s = (v or "").strip().lower()
    if not s or s in ("none", "unknown", "n/a", "unexplained", "unidentified"):
        return None
    for fam, words in EXPLANATIONS:
        if any(w in s for w in words):
            return fam
    return "other"


@functools.lru_cache(maxsize=200_000)
def country_norm(v: str | None) -> str | None:
    s = " ".join((v or "").split())
    if not s or s.lower() in ("unknown", "unspecified", "n/a", "none"):
        return None
    return COUNTRY_ALIASES.get(s.lower(), s)


# ------------------------------------------------------- more normalising
DOW = ["Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"]
MOON8 = ["new", "waxing crescent", "first quarter", "waxing gibbous", "full", "waning gibbous", "last quarter",
         "waning crescent"]
SYNODIC = 29.530588853
NEW_MOON_2000 = 2451550.1         # Julian day of the new moon of 6 January 2000, 14:24 UTC
OBJECT_ORDER = ["1", "2", "3", "4–9", "10 or more", "several (not counted)"]
DURATION_BINS = [(10, "under 10 s"), (60, "10–60 s"), (300, "1–5 min"), (900, "5–15 min"), (3600, "15–60 min"),
                 (3 * 3600, "1–3 h"), (float("inf"), "over 3 h")]
DURATION_ORDER = [lab for _, lab in DURATION_BINS]
_WORDNUM = {"a": 1, "an": 1, "one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8,
            "nine": 9, "ten": 10, "eleven": 11, "twelve": 12, "fifteen": 15, "twenty": 20, "thirty": 30,
            "forty": 40, "forty-five": 45, "fifty": 50, "sixty": 60, "ninety": 90, "a few": 3, "few": 3,
            "several": 4, "a couple of": 2, "couple of": 2}
_UNIT = [(r"sec(?:ond)?s?|s\b", 1), (r"min(?:ute)?s?|mins?\b", 60), (r"h(?:ou)?rs?|hours?|h\b", 3600),
         (r"days?", 86400)]


def _full_date(v: str | None):
    import datetime as _dt
    m = re.fullmatch(r"\s*(\d{4})-(\d{2})-(\d{2})\s*", v or "")
    if not m:
        return None
    try:
        return _dt.date(int(m.group(1)), int(m.group(2)), int(m.group(3)))
    except ValueError:
        return None


@functools.lru_cache(maxsize=200_000)
def weekday(v: str | None) -> int | None:
    d = _full_date(v)
    return d.weekday() if d else None


@functools.lru_cache(maxsize=200_000)
def moon_phase8(v: str | None) -> int | None:
    """Phase of the Moon on that date (local noon taken as 12:00 UTC), as one of 8 equal parts of the cycle."""
    d = _full_date(v)
    if not d:
        return None
    jd = d.toordinal() + 1721424.5 + 0.5
    age = ((jd - NEW_MOON_2000) % SYNODIC) / SYNODIC
    return int((age * 8 + 0.5) % 8)


def objects_bucket(v) -> str | None:
    s = str(v or "").strip().lower()
    if not s or s in ("unknown", "unspecified", "n/a", "none"):
        return None
    m = re.match(r"(\d+)", s)
    vague = ("several", "multiple", "many", "numerous", "few", "group", "dozens", "hundreds", "formation", "couple")
    if not m and any(w in s for w in vague):
        return "several (not counted)"
    n = int(m.group(1)) if m else _WORDNUM.get(s.split(" or ")[0].split("-")[0].strip())
    if n is None:
        return None
    if n <= 0:
        return None
    return "1" if n == 1 else "2" if n == 2 else "3" if n == 3 else "4–9" if n < 10 else "10 or more"


@functools.lru_cache(maxsize=200_000)
def duration_seconds(v: str | None) -> float | None:
    """Seconds from free text such as 'about five minutes', 'two or three minutes', '15 min', 'half an hour'.
    Vague amounts count as a few (3) or several (4); 'brief' or 'some time' give None."""
    s = " ".join((v or "").lower().replace("–", "-").split())
    if not s:
        return None
    if re.search(r"\bhalf an? hour\b", s):
        return 1800.0
    if re.search(r"\b(a|an|one) and a half hours?\b", s):
        return 5400.0
    num = r"(\d+(?:\.\d+)?|a few|a couple of|couple of|few|several|forty-five|[a-z]+)"
    for unit, mult in _UNIT:
        m = re.search(rf"{num}(?:\s*(?:-|to|or)\s*{num})?\s*(?:{unit})", s)
        if not m:
            continue
        vals = []
        for g in (m.group(1), m.group(2)):
            if g is None:
                continue
            if re.fullmatch(r"\d+(?:\.\d+)?", g):
                vals.append(float(g))
            elif g in _WORDNUM:
                vals.append(float(_WORDNUM[g]))
        if vals:
            return sum(vals) / len(vals) * mult
    return None


def duration_bin(sec: float | None) -> str | None:
    if sec is None:
        return None
    return next(lab for top, lab in DURATION_BINS if sec < top)


def _js(v):
    import json as _json
    if isinstance(v, str):
        try:
            return _json.loads(v)
        except ValueError:
            return None
    return v


SKY_FLAGS = ["bright planet up", "Venus up", "Moon up, over half lit", "meteor shower peak (±1 day)",
             "rocket launch within 1,500 km, 3 h before"]


def sky_flags(r: dict) -> dict | None:
    """What the sky check found, reduced to a few yes/no facts. basis: clock (a stated time), approx (a part of
    the day taken as a time) or date (no time: checked at 22:00 local)."""
    g = r.get
    basis_txt = g("sky_basis")
    if basis_txt is None:
        return None
    basis = ("date" if "date only" in basis_txt or "no sunrise or sunset" in basis_txt
             else "approx" if basis_txt.startswith("approximate") else "clock")
    try:
        sun = float(g("sun_alt")) if g("sun_alt") is not None else None
    except ValueError:
        sun = None
    dim = sun is not None and sun < -3          # dark enough to see a bright planet
    bodies = _js(g("sky_bodies")) or []
    planets = [b for b in bodies if isinstance(b, dict) and not b.get("star") and (b.get("alt") or 0) >= 3]
    moon = _js(g("sky_moon")) or {}
    showers = _js(g("sky_showers")) or []
    launches = _js(g("sky_launches")) or []
    return {"basis": basis, "flags": {
        "bright planet up": dim and any((b.get("mag") if b.get("mag") is not None else 9) <= -1.5 for b in planets),
        "Venus up": dim and any(b.get("name") == "Venus" for b in planets),
        "Moon up, over half lit": (moon.get("alt") or -90) >= 3 and (moon.get("lit") or 0) >= 50,
        "meteor shower peak (±1 day)": any(abs(sh.get("days_from_peak", 99)) <= 1 and (sh.get("zhr") or 0) >= 20
                                           for sh in showers if isinstance(sh, dict)),
        "rocket launch within 1,500 km, 3 h before": any(
            l.get("km") is not None and l["km"] <= 1500 and 0 <= (l.get("hours_before") or -1) <= 3
            for l in launches if isinstance(l, dict))}}


# Context checks (dixie/skycontext.py): each fact is True/False only where its source was checked for that report
# (a clock time, inside the source's coverage); otherwise None and the report is left out of that fact's share.
CTX_FLAGS = ["large fireball within 60 min (CNEOS)", "scheduled weather-balloon launch within 200 km",
             "mostly cloudy or overcast", "fog or mist likely, or sky obscured", "precipitation"]
CTX_SOURCES = {CTX_FLAGS[0]: "fireballs", CTX_FLAGS[1]: "radiosondes", CTX_FLAGS[2]: "weather",
               CTX_FLAGS[3]: "weather", CTX_FLAGS[4]: "weather"}


def ctx_flags(r: dict) -> dict | None:
    fb, rs, wx = (_js(r.get(k)) or {} for k in ("ctx_fb", "ctx_rs", "ctx_wx"))
    if not (fb or rs or wx):
        return None
    ok = lambda d: isinstance(d, dict) and d.get("status") == "checked"
    fog = None
    if ok(wx) and (wx.get("fog_likely") is not None or wx.get("obscured") is not None):
        fog = bool(wx.get("fog_likely") or wx.get("obscured"))
    chance = None                       # share of the day inside a launch window at the nearest timed station
    if ok(rs):
        per = next((s.get("per_day") for s in rs.get("stations") or [] if (s.get("per_day") or 0) >= 1.5), None)
        if per is not None:
            chance = (4 if per >= 3 else 2) * 3 / 24
    return {"flags": {CTX_FLAGS[0]: fb.get("match") if ok(fb) else None,
                      CTX_FLAGS[1]: rs.get("match") if ok(rs) else None,
                      CTX_FLAGS[2]: wx.get("cloudy") if ok(wx) else None,
                      CTX_FLAGS[3]: fog,
                      CTX_FLAGS[4]: wx.get("precip") if ok(wx) else None},
            "status": {"fireballs": (fb.get("status") or "").split(":")[0] or None,
                       "radiosondes": (rs.get("status") or "").split(":")[0] or None,
                       "weather": (wx.get("status") or "").split(":")[0] or None},
            "balloon_chance": chance}


def context_checks(rows: list[dict]) -> dict:
    """Share of reports with each context fact, each over the reports its source could check."""
    have = [r for r in rows if r.get("ctx")]
    status: dict = {}
    for r in have:
        for src, st in r["ctx"]["status"].items():
            if st:
                status.setdefault(src, {}).setdefault(st, 0)
                status[src][st] += 1
    out = []
    for f in CTX_FLAGS:
        pool = [r for r in have if r["ctx"]["flags"][f] is not None]
        k = sum(1 for r in pool if r["ctx"]["flags"][f])
        lo, hi = wilson(k, len(pool))
        by_out = []
        for lab, keys in SKY_OUTCOMES:
            sub = [r for r in pool if r["outcome"] in keys]
            kk = sum(1 for r in sub if r["ctx"]["flags"][f])
            l2, h2 = wilson(kk, len(sub))
            by_out.append({"label": lab, "k": kk, "n": len(sub), "rate": kk / len(sub) if sub else 0, "lo": l2,
                           "hi": h2, "small": len(sub) < SMALL_N})
        by_dec = []
        for d in decade_order({r["decade"] for r in pool if r["decade"]}):
            sub = [r for r in pool if r["decade"] == d]
            kk = sum(1 for r in sub if r["ctx"]["flags"][f])
            by_dec.append({"decade": d, "k": kk, "n": len(sub), "small": len(sub) < SMALL_N})
        item = {"flag": f, "source": CTX_SOURCES[f], "k": k, "n": len(pool), "rate": k / len(pool) if pool else 0,
                "lo": lo, "hi": hi, "small": len(pool) < SMALL_N, "by_outcome": by_out, "by_decade": by_dec}
        if f == CTX_FLAGS[1]:
            ch = [r["ctx"]["balloon_chance"] for r in pool if r["ctx"].get("balloon_chance") is not None]
            item["chance"] = sum(ch) / len(ch) if ch else None
        out.append(item)
    decs = decade_order({x["decade"] for f in out for x in f["by_decade"] if x["n"]})
    return {"total": len(rows), "with": len(have), "status": status, "flags": out, "decades": decs}


# ------------------------------------------------------------- data
SQL = """
SELECT s.id, s.year, s.date, coalesce(c.name, '(no collection)') AS coll, c.id AS coll_id, s.shape, s.color, s.sensors, s.witnesses,
       s.witness_kind, s.outcome, s.explanation, s.source_class, s.time_of_day, s.country, s.duration,
       s.lat IS NOT NULL AS placed, k.data->>'light' AS light, s.object_count, s.quote_located,
       k.data->>'basis' AS sky_basis, k.data->>'sun_alt' AS sun_alt, k.data->'bodies' AS sky_bodies,
       k.data->'moon' AS sky_moon, k.data->'showers' AS sky_showers, k.data->'launches' AS sky_launches,
       k.data->'fireballs' AS ctx_fb, k.data->'radiosondes' AS ctx_rs, k.data->'weather' AS ctx_wx,
       ev.id AS event_id, ev.n_documents AS ndocs, ev.outcome AS event_outcome, ev.year AS event_year
FROM sightings s JOIN documents d ON d.id = s.document_id
LEFT JOIN collections c ON c.id = d.collection_id
LEFT JOIN sky_checks k ON k.sighting_id = s.id
LEFT JOIN (SELECT DISTINCT ON (es.sighting_id) es.sighting_id, e.id, e.n_documents, e.outcome, e.year
           FROM event_sightings es JOIN events e ON e.id = es.event_id
           ORDER BY es.sighting_id, e.n_documents DESC, e.id) ev ON ev.sighting_id = s.id
WHERE s.review IS DISTINCT FROM 'dropped'
ORDER BY s.id
"""


@functools.lru_cache(maxsize=50_000)
def _sensor_summary(sens: tuple) -> tuple[str | None, int]:
    return evidence_bucket(list(sens)), len(sensor_families(list(sens))[1])


def prepare(raw: list[dict]) -> list[dict]:
    out = []
    for r in raw:
        g = r.get
        part, hour = part_of_day(g("time_of_day"))
        sens = tuple(g("sensors") or ())
        ev_bucket, n_instr = _sensor_summary(sens)
        out.append({"id": r["id"], "year": r["year"], "coll": r["coll"], "coll_id": g("coll_id"),
                    "decade": decade(r["year"]),
                    "shape": shape_family(r["shape"]), "evidence": ev_bucket,
                    "n_instr": n_instr, "witnesses": witness_bucket(r["witnesses"]),
                    "kind": (r["witness_kind"] or "").strip().lower() or None,
                    "outcome": outcome_norm(r["outcome"]), "light": r["light"], "ndocs": r["ndocs"],
                    "cls": (r["source_class"] or "").strip() or None,
                    "month": month_of(g("date")), "part": part, "hour": hour,
                    "country": country_norm(g("country")), "explanation": explanation_family(g("explanation")),
                    "color": (g("color") or "").strip() or None, "duration": (g("duration") or "").strip() or None,
                    "placed": bool(g("placed")), "event": g("event_id"),
                    "dow": weekday(g("date")), "moon8": moon_phase8(g("date")),
                    "objects": objects_bucket(g("object_count")), "dur_s": duration_seconds(g("duration")),
                    "sky": sky_flags(r), "ctx": ctx_flags(r), "located": bool(g("quote_located")),
                    "event_outcome": outcome_norm(g("event_outcome")), "event_year": g("event_year"),
                    "ids": [r["id"]]})
    return out


def incidents(prepared: list[dict]) -> list[dict]:
    """One row per incident (the events table groups reports of the same date and place). Each field takes the
    first report that states it; the year is the event's (else the earliest report's); the outcome is the
    event's when it has one. Reports in no event count as their own incident. `colls` lists every collection
    the incident's reports come from, so a collection filter keeps an incident if any of its reports match."""
    groups: dict = {}
    for r in prepared:
        groups.setdefault(r["event"] if r["event"] is not None else ("s", r["id"]), []).append(r)
    out = []
    for reps in groups.values():
        first = dict(reps[0])
        for f in ("shape", "evidence", "witnesses", "kind", "outcome", "light", "cls", "month", "part", "hour",
                  "country", "explanation", "color", "duration", "objects", "dur_s", "dow", "moon8", "sky", "ctx"):
            if first.get(f) is None:
                first[f] = next((x.get(f) for x in reps if x.get(f) is not None), None)
        years = [x["year"] for x in reps if x["year"] is not None]
        first["year"] = reps[0]["event_year"] if reps[0]["event_year"] is not None else (min(years) if years else None)
        first["decade"] = decade(first["year"])
        if reps[0]["event_outcome"]:
            first["outcome"] = reps[0]["event_outcome"]
        first["placed"] = any(x["placed"] for x in reps)
        first["n_instr"] = max(x["n_instr"] for x in reps)
        first["colls"] = sorted({x["coll"] for x in reps})
        first["ids"] = [x["id"] for x in reps]
        first["n_reports"] = len(reps)
        out.append(first)
    return out


def _in_coll(r: dict, coll: str) -> bool:
    return not coll or coll in r.get("colls", [r["coll"]])


def _rate_rows(rows: list[dict], key, order: list[str] | None = None, min_n: int = 1, top: int | None = None):
    groups: dict[str, list[int]] = {}
    for r in rows:
        if r["outcome"] is None:
            continue
        g = key(r)
        if g is None:
            continue
        a = groups.setdefault(g, [0, 0])
        a[1] += 1
        a[0] += r["outcome"] == "unresolved"
    labels = [x for x in order if x in groups] if order else sorted(groups, key=lambda x: -groups[x][1])
    if order:
        labels += sorted((x for x in groups if x not in order), key=lambda x: -groups[x][1])
    if top:
        labels = labels[:top]
    out = []
    for g in labels:
        k, n = groups[g]
        if n < min_n:
            continue
        lo, hi = wilson(k, n)
        out.append({"label": g, "k": k, "n": n, "rate": k / n, "lo": lo, "hi": hi, "small": n < SMALL_N})
    return out


def _composition(rows: list[dict], field: str, order: list[str], decades: list[str], top: int = 7):
    """Share of each category per decade, over dated reports that state the field."""
    totals: dict[str, int] = {}
    for r in rows:
        if r["decade"] and r[field]:
            totals[r[field]] = totals.get(r[field], 0) + 1
    cats = [c for c in order if c in totals and c != "other"]
    cats += [c for c in sorted(totals, key=lambda c: -totals[c]) if c not in cats and c != "other"]
    keep = cats[:top]
    keep_set = set(keep)
    fold = any(c not in keep_set for c in totals)
    per: dict[str, dict[str, int]] = {d: {} for d in decades}
    for r in rows:
        v, d = r[field], r["decade"]
        if not v or d not in per:
            continue
        c = v if v in keep_set else "other"
        per[d][c] = per[d].get(c, 0) + 1
    out_rows = [{"decade": d, "n": sum(per[d].values()), "by": per[d]} for d in decades]
    stated = sum(totals.values())
    dated = sum(1 for r in rows if r["decade"])
    return {"cats": keep + (["other"] if fold else []), "rows": out_rows, "stated": stated,
            "excluded": {"undated": len(rows) - dated, "not_stated": dated - stated}}


def corro(r: dict) -> str:
    if r["ndocs"] is None:
        return "not grouped into an incident"
    return "1 document" if r["ndocs"] <= 1 else "2 documents" if r["ndocs"] == 2 else "3+ documents"


# How each "unresolved rate" panel groups a report; the atlas filter uses the same keys.
RATE_KEYS = {"collection": lambda r: r["coll"], "witnesses": lambda r: r["witnesses"], "kind": lambda r: r["kind"],
             "evidence": lambda r: r["evidence"], "corroboration": corro, "light": lambda r: r["light"],
             "class": lambda r: r["cls"], "objects": lambda r: r.get("objects")}
RATE_TITLES = {"collection": "Collection", "witnesses": "Witnesses", "kind": "Kind of witness",
               "evidence": "Sensors", "corroboration": "Documents reporting it", "light": "Sky",
               "class": "Grade", "objects": "Number of objects"}

# Fixed colour order per category list: a category keeps its colour whatever the filter (slot = position here).
COLOR_ORDER = {"shape": SHAPE_ORDER, "evidence": EVIDENCE_ORDER, "outcome": OUTCOME_ORDER,
               "part": PART_ORDER, "explanation": EXPLANATION_ORDER}


def _counts(rows: list[dict], key, order: list[str] | None = None, top: int | None = None) -> dict:
    c: dict[str, int] = {}
    for r in rows:
        v = key(r)
        if v is not None:
            c[v] = c.get(v, 0) + 1
    labels = ([x for x in order if x in c] + sorted((x for x in c if x not in order), key=lambda x: -c[x])
              if order else sorted(c, key=lambda x: (-c[x], x)))
    shown = labels[:top] if top else labels
    rest = sum(c[x] for x in labels[len(shown):])
    return {"rows": [{"label": x, "n": c[x]} for x in shown], "rest": rest, "rest_groups": len(labels) - len(shown),
            "stated": sum(c.values()), "total": len(rows)}


def _eda(rows: list[dict], unit: str) -> dict:
    """The extra exploratory panels, each with its denominator and what it leaves out."""
    hours = [0] * 24
    for r in rows:
        if r["hour"] is not None:
            hours[r["hour"]] += 1
    month = _counts(rows, lambda r: MONTHS[r["month"] - 1] if r["month"] else None, MONTHS)
    m1947 = sum(1 for r in rows if r["month"] == 7 and r["year"] == 1947)
    jul = next((x["n"] for x in month["rows"] if x["label"] == "Jul"), 0)
    expl = _counts(rows, lambda r: r["explanation"], EXPLANATION_ORDER)
    resolved_like = [r for r in rows if r["outcome"] in ("resolved", "hoax")]
    res_by: dict[str, int] = {}
    for r in rows:
        if r["explanation"] and r["outcome"] in ("resolved", "hoax"):
            res_by[r["explanation"]] = res_by.get(r["explanation"], 0) + 1
    for x in expl["rows"]:
        x["resolved"] = res_by.get(x["label"], 0)
    fields = [("date (year)", lambda r: r["year"] is not None), ("month", lambda r: r["month"] is not None),
              ("time of day", lambda r: r["part"] is not None), ("place on the map", lambda r: r["placed"]),
              ("country", lambda r: r["country"] is not None), ("shape", lambda r: r["shape"] is not None),
              ("colour", lambda r: r["color"] is not None), ("duration", lambda r: r["duration"] is not None),
              ("sensors", lambda r: r["evidence"] is not None),
              ("number of witnesses", lambda r: r["witnesses"] is not None),
              ("kind of witness", lambda r: r["kind"] is not None), ("outcome", lambda r: r["outcome"] is not None),
              ("explanation", lambda r: r["explanation"] is not None)]
    n = len(rows)
    filled = [0] * len(fields)
    for r in rows:                                   # one pass over the rows for every field
        for i, (_, fn) in enumerate(fields):
            if fn(r):
                filled[i] += 1
    return {
        "completeness": {"total": n, "rows": [{"label": f, "n": filled[i]} for i, (f, _) in enumerate(fields)]},
        "hours": {"counts": hours, "stated": sum(hours),
                  "words": _counts([r for r in rows if r["hour"] is None], lambda r: r["part"], PART_ORDER),
                  "total": n},
        "months": {**month, "jul_1947": m1947, "jul": jul},
        "countries": _counts(rows, lambda r: r["country"], None, top=12),
        "explanations": {**expl, "resolved_total": len(resolved_like),
                         "resolved_with": sum(1 for r in resolved_like if r["explanation"])},
        "unit": unit,
    }


def _median(xs: list[float]) -> float:
    xs = sorted(xs)
    n = len(xs)
    if not n:
        return 0.0
    return xs[n // 2] if n % 2 else (xs[n // 2 - 1] + xs[n // 2]) / 2


WAVE_HALF = 5          # years either side for the running baseline
WAVE_SCORE = 3.0       # robust z-score that marks a wave
WAVE_MIN = 20          # and at least this many in the year, and twice the baseline


def _top(counter: dict, k: int = 3) -> list[dict]:
    return [{"label": a, "n": b} for a, b in sorted(counter.items(), key=lambda x: (-x[1], x[0]))[:k]]


def waves(rows: list[dict]) -> dict:
    """Years far above their neighbours: count minus the median of the 10 years around it (the year itself left
    out), over a robust spread (1.4826 × median absolute deviation, at least √median and 1)."""
    import math
    by: dict[int, list[dict]] = {}
    for r in rows:
        if r["year"] is not None and r["year"] >= 1900:
            by.setdefault(r["year"], []).append(r)
    if not by:
        return {"series": [], "waves": [], "dated": 0}
    ys = range(min(by), max(by) + 1)
    n = {y: len(by.get(y, [])) for y in ys}
    series, found = [], []
    for y in ys:
        win = [n.get(x, 0) for x in range(y - WAVE_HALF, y + WAVE_HALF + 1) if x != y]
        med = _median(win)
        mad = _median([abs(v - med) for v in win])
        spread = max(1.4826 * mad, math.sqrt(max(med, 1.0)), 1.0)
        score = (n[y] - med) / spread
        wave = score >= WAVE_SCORE and n[y] >= WAVE_MIN and n[y] >= 2 * med
        series.append({"year": y, "n": n[y], "expected": med, "wave": wave})
        if wave:
            rs = by[y]
            countries: dict[str, int] = {}
            colls: dict[str, int] = {}
            for r in rs:
                if r["country"]:
                    countries[r["country"]] = countries.get(r["country"], 0) + 1
                for c in r.get("colls", [r["coll"]]):
                    colls[c] = colls.get(c, 0) + 1
            incidents_n = len({r["event"] if r["event"] is not None else ("s", r["id"]) for r in rs}) \
                if "n_reports" not in rs[0] else len(rs)
            found.append({"year": y, "n": n[y], "expected": med, "score": round(score, 1),
                          "reports": sum(len(r["ids"]) for r in rs), "incidents": incidents_n,
                          "countries": _top(countries), "collections": _top(colls),
                          "with_country": sum(countries.values())})
    return {"series": series, "waves": found, "dated": sum(n.values())}


REPEAT_ORDER = ["1 report", "2", "3", "4–5", "6–10", "11 or more"]
DOCS_ORDER = ["1 document", "2", "3", "4 or more"]


def repeats(reports: list[dict], events: dict | None, top: int = 15) -> dict:
    """How many reports and documents tell each incident (events table), and the most retold incidents."""
    groups: dict[int, list[dict]] = {}
    loose = 0
    for r in reports:
        if r["event"] is None:
            loose += 1
        else:
            groups.setdefault(r["event"], []).append(r)
    def rb(k: int) -> str:
        return "1 report" if k == 1 else str(k) if k <= 3 else "4–5" if k <= 5 else "6–10" if k <= 10 else "11 or more"
    def db(k) -> str:
        k = k or 1
        return "1 document" if k <= 1 else str(k) if k <= 3 else "4 or more"
    rep_c: dict[str, int] = {}
    doc_c: dict[str, int] = {}
    for eid, rs in groups.items():
        rep_c[rb(len(rs))] = rep_c.get(rb(len(rs)), 0) + 1
        nd = rs[0]["ndocs"]
        doc_c[db(nd)] = doc_c.get(db(nd), 0) + 1
    ranked = sorted(groups.items(), key=lambda kv: (-len(kv[1]), -(kv[1][0]["ndocs"] or 0), kv[0]))[:top]
    tops = []
    for eid, rs in ranked:
        meta = (events or {}).get(eid, {})
        tops.append({"event": eid, "reports": len(rs), "documents": rs[0]["ndocs"] or 1,
                     "collections": sorted({r["coll"] for r in rs}), "date": meta.get("date"),
                     "place": meta.get("place"), "country": meta.get("country"),
                     "summary": (meta.get("summary") or "")[:160]})
    return {"incidents": len(groups), "in_incidents": sum(len(v) for v in groups.values()), "loose": loose,
            "by_reports": [{"label": k, "n": rep_c.get(k, 0)} for k in REPEAT_ORDER],
            "by_documents": [{"label": k, "n": doc_c.get(k, 0)} for k in DOCS_ORDER],
            "multi_doc": sum(1 for rs in groups.values() if (rs[0]["ndocs"] or 1) >= 2), "top": tops}


SKY_TIMED = {"bright planet up", "Venus up", "Moon up, over half lit", "rocket launch within 1,500 km, 3 h before"}
SKY_OUTCOMES = [("unresolved", ("unresolved",)), ("resolved or hoax", ("resolved", "hoax")),
                ("insufficient data", ("insufficient data",))]


def sky(rows: list[dict]) -> dict:
    """Share of sky-checked reports with each sky fact; time-dependent facts only where a clock time was given."""
    checked = [r for r in rows if r.get("sky")]
    basis = {b: sum(1 for r in checked if r["sky"]["basis"] == b) for b in ("clock", "approx", "date")}
    out = []
    for f in SKY_FLAGS:
        pool = [r for r in checked if f not in SKY_TIMED or r["sky"]["basis"] == "clock"]
        k = sum(1 for r in pool if r["sky"]["flags"][f])
        lo, hi = wilson(k, len(pool))
        by_out = []
        for lab, keys in SKY_OUTCOMES:
            sub = [r for r in pool if r["outcome"] in keys]
            kk = sum(1 for r in sub if r["sky"]["flags"][f])
            l2, h2 = wilson(kk, len(sub))
            by_out.append({"label": lab, "k": kk, "n": len(sub), "rate": kk / len(sub) if sub else 0, "lo": l2,
                           "hi": h2, "small": len(sub) < SMALL_N})
        by_dec = []
        for d in decade_order({r["decade"] for r in pool if r["decade"]}):
            sub = [r for r in pool if r["decade"] == d]
            kk = sum(1 for r in sub if r["sky"]["flags"][f])
            by_dec.append({"decade": d, "k": kk, "n": len(sub), "small": len(sub) < SMALL_N})
        out.append({"flag": f, "timed": f in SKY_TIMED, "k": k, "n": len(pool), "rate": k / len(pool) if pool else 0,
                    "lo": lo, "hi": hi, "by_outcome": by_out, "by_decade": by_dec})
    return {"total": len(rows), "checked": len(checked), "basis": basis, "flags": out}


def _null_check(counts: list[int]) -> dict:
    tot = sum(counts)
    exp = tot / len(counts) if counts else 0
    chi2 = sum((c - exp) ** 2 / exp for c in counts) if exp else 0.0
    crit = {6: 12.59, 7: 14.07}.get(len(counts) - 1)
    return {"counts": counts, "total": tot, "expected": exp, "chi2": round(chi2, 1), "df": len(counts) - 1,
            "crit05": crit}


def durations(rows: list[dict]) -> dict:
    stated = [r for r in rows if r["duration"]]
    parsed = [r for r in stated if r["dur_s"] is not None]
    c = {lab: 0 for lab in DURATION_ORDER}
    for r in parsed:
        c[duration_bin(r["dur_s"])] += 1
    secs = sorted(r["dur_s"] for r in parsed)
    return {"rows": [{"label": k, "n": v} for k, v in c.items()], "stated": len(stated), "parsed": len(parsed),
            "total": len(rows), "median_s": _median(secs) if secs else None}


QUALITY_FIELDS = [("year", lambda r: r["year"] is not None), ("full date", lambda r: r["dow"] is not None),
                  ("place on map", lambda r: r["placed"]), ("country", lambda r: r["country"] is not None),
                  ("time of day", lambda r: r["part"] is not None), ("shape", lambda r: r["shape"] is not None),
                  ("sensors", lambda r: r["evidence"] is not None), ("duration", lambda r: r["duration"] is not None),
                  ("outcome", lambda r: r["outcome"] is not None)]


def quality(prepared: list[dict], review_rows: list[dict] | None) -> dict:
    """Per collection, over everything (filters don't apply): quote found on its page, hand review, and how often
    each field is stated (dropped reports left out of the field shares)."""
    rev = {r["coll"]: r for r in (review_rows or [])}
    by: dict[str, list[dict]] = {}
    for r in prepared:
        by.setdefault(r["coll"], []).append(r)
    out = []
    for c in sorted(by, key=lambda c: -len(by[c])):
        rs = by[c]
        q = rev.get(c, {})
        out.append({"coll": c, "reports": len(rs), "located": sum(1 for r in rs if r["located"]),
                    "ok": q.get("ok", 0), "fixed": q.get("fixed", 0), "dropped": q.get("dropped", 0),
                    "fields": {f: sum(1 for r in rs if fn(r)) for f, fn in QUALITY_FIELDS}})
    return {"rows": out, "fields": [f for f, _ in QUALITY_FIELDS]}


# ------------------------------------------------------------- source coverage
# Facts about a source that help read its range, matched on the collection name (case-insensitive).
COLL_NOTES = [
    (r"nuforc", "self-reported to NUFORC; not investigated or adjudicated"),
    (r"blue ?book", "US Air Force case index; Project Blue Book closed in December 1969"),
    (r"condon", "the Condon study (University of Colorado) ran 1966–68"),
    (r"aaro", "AARO was set up in 2022"),
    (r"geipan", "French CNES office; each case graded A–D"),
    (r"pursue", "US government records released under PURSUE"),
]


def coll_note(name: str) -> str | None:
    n = (name or "").lower()
    return next((note for pat, note in COLL_NOTES if re.search(pat, n)), None)


def coverage(rows: list[dict], colls: list[str] | None = None) -> dict:
    """Which collection supplies which years: per collection its first and last dated year, reports per year,
    and how many are undated; plus a caption, worked out from the data, about a fall in the counts that the
    sources explain (a large source ending, with little or nothing taking over)."""
    by: dict[str, dict] = {}
    for r in rows:
        for c in r.get("colls", [r["coll"]]):
            slot = by.setdefault(c, {"years": {}, "n": 0, "undated": 0})
            slot["n"] += 1
            if r["year"] is None:
                slot["undated"] += 1
            else:
                slot["years"][r["year"]] = slot["years"].get(r["year"], 0) + 1
    order = [c for c in (colls or []) if c in by] + sorted(c for c in by if c not in (colls or []))
    out = []
    for c in order:
        ys = by[c]["years"]
        core = None
        if ys:                                   # the years holding the middle 90% of its dated reports
            seq = sorted(ys.items())
            tot, acc, lo_y, hi_y = sum(ys.values()), 0, None, None
            for y, v in seq:
                acc += v
                if lo_y is None and acc >= 0.05 * tot:
                    lo_y = y
                if hi_y is None and acc >= 0.95 * tot:
                    hi_y = y
            core = [lo_y, hi_y]
        out.append({"coll": c, "n": by[c]["n"], "undated": by[c]["undated"], "dated": sum(ys.values()),
                    "first": min(ys) if ys else None, "last": max(ys) if ys else None, "core": core,
                    "peak": max(ys, key=lambda y: (ys[y], -y)) if ys else None,
                    "years": {str(y): v for y, v in sorted(ys.items())}, "note": coll_note(c)})
    dated = [x for x in out if x["first"] is not None]
    lo = min((x["first"] for x in dated), default=None)
    hi = max((x["last"] for x in dated), default=None)
    return {"rows": out, "from": lo, "to": hi, "caption": coverage_caption(out, hi)}


def coverage_caption(rows: list[dict], latest: int | None, window: int = 10) -> str:
    """One sentence on a drop in the counts that the sources explain, or "" when there is none to explain."""
    total = sum(x["dated"] for x in rows)
    if not total or latest is None:
        return ""
    per_year: dict[int, int] = {}
    for x in rows:
        for y, v in x["years"].items():
            per_year[int(y)] = per_year.get(int(y), 0) + v
    best = None
    for x in sorted(rows, key=lambda x: -x["dated"]):
        if x["last"] is None or x["dated"] < 0.15 * total or x["last"] > latest - 5:
            continue                          # a big source that stops well before the latest year
        end = x["last"]
        before = sum(per_year.get(y, 0) for y in range(end - window + 1, end + 1)) / window
        after = sum(per_year.get(y, 0) for y in range(end + 1, min(latest, end + window) + 1)) /             max(1, min(latest, end + window) - end)
        if before and after < 0.5 * before:
            best = (x, end, before, after)
            break
    if not best:
        return ""
    x, end, before, after = best
    after_total = sum(v for y in rows for yy, v in y["years"].items() if int(yy) > end) or 1
    later = [y["coll"] for y in rows if y is not x
             and sum(v for yy, v in y["years"].items() if int(yy) > end) >= 0.1 * after_total]
    first = (f"The drop after {end} reflects the sources: {x['coll']} ends in {end}" +
             (f" ({x['note'].split('; ')[-1]})" if x.get("note") and "closed" in x["note"] else ""))
    if later and after >= 0.1 * before:
        rest = (f", and after it mainly {', '.join(later)} contribute "
                f"(about {after:,.0f} a year in the next {window} years, against {before:,.0f} before)")
    else:
        rest = (f", and no source in the library collects ordinary reports for most later years "
                f"(about {after:,.0f} a year in the next {window} years, against {before:,.0f} before)")
    return first + rest + ". Counts per year follow what was collected, not how much was seen."


async def reference_counts(c) -> list[dict]:
    """Cited yearly totals from official and organisational reports (table reference_counts), if it exists.
    These are figures reported elsewhere, not rows in the library."""
    if not await c.fetchval("SELECT to_regclass('reference_counts') IS NOT NULL"):
        return []
    try:
        rows = await c.fetch("SELECT source, year, count, scope, kind, url, note FROM reference_counts "
                             "WHERE year IS NOT NULL AND count IS NOT NULL ORDER BY source, year")
    except Exception:                       # a table with another shape: show nothing rather than fail
        return []
    return [{k: (v if not hasattr(v, "isoformat") else v.isoformat()) for k, v in dict(r).items()} for r in rows]


# ------------------------------------------------------------- flows (Sankey)
SANKEY_FIELDS = {   # stage key: (title, value of one report or incident)
    "collection": ("Collection", lambda r: r["coll"]),
    "decade": ("Decade", lambda r: r["decade"]),
    "sensors": ("Sensors", lambda r: r["evidence"]),
    "kind": ("Kind of witness", lambda r: r["kind"]),
    "shape": ("Shape", lambda r: r["shape"]),
    "outcome": ("Outcome", lambda r: r["outcome"]),
    "explanation": ("Explanation given", lambda r: r["explanation"]),
}
SANKEY_DEFAULT = ["collection", "sensors", "outcome"]
SANKEY_TOP = 8            # values per stage before the rest are grouped as "other"
NOT_STATED = "not stated"
SANKEY_ORDER = {"sensors": EVIDENCE_ORDER, "outcome": OUTCOME_ORDER, "shape": SHAPE_ORDER,
                "explanation": EXPLANATION_ORDER}


def sankey_stages(v: str | None) -> list[str]:
    """2–4 distinct stage keys from 'a,b,c'; anything else gives the default."""
    out = []
    for k in (v or "").split(","):
        k = k.strip()
        if k in SANKEY_FIELDS and k not in out:
            out.append(k)
    return out[:4] if len(out) >= 2 else list(SANKEY_DEFAULT)


def sankey_keep(rows: list[dict], stages: list[str], top: int = SANKEY_TOP) -> dict[str, list[str]]:
    """Per stage, the values shown by name: the `top` most frequent over the rows in view (ties by name).
    Everything else in that stage is grouped as "other". Computed the same way for the chart and the atlas."""
    keep = {}
    for st in stages:
        fn = SANKEY_FIELDS[st][1]
        c: dict[str, int] = {}
        for r in rows:
            v = fn(r)
            if v is not None:
                c[v] = c.get(v, 0) + 1
        # decades are few and ordered in time: never folded into "other"
        keep[st] = sorted(c, key=lambda x: (-c[x], str(x)))[:None if st == "decade" else top]
    return keep


def sankey_value(r: dict, st: str, keep: dict, missing: bool):
    """The node a row falls in at one stage; None when the value is missing and missing values are left out."""
    v = SANKEY_FIELDS[st][1](r)
    if v is None:
        return NOT_STATED if missing else None
    return v if v in keep[st] else "other"


def sankey(rows: list[dict], stages: list[str], missing: bool = True, colls: list[str] | None = None,
           top: int = SANKEY_TOP) -> dict:
    """Flow counts between consecutive stages. With outcome among the stages every band is also split by
    outcome, so bands can be coloured by how the reports ended. In incident mode the rows are incidents, whose
    values are those of their first report that states each field (the event's outcome when it has one)."""
    keep = sankey_keep(rows, stages, top)
    by_outcome = "outcome" in stages
    oi = stages.index("outcome") if by_outcome else None
    paths = []
    excluded = 0
    for r in rows:
        vals = [sankey_value(r, st, keep, missing) for st in stages]
        if any(v is None for v in vals):
            excluded += 1
            continue
        paths.append(vals)
    nodes, index = [], {}
    for i, st in enumerate(stages):
        counts: dict = {}
        for vals in paths:
            counts[vals[i]] = counts.get(vals[i], 0) + 1
        order = SANKEY_ORDER.get(st) or (colls if st == "collection" and colls else None)
        if st == "decade":
            order = decade_order({v for v in counts if v not in ("other", NOT_STATED)})
        named = [v for v in keep[st] if v in counts]
        if order:
            named = [v for v in order if v in named] + [v for v in named if v not in order]
        for v in named + [v for v in ("other", NOT_STATED) if v in counts]:
            index[(i, v)] = len(nodes)
            nodes.append({"stage": i, "label": v, "n": counts[v],
                          "kind": "missing" if v == NOT_STATED else "other" if v == "other" and v not in keep[st]
                          else "value"})
    links: dict = {}
    for vals in paths:
        o = vals[oi] if by_outcome else None
        for i in range(len(stages) - 1):
            key = (index[(i, vals[i])], index[(i + 1, vals[i + 1])], o)
            links[key] = links.get(key, 0) + 1
    folded = {st: max(0, len({SANKEY_FIELDS[st][1](r) for r in rows} - {None}) - len(keep[st])) for st in stages}
    return {"stages": [{"key": st, "title": SANKEY_FIELDS[st][0]} for st in stages],
            "options": [{"key": k, "title": t} for k, (t, _) in SANKEY_FIELDS.items()],
            "nodes": nodes, "links": [{"source": a, "target": b, "outcome": o, "n": n}
                                      for (a, b, o), n in sorted(links.items(), key=lambda x: (x[0][0], x[0][1], str(x[0][2])))],
            "total": len(paths), "in_view": len(rows), "excluded": excluded, "missing": missing,
            "by_outcome": by_outcome, "top": top, "folded": folded,
            "missing_shown": sum(1 for n in nodes if n["kind"] == "missing")}


# ------------------------------------------------------------- how sources compare
SOURCE_GROUPS = ["Project Blue Book", "GEIPAN", "Documents and books", "NUFORC (self-reported)"]
ADJUDICATING = SOURCE_GROUPS[:3]
VERDICT_ORDER = ["explained", "insufficient data", "unexplained"]
NOT_STATED_V = "not stated"


@functools.lru_cache(maxsize=256)
def source_group(coll: str | None) -> str:
    n = (coll or "").lower()
    if re.search(r"blue ?book", n):
        return "Project Blue Book"
    if "geipan" in n:
        return "GEIPAN"
    if "nuforc" in n:
        return "NUFORC (self-reported)"
    return "Documents and books"


def verdict(outcome: str | None) -> str:
    """One vocabulary for every source: GEIPAN A/B, Blue Book's named explanations and the documents' "resolved"
    or "hoax" are explained; C and "Insufficient Data" are insufficient data; D and "Unidentified" are
    unexplained. "Under analysis" and no outcome are not stated."""
    if outcome in ("resolved", "hoax"):
        return "explained"
    if outcome == "insufficient data":
        return "insufficient data"
    if outcome == "unresolved":
        return "unexplained"
    return NOT_STATED_V


def _fold(s: str) -> str:
    import unicodedata
    return "".join(c for c in unicodedata.normalize("NFKD", s.lower()) if not unicodedata.combining(c))


# GEIPAN's identification texts are French; mapped to the same families by keyword (first match wins). Anything
# that matches nothing stays "other" rather than being guessed.
GEIPAN_FAMILIES = [   # (family, regular expressions on the accent-folded text)
    ("hoax", (r"canular", r"mystification", r"supercherie", r"trucage", r"\bmontage", r"\bfarce", r"fabrication")),
    ("meteor / comet", (r"meteor", r"bolide", r"comete", r"etoile filante", r"boule de feu")),
    ("flares / searchlights", (r"fusee eclairante", r"projecteur", r"laser", r"sky ?tracer", r"feux? d.artifice",
                               r"\bphare", r"animation lumineuse", r"festivit", r"spectacle")),
    ("balloon / lantern", (r"ballon", r"lanterne")),
    ("satellite / rocket / debris", (r"satellite", r"starlink", r"station spatiale", r"\biss\b", r"iridium",
                                     r"\bfusee", r"debris", r"lanceur", r"rentree", r"vehicule spatial")),
    ("star / planet / moon", (r"venus", r"jupiter", r"saturne", r"\bmars\b", r"planete", r"etoile", r"\blune\b",
                              r"astronomique", r"sirius", r"\bastre")),
    ("aircraft / drone", (r"avion", r"helicoptere", r"aeronef", r"drone", r"dirigeable", r"planeur", r"\bulm\b",
                          r"trafic aerien", r"trainee", r"paramoteur", r"parapente", r"patrouille de france",
                          r"man(oe|œ)uvres? aerienne", r"aerien")),
    ("birds / animals", (r"oiseau", r"insecte", r"animal")),
    ("reflection / optical / sensor", (r"reflet", r"optique", r"poussiere", r"artefact", r"parasite", r"lentille",
                                       r"defaut", r"capteur", r"pixel")),
    ("atmospheric / natural light", (r"foudre", r"aurore", r"nuage", r"atmospherique", r"eclair\b", r"\bhalo",
                                     r"orage")),
]
_GEIPAN_RES = [(fam, re.compile("|".join(pats))) for fam, pats in GEIPAN_FAMILIES]


@functools.lru_cache(maxsize=50_000)
def geipan_family(text: str | None) -> str | None:
    t = _fold(text or "")
    if not t:
        return None
    return next((fam for fam, rx in _GEIPAN_RES if rx.search(t)), "other")


def _group_share(rows: list[dict], key, cats: list[str], groups: list[str]) -> list[dict]:
    out = []
    for g in groups:
        rr = [r for r in rows if r["_g"] == g]
        by: dict[str, int] = {}
        for r in rr:
            v = key(r)
            if v is not None:
                by[v] = by.get(v, 0) + 1
        n = sum(by.values())
        out.append({"group": g, "n": n, "of": len(rr), "by": {c: by.get(c, 0) for c in cats if by.get(c)},
                    "small": n < SMALL_N})
    return out


def compare(prepared: list[dict], raw_expl: dict | None = None, events: dict | None = None) -> dict:
    """Official sources side by side, ignoring the page filters (computed once per reload). raw_expl maps
    report id -> the explanation text as stored (needed for GEIPAN's French wording)."""
    raw_expl = raw_expl or {}
    rows = []
    for r in prepared:
        g = source_group(r["coll"])
        v = verdict(r["outcome"])
        fam = None
        if v == "explained":
            fam = (geipan_family(raw_expl.get(r["id"])) if g == "GEIPAN" else r["explanation"]) or "other"
            if r["outcome"] == "hoax":
                fam = "hoax"
        rows.append({**r, "_g": g, "_v": v, "_fam": fam})
    present = [g for g in SOURCE_GROUPS if any(x["_g"] == g for x in rows)]
    adj = [g for g in ADJUDICATING if g in present]

    # 1. outcome mix, among adjudicated records, with intervals; "not stated" counted beside it
    outcome = []
    for g in present:
        rr = [r for r in rows if r["_g"] == g]
        cnt = {c: sum(1 for r in rr if r["_v"] == c) for c in VERDICT_ORDER + [NOT_STATED_V]}
        n = sum(cnt[c] for c in VERDICT_ORDER)
        cis = {c: wilson(cnt[c], n) for c in VERDICT_ORDER} if n else {}
        outcome.append({"group": g, "total": len(rr), "n": n, "not_stated": cnt[NOT_STATED_V],
                        "by": {c: cnt[c] for c in VERDICT_ORDER}, "ci": cis, "small": n < SMALL_N,
                        "adjudicating": g in ADJUDICATING})
    bb = next((o for o in outcome if o["group"] == "Project Blue Book"), None)
    # 2. explanation families among the explained
    explained = [r for r in rows if r["_v"] == "explained" and r["_g"] in adj]
    expl = _group_share(explained, lambda r: r["_fam"], EXPLANATION_ORDER, adj)
    # 3. unexplained share by decade
    decs = decade_order({r["decade"] for r in rows if r["decade"] and r["_v"] != NOT_STATED_V and r["_g"] in adj})
    by_decade, hidden = [], 0
    for g in adj:
        pts = []
        for d in decs:
            rr = [r for r in rows if r["_g"] == g and r["decade"] == d and r["_v"] != NOT_STATED_V]
            if not rr:
                continue
            k = sum(1 for r in rr if r["_v"] == "unexplained")
            if len(rr) < SMALL_N:
                hidden += 1
                continue
            lo, hi = wilson(k, len(rr))
            pts.append({"decade": d, "k": k, "n": len(rr), "rate": k / len(rr), "lo": lo, "hi": hi})
        by_decade.append({"group": g, "points": pts})
    # 4. the same incident in two adjudicating sources: do their verdicts agree?
    ev: dict = {}
    for r in rows:
        if r["event"] is not None and r["_g"] in adj and r["_v"] != NOT_STATED_V:
            ev.setdefault(r["event"], {}).setdefault(r["_g"], []).append(r["_v"])
    pairs: dict[tuple, dict] = {}
    disagree = []
    for eid, per in ev.items():
        if len(per) < 2:
            continue
        top = {g: max(set(vs), key=lambda v: (vs.count(v), -VERDICT_ORDER.index(v))) for g, vs in per.items()}
        gs = [g for g in adj if g in top]
        for i in range(len(gs)):
            for j in range(i + 1, len(gs)):
                key = (gs[i], gs[j])
                p = pairs.setdefault(key, {"a": gs[i], "b": gs[j], "n": 0, "agree": 0})
                p["n"] += 1
                if top[gs[i]] == top[gs[j]]:
                    p["agree"] += 1
                elif len(disagree) < 40:
                    e = (events or {}).get(eid) or {}
                    disagree.append({"event": eid, "date": e.get("date"), "place": e.get("place") or e.get("country"),
                                     "a": gs[i], "va": top[gs[i]], "b": gs[j], "vb": top[gs[j]]})
    agreement = []
    for p in pairs.values():
        lo, hi = wilson(p["agree"], p["n"])
        agreement.append({**p, "rate": p["agree"] / p["n"], "lo": lo, "hi": hi, "small": p["n"] < SMALL_N})
    # 5. what people describe, every source including the self-reported one
    describe = {
        "shape": {"cats": SHAPE_ORDER, "rows": _group_share(rows, lambda r: r["shape"], SHAPE_ORDER, present)},
        "evidence": {"cats": EVIDENCE_ORDER, "rows": _group_share(rows, lambda r: r["evidence"], EVIDENCE_ORDER,
                                                                   present)},
        "part": {"cats": PART_ORDER, "rows": _group_share(rows, lambda r: r["part"], PART_ORDER, present)},
    }
    return {"groups": present, "adjudicating": adj, "outcome": outcome, "explanations": expl,
            "explanation_order": EXPLANATION_ORDER, "decades": decs, "by_decade": by_decade,
            "hidden_decades": hidden, "agreement": agreement, "disagreements": disagree,
            "incidents_shared": sum(1 for per in ev.values() if len(per) >= 2), "describe": describe,
            "bluebook": {"read": bb["n"] if bb else 0, "total": bb["total"] if bb else 0},
            "small_n": SMALL_N}



def aggregate(prepared: list[dict], coll: str = "", y0: int | None = None, y1: int | None = None,
              all_colls: list[str] | None = None, mode: str = "reports", extra: dict | None = None,
              stages: list[str] | None = None, missing: bool = True) -> dict:
    base = ((extra or {}).get("_incidents") or incidents(prepared)) if mode == "incidents" else prepared
    rows = [r for r in base if _in_coll(r, coll)]
    in_coll = len(rows)
    undated_total = sum(1 for r in rows if r["year"] is None)
    if y0 is not None or y1 is not None:
        rows = [r for r in rows if r["year"] is not None and (y0 is None or r["year"] >= y0)
                and (y1 is None or r["year"] <= y1)]
    decades = decade_order({r["decade"] for r in rows if r["decade"]})
    colls = all_colls or sorted({r["coll"] for r in prepared})
    vol: dict[str, dict[str, int]] = {d: {} for d in decades}
    for r in rows:
        if r["decade"]:
            by = vol[r["decade"]]
            by[r["coll"]] = by.get(r["coll"], 0) + 1
    volume = [{"decade": d, "n": sum(vol[d].values()), "by": vol[d]} for d in decades]
    dated = sum(v["n"] for v in volume)
    stated = [r for r in rows if r["outcome"]]
    unres = sum(1 for r in stated if r["outcome"] == "unresolved")
    lo, hi = wilson(unres, len(stated))

    panels = [
        ("collection", "By collection",
         "Different populations: declassified records, books written about cases, and AARO's own imagery.",
         lambda r: r["coll"], colls, None),
        ("witnesses", "Number of witnesses", "Estimated from the free-text witness field: named people, numbers "
         "and plurals.", lambda r: r["witnesses"], WITNESS_ORDER, None),
        ("kind", "Kind of witness", "The eight most common kinds.", lambda r: r["kind"], None, 8),
        ("evidence", "Sensors", "Instrument types: radar, photo, video/infrared, other.", lambda r: r["evidence"],
         EVIDENCE_ORDER, None),
        ("corroboration", "Documents reporting the same incident", "From the events table. More documents is not "
         "more independent witnesses: books often retell the same account.", corro,
         ["1 document", "2 documents", "3+ documents", "not grouped into an incident"], None),
        ("light", "Sky at the time", "Only reports with a sky check (a full date and a place precise enough).",
         lambda r: r["light"], LIGHT_ORDER, None),
        ("objects", "Number of objects", "As stated in the report; \u201cseveral\u201d and the like are not counted.",
         lambda r: r.get("objects"), OBJECT_ORDER, None),
    ]
    self_rep = [c for c in colls if "self-reported" in (coll_note(c) or "")]
    if self_rep:
        panels[0] = (panels[0][0], panels[0][1], panels[0][2] + f" {', '.join(self_rep)}: self-reported and not "
                     "investigated, so its outcomes (if any) are not adjudications.", *panels[0][3:])
    if any(r["cls"] for r in rows):
        panels.append(("class", "Outside database's grade", "GEIPAN A–D where imported.", lambda r: r["cls"], None,
                       None))
    by_coll: dict[str, list[dict]] = {}
    for r in rows:
        by_coll.setdefault(r["coll"], []).append(r)
    rates = []
    for key, title, note, fn, order, top in panels:
        pooled = _rate_rows(rows, fn, order, top=top)
        with_field = sum(1 for r in stated if fn(r) is not None)
        within = []
        if key != "collection":
            for c in colls:
                rr = _rate_rows(by_coll.get(c, []), fn, order, top=top)
                if rr:
                    within.append({"coll": c, "rows": rr})
        rates.append({"key": key, "title": title, "note": note, "rows": pooled, "within": within,
                      "with_field": with_field, "with_outcome": len(stated)})

    kinds: dict[str, int] = {}
    for r in prepared:                      # fixed order (and colour) for kinds of witness: overall frequency
        if r["kind"]:
            kinds[r["kind"]] = kinds.get(r["kind"], 0) + 1
    kind_order = sorted(kinds, key=lambda k: (-kinds[k], k))[:7]
    comps = []
    for key, title, of, order, top in (("shape", "Shape", "a stated shape", SHAPE_ORDER, 7),
                                       ("evidence", "Sensors", "a stated sensor", EVIDENCE_ORDER, 7),
                                       ("outcome", "Outcome", "a stated outcome", OUTCOME_ORDER, 7),
                                       ("coll", "Collection", "a collection", colls, 8),
                                       ("kind", "Kind of witness", "a stated kind of witness", kind_order, 7),
                                       ("explanation", "Explanation given", "a stated explanation",
                                        EXPLANATION_ORDER, 7)):
        comps.append({"key": key, "title": title, "of": of, **_composition(rows, key, order, decades, top)})
    unit = "incidents" if mode == "incidents" else "reports"
    reports_view = [r for r in prepared if _in_coll(r, coll) and (
        (y0 is None and y1 is None) or (r["year"] is not None and (y0 is None or r["year"] >= y0)
                                         and (y1 is None or r["year"] <= y1)))]
    more = {"waves": waves(rows), "repeats": repeats(reports_view, (extra or {}).get("events")),
            "sky": sky(reports_view), "context": context_checks(reports_view), "durations": durations(rows),
            "objects": _counts(rows, lambda r: r.get("objects"), OBJECT_ORDER),
            "dow": {**_null_check([sum(1 for r in reports_view if r["dow"] == i) for i in range(7)]), "labels": DOW},
            "moon": {**_null_check([sum(1 for r in reports_view if r["moon8"] == i) for i in range(8)]),
                     "labels": MOON8},
            "quality": (extra or {}).get("_quality") or quality(prepared, (extra or {}).get("review"))}
    return {
        "mode": mode, "unit": unit, "n": len(rows), "in_collection": in_coll, "undated": undated_total,
        "dated": dated, "undated_in_view": len(rows) - dated, "year_filter": y0 is not None or y1 is not None,
        "collections": colls, "decades": decades, "volume": volume,
        "unresolved": {"k": unres, "n": len(stated), "rate": unres / len(stated) if stated else 0, "lo": lo,
                       "hi": hi},
        "corroborated": sum(1 for r in rows if (r["ndocs"] or 0) >= 2),
        "reports_total": sum(len(r["ids"]) for r in rows),
        "compositions": comps, "rates": rates, "small_n": SMALL_N, "fade_n": FADE_N,
        "colors": {**COLOR_ORDER, "kind": kind_order, "objects": OBJECT_ORDER, "duration": DURATION_ORDER},
        "eda": _eda(rows, unit), "more": more,
        "sankey": sankey(rows, stages or list(SANKEY_DEFAULT), missing, colls),
        "coverage": coverage(rows, colls),
        "reference": [r for r in (extra or {}).get("reference", []) if (y0 is None or r["year"] >= y0)
                      and (y1 is None or r["year"] <= y1)],
        "coll_notes": {c: coll_note(c) for c in colls if coll_note(c)},
        "compare": (extra or {}).get("_compare") or compare(prepared, (extra or {}).get("geipan_expl"),
                                                            (extra or {}).get("events")),
    }


# ------------------------------------------------------------- page
PAGE_HTML = r"""<title>Patterns in reported UFO sightings · __TITLE__</title>
<style>__STYLE__
.viz-root { color-scheme: light; --surface-1: #ffffff; --text-1: #1b1d24; --text-2: #4a4f5c; --muted: #737887;
  --grid: #e1e0d9; --axis: #c3c2b7; --other: #b9b8b1; --small: #a7a59c;
  --s1: #2a78d6; --s2: #eb6834; --s3: #1baf7a; --s4: #eda100; --s5: #e87ba4; --s6: #008300; --s7: #6250d6; --s8: #e34948 }
@media (prefers-color-scheme: dark) { :root:where(:not([data-theme="light"])) .viz-root { color-scheme: dark;
  --surface-1: #1a1f29; --text-1: #ebe7df; --text-2: #b2b6c2; --muted: #8a8f9c; --grid: #2a303c; --axis: #3a4650;
  --other: #5d6468; --small: #56606a;
  --s1: #3987e5; --s2: #d95926; --s3: #199e70; --s4: #c98500; --s5: #d55181; --s6: #2e9b2e; --s7: #9085e9; --s8: #e66767 } }
:root[data-theme="dark"] .viz-root { color-scheme: dark;
  --surface-1: #1a1f29; --text-1: #ebe7df; --text-2: #b2b6c2; --muted: #8a8f9c; --grid: #2a303c; --axis: #3a4650;
  --other: #5d6468; --small: #56606a;
  --s1: #3987e5; --s2: #d95926; --s3: #199e70; --s4: #c98500; --s5: #d55181; --s6: #2e9b2e; --s7: #9085e9; --s8: #e66767 }
main { max-width: 1280px; margin: 0 auto; padding: 24px 24px 60px; display: grid; grid-template-columns: minmax(0, 1fr);
  gap: 18px }
@media (max-width: 640px) { main { padding: 16px 16px 48px } }
main > *, .card > *, .grid2 > * { min-width: 0 }
h2 { margin: 10px 0 -6px; font-size: 17px; font-weight: 600; scroll-margin-top: 120px }
details > div { overflow-x: auto }
/* narrow charts (drawn 560-620 wide) stay at a readable size in full-width cards */
svg[viewBox^="0 0 560 "], svg[viewBox^="0 0 620 "] { max-width: 720px }
/* wide charts keep their labels legible on a phone: they scroll inside their card instead */
@media (max-width: 700px) { #vol, #cov, #wave, #flow, #cmp-dec { overflow-x: auto }
  svg[viewBox^="0 0 1100 "], svg[viewBox^="0 0 960 "] { min-width: 720px } }
h3 { margin: 0; font-size: 14px }
p { margin: 0; color: var(--ink-2); max-width: 78ch } .sub { font-size: 13px; color: var(--ink-2) }
.excl { font-size: 12px; color: var(--ink-2); font-variant-numeric: tabular-nums }
.filters.bar { position: sticky; top: var(--bar-h, 52px); z-index: 2; background: var(--paper); padding: 8px 0;
  border-bottom: 1px solid var(--rule); margin: -8px 0 0 }
.filters label.fld { display: inline-flex; gap: 6px; align-items: center; font-size: 13px; color: var(--ink-2) }
.filters input[inputmode] { width: 84px; height: 34px; border-radius: 8px } .filters .push { margin-left: auto }
.seg { flex-wrap: wrap; max-width: 100% }
.seg label { padding: 4px 10px; border-radius: 7px; cursor: pointer; font-size: 13px; color: var(--ink-2); white-space: nowrap }
.seg input { position: absolute; opacity: 0; pointer-events: none }
.seg label:has(input:checked) { background: var(--surface); color: var(--ink); font-weight: 600; box-shadow: 0 1px 2px rgba(0, 0, 0, .08) }
.seg label:has(input:focus-visible) { outline: 2px solid var(--accent); outline-offset: -2px }
nav.jump { font-size: 13px }
.flowctl { display: flex; flex-wrap: wrap; gap: 6px 14px; align-items: center; margin: 4px 0 8px; font-size: 13px }
#flow svg .band { fill-opacity: .42; transition: fill-opacity .12s } #flow svg .mk:hover .band, #flow svg .mk:focus .band { fill-opacity: .78 }
#flow svg .mk:focus { outline: none } #flow svg .mk:focus rect.node, #flow svg .mk:focus .band { stroke: var(--ink); stroke-width: 1.5 }
#flow svg text { font-size: 11px; fill: var(--ink) } #flow svg text.st { font-weight: 600; fill: var(--ink-2) }
.statgrid .stat { align-content: start }
.statgrid .stat:nth-child(1) { --hue: var(--hue-3) } .statgrid .stat:nth-child(2) { --hue: var(--bad) }
.statgrid .stat:nth-child(3) { --hue: var(--hue-4) } .statgrid .stat:nth-child(4) { --hue: var(--hue-2) }
.card { display: grid; gap: 6px; align-content: start } .card h3 { font-size: 15px; font-weight: 600 }
.grid2 { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 14px }
@media (max-width: 760px) { .grid2 { grid-template-columns: 1fr } }
.legend { display: flex; flex-wrap: wrap; gap: 4px 14px; font-size: 12px; color: var(--ink-2) }
.legend i { display: inline-block; width: 10px; height: 10px; border-radius: 2px; margin-right: 5px; vertical-align: -1px }
svg { display: block; width: 100%; height: auto; overflow: visible }
svg text { fill: var(--muted); font: 11px system-ui, -apple-system, "Segoe UI", sans-serif; font-variant-numeric: tabular-nums }
svg .lab { fill: var(--text-2); font-size: 12px } svg .val { fill: var(--text-1) } svg .smalltxt { fill: var(--muted); font-style: italic }
.gridl { stroke: var(--grid); stroke-width: 1 } .axis { stroke: var(--axis); stroke-width: 1 }
.mk { cursor: default; outline: none } .mk.go { cursor: pointer }
.mk rect.hit { fill: transparent }
.mk:hover rect.hit { fill: var(--rule); fill-opacity: .35 }
.mk:focus-visible rect.hit { fill: var(--rule); fill-opacity: .35; stroke: var(--accent); stroke-width: 2 }
.faded { opacity: .45 }
details { font-size: 13px } summary { cursor: pointer; color: var(--accent) }
summary:focus-visible, a:focus-visible, button:focus-visible, select:focus-visible, input:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px }
.method { font-size: 13.5px; color: var(--ink-2) } .method summary { color: var(--ink); font-weight: 600 }
.method ul { margin: 6px 0 0; padding-left: 20px } .method li { margin: 4px 0; max-width: 90ch }
table { border-collapse: collapse; margin-top: 6px; font-size: 12px; font-variant-numeric: tabular-nums }
th, td { padding: 3px 8px; border-bottom: 1px solid var(--rule); text-align: right } th:first-child, td:first-child { text-align: left }
td a { color: var(--accent) }
#tip { position: fixed; pointer-events: none; background: var(--surface); color: var(--ink); border: 1px solid var(--rule);
  border-radius: 4px; padding: 6px 9px; font-size: 12px; box-shadow: 0 3px 12px rgba(0,0,0,.18); display: none; z-index: 5;
  max-width: 300px }
.note { font-size: 13px; color: var(--ink-2); background: var(--surface); border: 1px solid var(--rule);
  border-left: 3px solid var(--accent); padding: 10px 14px; border-radius: 12px; max-width: none }
.flag { display: inline-block; font-size: 11px; color: var(--ink-2); border: 1px dashed var(--small); border-radius: 3px; padding: 0 4px }
#app.loading { opacity: .55; transition: opacity .15s }
#app { display: grid; gap: 18px; grid-template-columns: minmax(0, 1fr) } #app > * { min-width: 0 }
@media (max-width: 700px) { .filters.bar { position: static; border-bottom: 0; padding: 0 } }
</style>
__TOPBAR__
<main class="viz-root">
  <div class="phead"><div><h1>Patterns in reported UFO sightings</h1><p id="scope"></p></div>
    <span class="seg" role="radiogroup" aria-label="count reports or incidents">
      <label><input type="radio" name="mode" value="reports" checked>Reports</label>
      <label><input type="radio" name="mode" value="incidents">Incidents</label></span></div>
  <div class="statgrid" id="tiles"></div>
  <div class="filters bar" role="group" aria-label="filters">
    <select id="coll" aria-label="Collection"><option value="">All collections</option>__COLLS__</select>
    <label class="fld">Years <input id="y0" inputmode="numeric" placeholder="from" aria-label="from year"> – <input id="y1" inputmode="numeric" placeholder="to" aria-label="to year"></label>
    <nav class="seg jump" aria-label="Jump to a section"><a href="#s-when">When</a><a href="#s-what">What</a><a href="#s-time">Over time</a><a href="#s-out">Outcomes</a><a href="#s-src">Sources</a><a href="#s-trust">Trust</a></nav>
    <span class="sub" id="status" aria-live="polite"></span>
    <button id="reset" class="btn ghost push">Reset</button>
  </div>
  <div id="app">
    <div class="card"><h3>How complete the data is</h3><div class="excl" id="comp-sub"></div><div id="compl"></div></div>

    <h2 id="s-when">When were reports dated?</h2>
    <div class="card"><h3 id="vol-h">Reports per decade</h3><div class="excl" id="vol-sub"></div>
      <div class="legend" id="vol-leg"></div><div id="vol"></div>
      <details><summary>Table, with links to the atlas</summary><div id="vol-t"></div></details></div>
    <div class="card"><h3>Which source covers which years</h3><div class="excl" id="cov-sub"></div><div id="cov"></div></div>
    <div class="card"><h3>Waves: years far above their neighbours</h3><div class="excl" id="wave-sub"></div>
      <div class="legend" id="wave-leg"></div><div id="wave"></div>
      <details id="ref-d" hidden><summary>Yearly totals reported elsewhere (the diamonds)</summary><div class="sub" id="ref-sub"></div><div id="ref-t" style="overflow-x:auto"></div></details>
      <details open><summary>The waves, with where their reports come from</summary><div id="wave-t"></div></details></div>
    <div class="grid2">
      <div class="card"><h3>Month of the year</h3><div class="excl" id="mon-sub"></div><div id="mon"></div>
        <details><summary>Table</summary><div id="mon-t"></div></details></div>
      <div class="card"><h3>Hour of the day</h3><div class="excl" id="hr-sub"></div><div id="hr"></div>
        <details><summary>Table</summary><div id="hr-t"></div></details></div>
    </div>

    <div class="grid2">
      <div class="card"><h3>Day of the week <span class="flag">null check</span></h3><div class="excl" id="dow-sub"></div><div id="dow"></div>
        <details><summary>Table</summary><div id="dow-t"></div></details></div>
      <div class="card"><h3>Phase of the Moon <span class="flag">null check</span></h3><div class="excl" id="moon-sub"></div><div id="moon"></div>
        <details><summary>Table</summary><div id="moon-t"></div></details></div>
    </div>

    <h2 id="s-what">What was described?</h2>
    <div class="grid2"><div class="card"><h3>Country</h3><div class="excl" id="cty-sub"></div><div id="cty"></div>
      <details><summary>Table</summary><div id="cty-t"></div></details></div>
      <div class="card"><h3>How long it lasted</h3><div class="excl" id="dur-sub"></div><div id="dur"></div>
      <details><summary>Table</summary><div id="dur-t"></div></details></div>
      <div class="card"><h3>Number of objects</h3><div class="excl" id="obj-sub"></div><div id="obj"></div>
      <details><summary>Table</summary><div id="obj-t"></div></details></div></div>

    <h2 id="s-time">What changed over time?</h2>
    <p class="sub">Share within each decade, so the busy decades don't drown the quiet ones; the n under each column is
      its denominator, and faded columns have too few reports to read shares from. Click a column, or use the table
      links, to see those reports on the atlas. A change in what is reported can come from a change in which documents
      survive and were collected (the first chart), not only from a change in what people saw.</p>
    <div class="grid2" id="comps-what"></div>

    <h2 id="s-out">How do outcomes vary?</h2>
    <div class="card" id="flow-card"><h3>How reports flow</h3>
      <p class="sub" id="flow-how">Read left to right: each band is the reports that share both values, and its width is how
        many. Pick the stages to follow; click a band or a box to see those reports on the atlas.</p>
      <div class="flowctl" role="group" aria-label="Stages of the flow chart">
        <label>1 <select id="fs1" aria-label="first stage"></select></label>
        <label>2 <select id="fs2" aria-label="second stage"></select></label>
        <label>3 <select id="fs3" aria-label="third stage"></select></label>
        <label>4 <select id="fs4" aria-label="fourth stage"></select></label>
        <label><input type="checkbox" id="fsm" checked> include “not stated”</label></div>
      <div class="excl" id="flow-sub"></div><div id="flow"></div><div class="legend" id="flow-leg"></div>
      <details><summary>The flows as a table</summary><div id="flow-t" style="overflow-x:auto"></div></details></div>
    <div class="grid2" id="comps-out"></div>
    <h3 style="margin-top:8px">How unresolved rates vary</h3>
    <p class="sub">Share of reports with a stated outcome that are unresolved, with a 95% interval; the vertical line is
      the rate for everything in view. Witness count, sensors and the number of documents measure different things,
      and a pooled difference can simply reflect which collection the reports come from — compare within each
      collection before reading much into a gap.</p>
    <div class="filters"><span class="seg" role="radiogroup" aria-label="pooled or within each collection">
      <label><input type="radio" name="within" value="pooled" checked>All pooled</label>
      <label><input type="radio" name="within" value="within">Within each collection</label></span></div>
    <div class="grid2" id="rates"></div>
    <div class="card"><h3>What was in the sky at the time</h3><div class="excl" id="sky-sub"></div><div id="sky"></div>
      <details><summary>By outcome and by decade</summary><div id="sky-t"></div></details></div>
    <div class="card"><h3>Fireballs, weather balloons and the weather</h3><div class="excl" id="ctx-sub"></div><div id="ctx"></div>
      <details><summary>By outcome and by decade</summary><div id="ctx-t"></div></details></div>

    <h2 id="s-src">How do sources compare?</h2>
    <p class="sub">The official sources side by side, one bar per source. This section ignores the filters above: it
      always compares everything each source holds. Click a bar segment or a point to see those records on the atlas.</p>
    <p class="note">Sources differ in era, country, intake and standards, so these comparisons describe the records, not the
      phenomenon. GEIPAN's D is the small residue left after an investigation; Blue Book's “Unidentified” was a label
      shaped by Air Force policy; the documents and books are the cases someone chose to keep or write about; NUFORC is
      self-reported and never adjudicated, so it appears only where people's descriptions are compared.</p>
    <div class="card"><h3>Verdicts by source</h3><div class="excl" id="cmp-out-sub"></div>
      <div class="legend" id="cmp-out-leg"></div><div id="cmp-out"></div>
      <details><summary>Table, with 95% intervals</summary><div id="cmp-out-t" style="overflow-x:auto"></div></details></div>
    <div class="grid2">
      <div class="card"><h3>What the explained cases turned out to be</h3><div class="excl" id="cmp-ex-sub"></div>
        <div class="legend" id="cmp-ex-leg"></div><div id="cmp-ex"></div>
        <details><summary>Table</summary><div id="cmp-ex-t" style="overflow-x:auto"></div></details></div>
      <div class="card"><h3>Unexplained share by decade</h3><div class="excl" id="cmp-dec-sub"></div>
        <div class="legend" id="cmp-dec-leg"></div><div id="cmp-dec"></div>
        <details><summary>Table</summary><div id="cmp-dec-t" style="overflow-x:auto"></div></details></div>
    </div>
    <div class="card"><h3>The same incident in two sources: do the verdicts agree?</h3><div class="excl" id="cmp-ag-sub"></div>
      <div id="cmp-ag" style="overflow-x:auto"></div>
      <details id="cmp-dis-d"><summary>Where they disagree</summary><div id="cmp-dis" style="overflow-x:auto"></div></details></div>
    <div class="card"><h3>What people describe, by source</h3><div class="excl" id="cmp-desc-sub"></div><div id="cmp-desc"></div></div>

    <h2 id="s-trust">How far can the counts be trusted?</h2>
    <div class="grid2">
      <div class="card"><h3>How many times one incident is told</h3><div class="excl" id="rep-sub"></div>
        <div class="sub">Reports per incident</div><div id="rep"></div><div class="sub">Documents per incident</div><div id="repd"></div></div>
      <div class="card"><h3>The most retold incidents</h3><div class="excl" id="top-sub"></div><div id="top-t"></div></div>
    </div>
    <div class="card"><h3>Source coverage</h3><div class="excl" id="covt-sub"></div><div id="cov-t" style="overflow-x:auto"></div></div>
    <div class="card"><h3>Data quality by collection</h3><div class="excl" id="q-sub"></div><div id="q-t" style="overflow-x:auto"></div></div>
  </div>
  <details class="method card"><summary>How this works (methodology)</summary><ul>
    <li><b>Reports, not events.</b> A report is one account of a sighting in one document. The same incident is often
      told in several documents — books retell cases, files copy each other — so more reports of an incident do not
      mean more independent witnesses. Switch <i>Count</i> to <b>Incidents</b> to count each incident once: reports
      grouped by date and place in the events table (a report in no group counts as its own incident).</li>
    <li><b>Different collections, different populations.</b> The government releases are what was kept and
      declassified, the books are cases authors chose to write about, and AARO's imagery is its own recent caseload.
      Pooled comparisons mix these; use <i>Within each collection</i> in the last section to compare like with like.</li>
    <li><b>Normalised from free text.</b> Shape, sensors, witnesses, time of day, country and explanation were extracted
      from the documents by a model and grouped into families here (disc, sphere…; visual only, radar…). Small
      differences are within that noise.</li>
    <li><b>Every chart states its denominator.</b> A chart over time needs a year, so undated reports are left out of it
      and the count left out is shown beside the chart. Charts of one field leave out reports that don't state it.</li>
    <li><b>Uncertainty.</b> Unresolved rates come with 95% Wilson intervals. Groups of fewer than __SMALLN__ reports
      are greyed and marked <span class="flag">small sample</span>; composition columns of fewer than __FADEN__ are faded.</li>
    <li><b>Waves.</b> A year is marked as a wave when its count is at least three robust deviations above the median
      of the ten years around it (the year itself left out; deviation = 1.4826 × the median absolute deviation, at
      least the square root of the median), has at least 20 reports and is at least twice that median. A wave can be
      a real flap or one well-documented year in the sources: its table shows which collections it comes from.</li>
    <li><b>Null checks.</b> Day of the week and phase of the Moon should not matter much; the dashed line is what an
      even spread would give. The χ² figure measures distance from even; with thousands of reports small, unimportant
      differences pass the 5% threshold, and reports of one wave share their dates, so they are not independent.</li>
    <li><b>Sky checks</b> were computed for reports with a full date and a place on the map. Facts that depend on the
      hour (planets, Moon, launches) use only reports that state a clock time; meteor-shower dates use every check.
      A bright planet in the sky is an opportunity for a mistaken sighting, not evidence that one happened.</li>
    <li><b>Comparing sources.</b> One vocabulary for every source: GEIPAN A and B, Blue Book's named explanations
      (including “possible” and “probable”) and the documents' “resolved” or “hoax” count as <i>explained</i>; GEIPAN C
      and Blue Book's “Insufficient Data” as <i>insufficient data</i>; GEIPAN D and Blue Book's “Unidentified” as
      <i>unexplained</i>; “under analysis” and no verdict as <i>not stated</i>. GEIPAN's explanation texts are French and
      are sorted into the same families by keyword (ballon → balloon, Vénus/étoile/Lune → star/planet/moon, ISS/rentrée →
      satellite/debris…); a text that names no cause stays <i>other</i> rather than being guessed. Blue Book verdicts
      are being read from the record cards, so its bars cover only the cases read so far.</li>
    <li>Rows a reviewer dropped are left out everywhere (the data-quality table counts them).</li></ul></details>
</main>
<div id="tip" role="tooltip"></div>
<script>
const T = __TOKEN__, COLLS = __COLLSJSON__;
const NARROW = matchMedia("(max-width: 600px)").matches;   // horizontal bars drawn narrower: labels stay legible
const $ = s => document.querySelector(s);
const esc = s => String(s ?? "").replace(/[&<>"]/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;"}[c]));
const fmt = n => Number(n).toLocaleString("en-US");
const pct = (x, d = 0) => (x * 100).toFixed(d) + "%";
const share = (k, n, d = 0) => n ? pct(k / n, d) : "–";
const NS = "http://www.w3.org/2000/svg";
const slot = i => `var(--s${i + 1})`;
let D = null;
// colours never depend on the filter: collections by their overall size, categories by a fixed list per chart
const collColor = c => { const i = COLLS.indexOf(c); return i >= 0 && i < 8 ? slot(i) : "var(--other)"; };
const catColor = key => c => { if (c === "other") return "var(--other)"; const i = (D.colors[key] || []).indexOf(c);
  return i >= 0 && i < 8 ? slot(i) : "var(--other)"; };
const tip = $("#tip");
function showTip(e, html) { tip.innerHTML = html; tip.style.display = "block";
  const r = (e.currentTarget || e.target).getBoundingClientRect(); const x = e.clientX || (r.left + r.width / 2), y = e.clientY || r.top;
  tip.style.left = Math.max(8, Math.min(innerWidth - tip.offsetWidth - 8, x + 12)) + "px"; tip.style.top = Math.max(8, y - tip.offsetHeight - 10) + "px"; }
function hideTip() { tip.style.display = "none"; }
function el(tag, attrs = {}, parent) { const n = document.createElementNS(NS, tag);
  for (const [k, v] of Object.entries(attrs)) n.setAttribute(k, v); if (parent) parent.appendChild(n); return n; }
const unit = () => D.unit, Unit = () => D.unit[0].toUpperCase() + D.unit.slice(1);
// the atlas, showing only the reports behind one bar (same collection, years and count as this page)
function atlasHref(extra) { const p = {t: T, c: $("#coll").value, from: $("#y0").value.trim(), to: $("#y1").value.trim(),
  m: mode() === "incidents" ? "incidents" : "", ...extra};
  return "/atlas?" + new URLSearchParams(Object.fromEntries(Object.entries(p).filter(([, v]) => v))); }
// one bar or row: focusable, a tooltip, a spoken label, and a link to the atlas when there is one
function mark(parent, html, label, href) {
  const g = el("g", {class: "mk" + (href ? " go" : ""), tabindex: 0, role: href ? "link" : "img", "aria-label": label + (href ? " — view in atlas" : "")}, parent);
  if (href) { html += `<br><span style="color:var(--muted)">click or Enter: view in atlas</span>`;
    g.addEventListener("click", () => { location.href = href(); });
    g.addEventListener("keydown", e => { if (e.key === "Enter") location.href = href(); }); }
  g.addEventListener("mousemove", e => showTip(e, html)); g.addEventListener("mouseleave", hideTip);
  g.addEventListener("focus", e => showTip(e, html)); g.addEventListener("blur", hideTip); return g; }
function colPath(x, y, w, h, r = 3) { r = Math.min(r, w / 2, h); if (h <= 0) return "";
  return `M${x},${y + h}V${y + r}Q${x},${y} ${x + r},${y}H${x + w - r}Q${x + w},${y} ${x + w},${y + r}V${y + h}Z`; }
// an axis that just fits the data: a round step, and the top at the first step above the largest value
function axis(max, most = 5) { if (max <= 0) return {top: 1, step: 1};
  const p = Math.pow(10, Math.floor(Math.log10(max)) - 1);
  for (const k of [1, 2, 2.5, 5, 10, 20, 25, 50, 100]) { const step = Math.round(k * p * 1e6) / 1e6;
    if (!Number.isInteger(step)) continue;                        // counts: whole-number ticks only
    if (Math.ceil(max / step) <= most) return {top: Math.ceil(max / step) * step, step}; }   // finest step, ≤ 5 intervals
  return {top: max, step: max}; }
const tickFmt = v => v >= 10000 ? (v / 1000) + "K" : fmt(v);
function table(head, rows) { return `<div style="overflow-x:auto;max-width:100%"><table><thead><tr>${head.map(h => `<th scope="col">${esc(h)}</th>`).join("")}</tr></thead><tbody>` +
  rows.map(r => `<tr>${r.map(c => `<td>${c && c.html ? c.html : esc(c)}</td>`).join("")}</tr>`).join("") + `</tbody></table></div>`; }
function legend(node, items) { node.innerHTML = items.map(([c, l]) => `<span><i style="background:${c}"></i>${esc(l)}</span>`).join(""); }
const decLab = (d, many) => d.startsWith("before") ? "<" + d.slice(7) : d.replace(/^(\d\d)(\d\d)s$/, (m, a, b) => many ? "'" + b : a + b + "s");
const atlasLink = (text, extra) => ({html: `<a href="${esc(atlasHref(extra))}">${esc(text)}</a>`});

function stacked(node, decades, rows, cats, colorOf, opts = {}) {
  node.innerHTML = "";
  const W = opts.w || 620, H = opts.h || 170, L = opts.share ? 34 : 46, R = 6, TOP = 14, B = opts.share ? 34 : 22;
  const svg = el("svg", {viewBox: `0 0 ${W} ${H + TOP + B}`, role: "group", "aria-label": opts.label || ""}, node);
  const pw = W - L - R, band = pw / Math.max(1, decades.length), bw = Math.min(opts.share ? 26 : 40, band * 0.7);
  const ax = opts.share ? {top: 1, step: .25} : axis(Math.max(1, ...rows.map(r => r.n)));
  const y = v => TOP + H - v / ax.top * H;
  for (let t = 0; t <= ax.top + 1e-9; t += ax.step) { el("line", {x1: L, x2: W - R, y1: y(t), y2: y(t), class: t ? "gridl" : "axis"}, svg);
    el("text", {x: L - 6, y: y(t) + 4, "text-anchor": "end"}, svg).textContent = opts.share ? pct(t) : tickFmt(t); }
  const total = rows.reduce((a, r) => a + r.n, 0);
  rows.forEach((r, i) => {
    const x = L + band * i + (band - bw) / 2;
    const parts = cats.filter(c => r.by[c]).map(c => [c, r.by[c]]);
    const head = opts.share ? `<b>${esc(r.decade)}</b> · ${fmt(r.n)} dated ${unit()} with ${esc(opts.of)}`
                            : `<b>${esc(r.decade)}</b> · ${fmt(r.n)} ${unit()} (${share(r.n, total, 1)} of ${fmt(total)} dated)`;
    const html = head + "<br>" + parts.map(([c, v]) =>
      `<span style="display:inline-block;width:8px;height:8px;border-radius:2px;background:${colorOf(c)};margin-right:5px"></span>${esc(c)}: ${fmt(v)} (${share(v, r.n)} of ${fmt(r.n)})`).join("<br>") +
      (opts.share && r.n < D.fade_n ? `<br><i>fewer than ${D.fade_n}: shares are unreliable</i>` : "");
    const label = `${r.decade}: ${fmt(r.n)} ${unit()}` + (opts.share ? ` with ${opts.of}` : "");
    const g = mark(svg, html, label, r.n ? () => atlasHref({d: r.decade}) : null);
    el("rect", {class: "hit", x: L + band * i, y: TOP, width: band, height: H}, g);
    if (opts.share && r.n < D.fade_n) g.classList.add("faded");
    let acc = 0;
    parts.forEach(([c, v], j) => {
      const val = opts.share ? (r.n ? v / r.n : 0) : v;
      const y1 = y(acc + val), y0 = y(acc), h = Math.max(0, y0 - y1);
      const gap = j > 0 ? 1.5 : 0;
      if (j === parts.length - 1) el("path", {d: colPath(x, y1, bw, Math.max(0, h - gap)), fill: colorOf(c)}, g);
      else el("rect", {x, y: y1, width: bw, height: Math.max(0, h - gap), fill: colorOf(c)}, g);
      acc += val;
    });
    el("text", {x: x + bw / 2, y: TOP + H + 14, "text-anchor": "middle"}, svg).textContent = decLab(r.decade, decades.length > 9 && !opts.wide);
    if (opts.share) el("text", {x: x + bw / 2, y: TOP + H + 27, "text-anchor": "middle"}, svg).textContent = r.n >= 1000 ? (r.n / 1000).toFixed(1) + "K" : r.n;
    else if (r.n) el("text", {x: x + bw / 2, y: y(r.n) - 4, "text-anchor": "middle", class: "val"}, svg).textContent = tickFmt(r.n);
  });
  if (opts.share) el("text", {x: L - 6, y: TOP + H + 27, "text-anchor": "end"}, svg).textContent = "n";
}

// simple vertical bars (months, hours)
function vbars(node, labels, values, opts) {
  node.innerHTML = "";
  const W = 560, H = 120, L = 40, R = 6, TOP = 12, B = 20;
  const svg = el("svg", {viewBox: `0 0 ${W} ${H + TOP + B}`, role: "group", "aria-label": opts.label}, node);
  const ax = axis(Math.max(1, ...values)), y = v => TOP + H - v / ax.top * H;
  for (let t = 0; t <= ax.top + 1e-9; t += ax.step) { el("line", {x1: L, x2: W - R, y1: y(t), y2: y(t), class: t ? "gridl" : "axis"}, svg);
    el("text", {x: L - 6, y: y(t) + 4, "text-anchor": "end"}, svg).textContent = tickFmt(t); }
  const band = (W - L - R) / labels.length, bw = Math.min(26, band * .72), tot = opts.total;
  labels.forEach((lab, i) => {
    const v = values[i], x = L + band * i + (band - bw) / 2;
    const g = mark(svg, `<b>${esc(opts.long ? opts.long(i) : lab)}</b><br>${fmt(v)} ${unit()} · ${share(v, tot, 1)} of the ${fmt(tot)} ${esc(opts.of)}`,
                   `${opts.long ? opts.long(i) : lab}: ${fmt(v)} ${unit()}, ${share(v, tot, 1)} of ${fmt(tot)}`, null);
    el("rect", {class: "hit", x: L + band * i, y: TOP, width: band, height: H}, g);
    el("path", {d: colPath(x, y(v), bw, TOP + H - y(v)), fill: opts.color || "var(--s1)"}, g);
    if (!opts.every || i % opts.every === 0) el("text", {x: x + bw / 2, y: TOP + H + 14, "text-anchor": "middle"}, svg).textContent = lab;
  });
  if (opts.expect) { const ye = y(opts.expect);
    el("line", {x1: L, x2: W - R, y1: ye, y2: ye, stroke: "var(--text-2)", "stroke-dasharray": "4 3", "stroke-width": 1}, svg);
    el("text", {x: W - R, y: ye - 4, "text-anchor": "end"}, svg).textContent = "even spread"; }
}

// one bar per year, the running baseline as a line, waves highlighted; click a year for the atlas
function yearBars(node, series, opts) {
  node.innerHTML = "";
  if (!series.length) { node.innerHTML = `<div class="sub">No dated ${unit()} in view.</div>`; return; }
  const W = 1100, H = 130, L = 46, R = (opts.refs || []).length ? 44 : 6, TOP = 12, B = 20;
  const svg = el("svg", {viewBox: `0 0 ${W} ${H + TOP + B}`, role: "group", "aria-label": opts.label}, node);
  const ax = axis(Math.max(1, ...series.map(r => r.n))), y = v => TOP + H - v / ax.top * H;
  for (let t = 0; t <= ax.top + 1e-9; t += ax.step) { el("line", {x1: L, x2: W - R, y1: y(t), y2: y(t), class: t ? "gridl" : "axis"}, svg);
    el("text", {x: L - 6, y: y(t) + 4, "text-anchor": "end"}, svg).textContent = tickFmt(t); }
  const band = (W - L - R) / series.length, bw = Math.max(1, band * .8);
  series.forEach((r, i) => {
    const x = L + band * i;
    const html = `<b>${r.year}</b> · ${fmt(r.n)} ${unit()}<br>baseline (median of the 10 years around) ${fmt(r.expected)}` + (r.wave ? "<br><b>wave</b>" : "");
    const g = mark(svg, html, `${r.year}: ${fmt(r.n)} ${unit()}${r.wave ? ", a wave" : ""}`, r.n ? () => atlasHref({y: r.year}) : null);
    if (!r.wave) g.setAttribute("tabindex", "-1");          // keyboard: the waves only, not 120 years
    el("rect", {class: "hit", x, y: TOP, width: band, height: H}, g);
    el("rect", {x: x + (band - bw) / 2, y: y(r.n), width: bw, height: TOP + H - y(r.n), fill: r.wave ? "var(--s2)" : "var(--s1)", opacity: r.wave ? 1 : .55}, g);
    if (r.year % 10 === 0) el("text", {x: x + band / 2, y: TOP + H + 14, "text-anchor": "middle"}, svg).textContent = r.year;
  });
  el("path", {d: series.map((r, i) => `${i ? "L" : "M"}${L + band * i + band / 2},${y(r.expected)}`).join(""), fill: "none",
              stroke: "var(--text-2)", "stroke-width": 1.2}, svg);
  const refs = opts.refs || [];
  if (refs.length) {                       // totals reported elsewhere: hollow diamonds on their own axis (right)
    const srcs = [...new Set(refs.map(r => r.source))], rax = axis(Math.max(1, ...refs.map(r => r.count))),
          ry = v => TOP + H - v / rax.top * H, first = series[0].year;
    for (let t = rax.step; t <= rax.top + 1e-9; t += rax.step)
      el("text", {x: W - R + 2, y: ry(t) + 4, "text-anchor": "start", fill: "var(--muted)"}, svg).textContent = tickFmt(t);
    refs.forEach(r => {
      const i = r.year - first, cx = L + band * i + band / 2, cy = ry(r.count), c = `var(--s${(srcs.indexOf(r.source) + 3) % 8 + 1})`;
      const g = mark(svg, `<b>${esc(r.source)}</b> · ${r.year}: ${fmt(r.count)}${r.kind ? " " + esc(r.kind) : ""}` +
        (r.scope ? `<br>${esc(r.scope)}` : "") + (r.note ? `<br>${esc(r.note)}` : "") +
        `<br><span style="color:var(--muted)">a reported total, not rows in this library${r.url ? " · link in the table below" : ""}</span>`,
        `${r.source} reported ${fmt(r.count)} for ${r.year}`, null);
      el("path", {d: `M${cx},${cy - 6}L${cx + 6},${cy}L${cx},${cy + 6}L${cx - 6},${cy}Z`, fill: "var(--surface)", stroke: c, "stroke-width": 2}, g);
    });
  }
}

function nullCheck(nodeId, data, labels, long, what) {
  const nc = data, sig = nc.crit05 && nc.chi2 > nc.crit05;
  $(`#${nodeId}-sub`).textContent = `${fmt(nc.total)} reports with a full date (day, month and year) · the rest excluded. ` +
    `χ² ${nc.chi2} on ${nc.df} degrees of freedom (5% threshold ${nc.crit05}): ` +
    (sig ? `the spread is uneven beyond chance, but with this many reports a small difference passes; check its size.`
         : `consistent with an even spread.`) + ` Counted by report even in Incidents mode.`;
  vbars($(`#${nodeId}`), labels, nc.counts, {label: what, total: nc.total, of: "reports with a full date", long, color: "var(--s7)", expect: nc.expected});
  $(`#${nodeId}-t`).innerHTML = table([what, "reports", "share", "vs even"], nc.counts.map((v, i) =>
    [long(i), fmt(v), share(v, nc.total, 1), (v >= nc.expected ? "+" : "") + pct((v - nc.expected) / (nc.expected || 1))]));
}

// horizontal bars with labels (countries, explanations, completeness)
function hbars(node, rows, opts) {
  node.innerHTML = "";
  const W = NARROW ? 420 : 560, ROW = 22, LW = opts.lw || 170, RW = 92, TOP = 4, H = rows.length * ROW;
  const svg = el("svg", {viewBox: `0 0 ${W} ${H + TOP + 4}`, role: "group", "aria-label": opts.label}, node);
  const max = opts.max || Math.max(1, ...rows.map(r => r.n)), x = v => LW + v / max * (W - LW - RW);
  rows.forEach((r, i) => {
    const cy = TOP + i * ROW + ROW / 2;
    const g = mark(svg, opts.tip(r), opts.aria(r), null);
    el("rect", {class: "hit", x: 0, y: cy - ROW / 2, width: W, height: ROW}, g);
    el("text", {x: 0, y: cy + 4, class: "lab"}, g).textContent = r.label.length > 26 ? r.label.slice(0, 25) + "…" : r.label;
    el("rect", {x: LW, y: cy - 7, width: Math.max(1, x(r.n) - LW), height: 14, rx: 2, fill: opts.color ? opts.color(r) : "var(--s1)"}, g);
    el("text", {x: W, y: cy + 4, "text-anchor": "end", class: "val"}, g).textContent = opts.value(r);
  });
}

function ratePanel(node, panel, overall, within, collRate) {
  const card = document.createElement("div"); card.className = "card"; node.appendChild(card);
  const ex = `${fmt(panel.with_field)} of the ${fmt(panel.with_outcome)} ${unit()} with a stated outcome state this` +
             (panel.with_outcome > panel.with_field ? ` · ${fmt(panel.with_outcome - panel.with_field)} don't and are left out` : "");
  card.innerHTML = `<h3>${esc(panel.title)}</h3><div class="sub">${esc(panel.note)}</div><div class="excl">${ex}</div>`;
  let items = [];
  if (within && panel.key !== "collection") {
    if (!panel.within.length) { card.insertAdjacentHTML("beforeend", `<div class="sub">No ${unit()} in view have this.</div>`); return; }
    for (const w of panel.within) { items.push({head: w.coll, rate: collRate[w.coll]}); items.push(...w.rows.map(r => ({...r, coll: w.coll}))); }
  } else items = panel.rows.slice();
  if (!items.length) { card.insertAdjacentHTML("beforeend", `<div class="sub">No ${unit()} in view have this.</div>`); return; }
  if (within && panel.key === "collection") card.insertAdjacentHTML("beforeend", `<div class="sub">This panel is the comparison between collections.</div>`);
  const W = NARROW ? 440 : 560, ROW = 28, LW = 196, RW = 118, TOP = 18, H = items.length * ROW;
  const svg = el("svg", {viewBox: `0 0 ${W} ${H + TOP + 6}`, role: "group", "aria-label": panel.title + ": unresolved rate"});
  card.appendChild(svg);
  const x0 = LW, x1 = W - RW, x = v => x0 + v * (x1 - x0);
  for (const t of [0, .25, .5, .75, 1]) { el("line", {x1: x(t), x2: x(t), y1: TOP - 4, y2: TOP + H, class: t ? "gridl" : "axis"}, svg);
    el("text", {x: x(t), y: TOP - 7, "text-anchor": "middle"}, svg).textContent = pct(t); }
  el("line", {x1: x(overall), x2: x(overall), y1: TOP - 4, y2: TOP + H, stroke: "var(--text-2)", "stroke-width": 1}, svg);
  items.forEach((r, i) => {
    const cy = TOP + i * ROW + ROW / 2;
    if (r.head) { const t = el("text", {x: 0, y: cy + 4, class: "val", "font-weight": 600}, svg);
      t.textContent = r.head + (r.rate ? ` — ${pct(r.rate.rate)} overall` : "");
      if (r.rate) el("line", {x1: x(r.rate.rate), x2: x(r.rate.rate), y1: cy - 8, y2: cy + 8, stroke: "var(--text-2)", "stroke-dasharray": "2 2"}, svg);
      return; }
    const c = r.small ? "var(--small)" : "var(--s1)";
    const html = `<b>${esc(r.label)}</b>${r.coll ? ` · ${esc(r.coll)}` : ""}<br>${fmt(r.k)} unresolved of ${fmt(r.n)} with an outcome: ${pct(r.rate, 1)}` +
      `<br>95% interval ${pct(r.lo, 1)}–${pct(r.hi, 1)}` + (r.small ? `<br><i>small sample (n &lt; ${D.small_n}): read with care</i>` : "");
    const extra = {k: panel.key, v: r.label}; if (r.coll) extra.c = r.coll;
    const g = mark(svg, html, `${r.label}${r.coll ? ", " + r.coll : ""}: ${pct(r.rate)} unresolved of ${fmt(r.n)}${r.small ? ", small sample" : ""}`, () => atlasHref(extra));
    el("rect", {class: "hit", x: 0, y: cy - ROW / 2, width: W, height: ROW}, g);
    const lab = el("text", {x: within ? 10 : 0, y: cy + 4, class: "lab" + (r.small ? " smalltxt" : "")}, g);
    lab.textContent = r.label.length > 26 ? r.label.slice(0, 25) + "…" : r.label;
    el("line", {x1: x(r.lo), x2: x(r.hi), y1: cy, y2: cy, stroke: c, "stroke-width": 2, "stroke-linecap": "round", opacity: .6}, g);
    el("circle", {cx: x(r.rate), cy, r: 5, fill: r.small ? "var(--surface-1)" : c, stroke: r.small ? c : "var(--surface-1)", "stroke-width": 2}, g);
    const v = el("text", {x: W, y: cy + 4, "text-anchor": "end", class: r.small ? "smalltxt" : "val"}, g);
    v.textContent = `${pct(r.rate)} · n ${fmt(r.n)}${r.small ? " · small" : ""}`;
  });
  const tr = items.filter(r => !r.head);
  card.insertAdjacentHTML("beforeend", `<details><summary>Table</summary>${table(
    [within && panel.key !== "collection" ? "collection · group" : "group", "unresolved", "with outcome", "rate", "95% interval", "note", "atlas"],
    tr.map(r => { const extra = {k: panel.key, v: r.label}; if (r.coll) extra.c = r.coll;
      return [(r.coll ? r.coll + " · " : "") + r.label, fmt(r.k), fmt(r.n), pct(r.rate, 1), pct(r.lo, 1) + "–" + pct(r.hi, 1),
              r.small ? "small sample" : "", atlasLink(`${r.label}: ${fmt(r.n)} ${unit()} — view in atlas`, extra)]; }))}</details>`);
}

function composition(container, c, decades) {
  const card = document.createElement("div"); card.className = "card"; container.appendChild(card);
  const u = D.unresolved, ex = c.excluded;
  let sub = `${fmt(c.stated)} dated ${unit()} with ${esc(c.of)} shown · ${fmt(ex.not_stated)} dated without it · ${fmt(ex.undated)} undated excluded.`;
  if (c.key === "outcome") sub += ` The “Unresolved” figure at the top counts all ${fmt(u.n)} ${unit()} with an outcome, dated or not; this chart needs a year, so it uses ${fmt(c.stated)}.`;
  card.innerHTML = `<h3>${esc(c.title)}</h3><div class="excl">${sub}</div><div class="legend"></div><div class="ch"></div>`;
  const col = c.key === "coll" ? collColor : catColor(c.key);
  legend(card.querySelector(".legend"), c.cats.map(k => [col(k), k]));
  stacked(card.querySelector(".ch"), decades, c.rows, c.cats, col, {share: true, of: c.of, label: c.title + " share by decade", h: 150});
  card.insertAdjacentHTML("beforeend", `<details><summary>Table</summary>${table(["decade", ...c.cats, "n", "atlas"],
    c.rows.map(r => [r.decade, ...c.cats.map(k => r.n ? pct((r.by[k] || 0) / r.n) : "–"), fmt(r.n),
                     r.n ? atlasLink(`${r.decade}: ${fmt(r.n)} ${unit()} — view in atlas`, {d: r.decade}) : ""]))}</details>`);
}

function render(d) {
  D = d;
  const u = d.unresolved, e = d.eda, inc = d.mode === "incidents";
  $("#scope").innerHTML = `UFO sighting reports extracted from the documents in ${COLLS.length} collection(s) (${COLLS.map(esc).join(", ")}). ` +
    (inc ? `Each incident is counted once: ${fmt(d.reports_total)} reports grouped by date and place into ${fmt(d.n)} incidents.`
         : `A report is one account in one document; one incident can be reported several times.`) +
    ` Charts show when reports are dated, what they describe, and how outcomes vary.` +
    Object.entries(d.coll_notes || {}).filter(([, n]) => n.includes("self-reported")).map(([c, n]) => ` ${c}: ${n}; pooled totals include it, so compare collections before pooling.`).join("");
  const undatedOut = d.year_filter ? d.undated : d.undated_in_view;
  $("#tiles").innerHTML = [
    [`${Unit()} in view`, fmt(d.n), d.year_filter ? `${fmt(d.undated)} undated left out by the year filter`
       : `${fmt(d.dated)} dated · ${fmt(d.undated_in_view)} undated (${share(d.undated_in_view, d.n)})`],
    ["Unresolved", u.n ? pct(u.rate) : "–", `${fmt(u.k)} of ${fmt(u.n)} ${unit()} with a stated outcome (dated or not)`],
    [inc ? "Incidents in 2+ documents" : "Reports of multi-document incidents", fmt(d.corroborated),
     "repeats of one account, not independent witnesses"],
    ["Decades covered", d.decades.length ? `${decLab(d.decades[0])} – ${d.decades.at(-1)}` : "–", `dated ${unit()} only`],
  ].map(([l, v, s]) => `<div class="stat"><span class="lab">${esc(l)}</span><span class="val">${esc(v)}</span><span class="sub">${esc(s)}</span></div>`).join("");

  const cp = e.completeness;
  $("#comp-sub").textContent = `Share of the ${fmt(cp.total)} ${unit()} in view that state each field. Charts of a field can only use these.`;
  hbars($("#compl"), cp.rows, {label: "share of " + unit() + " stating each field", max: cp.total || 1, lw: 150,
    tip: r => `<b>${esc(r.label)}</b><br>stated in ${fmt(r.n)} of ${fmt(cp.total)} ${unit()} (${share(r.n, cp.total, 1)})<br>missing in ${fmt(cp.total - r.n)}`,
    aria: r => `${r.label}: stated in ${share(r.n, cp.total)} of ${fmt(cp.total)}`, value: r => `${share(r.n, cp.total)} · ${fmt(r.n)}`,
    color: r => r.n / (cp.total || 1) < .5 ? "var(--other)" : "var(--s3)"});

  // when
  const colls = d.collections.filter(c => d.volume.some(r => r.by[c]));
  $("#vol-h").textContent = `${Unit()} per decade`;
  legend($("#vol-leg"), colls.map(c => [collColor(c), c]));
  $("#vol-sub").textContent = `${fmt(d.dated)} dated ${unit()} shown · ${fmt(undatedOut)} undated excluded` +
    (d.year_filter ? " (by the year filter)" : ` (${share(undatedOut, d.n)} of the ${unit()} in view)`) +
    (d.decades.length && d.decades[0].startsWith("before") ? ". Everything before 1940 is one column." : ".");
  if (d.coverage.caption) $("#vol-sub").textContent += " " + d.coverage.caption;
  stacked($("#vol"), d.decades, d.volume, colls, collColor, {label: unit() + " per decade by collection", w: 1100, h: 150, wide: true});
  drawCoverage(d);
  $("#vol-t").innerHTML = table(["decade", ...colls, "total", "share of dated", "atlas"], d.volume.map(r =>
    [r.decade, ...colls.map(c => fmt(r.by[c] || 0)), fmt(r.n), share(r.n, d.dated, 1),
     atlasLink(`${r.decade}: ${fmt(r.n)} ${unit()} — view in atlas`, {d: r.decade})]));

  const mo = e.months, mvals = ["Jan","Feb","Mar","Apr","May","Jun","Jul","Aug","Sep","Oct","Nov","Dec"].map(m => (mo.rows.find(r => r.label === m) || {n: 0}).n);
  $("#mon-sub").textContent = `${fmt(mo.stated)} ${unit()} with a month in their date · ${fmt(mo.total - mo.stated)} with only a year or no date excluded.` +
    (mo.jul_1947 ? ` ${fmt(mo.jul_1947)} of July's ${fmt(mo.jul)} are from the 1947 wave alone.` : "");
  const MONTHS_LONG = ["January","February","March","April","May","June","July","August","September","October","November","December"];
  vbars($("#mon"), ["J","F","M","A","M","J","J","A","S","O","N","D"], mvals, {label: unit() + " by month", total: mo.stated, of: unit() + " with a month", long: i => MONTHS_LONG[i], color: "var(--s1)"});
  $("#mon-t").innerHTML = table(["month", unit(), "share"], MONTHS_LONG.map((m, i) => [m, fmt(mvals[i]), share(mvals[i], mo.stated, 1)]));

  const hr = e.hours, w = hr.words;
  $("#hr-sub").textContent = `${fmt(hr.stated)} ${unit()} give a clock time (shown). Another ${fmt(w.stated)} give only a part of the day (` +
    w.rows.map(r => `${r.label} ${fmt(r.n)}`).join(", ") + `) · ${fmt(hr.total - hr.stated - w.stated)} state no usable time. Local time as reported.`;
  vbars($("#hr"), [...Array(24).keys()].map(h => String(h).padStart(2, "0")), hr.counts,
        {label: unit() + " by hour of the day", total: hr.stated, of: unit() + " with a clock time", long: i => `${String(i).padStart(2, "0")}:00–${String(i).padStart(2, "0")}:59`, every: 3, color: "var(--s7)"});
  $("#hr-t").innerHTML = table(["hour", unit(), "share"], hr.counts.map((v, i) => [`${String(i).padStart(2, "0")}:00`, fmt(v), share(v, hr.stated, 1)]))
    + table(["part of day only", unit()], w.rows.map(r => [r.label, fmt(r.n)]));

  // what
  const what = $("#comps-what"); what.innerHTML = "";
  for (const k of ["coll", "shape", "evidence", "kind", "explanation"]) { const c = d.compositions.find(x => x.key === k); if (c) composition(what, c, d.decades); }
  const ct = e.countries;
  $("#cty-sub").textContent = `${fmt(ct.stated)} ${unit()} name a country · ${fmt(ct.total - ct.stated)} don't and are excluded. Top ${ct.rows.length} shown; ` +
    `${fmt(ct.rest)} more in ${fmt(ct.rest_groups)} other countries or seas. Counts follow where the documents come from, not where sightings happen.`;
  hbars($("#cty"), ct.rows, {label: unit() + " by country", lw: 150,
    tip: r => `<b>${esc(r.label)}</b><br>${fmt(r.n)} ${unit()} · ${share(r.n, ct.stated, 1)} of the ${fmt(ct.stated)} naming a country`,
    aria: r => `${r.label}: ${fmt(r.n)} ${unit()}, ${share(r.n, ct.stated)}`, value: r => `${fmt(r.n)} · ${share(r.n, ct.stated)}`});
  $("#cty-t").innerHTML = table(["country", unit(), "share"], ct.rows.map(r => [r.label, fmt(r.n), share(r.n, ct.stated, 1)]).concat([["all other", fmt(ct.rest), share(ct.rest, ct.stated, 1)]]));

  // outcomes
  const out = $("#comps-out"); out.innerHTML = "";
  composition(out, d.compositions.find(c => c.key === "outcome"), d.decades);
  const ex = e.explanations, card = document.createElement("div"); card.className = "card"; out.appendChild(card);
  card.innerHTML = `<h3>Explanations given</h3><div class="excl">${fmt(ex.stated)} ${unit()} name an explanation (grouped into families) · ` +
    `${fmt(ex.total - ex.stated)} don't. Of the ${fmt(ex.resolved_total)} marked resolved or hoax, ${fmt(ex.resolved_with)} name one. ` +
    `An explanation is what the source proposed, official or not, sometimes disputed in the text.</div><div class="legend"></div><div class="ch"></div><details><summary>Table</summary><div class="t"></div></details>`;
  legend(card.querySelector(".legend"), [["var(--s3)", "resolved or hoax"], ["var(--s4)", "other outcome or none"]]);
  const er = ex.rows.slice().sort((a, b) => (a.label === "other") - (b.label === "other") || b.n - a.n);
  const ch = card.querySelector(".ch");
  hbars(ch, er, {label: "explanations given", lw: 196,
    tip: r => `<b>${esc(r.label)}</b><br>${fmt(r.n)} ${unit()} · ${share(r.n, ex.stated, 1)} of the ${fmt(ex.stated)} naming an explanation<br>${fmt(r.resolved)} of them marked resolved or hoax`,
    aria: r => `${r.label}: ${fmt(r.n)} ${unit()}, ${fmt(r.resolved)} resolved or hoax`, value: r => `${fmt(r.n)} · ${share(r.n, ex.stated)}`,
    color: () => "var(--s4)"});
  // overlay the resolved part of each bar
  const svg = ch.querySelector("svg"), mx = Math.max(1, ...er.map(r => r.n));
  [...svg.querySelectorAll("g.mk")].forEach((g, i) => { const bar = g.querySelectorAll("rect")[1]; const w0 = +bar.getAttribute("width");
    el("rect", {x: bar.getAttribute("x"), y: bar.getAttribute("y"), width: Math.max(0, w0 * er[i].resolved / er[i].n), height: 14, rx: 2, fill: "var(--s3)"}, g); });
  card.querySelector(".t").innerHTML = table(["explanation", unit(), "resolved or hoax", "share"], er.map(r => [r.label, fmt(r.n), fmt(r.resolved), share(r.n, ex.stated, 1)]));

  renderMore(d);
  const within = document.querySelector('input[name="within"]:checked').value === "within";
  const collRate = Object.fromEntries((d.rates.find(p => p.key === "collection")?.rows || []).map(r => [r.label, r]));
  const rates = $("#rates"); rates.innerHTML = "";
  for (const p of d.rates) ratePanel(rates, p, u.rate, within, collRate);
}

// ---- which source covers which years: one band per collection, darker where it has more reports per year
function drawCoverage(d) {
  const cv = d.coverage, node = $("#cov"); node.innerHTML = "";
  const rows = cv.rows.filter(r => r.first != null);
  const noDate = cv.rows.filter(r => r.first == null);
  $("#cov-sub").textContent = rows.length ? `Each band spans the years a collection has dated ${unit()}; the darker a year, the more ${unit()} it has ` +
    `(relative to that collection's busiest year). Labels give the full range, the years holding the middle 90% of its dated ${unit()}, and the total.` +
    (noDate.length ? ` No dated ${unit()}: ${noDate.map(r => r.coll).join(", ")}.` : "") + (cv.caption ? " " + cv.caption : "") : `No dated ${unit()} in view.`;
  const tbl = cv.rows.map(r => [r.coll, r.first != null ? `${r.first}–${r.last}` : "–", r.core ? `${r.core[0]}–${r.core[1]}` : "–",
    fmt(r.dated), fmt(r.undated), r.peak ?? "–", r.note || ""]);
  $("#covt-sub").textContent = `Where each collection's ${unit()} fall in time, over the filters above. Counts per year rise and fall with what each source collected, so read the timelines with these ranges in mind.`;
  $("#cov-t").innerHTML = table(["collection", "years", "middle 90%", "dated", "undated", "busiest year", "about the source"], tbl);
  if (!rows.length) return;
  const W = 1100, L = 300, R = 10, rowH = 24, TOP = 6, y0 = cv.from, y1 = cv.to, span = Math.max(1, y1 - y0 + 1);
  const H = TOP + rows.length * rowH + 22, x = y => L + (y - y0) / span * (W - L - R), bw = Math.max(1, (W - L - R) / span);
  const svg = el("svg", {viewBox: `0 0 ${W} ${H}`, role: "group", "aria-label": `years covered by each collection, ${y0}–${y1}`}, node);
  rows.forEach((r, i) => {
    const top = TOP + i * rowH, max = Math.max(...Object.values(r.years));
    const html = `<b>${esc(r.coll)}</b><br>${r.first}–${r.last} · middle 90% ${r.core[0]}–${r.core[1]}<br>${fmt(r.dated)} dated ${unit()}` +
      (r.undated ? ` · ${fmt(r.undated)} undated` : "") + `<br>busiest year ${r.peak} (${fmt(r.years[r.peak])})` + (r.note ? `<br>${esc(r.note)}` : "");
    const g = mark(svg, html, `${r.coll}: ${r.first} to ${r.last}, ${fmt(r.dated)} dated ${unit()}`, () => atlasHref({c: r.coll}));
    el("rect", {class: "hit", x: 0, y: top, width: W, height: rowH - 2}, g);
    el("rect", {x: x(r.first), y: top + 4, width: Math.max(1, x(r.last + 1) - x(r.first)), height: rowH - 10, fill: "none",
                stroke: collColor(r.coll), "stroke-opacity": .5}, g);
    for (const [yy, v] of Object.entries(r.years)) el("rect", {x: x(+yy), y: top + 4, width: bw, height: rowH - 10,
      fill: collColor(r.coll), "fill-opacity": (0.15 + 0.85 * Math.sqrt(v / max)).toFixed(2)}, g);
    const t = el("text", {x: L - 8, y: top + rowH / 2 + 3, "text-anchor": "end"}, g);
    t.textContent = `${r.coll.length > 30 ? r.coll.slice(0, 29) + "…" : r.coll} ${r.first}–${r.last} · ${fmt(r.dated)}`;
  });
  const step = span > 120 ? 20 : span > 60 ? 10 : 5;
  for (let yy = Math.ceil(y0 / step) * step; yy <= y1; yy += step) {
    el("line", {x1: x(yy), x2: x(yy), y1: TOP, y2: H - 18, class: "gridl"}, svg);
    el("text", {x: x(yy), y: H - 6, "text-anchor": "middle"}, svg).textContent = yy; }
}

// ---- flow chart: a small Sankey layout (columns = stages; boxes stacked; bands as curved ribbons)
const FLOW_COLOR = {collection: v => collColor(v), sensors: v => catColor("evidence")(v), outcome: v => catColor("outcome")(v),
  shape: v => catColor("shape")(v), explanation: v => catColor("explanation")(v), kind: v => catColor("kind")(v)};
function flowColor(stage, v, decades) {
  if (v === "not stated") return "var(--small)"; if (v === "other") return "var(--other)";
  if (stage === "decade") { const i = decades.indexOf(v), f = decades.length > 1 ? i / (decades.length - 1) : 0;
    return `color-mix(in srgb, var(--s1) ${Math.round(100 - f * 100)}%, var(--s7))`; }
  return (FLOW_COLOR[stage] || (() => "var(--s1)"))(v); }
function drawFlow(d) {
  const S = d.sankey, node = $("#flow"); node.innerHTML = ""; $("#flow-t").innerHTML = ""; $("#flow-leg").innerHTML = "";
  const st = S.stages, U = unit();
  const folded = st.filter(x => S.folded[x.key] > 0).map(x => `${x.title.toLowerCase()} (${fmt(S.folded[x.key])} more values)`);
  const bb = st.some(x => x.key === "outcome") && S.nodes.some(n => n.stage === 0 && n.label === "Project Blue Book index") ;
  $("#flow-sub").textContent = `${fmt(S.total)} ${U} shown` +
    (S.missing ? (S.missing_shown ? ` · “not stated” boxes (grey) hold the ${U} that don't give a value, so every stage adds up to the same total` : "")
               : ` · ${fmt(S.excluded)} excluded because at least one stage is not stated`) +
    (folded.length ? ` · beyond the ${S.top} largest values per stage the rest are grouped as “other”: ${folded.join(", ")}` : "") +
    (d.mode === "incidents" ? ` · each incident counted once, with the values of its first report that states each field (and the incident's own outcome when it has one)` : "") +
    (bb ? ` · Project Blue Book index outcomes stay “not stated” until its verdicts are read` : "") +
    S.nodes.filter(n => st[n.stage].key === "collection" && ((D.coll_notes || {})[n.label] || "").includes("self-reported"))
      .map(n => ` · ${n.label} is self-reported and not investigated`).join("") + ".";
  if (!S.total) { node.innerHTML = `<p class="sub">Nothing to show with these filters.</p>`; return; }
  const decs = S.nodes.filter(n => st[n.stage].key === "decade" && n.label !== "other" && n.label !== "not stated").map(n => n.label);
  const W = 960, cols = st.length, nw = 14, gap = 6, labW = 150;
  const perCol = st.map((_, i) => S.nodes.filter(n => n.stage === i));
  const H = Math.max(260, Math.min(620, 22 * Math.max(...perCol.map(c => c.length)) + 60));
  const top = 22, inner = H - top - 8;
  const k = Math.min(...perCol.map(c => (inner - gap * (c.length - 1)) / S.total));
  const x = i => labW / 2 + i * ((W - labW - nw) / Math.max(1, cols - 1));
  const svg = el("svg", {viewBox: `0 0 ${W} ${H}`, role: "group", "aria-label": `flow of ${U}: ` + st.map(s => s.title).join(" → ")}, node);
  st.forEach((s, i) => { const t = el("text", {x: x(i) + nw / 2, y: 12, "text-anchor": i === 0 ? "start" : i === cols - 1 ? "end" : "middle", class: "st"}, svg);
    if (i === 0) t.setAttribute("x", x(i)); if (i === cols - 1) t.setAttribute("x", x(i) + nw); t.textContent = s.title; });
  perCol.forEach((c, i) => { let y = top; c.forEach(n => { n.x = x(i); n.y = y; n.h = Math.max(1, n.n * k); n.out = n.y; n.in = n.y; y += n.h + gap; }); });
  const N = S.nodes, oc = st.findIndex(s => s.key === "outcome");
  const ord = l => (S.by_outcome ? (D.colors.outcome || []).indexOf(l.outcome) : 0);
  const links = S.links.map(l => ({...l, s: N[l.source], t: N[l.target]}));
  // stack bands within each box: outgoing by target position then outcome; incoming by source position then outcome
  links.slice().sort((a, b) => a.t.y - b.t.y || ord(a) - ord(b)).forEach(l => { l.y0 = l.s.out; l.s.out += l.n * k; });
  links.slice().sort((a, b) => a.s.y - b.s.y || ord(a) - ord(b)).forEach(l => { l.y1 = l.t.in; l.t.in += l.n * k; });
  const bandColor = l => S.by_outcome ? flowColor("outcome", l.outcome, decs) : flowColor(st[l.s.stage].key, l.s.label, decs);
  const href = conds => () => atlasHref({sk: st.map(s => s.key).join(","), sm: S.missing ? "1" : "0",
    ...Object.fromEntries(conds.flatMap(([k, v], i) => [["s" + (i + 1), k], ["v" + (i + 1), v]]))});
  const bands = el("g", {}, svg);
  links.forEach(l => {
    const h = l.n * k, x0 = l.s.x + nw, x1 = l.t.x, xm = (x0 + x1) / 2;
    const sk = st[l.s.stage].key, tk = st[l.t.stage].key;
    const conds = [[sk, l.s.label], [tk, l.t.label]];
    if (S.by_outcome && sk !== "outcome" && tk !== "outcome") conds.push(["outcome", l.outcome]);
    const what = `${l.s.label} → ${l.t.label}` + (S.by_outcome && sk !== "outcome" && tk !== "outcome" ? ` (outcome: ${l.outcome})` : "");
    const g = mark(bands, `<b>${esc(what)}</b><br>${fmt(l.n)} ${U} · ${share(l.n, S.total, 1)} of ${fmt(S.total)} · ${share(l.n, l.s.n, 1)} of “${esc(l.s.label)}” (${fmt(l.s.n)})`,
      `${what}: ${fmt(l.n)} ${U}`, href(conds));
    el("path", {class: "band", fill: bandColor(l), d: `M${x0},${l.y0}C${xm},${l.y0} ${xm},${l.y1} ${x1},${l.y1}V${l.y1 + h}C${xm},${l.y1 + h} ${xm},${l.y0 + h} ${x0},${l.y0 + h}Z`}, g);
  });
  const boxes = el("g", {}, svg);
  N.forEach(n => { const key = st[n.stage].key;
    const g = mark(boxes, `<b>${esc(st[n.stage].title)}: ${esc(n.label)}</b><br>${fmt(n.n)} ${U} · ${share(n.n, S.total, 1)} of ${fmt(S.total)}`,
      `${st[n.stage].title} ${n.label}: ${fmt(n.n)} ${U}`, href([[key, n.label]]));
    el("rect", {class: "node", x: n.x, y: n.y, width: nw, height: n.h, rx: 2, fill: flowColor(key, n.label, decs)}, g);
    if (n.h >= 9) { const right = n.stage < cols - 1;
      const t = el("text", {x: right ? n.x + nw + 5 : n.x - 5, y: n.y + n.h / 2 + 4, "text-anchor": right ? "start" : "end"}, g);
      t.textContent = `${n.label.length > 26 ? n.label.slice(0, 25) + "…" : n.label} · ${fmt(n.n)}`; } });
  // legend: what the band colours mean
  if (S.by_outcome) legend($("#flow-leg"), [...(D.colors.outcome || []).filter(o => links.some(l => l.outcome === o)).map(o => [flowColor("outcome", o, decs), o]),
      ...(links.some(l => l.outcome === "not stated") ? [["var(--small)", "not stated"]] : [])]);
  $("#flow-leg").insertAdjacentHTML("afterbegin", `<span style="color:var(--muted)">${S.by_outcome ? "Bands are coloured by outcome:" : "Bands take the colour of the box they leave:"}</span>`);
  $("#flow-t").innerHTML = table(["from", "to", ...(S.by_outcome ? ["outcome"] : []), U, "share", "atlas"], links.map(l => {
    const sk = st[l.s.stage].key, tk = st[l.t.stage].key, conds = [[sk, l.s.label], [tk, l.t.label]];
    const extra = S.by_outcome && sk !== "outcome" && tk !== "outcome"; if (extra) conds.push(["outcome", l.outcome]);
    return [`${st[l.s.stage].title}: ${l.s.label}`, `${st[l.t.stage].title}: ${l.t.label}`, ...(S.by_outcome ? [extra ? l.outcome : "–"] : []),
      fmt(l.n), share(l.n, S.total, 1), {html: `<a href="${esc(href(conds)())}">${esc(`${l.s.label} → ${l.t.label}: ${fmt(l.n)} ${U} — view in atlas`)}</a>`}]; }));
}

// ---- how sources compare (ignores the filters; one bar per source)
const GROUP_SLOT = {"Project Blue Book": 0, "GEIPAN": 1, "Documents and books": 2, "NUFORC (self-reported)": 3};
const groupColor = g => slot(GROUP_SLOT[g] ?? 7);
const VERDICTS = ["explained", "insufficient data", "unexplained"];
const verdictColor = v => ({"explained": "var(--s3)", "insufficient data": "var(--s4)", "unexplained": "var(--s2)"}[v] || "var(--other)");
const cmpHref = extra => "/atlas?" + new URLSearchParams({t: T, ...extra});
// 100% bars, one row per source; each segment focusable, with count, share and denominator
function shareBars(node, rows, cats, colorOf, opts) {
  node.innerHTML = "";
  const W = NARROW ? 420 : 560, ROW = 30, LW = 176, RW = 86, TOP = 4, H = rows.length * ROW;
  const svg = el("svg", {viewBox: `0 0 ${W} ${H + TOP + 4}`, role: "group", "aria-label": opts.label}, node);
  const x = v => LW + v * (W - LW - RW);
  rows.forEach((r, i) => {
    const cy = TOP + i * ROW + ROW / 2;
    const lab = el("text", {x: 0, y: cy + 4, class: "lab" + (r.small ? " smalltxt" : "")}, svg);
    lab.textContent = r.group.length > 27 ? r.group.slice(0, 26) + "…" : r.group;
    const nt = el("text", {x: W, y: cy + 4, "text-anchor": "end", class: r.small ? "smalltxt" : "val"}, svg);
    nt.textContent = r.n ? `n ${fmt(r.n)}${r.small ? " · small" : ""}` : "none";
    if (!r.n) return;
    let acc = 0;
    for (const c of cats) {
      const k = (r.by || {})[c] || 0; if (!k) continue;
      const w = k / r.n, ci = r.ci && r.ci[c];
      const html = `<b>${esc(r.group)}</b> · ${esc(c)}<br>${fmt(k)} of ${fmt(r.n)} ${esc(opts.of)}: ${pct(w, 1)}` +
        (ci ? `<br>95% interval ${pct(ci[0], 1)}–${pct(ci[1], 1)}` : "") + (r.small ? `<br><i>small sample (n &lt; ${D.small_n})</i>` : "");
      const g = mark(svg, html, `${r.group}, ${c}: ${fmt(k)} of ${fmt(r.n)} (${pct(w)})`, opts.href ? () => opts.href(r, c) : null);
      el("rect", {x: x(acc), y: cy - 9, width: Math.max(1, x(acc + w) - x(acc) - 1), height: 18, fill: colorOf(c),
                  opacity: r.small ? .5 : 1}, g);
      if (w >= .09) { const t = el("text", {x: x(acc + w / 2), y: cy + 4, "text-anchor": "middle", fill: "var(--surface-1)",
        "font-size": 11}, g); t.textContent = pct(w); }
      acc += w;
    }
  });
}
function drawCompare(c) {
  const outs = c.outcome.filter(o => o.adjudicating), nuf = c.outcome.find(o => !o.adjudicating);
  const bb = c.bluebook;
  let sub = `Share of each source's records with a verdict. Not stated, left out of the bars: ` +
    (outs.filter(o => o.not_stated).map(o => `${o.group} ${fmt(o.not_stated)}`).join(" · ") || "none") + ".";
  if (bb.total) sub += ` Blue Book verdicts read so far: ${fmt(bb.read)} of ${fmt(bb.total)} (the reading run is still going; the bar grows with it).`;
  if (nuf) sub += ` NUFORC (${fmt(nuf.total)}) is self-reported and never adjudicated, so it has no bar here.`;
  $("#cmp-out-sub").textContent = sub;
  legend($("#cmp-out-leg"), VERDICTS.map(v => [verdictColor(v), v]));
  shareBars($("#cmp-out"), outs, VERDICTS, verdictColor, {label: "Verdicts by source", of: "records with a verdict",
    href: (r, v) => cmpHref({g: r.group, o: v})});
  $("#cmp-out-t").innerHTML = table(["source", "records", "with a verdict", ...VERDICTS, "not stated"],
    outs.map(o => [o.group, fmt(o.total), fmt(o.n), ...VERDICTS.map(v => o.n ? `${pct(o.by[v] / o.n, 1)} (${pct(o.ci[v][0], 1)}–${pct(o.ci[v][1], 1)})` : "–"),
                   fmt(o.not_stated)]));
  // explanations
  const exCol = catColor("explanation"), exCats = c.explanation_order.filter(k => c.explanations.some(r => r.by[k]));
  $("#cmp-ex-sub").textContent = `Among records with an explained verdict: ` + c.explanations.map(r => `${r.group} ${fmt(r.n)}`).join(" · ") +
    `. GEIPAN's French texts are sorted by keyword; a text that names no cause is “other”.`;
  legend($("#cmp-ex-leg"), exCats.map(k => [exCol(k), k]));
  shareBars($("#cmp-ex"), c.explanations, exCats, exCol, {label: "Explanations by source", of: "explained records"});
  $("#cmp-ex-t").innerHTML = table(["family", ...c.explanations.map(r => r.group)],
    exCats.map(k => [k, ...c.explanations.map(r => r.n ? `${fmt(r.by[k] || 0)} (${pct((r.by[k] || 0) / r.n)})` : "–")]));
  // unexplained by decade
  const decs = c.decades.filter(d => c.by_decade.some(b => b.points.some(p => p.decade === d)));
  $("#cmp-dec-sub").textContent = `Unexplained among records with a verdict, per decade, with 95% intervals. A decade is drawn only ` +
    `where the source has at least ${c.small_n} such records` + (c.hidden_decades ? ` (${c.hidden_decades} source-decade(s) with fewer left out).` : ".");
  legend($("#cmp-dec-leg"), c.by_decade.filter(b => b.points.length).map(b => [groupColor(b.group), b.group]));
  const node = $("#cmp-dec"); node.innerHTML = "";
  if (!decs.length) { node.innerHTML = `<div class="sub">No decade has enough records yet.</div>`; }
  else {
    const W = 560, H = 190, L = 40, R = 10, TOP = 8, B = 22;
    const svg = el("svg", {viewBox: `0 0 ${W} ${H}`, role: "group", "aria-label": "Unexplained share by decade and source"}, node);
    const x = d => L + (decs.indexOf(d) + .5) * (W - L - R) / decs.length, y = v => TOP + (1 - v) * (H - TOP - B);
    for (const t of [0, .25, .5, .75, 1]) { el("line", {x1: L, x2: W - R, y1: y(t), y2: y(t), class: t ? "gridl" : "axis"}, svg);
      el("text", {x: L - 4, y: y(t) + 4, "text-anchor": "end"}, svg).textContent = pct(t); }
    decs.forEach(d => { el("text", {x: x(d), y: H - 6, "text-anchor": "middle"}, svg).textContent = decLab(d, decs.length > 8); });
    c.by_decade.forEach((b, gi) => {
      const col = groupColor(b.group), off = (gi - 1) * 5;
      const pts = b.points.filter(p => decs.includes(p.decade));
      if (pts.length > 1) el("polyline", {points: pts.map(p => `${x(p.decade) + off},${y(p.rate)}`).join(" "), fill: "none", stroke: col,
                                         "stroke-width": 1.5, opacity: .7}, svg);
      pts.forEach(p => {
        const html = `<b>${esc(b.group)}</b> · ${esc(p.decade)}<br>${fmt(p.k)} unexplained of ${fmt(p.n)} with a verdict: ${pct(p.rate, 1)}` +
          `<br>95% interval ${pct(p.lo, 1)}–${pct(p.hi, 1)}`;
        const g = mark(svg, html, `${b.group}, ${p.decade}: ${pct(p.rate)} unexplained of ${fmt(p.n)}`, () => cmpHref({g: b.group, d: p.decade, o: "stated"}));
        el("line", {x1: x(p.decade) + off, x2: x(p.decade) + off, y1: y(p.lo), y2: y(p.hi), stroke: col, "stroke-width": 2, opacity: .55}, g);
        el("circle", {cx: x(p.decade) + off, cy: y(p.rate), r: 4.5, fill: col, stroke: "var(--surface-1)", "stroke-width": 1.5}, g);
      });
    });
  }
  $("#cmp-dec-t").innerHTML = table(["source", "decade", "unexplained", "with a verdict", "share", "95% interval"],
    c.by_decade.flatMap(b => b.points.map(p => [b.group, p.decade, fmt(p.k), fmt(p.n), pct(p.rate, 1), `${pct(p.lo, 1)}–${pct(p.hi, 1)}`])));
  // agreement on shared incidents
  if (!c.agreement.length) {
    $("#cmp-ag-sub").textContent = `No incident yet holds verdicts from two of these sources. Incidents come from the events grouping, ` +
      `which has to be re-run after a new source is imported; this panel fills in by itself once it has been.`;
    $("#cmp-ag").innerHTML = ""; $("#cmp-dis-d").hidden = true;
  } else {
    $("#cmp-ag-sub").textContent = `${fmt(c.incidents_shared)} incident(s) hold verdicts from two or more sources. Each source's verdict ` +
      `for an incident is the most common among its reports of it. Agreement means the same one of: explained, insufficient data, unexplained.`;
    $("#cmp-ag").innerHTML = table(["sources", "shared incidents", "same verdict", "share", "95% interval", "note"],
      c.agreement.map(a => [`${a.a} · ${a.b}`, fmt(a.n), fmt(a.agree), pct(a.rate, 1), `${pct(a.lo, 1)}–${pct(a.hi, 1)}`, a.small ? "small sample" : ""]));
    $("#cmp-dis-d").hidden = !c.disagreements.length;
    $("#cmp-dis").innerHTML = table(["incident", "date", "place", "one source", "the other"],
      c.disagreements.map(x => [{html: `<a href="${esc(cmpHref({e: x.event}))}">incident ${x.event} — view in atlas</a>`}, x.date || "", x.place || "",
                                `${x.a}: ${x.va}`, `${x.b}: ${x.vb}`]));
  }
  // descriptions, including the self-reported source
  const box = $("#cmp-desc"); box.innerHTML = "";
  $("#cmp-desc-sub").textContent = `Share of each source's records that state the field. NUFORC is included here: what people say they saw ` +
    `can be compared even where nothing was investigated.`;
  for (const [key, title, colKey] of [["shape", "Shape", "shape"], ["evidence", "Sensors", "evidence"], ["part", "Time of day", "part"]]) {
    const blk = c.describe[key], col = catColor(colKey);
    const cats = blk.cats.filter(k => blk.rows.some(r => r.by[k]));
    const div = document.createElement("div"); div.style.marginTop = "8px"; box.appendChild(div);
    div.innerHTML = `<div class="sub"><b>${esc(title)}</b> · ` + blk.rows.map(r => `${esc(r.group)}: ${fmt(r.n)} of ${fmt(r.of)} state it`).join(" · ") +
      `</div><div class="legend"></div><div class="ch"></div>`;
    legend(div.querySelector(".legend"), cats.map(k => [col(k), k]));
    shareBars(div.querySelector(".ch"), blk.rows, cats, col, {label: title + " by source", of: "records stating it"});
  }
}

function renderMore(d) {
  drawFlow(d);
  if (d.compare) drawCompare(d.compare);
  const m = d.more;
  // waves
  const wv = m.waves, ws = wv.waves;
  $("#wave-sub").textContent = `${fmt(wv.dated)} ${unit()} dated 1900 or later, one bar per year; the line is each year's baseline. ` +
    `${ws.length} wave year(s) marked. A wave can be a real flap or a year the sources happen to document well — see where its reports come from.`;
  legend($("#wave-leg"), [["var(--s2)", "wave year"], ["var(--s1)", "other years"]]);
  const refs = (d.reference || []).filter(r => wv.series.length && r.year >= wv.series[0].year && r.year <= wv.series[wv.series.length - 1].year);
  if (d.coverage.caption) $("#wave-sub").textContent += " " + d.coverage.caption;
  yearBars($("#wave"), wv.series, {label: unit() + " per year, waves highlighted", refs});
  const srcs = [...new Set(refs.map(r => r.source))];
  if (refs.length) legend($("#wave-leg"), [["var(--s2)", "wave year"], ["var(--s1)", "other years"],
    ...srcs.map((s, i) => [`var(--s${(i + 3) % 8 + 1})`, `◇ ${s} (reported total, right axis)`])]);
  $("#ref-d").hidden = !(d.reference || []).length;
  if ((d.reference || []).length) {
    $("#ref-sub").textContent = `Totals as published by each source, for the period it states. These are reported figures, not rows in this library, ` +
      `and they count different things (reports received, cases opened, cases resolved) over different areas, so compare their shape, not their size, with the bars.` +
      (refs.length < d.reference.length ? ` ${fmt(d.reference.length - refs.length)} figure(s) fall outside the years shown.` : "");
    $("#ref-t").innerHTML = table(["source", "year", "count", "what is counted", "scope", "note", "link"], d.reference.map(r =>
      [r.source, String(r.year), fmt(r.count), r.kind || "–", r.scope || "–", r.note || "", r.url ? {html: `<a href="${esc(r.url)}" rel="noreferrer" target="_blank">source</a>`} : "–"]));
  }
  $("#wave-t").innerHTML = ws.length ? table(["year", unit(), "baseline", "reports", "incidents", "top countries", "top collections", "atlas"], ws.map(w =>
    [String(w.year), fmt(w.n), fmt(w.expected), fmt(w.reports), fmt(w.incidents),
     w.countries.map(c => `${c.label} ${fmt(c.n)}`).join(", ") + (w.with_country < w.n ? ` (${fmt(w.n - w.with_country)} no country)` : ""),
     w.collections.map(c => `${c.label} ${fmt(c.n)}`).join(", "), atlasLink(`${w.year}: ${fmt(w.n)} ${unit()} — view in atlas`, {y: w.year})]))
    : `<div class="sub">No year stands out in this view.</div>`;
  // null checks
  const DOW_LONG = ["Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"];
  nullCheck("dow", m.dow, m.dow.labels, i => DOW_LONG[i], "day of the week");
  nullCheck("moon", m.moon, ["new", "wax. cr.", "1st q.", "wax. gib.", "full", "wan. gib.", "last q.", "wan. cr."], i => m.moon.labels[i], "phase of the Moon");
  // duration
  const du = m.durations;
  $("#dur-sub").textContent = `${fmt(du.parsed)} ${unit()} with a duration we could read as a length of time · ${fmt(du.stated - du.parsed)} more state one we couldn't (“brief”, “some time”) · ` +
    `${fmt(du.total - du.stated)} state none. Bins grow roughly fivefold. “A few” is read as 3, “several” as 4.` + (du.median_s ? ` Median ${du.median_s >= 60 ? fmt(Math.round(du.median_s / 60)) + " min" : fmt(du.median_s) + " s"}.` : "");
  vbars($("#dur"), du.rows.map(r => r.label.replace(" min", "m").replace(" s", "s").replace(" h", "h")), du.rows.map(r => r.n),
        {label: unit() + " by duration", total: du.parsed, of: unit() + " with a readable duration", long: i => du.rows[i].label, color: "var(--s3)"});
  $("#dur-t").innerHTML = table(["duration", unit(), "share"], du.rows.map(r => [r.label, fmt(r.n), share(r.n, du.parsed, 1)]));
  // objects
  const ob = m.objects, ocol = catColor("objects");
  $("#obj-sub").textContent = `${fmt(ob.stated)} ${unit()} state how many objects · ${fmt(ob.total - ob.stated)} don't. The unresolved rate by number of objects is with the other rates below.`;
  hbars($("#obj"), ob.rows, {label: unit() + " by number of objects", lw: 170,
    tip: r => `<b>${esc(r.label)}</b><br>${fmt(r.n)} ${unit()} · ${share(r.n, ob.stated, 1)} of the ${fmt(ob.stated)} stating a number`,
    aria: r => `${r.label}: ${fmt(r.n)} ${unit()}`, value: r => `${fmt(r.n)} · ${share(r.n, ob.stated)}`, color: r => ocol(r.label)});
  $("#obj-t").innerHTML = table(["objects", unit(), "share"], ob.rows.map(r => [r.label, fmt(r.n), share(r.n, ob.stated, 1)]));
  // sky
  const sk = m.sky, b = sk.basis;
  $("#sky-sub").textContent = `${fmt(sk.checked)} of the ${fmt(sk.total)} reports in view have a sky check (a full date and a place on the map). ` +
    `${fmt(b.clock)} state a clock time; ${fmt(b.approx)} give a part of the day and ${fmt(b.date)} no time (checked at 22:00 local), so planet, Moon and launch shares use only the ${fmt(b.clock)} with a clock time. ` +
    `Counted by report. Coincidence is not cause: a bright planet is up on many nights, so compare outcomes rather than reading the share alone. There is no direction field in the reports, so “in the direction reported” can't be checked.`;
  hbars($("#sky"), sk.flags.map(f => ({...f, label: f.flag, n: f.rate, of: f.n})), {label: "sky facts at the time of the report", lw: 250,
    max: Math.max(.05, ...sk.flags.map(f => f.rate)),
    tip: f => `<b>${esc(f.flag)}</b><br>${fmt(f.k)} of ${fmt(f.of)} ${f.timed ? "reports with a clock time" : "sky-checked reports"}: ${pct(f.rate, 1)}<br>95% interval ${pct(f.lo, 1)}–${pct(f.hi, 1)}`,
    aria: f => `${f.flag}: ${pct(f.rate, 1)} of ${fmt(f.of)}`, value: f => `${pct(f.rate, 1)} · ${fmt(f.k)}/${fmt(f.of)}`, color: () => "var(--s4)"});
  $("#sky-t").innerHTML = table(["sky fact", "of", ...sk.flags[0].by_outcome.map(o => o.label)], sk.flags.map(f =>
      [f.flag, f.timed ? "clock time" : "all checks", ...f.by_outcome.map(o => o.n ? `${pct(o.rate, 1)} (${fmt(o.k)}/${fmt(o.n)})${o.small ? " small" : ""}` : "–")])) +
    table(["sky fact", ...sk.flags[0].by_decade.map(x => x.decade)], sk.flags.map(f =>
      [f.flag, ...sk.flags[0].by_decade.map(x => { const r = f.by_decade.find(y => y.decade === x.decade); return r && r.n ? `${share(r.k, r.n)} of ${fmt(r.n)}${r.small ? "*" : ""}` : "–"; })])) +
    `<div class="sub">* fewer than ${D.small_n} reports.</div>`;
  // context checks: fireballs, weather balloons, weather
  const cx = m.context, st = cx.status || {}, sv = (src, k) => fmt((st[src] || {})[k] || 0);
  const cf = cx.flags.find(f => f.source === "fireballs"), cb = cx.flags.find(f => f.source === "radiosondes");
  const cw = cx.flags.find(f => f.source === "weather");
  $("#ctx-sub").textContent = cx.with ? (
    `Only reports that state a clock time, each over the reports its source could check. ` +
    `Fireballs: NASA/JPL CNEOS, large bolides seen by government sensors since April 1988 — ${fmt(cf.n)} reports checked ` +
    `(${sv("fireballs", "not covered")} before 1988 not covered). A match is within 60 minutes and inside the fireball's horizon distance. ` +
    `Weather balloons: NOAA IGRA station list with the standard 00/12 UTC schedule (scheduled, not confirmed launches), ` +
    `from 1957, stations within 200 km, 1 h before to 2 h after the nominal hour — ${fmt(cb.n)} reports checked` +
    (cb.chance != null ? `; by chance alone about ${pct(cb.chance, 0)} of times fall in such a window, so compare with that, not with zero` : "") + `. ` +
    `Weather: NOAA ISD-Lite, nearest station within 100 km with an observation within 2 h — ${fmt(cw.n)} reports (` +
    `${sv("weather", "no station within range")} had no station in range, ${sv("weather", "no observation near that time")} no observation near the time). ` +
    `“Fog or mist likely” is a dew-point spread of 1 °C or less; ISD-Lite has no visibility field. ` +
    `A coincidence is an opportunity for a mistaken sighting, not an explanation of it.`)
    : "No context checks yet: run `skycheck --only fireball,balloon,weather`.";
  if (cx.with) {
    hbars($("#ctx"), cx.flags.map(f => ({...f, label: f.flag + (f.small ? " (small sample)" : ""), n: f.rate, of: f.n})),
      {label: "fireballs, weather balloons and weather at the time of the report", lw: 300,
      max: Math.max(.05, ...cx.flags.map(f => Math.max(f.rate, f.chance || 0))),
      tip: f => `<b>${esc(f.flag)}</b><br>${fmt(f.k)} of ${fmt(f.of)} reports checked for it: ${pct(f.rate, 1)}<br>95% interval ${pct(f.lo, 1)}–${pct(f.hi, 1)}` +
        (f.chance != null ? `<br>by chance: about ${pct(f.chance, 0)}` : ""),
      aria: f => `${f.flag}: ${pct(f.rate, 1)} of ${fmt(f.of)} reports checked` + (f.chance != null ? `, chance about ${pct(f.chance, 0)}` : ""),
      value: f => `${pct(f.rate, 1)} · ${fmt(f.k)}/${fmt(f.of)}` + (f.chance != null ? ` (chance ~${pct(f.chance, 0)})` : ""),
      color: f => f.small ? "var(--ink-3)" : "var(--s6)"});
    $("#ctx-t").innerHTML = table(["fact", "checked", ...cx.flags[0].by_outcome.map(o => o.label)], cx.flags.map(f =>
        [f.flag, fmt(f.n), ...f.by_outcome.map(o => o.n ? `${pct(o.rate, 1)} (${fmt(o.k)}/${fmt(o.n)})${o.small ? " small" : ""}` : "–")])) +
      table(["fact", ...cx.decades], cx.flags.map(f =>
        [f.flag, ...cx.decades.map(d => { const r = f.by_decade.find(y => y.decade === d); return r && r.n ? `${share(r.k, r.n)} of ${fmt(r.n)}${r.small ? "*" : ""}` : "–"; })])) +
      `<div class="sub">* fewer than ${D.small_n} reports. – : not checked in that decade (fireballs start in 1988, balloon schedules in 1957).</div>`;
  } else { $("#ctx").innerHTML = ""; $("#ctx-t").innerHTML = ""; }
  // repeats
  const rp = m.repeats;
  $("#rep-sub").textContent = `${fmt(rp.in_incidents)} reports in view grouped into ${fmt(rp.incidents)} incidents by date and place (events table)` +
    (rp.loose ? ` · ${fmt(rp.loose)} reports in no incident left out` : "") + `. ${fmt(rp.multi_doc)} incidents appear in two or more documents: ` +
    `usually one account retold by books and files, not independent witnesses. Counted by report whatever the Count setting.`;
  const rbar = (node, rows, what) => hbars(node, rows, {label: what, lw: 110,
    tip: r => `<b>${esc(r.label)}</b><br>${fmt(r.n)} incidents · ${share(r.n, rp.incidents, 1)} of ${fmt(rp.incidents)}`,
    aria: r => `${r.label}: ${fmt(r.n)} incidents`, value: r => `${fmt(r.n)} · ${share(r.n, rp.incidents, 1)}`, color: () => "var(--s5)"});
  rbar($("#rep"), rp.by_reports, "incidents by number of reports"); rbar($("#repd"), rp.by_documents, "incidents by number of documents");
  $("#top-sub").textContent = `The ${rp.top.length} incidents with the most reports in view. Many reports of one incident make it well known, not better attested.`;
  $("#top-t").innerHTML = table(["date", "place", "reports", "documents", "collections", "atlas"], rp.top.map(t =>
    [t.date || "–", (t.place || t.country || "–").slice(0, 48), fmt(t.reports), fmt(t.documents), t.collections.join(", "),
     atlasLink(`${t.date || "undated"}: ${fmt(t.reports)} reports — view in atlas`, {e: t.event, m: ""})]));
  // quality
  const q = m.quality;
  $("#q-sub").textContent = `Per collection, over all its reports (the filters above don't apply). “Quote found” is the share whose quote was located on its page; review counts are hand checks in the Review page; the field columns are the share stating each field (dropped reports left out).`;
  const cell = (k, n) => ({html: `<span style="display:block;padding:0 4px;background:color-mix(in srgb, var(--s3) ${Math.round(n ? k / n * 60 : 0)}%, transparent)">${share(k, n)}</span>`});
  $("#q-t").innerHTML = table(["collection", "reports", "quote found", "reviewed ok", "fixed", "dropped", ...q.fields], q.rows.map(r =>
    [r.coll, fmt(r.reports), cell(r.located, r.reports), fmt(r.ok), fmt(r.fixed), fmt(r.dropped), ...q.fields.map(f => cell(r.fields[f], r.reports))]));
}

const mode = () => document.querySelector('input[name="mode"]:checked').value;
let timer, seq = 0;
// flow chart stages (kept in the URL as sk=a,b,c and sm=0 when "not stated" is left out)
const FLOW_DEFAULT = ["collection", "sensors", "outcome"];
function flowStages() { const v = [1, 2, 3, 4].map(i => $("#fs" + i).value).filter(Boolean);
  return [...new Set(v)]; }
function flowParams() { const st = flowStages();
  return {sk: st.join(",") === FLOW_DEFAULT.join(",") ? "" : st.join(","), sm: $("#fsm").checked ? "" : "0"}; }
async function load() {
  const params = {t: T, c: $("#coll").value, from: $("#y0").value.trim(), to: $("#y1").value.trim(), m: mode() === "incidents" ? "incidents" : "",
                  ...flowParams()};
  const mine = ++seq; $("#app").classList.add("loading"); $("#status").textContent = "counting…";
  const slow = setTimeout(() => { if (mine === seq) $("#status").textContent =
    "counting every report… the first count after the app starts takes about a minute"; }, 2500);
  try {
    const r = await fetch("/trends/data?" + new URLSearchParams(Object.fromEntries(Object.entries(params).filter(([k, v]) => v || k === "t"))));
    if (!r.ok) throw new Error(await r.text());
    const d = await r.json(); if (mine !== seq) return;
    render(d); $("#status").textContent = "";
    history.replaceState(null, "", "/trends?" + new URLSearchParams(Object.fromEntries(Object.entries(params).filter(([, v]) => v))));
  } catch (e) { $("#status").textContent = "could not load: " + e.message; }
  finally { clearTimeout(slow); if (mine === seq) $("#app").classList.remove("loading"); }
}
const later = () => { clearTimeout(timer); timer = setTimeout(load, 350); };
$("#coll").onchange = load; $("#y0").oninput = later; $("#y1").oninput = later;
document.querySelectorAll('input[name="mode"]').forEach(r => r.onchange = load);
document.querySelectorAll('input[name="within"]').forEach(r => r.onchange = () => D && render(D));
$("#reset").onclick = () => { $("#coll").value = ""; $("#y0").value = ""; $("#y1").value = ""; document.querySelector('input[name="mode"][value="reports"]').checked = true; load(); };
const qs = new URLSearchParams(location.search);
$("#coll").value = qs.get("c") || ""; $("#y0").value = qs.get("from") || ""; $("#y1").value = qs.get("to") || "";
{ const want = (qs.get("sk") || "").split(",").filter(Boolean); const st = want.length >= 2 ? want : FLOW_DEFAULT;
  const OPTS = [["collection", "Collection"], ["decade", "Decade"], ["sensors", "Sensors"], ["kind", "Kind of witness"],
                ["shape", "Shape"], ["outcome", "Outcome"], ["explanation", "Explanation given"]];
  [1, 2, 3, 4].forEach(i => { const s = $("#fs" + i);
    s.innerHTML = (i > 2 ? `<option value="">—</option>` : "") + OPTS.map(([k, t]) => `<option value="${k}">${t}</option>`).join("");
    s.value = st[i - 1] || ""; s.onchange = load; });
  $("#fsm").checked = qs.get("sm") !== "0"; $("#fsm").onchange = load; }
if (qs.get("m") === "incidents") document.querySelector('input[name="mode"][value="incidents"]').checked = true;
addEventListener("scroll", hideTip, {passive: true});
load();
</script>"""


def page_html(colls: list[str], token: str, title: str) -> str:
    import json
    js = lambda v: json.dumps(v, ensure_ascii=False).replace("</", "<\\/")
    opts = "".join(f"<option>{_h(c)}</option>" for c in colls)
    from .web_nav import TOPBAR_CSS, topbar
    return (PAGE_HTML.replace("__STYLE__", STYLE).replace("__TITLE__", _h(title)).replace("__T__", _h(token))
            .replace("__TOPBAR__", TOPBAR_CSS + topbar(token, "Trends", active="trends", site=title))
            .replace("__COLLS__", opts).replace("__TOKEN__", js(token)).replace("__COLLSJSON__", js(colls))
            .replace("__SMALLN__", str(SMALL_N)).replace("__FADEN__", str(FADE_N)))


def _year(v: str | None) -> int | None:
    v = (v or "").strip()
    return int(v) if re.fullmatch(r"\d{3,4}", v) else None


def wants_filter(qp) -> bool:
    """True when an atlas URL carries a Trends selection."""
    return bool(qp.get("d") or (qp.get("k") in RATE_KEYS and qp.get("v")) or qp.get("c") or qp.get("from")
                or qp.get("to") or qp.get("e") or qp.get("y") or qp.get("s1") in SANKEY_FIELDS
                or qp.get("g") in SOURCE_GROUPS or (qp.get("fam") or "").isdigit()
                or qp.get("fl") in ("outliers", "resembles") or (qp.get("flap") or "").isdigit())


def matching(prepared: list[dict], qp) -> tuple[list[int], str]:
    """The report ids behind one Trends bar, and a plain description of the selection.

    Same rules as aggregate(): collection and year range first, then a decade column (every dated report in it)
    and/or one row of an "unresolved" panel (only reports with a stated outcome, which is what the bar counts).
    With m=incidents the bar counted incidents; the atlas then shows every report of those incidents.
    """
    inc = qp.get("m") == "incidents"
    coll, y0, y1 = qp.get("c", ""), _year(qp.get("from")), _year(qp.get("to"))
    rows = [r for r in (incidents(prepared) if inc else prepared) if _in_coll(r, coll)]
    parts = []
    if coll:
        parts.append(f"collection {coll}")
    if y0 is not None or y1 is not None:
        rows = [r for r in rows if r["year"] is not None and (y0 is None or r["year"] >= y0)
                and (y1 is None or r["year"] <= y1)]
        parts.append(f"years {y0 if y0 is not None else '…'}–{y1 if y1 is not None else '…'}")
    conds = list(dict.fromkeys((qp.get(f"s{i}"), qp.get(f"v{i}")) for i in range(1, 5)
                               if qp.get(f"s{i}") in SANKEY_FIELDS and qp.get(f"v{i}") is not None))
    if conds:                                       # a band or node of the flow chart
        stages = sankey_stages(qp.get("sk"))
        missing = qp.get("sm") != "0"
        keep = sankey_keep(rows, list(dict.fromkeys(stages + [st for st, _ in conds])))
        if not missing:
            rows = [r for r in rows if all(SANKEY_FIELDS[st][1](r) is not None for st in stages)]
        for st, v in conds:
            rows = [r for r in rows if sankey_value(r, st, keep, True) == v]
            parts.append(f"{SANKEY_FIELDS[st][0]}: {v}")
    grp, vd = qp.get("g", ""), qp.get("o", "")
    if grp in SOURCE_GROUPS:                         # "How do sources compare?": one source, and one verdict
        rows = [r for r in rows if source_group(r["coll"]) == grp]
        parts.append(grp)
        if vd in VERDICT_ORDER + [NOT_STATED_V]:
            rows = [r for r in rows if verdict(r["outcome"]) == vd]
            parts.append(vd)
        elif vd == "stated":
            rows = [r for r in rows if verdict(r["outcome"]) != NOT_STATED_V]
            parts.append("with a verdict")
    dec, key, val = qp.get("d", ""), qp.get("k", ""), qp.get("v", "")
    ev = qp.get("e", "")
    if ev.isdigit():
        rows = [r for r in rows if r["event"] == int(ev)]
        parts.append(f"incident {ev}: every report of it")
    yr = _year(qp.get("y"))
    if yr is not None:
        rows = [r for r in rows if r["year"] == yr]
        parts.append(str(yr))
    if dec:
        rows = [r for r in rows if r["decade"] == dec]
        parts.append(dec)
    if key in RATE_KEYS and val:
        fn = RATE_KEYS[key]
        rows = [r for r in rows if r["outcome"] is not None and fn(r) == val]
        parts.append(f"{RATE_TITLES[key]}: {val} (with a stated outcome)")
    if inc:
        parts.append(f"{len(rows):,} incident(s), all their reports")
    return [i for r in rows for i in r["ids"]], " · ".join(parts) or "all reports"


async def load(repo) -> list[dict]:
    async with repo.db.acquire() as c:
        return prepare([dict(x) for x in await c.fetch(SQL)])


async def load_extra(repo) -> dict:
    """What a few panels need beyond the report rows: incident details, and hand-review counts per collection
    (including dropped reports, which the rows leave out)."""
    async with repo.db.acquire() as c:
        ev = await c.fetch("SELECT id, date, place, country, summary FROM events")
        rv = await c.fetch(
            "SELECT coalesce(cl.name, '(no collection)') AS coll, count(*) FILTER (WHERE s.review='ok') AS ok, "
            "count(*) FILTER (WHERE s.review='fixed') AS fixed, count(*) FILTER (WHERE s.review='dropped') AS dropped "
            "FROM sightings s JOIN documents d ON d.id=s.document_id LEFT JOIN collections cl ON cl.id=d.collection_id "
            "GROUP BY 1")
        ref = await reference_counts(c)
        gx = await c.fetch(
            "SELECT s.id, s.explanation FROM sightings s JOIN documents d ON d.id=s.document_id "
            "JOIN collections cl ON cl.id=d.collection_id WHERE cl.name ILIKE '%geipan%' AND s.explanation IS NOT NULL")
    return {"events": {r["id"]: dict(r) for r in ev}, "review": [dict(r) for r in rv], "reference": ref,
            "geipan_expl": {r["id"]: r["explanation"] for r in gx}}


async def atlas_filter(repo, qp) -> dict | None:
    """What the atlas needs to show only one Trends bar: {ids, label, back}, or None without a selection."""
    if not wants_filter(qp):
        return None
    if (qp.get("flap") or "").isdigit():                   # one flap (flaps.py)
        from . import flaps as fp
        fid = int(qp["flap"])
        ids = sorted(await fp.flap_ids(repo, fid))
        async with repo.db.acquire() as c:
            name = await c.fetchval("SELECT name FROM flaps WHERE id=$1", fid) or f"flap {fid}"
        return {"ids": ids, "label": f"flap: {name}", "back": {}}
    fam, fl = qp.get("fam") or "", qp.get("fl") or ""
    if fam.isdigit() or fl in ("outliers", "resembles"):    # report families (families.py)
        from . import families as fm
        fids = set(await fm.family_ids(repo, int(fam) if fam.isdigit() else 0, fl))
        name = ""
        if fam.isdigit():
            async with repo.db.acquire() as c:
                name = await c.fetchval("SELECT name FROM report_families WHERE id=$1", int(fam)) or f"family {fam}"
        flab = {"outliers": "that fit no family", "resembles": "unexplained, resembling explained reports"}.get(fl, "")
        flabel = " · ".join(x for x in (f"report family: {name}" if name else "report families", flab) if x)
        others = {k: v for k, v in qp.items() if k not in ("fam", "fl", "t")}
        if not others or not any(others.values()):
            return {"ids": sorted(fids), "label": flabel, "back": {}}
        ids, label = matching(await load(repo), qp)
        return {"ids": [i for i in ids if i in fids], "label": f"{flabel} · {label}", "back": {}}
    ids, label = matching(await load(repo), qp)
    return {"ids": ids, "label": label,
            "back": {k: qp.get(k) for k in ("c", "from", "to", "m", "sk", "sm") if qp.get(k)}}


def routes(env) -> list:
    from starlette.responses import HTMLResponse, JSONResponse
    from starlette.routing import Route
    cache: dict = {"at": 0.0, "rows": None, "colls": None, "extra": None, "results": {}}

    import asyncio

    def default_view(prepared, colls, extra):
        return aggregate(prepared, "", None, None, colls, "reports", extra, list(SANKEY_DEFAULT), True)

    lock = asyncio.Lock()

    async def rebuild() -> None:
        """Count everything into fresh objects, then swap them in at once: readers never see half a reload."""
        repo = await env.repo()
        async with repo.db.acquire() as c:
            raw = [dict(x) for x in await c.fetch(SQL)]
        prepared = await asyncio.to_thread(prepare, raw)      # the counting runs off the server's event loop
        extra = await load_extra(repo)
        first_id: dict[str, int] = {}
        for x in prepared:
            cid = x.get("coll_id")
            first_id[x["coll"]] = min(first_id.get(x["coll"], 10 ** 9), cid if cid is not None else 10 ** 9)
        # colour follows the collection's creation order, so adding a collection never recolours the others
        colls = sorted(first_id, key=lambda k: (first_id[k], k))
        # filter-independent parts, once per reload
        extra["_incidents"] = await asyncio.to_thread(incidents, prepared)
        extra["_quality"] = await asyncio.to_thread(quality, prepared, extra.get("review"))
        extra["_compare"] = await asyncio.to_thread(compare, prepared, extra.get("geipan_expl"), extra.get("events"))
        # the default view, counted now so the first page load doesn't wait for it
        key = ("", None, None, "reports", tuple(SANKEY_DEFAULT), True)
        results = {key: await asyncio.to_thread(default_view, prepared, colls, extra)}
        cache.update(at=time.monotonic(), rows=prepared, colls=colls, extra=extra, results=results)

    async def refresh() -> None:
        async with lock:
            if cache["rows"] is None or time.monotonic() - cache["at"] > CACHE_SECONDS:
                await rebuild()

    def refresh_later() -> None:
        """Recount in the background; until it finishes, requests are answered from the previous count."""
        task = cache.get("task")
        if task is None or task.done():
            cache["task"] = asyncio.get_running_loop().create_task(refresh())

    async def rows():
        if cache["rows"] is None:                    # nothing counted yet: wait (one rebuild, however many ask)
            await refresh()
        elif time.monotonic() - cache["at"] > CACHE_SECONDS:
            refresh_later()                          # stale: answer now, recount behind the scenes
        return cache["rows"], cache["colls"]

    async def quick_colls() -> list[str]:
        """The collections in creation order, without counting every report (for the page before the first count)."""
        repo = await env.repo()
        async with repo.db.acquire() as c:
            got = await c.fetch(
                "SELECT coalesce(c.name, '(no collection)') AS coll, min(coalesce(c.id, 1000000000)) AS k "
                "FROM documents d LEFT JOIN collections c ON c.id = d.collection_id "
                "WHERE EXISTS (SELECT 1 FROM sightings s WHERE s.document_id = d.id) GROUP BY 1")
        return [r["coll"] for r in sorted(got, key=lambda r: (r["k"], r["coll"]))]

    async def trends(request):
        if not env.authorized(request):
            return env.denied()
        if cache["rows"] is None:                    # first visit since start: draw the page now, count meanwhile
            refresh_later()
            colls = await quick_colls()
        else:
            _, colls = await rows()
        return HTMLResponse(env.skeleton(page_html(colls, request.query_params["t"], env.title)),
                            headers=env.headers)

    async def data(request):
        if not env.authorized(request):
            return env.denied()
        qp = request.query_params
        prepared, colls = await rows()
        mode = "incidents" if qp.get("m") == "incidents" else "reports"
        args = (qp.get("c", ""), _year(qp.get("from")), _year(qp.get("to")), mode, tuple(sankey_stages(qp.get("sk"))),
                qp.get("sm") != "0")
        res = cache["results"].get(args)
        if res is None:                              # the same filters again before the next reload: no recount
            res = await asyncio.to_thread(aggregate, prepared, args[0], args[1], args[2], colls, mode, cache["extra"],
                                          list(args[4]), args[5])
            if len(cache["results"]) >= 64:
                cache["results"].clear()
            cache["results"][args] = res
        return JSONResponse(res, headers=env.headers)

    return [Route("/trends", trends), Route("/trends/data", data)]
