"""Sighting facets: the normalisers that put the sightings table's free-text fields into families (shape,
sensors, outcome, witnesses, part of day, explanation, country, objects, duration), the sky-check and context
flags, and the source groups and verdicts the comparisons use. Report families (families.py) and resemblance
(resemblance.py) build on these; the Go server's Trends page (internal/web/pages_trends.go) has its own copy.
"""
from __future__ import annotations

import functools
import math
import re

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
