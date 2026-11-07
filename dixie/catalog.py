"""Case catalogues: whole lists of cases from an outside archive, as a collection plus one sightings row per case.

Project Blue Book (US Air Force, 1947–69). The Internet Archive item `bluebook` ("Project Blue Book, 10,000+
case files", U.S. Air Force, public-domain mark) holds one PDF per case in four zips (1940s, 1950s, 1960s,
19XXs), each named year-month-case number-place, e.g. `1947-06-9668874-Boise-Idaho.pdf`. The zip listings give
a full index of cases by month and place. They do not give the Air Force's verdict, which is on each case's
record card inside the PDF, so the rows' outcome is left empty (unstated) rather than guessed.

Each catalogue becomes:
  - a collection ("Project Blue Book index");
  - one document per year, one page per month listing that month's cases (searchable, and what each row's
    quote points at);
  - one sightings row per case: date (year-month), year, place and state/country read from the file name,
    case_ref "BB <case number>", source_class "Blue Book case file", model "catalog: bluebook".
Re-running replaces the catalogue's documents and rows (idempotent); hand reviews are not carried over, as
these rows are a plain index.

GEIPAN (France) is imported by geipan.py from a CSV the user downloads (the site's robots.txt disallows the
case search and its export).
"""
from __future__ import annotations

import html
import json
import re
from collections import defaultdict

BLUEBOOK_ITEM = "bluebook"
BLUEBOOK_ZIPS = ("1940s", "1950s", "1960s", "19XXs")
BLUEBOOK_LIST = "https://archive.org/download/bluebook/{zip}.zip/"
BLUEBOOK_FILE = "https://archive.org/download/bluebook/{zip}.zip/{path}"
BLUEBOOK_COLLECTION = "Project Blue Book index"
SOURCE_CLASS = "Blue Book case file"

US_STATES = {
    "alabama": "Alabama", "ala": "Alabama", "alaska": "Alaska", "arizona": "Arizona", "ariz": "Arizona",
    "arkansas": "Arkansas", "ark": "Arkansas", "california": "California", "calif": "California", "cal": "California",
    "colorado": "Colorado", "colo": "Colorado", "connecticut": "Connecticut", "conn": "Connecticut",
    "delaware": "Delaware", "del": "Delaware", "florida": "Florida", "fla": "Florida", "georgia": "Georgia",
    "ga": "Georgia", "hawaii": "Hawaii", "idaho": "Idaho", "illinois": "Illinois", "ill": "Illinois",
    "indiana": "Indiana", "ind": "Indiana", "iowa": "Iowa", "kansas": "Kansas", "kan": "Kansas", "kans": "Kansas",
    "kentucky": "Kentucky", "ky": "Kentucky", "louisiana": "Louisiana", "la": "Louisiana", "maine": "Maine",
    "maryland": "Maryland", "md": "Maryland", "massachusetts": "Massachusetts", "mass": "Massachusetts",
    "michigan": "Michigan", "mich": "Michigan", "minnesota": "Minnesota", "minn": "Minnesota",
    "mississippi": "Mississippi", "miss": "Mississippi", "missouri": "Missouri", "mo": "Missouri",
    "montana": "Montana", "mont": "Montana", "nebraska": "Nebraska", "neb": "Nebraska", "nebr": "Nebraska",
    "nevada": "Nevada", "nev": "Nevada", "newhampshire": "New Hampshire", "nh": "New Hampshire",
    "newjersey": "New Jersey", "nj": "New Jersey", "newmexico": "New Mexico", "nm": "New Mexico",
    "newyork": "New York", "ny": "New York", "northcarolina": "North Carolina", "nc": "North Carolina",
    "northdakota": "North Dakota", "nd": "North Dakota", "ohio": "Ohio", "oklahoma": "Oklahoma", "okla": "Oklahoma",
    "oregon": "Oregon", "ore": "Oregon", "pennsylvania": "Pennsylvania", "pa": "Pennsylvania", "penn": "Pennsylvania",
    "rhodeisland": "Rhode Island", "ri": "Rhode Island", "southcarolina": "South Carolina", "sc": "South Carolina",
    "southdakota": "South Dakota", "sd": "South Dakota", "soughdakota": "South Dakota", "tennessee": "Tennessee",
    "tenn": "Tennessee", "texas": "Texas", "tex": "Texas", "utah": "Utah", "vermont": "Vermont", "vt": "Vermont",
    "virginia": "Virginia", "va": "Virginia", "washington": "Washington", "wash": "Washington",
    "westvirginia": "West Virginia", "wva": "West Virginia", "wisconsin": "Wisconsin", "wis": "Wisconsin",
    "wisc": "Wisconsin", "wyoming": "Wyoming", "wyo": "Wyoming", "dc": "District of Columbia",
    "washingtondc": "District of Columbia", "puertorico": "Puerto Rico",
}
US_STATES.update({"penna": "Pennsylvania", "pac": "Pennsylvania", "ncarolina": "North Carolina",
                  "scarolina": "South Carolina", "ndakota": "North Dakota", "sdakota": "South Dakota",
                  "ndak": "North Dakota", "sdak": "South Dakota", "nmex": "New Mexico", "nmexico": "New Mexico",
                  "wvirginia": "West Virginia", "wva": "West Virginia", "nhamp": "New Hampshire", "ri": "Rhode Island",
                  "dc": "District of Columbia", "nebraska": "Nebraska", "okla": "Oklahoma", "ariz": "Arizona"})
# last token -> (country, region): places that are not countries, other spellings, seas and areas
PLACES = {"pacific": (None, "Pacific Ocean"), "pacificocean": (None, "Pacific Ocean"), "atlantic": (None, "Atlantic Ocean"),
          "atlanticocean": (None, "Atlantic Ocean"), "gulfofmexico": (None, "Gulf of Mexico"), "fareast": (None, "Far East"),
          "africa": (None, "Africa"), "westindies": (None, "West Indies"), "caribbean": (None, "Caribbean"),
          "mediterranean": (None, "Mediterranean"), "england": ("United Kingdom", "England"),
          "scotland": ("United Kingdom", "Scotland"), "wales": ("United Kingdom", "Wales"),
          "newfoundland": ("Canada", "Newfoundland"), "nfld": ("Canada", "Newfoundland"),
          "labrador": ("Canada", "Labrador"), "okinawa": ("Japan", "Okinawa"), "mex": ("Mexico", None),
          "frenchmorocco": ("Morocco", None), "ussr": ("Soviet Union", None), "russia": ("Soviet Union", None),
          "germany": ("Germany", None), "korea": ("Korea", None)}
SEASONS = {"spring", "summer", "fall", "autumn", "winter"}
NAME_RE = re.compile(r"^(?:[^/]+/)?(\d{4}|19XX|XXXX)-(\d{2}|XX|Spring|Summer|Fall|Autumn|Winter)-(\d+)-?(.*?)\.pdf$",
                     re.I)


def _words(token: str) -> str:
    """'TomsRiver' -> 'Toms River'; '30MilesNWLakeMeade' -> '30 Miles NW Lake Meade'."""
    t = re.sub(r"(?<=[a-z])(?=[A-Z])|(?<=[A-Za-z])(?=\d)|(?<=\d)(?=[A-Za-z])|(?<=[A-Z])(?=[A-Z][a-z])", " ", token)
    return " ".join(t.split())


def parse_name(path: str) -> dict | None:
    """One case from a zip member name. None for anything that isn't a case PDF."""
    m = NAME_RE.match(path.strip())
    if not m:
        return None
    year, month, number, rest = m.groups()
    rest = re.sub(r"(-\d+)+-?$", "", rest)                        # trailing page/serial numbers: "-2853-", "-21-"
    parts = [p for p in rest.split("-") if p and not re.fullmatch(r"\[?ILLEGIBLE\]?|\[?BLANK\]?", p, re.I)]
    state = country = None
    # state at the end, possibly split by hyphens ("N-M", "N-J", "N-Y")
    for k in (3, 2, 1):
        if len(parts) >= k:
            key = re.sub(r"(area|vicinity|state)$", "", "".join(parts[-k:]).lower().replace(".", ""))
            if key in US_STATES:
                state, parts = US_STATES[key], parts[:-k]
                break
    region = state
    if state:
        country = "United States" if state != "Puerto Rico" else "Puerto Rico"
    elif parts and re.search(r"\d", parts[-1]):
        pass                                                     # coordinates ("40 W"): leave the whole as the place
    elif parts and len(parts[-1]) > 2:
        key = parts[-1].lower().replace(" ", "")
        if key in PLACES:
            country, region = PLACES[key]
        else:
            w = _words(parts[-1])
            country = w.title() if w.isupper() and len(w) > 3 else w      # "JAPAN" -> "Japan"; checked by geocoding
        parts = parts[:-1]
    place = " ".join(_words(p) for p in parts).strip() or None
    y = int(year) if year.isdigit() else None
    mo = int(month) if month.isdigit() and 1 <= int(month) <= 12 else None
    date = f"{y}-{mo:02d}" if y and mo else (str(y) if y else None)
    season = month.lower() if month.lower() in SEASONS else None
    return {"number": number, "year": y, "month": mo, "date": date, "place": place, "state": region,
            "country": country, "path": path, "raw": rest, "season": season}


def parse_listing(page: str) -> list[str]:
    """Member paths from an archive.org zip listing page."""
    return [html.unescape(x) for x in re.findall(r'<a href="[^"]*">([^<]+\.pdf)</a>', page)]


class _RangeFile:
    """Just enough of a file for zipfile to read a remote zip's table of contents (its central directory) with
    ranged GETs, cached in 1 MB blocks: two or three requests, nothing else of the zip is downloaded."""

    def __init__(self, url: str, client, block: int = 1 << 20) -> None:
        r = client.head(url, follow_redirects=True)
        r.raise_for_status()
        self.url, self.c, self.size = str(r.url), client, int(r.headers["content-length"])
        self.pos, self.block, self.cache, self.requests = 0, block, {}, 1

    def seek(self, off: int, whence: int = 0) -> int:
        self.pos = off if whence == 0 else (self.pos + off if whence == 1 else self.size + off)
        return self.pos

    def tell(self) -> int:
        return self.pos

    def _blk(self, i: int) -> bytes:
        if i not in self.cache:
            a = i * self.block
            r = self.c.get(self.url, headers={"Range": f"bytes={a}-{min(self.size, a + self.block) - 1}"})
            self.requests += 1
            if r.status_code != 206:
                raise IOError(f"ranged request refused (HTTP {r.status_code})")
            self.cache[i] = r.content
        return self.cache[i]

    def read(self, n: int = -1) -> bytes:
        if n is None or n < 0:
            n = self.size - self.pos
        out = b""
        while n > 0 and self.pos < self.size:
            i, off = divmod(self.pos, self.block)
            chunk = self._blk(i)[off:off + n]
            if not chunk:
                break
            out += chunk
            self.pos += len(chunk)
            n -= len(chunk)
        return out


def _zip_names(url: str, timeout: float) -> list[str]:
    import zipfile
    import httpx
    with httpx.Client(timeout=timeout, headers={"User-Agent": "dixie-research/1.0 (catalog import)"}) as c:
        return [n for n in zipfile.ZipFile(_RangeFile(url, c)).namelist() if n.lower().endswith(".pdf")]


async def fetch_listing(zip_name: str, timeout: float = 600) -> list[str]:
    """One zip's member names, read from its table of contents on the Internet Archive."""
    import asyncio
    return await asyncio.to_thread(_zip_names, f"https://archive.org/download/{BLUEBOOK_ITEM}/{zip_name}.zip", timeout)


def bluebook_cases(listings: dict[str, list[str]]) -> tuple[list[dict], list[str]]:
    """Cases from the zip listings, de-duplicated by case number. Returns (cases, names not understood)."""
    cases, bad, seen = [], [], set()
    for zip_name, names in listings.items():
        for n in names:
            c = parse_name(n)
            if c is None:
                bad.append(n)
                continue
            if c["number"] in seen:
                continue
            seen.add(c["number"])
            c["zip"] = zip_name
            c["url"] = BLUEBOOK_FILE.format(zip=zip_name, path=n.replace("/", "%2F"))
            cases.append(c)
    cases.sort(key=lambda c: (c["year"] or 9999, c["month"] or 13, int(c["number"])))
    return cases, bad


def _line(c: dict) -> str:
    where = ", ".join(x for x in (c["place"], c["state"] or (c["country"] if c["country"] != "United States" else None))
                      if x) or "place illegible"
    return f"{c['date'] or 'undated'} · {where} · case {c['number']} · {c['url']}"


def describe(cases: list[dict], bad: list[str], n: int = 8) -> str:
    from collections import Counter
    years = Counter(c["year"] for c in cases)
    lines = [f"{len(cases)} case(s); {len(bad)} file name(s) not understood; "
             f"{sum(1 for c in cases if not c['year'])} undated, {sum(1 for c in cases if not c['place'])} without a "
             f"place, {sum(1 for c in cases if c['country'] and c['country'] != 'United States')} outside the US",
             "by year: " + ", ".join(f"{y or '?'} {k}" for y, k in sorted(years.items(), key=lambda x: x[0] or 0))]
    lines += [f"  {_line(c)}" for c in cases[:n]]
    if bad:
        lines.append("not understood: " + "; ".join(bad[:5]))
    return "\n".join(lines)


async def import_bluebook(repo, cases: list[dict], collection: str = BLUEBOOK_COLLECTION, embed: bool = True,
                          progress=None) -> dict:
    """One document per year (a page per month) and one sightings row per case. Replaces an earlier import."""
    coll = await repo.ensure_collection(
        collection, "records", description="Project Blue Book (US Air Force, 1947–69): an index of the case files on "
        "the Internet Archive (item 'bluebook'), one row per case with month and place. The Air Force's verdict is "
        "not in this index.", source_url="https://archive.org/details/bluebook")
    by_year: dict = defaultdict(lambda: defaultdict(list))
    for c in cases:
        by_year[c["year"]][c["month"]].append(c)
    docs = rows = 0
    batch: list[tuple[int, int, str]] = []

    async def flush() -> None:
        if not batch or not embed:
            batch.clear()
            return
        from pgvector import Vector
        from . import llm
        from .config import settings
        vecs = await llm.embed(settings.dixie_embedding_model, [t for _, _, t in batch])
        async with repo.db.acquire() as c:
            await c.executemany("INSERT INTO chunks(document_id,idx,content,embedding,page_idx) VALUES($1,$2,$3,$4,$2)",
                                [(d, i, t, Vector(v)) for (d, i, t), v in zip(batch, vecs)])
        batch.clear()

    async with repo.db.acquire() as conn:
        old = await conn.fetchval("SELECT count(*) FROM documents WHERE source LIKE 'catalog://bluebook/%'")
        await conn.execute("DELETE FROM documents WHERE source LIKE 'catalog://bluebook/%'")   # rows, pages cascade
    for year in sorted(by_year, key=lambda y: y or 9999):
        months = by_year[year]
        label = str(year) if year else "undated"
        title = f"Project Blue Book case index, {label}"
        pages = []
        for mo in sorted(months, key=lambda m: m or 13):
            head = f"{title} — {f'{year}-{mo:02d}' if year and mo else 'month not given'}"
            pages.append((str(mo or "?"), head + "\n\n" + "\n".join(_line(c) for c in months[mo]), months[mo]))
        async with repo.db.acquire() as conn:
            async with conn.transaction():
                doc = await conn.fetchval(
                    "INSERT INTO documents(title,source,tags,created_by,kind,published,url,meta,collection_id) "
                    "VALUES($1,$2,$3,'catalog import','text',$4,$5,$6::jsonb,$7) RETURNING id",
                    title, f"catalog://bluebook/{label}", ["blue-book", "catalog"], str(year) if year else None,
                    "https://archive.org/details/bluebook",
                    json.dumps({"catalog": "bluebook", "cases": sum(len(p[2]) for p in pages),
                                "licence": "public domain (US Air Force records; Internet Archive public-domain mark)"}),
                    coll.id)
                await conn.executemany("INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,$2,$3,$4)",
                                       [(doc, i, lab, text) for i, (lab, text, _) in enumerate(pages)])
                await conn.executemany(
                    "INSERT INTO sightings(document_id,page_idx,case_ref,date,year,location,region,country,summary,"
                    "quote,quote_located,model,source_class) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,true,"
                    "'catalog: bluebook',$11)",
                    [(doc, i, f"BB {c['number']}", c["date"], c["year"], c["place"], c["state"], c["country"],
                      f"Project Blue Book case file {c['number']}: {c['place'] or 'place illegible'}"
                      f"{', ' + c['state'] if c['state'] else ''} ({c['date'] or 'undated'}). Verdict not in the index.",
                      _line(c), SOURCE_CLASS) for i, (_, _, cs) in enumerate(pages) for c in cs])
        docs += 1
        rows += sum(len(p[2]) for p in pages)
        batch.extend((doc, i, text[:4000]) for i, (_, text, _) in enumerate(pages))
        if len(batch) >= 32:
            await flush()
        if progress:
            await progress(f"  {label}: {sum(len(p[2]) for p in pages)} case(s)")
    await flush()
    return {"collection": coll.name, "documents": docs, "rows": rows, "replaced_documents": old}
