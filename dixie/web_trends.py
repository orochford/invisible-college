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

from .assets import asset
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
PAGE_HTML = asset("trends.html")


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
