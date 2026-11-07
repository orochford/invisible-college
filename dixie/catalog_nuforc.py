"""NUFORC reports: the National UFO Reporting Center's public reports, as cleaned for TidyTuesday 2023.

Source: the TidyTuesday dataset of 2023-06-20 ("UFO Sightings Redux"), github.com/rfordatascience/tidytuesday,
data/2023/2023-06-20: ufo_sightings.csv, places.csv. NUFORC's reports were cleaned by Jon Harmon
(github.com/jonthegeek/apis) and the places geocoded from geonames.org. The TidyTuesday repository is CC0 1.0.
The reports themselves come from NUFORC (nuforc.org), whose own terms couldn't be read (the site answers
automated clients with a Cloudflare challenge); they are used here for personal research with credit to NUFORC,
and NUFORC's site was not accessed.

These are self-reported civilian reports that NUFORC posts without adjudicating them, so `outcome` stays empty.
They are kept as their own collection and should not be pooled with official sources.

Each import becomes:
  - a collection "NUFORC reports (TidyTuesday 2023)";
  - one document per year with one page per month listing that month's reports (searchable; each row's quote
    points at its line);
  - one sightings row per report: date, year, time (HH:MM as reported; 00:00 is treated as "not given", since
    the cleaned data uses it for reports without a time), city, state, country, latitude/longitude from
    places.csv (geo_source "geonames (TidyTuesday places.csv)", precision "place"), shape, duration, summary,
    source_class "NUFORC report (self-reported)", model "catalog: nuforc".
Re-running replaces the earlier import (idempotent).
"""
from __future__ import annotations

import csv
import json
from collections import defaultdict
from pathlib import Path

BASE = "https://raw.githubusercontent.com/rfordatascience/tidytuesday/main/data/2023/2023-06-20/"
FILES = ("ufo_sightings.csv", "places.csv")
COLLECTION = "NUFORC reports (TidyTuesday 2023)"
SOURCE_CLASS = "NUFORC report (self-reported)"
GEO_SOURCE = "geonames (TidyTuesday places.csv)"
LICENCE = ("TidyTuesday repository: CC0 1.0. Reports: National UFO Reporting Center (nuforc.org), cleaned by "
           "Jon Harmon; NUFORC's own terms could not be read (Cloudflare challenge). Personal research use, credited.")
COUNTRY_NAMES = {"USA": "United States"}


async def download(folder: Path, timeout: float = 300) -> list[Path]:
    """Fetch the two CSVs from GitHub (not from nuforc.org)."""
    import httpx
    from .fetcher import UA
    folder.mkdir(parents=True, exist_ok=True)
    out = []
    async with httpx.AsyncClient(timeout=timeout, headers={"User-Agent": UA}, follow_redirects=True) as c:
        for name in FILES:
            r = await c.get(BASE + name)
            r.raise_for_status()
            (folder / name).write_bytes(r.content)
            out.append(folder / name)
    return out


def _clean(v: str | None) -> str | None:
    v = (v or "").strip()
    return None if v in ("", "NA") else v


def read_reports(folder: Path) -> list[dict]:
    """Rows of ufo_sightings.csv joined to places.csv, in import shape."""
    places = {}
    with open(folder / "places.csv", newline="", encoding="utf-8") as f:
        for p in csv.DictReader(f):
            try:
                ll = (float(p["latitude"]), float(p["longitude"]))
            except (TypeError, ValueError):
                ll = None
            places[(p["city"], p["state"], p["country_code"])] = (ll, _clean(p["country"]))
    out = []
    with open(folder / "ufo_sightings.csv", newline="", encoding="utf-8") as f:
        for r in csv.DictReader(f):
            when = _clean(r["reported_date_time"]) or ""
            date = when[:10] if len(when) >= 10 else None
            year = int(when[:4]) if when[:4].isdigit() else None
            month = int(when[5:7]) if len(when) >= 7 and when[5:7].isdigit() else None
            hhmm = when[11:16] if len(when) >= 16 else None
            city, state, cc = _clean(r["city"]), _clean(r["state"]), _clean(r["country_code"])
            ll, cname = places.get((r["city"], r["state"], r["country_code"]), (None, None))
            out.append({
                "date": date, "year": year, "month": month,
                "time": hhmm if hhmm and hhmm != "00:00" else None,
                "city": city, "state": state, "country": COUNTRY_NAMES.get(cname or "", cname) or cc,
                "lat": ll[0] if ll else None, "lon": ll[1] if ll else None,
                "shape": (_clean(r["shape"]) or "").lower() or None,
                "duration": _clean(r["reported_duration"]),
                "summary": _clean(r["summary"]) or "",
                "posted": _clean(r["posted_date"]),
                "day_part": _clean(r["day_part"]),
            })
    return out


def _line(c: dict) -> str:
    where = ", ".join(x for x in (c["city"], c["state"], c["country"]) if x) or "place not given"
    bits = [c["date"] or "undated", c["time"] or "", where, c["shape"] or "", c["duration"] or ""]
    return " · ".join(b for b in bits if b) + f" — {c['summary'][:400]}"


def describe(rows: list[dict], n: int = 6) -> str:
    from collections import Counter
    years = Counter(r["year"] for r in rows)
    dec = Counter((r["year"] // 10 * 10) if r["year"] else None for r in rows)
    lines = [f"{len(rows)} report(s); {sum(1 for r in rows if r['lat'] is None)} without coordinates; "
             f"{sum(1 for r in rows if not r['time'])} without a clock time; "
             f"{sum(1 for r in rows if r['country'] != 'United States')} outside the US",
             "by decade: " + ", ".join(f"{d or '?'}s {k}" for d, k in sorted(dec.items(), key=lambda x: x[0] or 0)),
             f"years {min(y for y in years if y)}–{max(y for y in years if y)}"]
    lines += [f"  {_line(r)[:160]}" for r in rows[:n]]
    return "\n".join(lines)


async def import_nuforc(repo, rows: list[dict], embed: bool = True, progress=None) -> dict:
    """One document per year (a page per month) and one sightings row per report. Replaces an earlier import."""
    coll = await repo.ensure_collection(
        COLLECTION, "records", description="NUFORC (National UFO Reporting Center) public reports, 1925–2023, as "
        "cleaned for TidyTuesday 2023-06-20. Self-reported and not adjudicated: no outcome. Mostly United States.",
        source_url="https://github.com/rfordatascience/tidytuesday/tree/main/data/2023/2023-06-20")
    by_year: dict = defaultdict(lambda: defaultdict(list))
    for r in rows:
        by_year[r["year"]][r["month"]].append(r)
    docs = n = 0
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
        old = await conn.fetchval("SELECT count(*) FROM documents WHERE source LIKE 'catalog://nuforc/%'")
        await conn.execute("DELETE FROM documents WHERE source LIKE 'catalog://nuforc/%'")   # rows, pages cascade
    for year in sorted(by_year, key=lambda y: y or 9999):
        months = by_year[year]
        label = str(year) if year else "undated"
        title = f"NUFORC reports, {label}"
        pages = []
        for mo in sorted(months, key=lambda m: m or 13):
            head = f"{title} — {f'{year}-{mo:02d}' if year and mo else 'month not given'}"
            pages.append((str(mo or "?"), head + "\n\n" + "\n".join(_line(c) for c in months[mo]), months[mo]))
        async with repo.db.acquire() as conn:
            async with conn.transaction():
                doc = await conn.fetchval(
                    "INSERT INTO documents(title,source,tags,created_by,kind,published,url,meta,collection_id) "
                    "VALUES($1,$2,$3,'catalog import','text',$4,$5,$6::jsonb,$7) RETURNING id",
                    title, f"catalog://nuforc/{label}", ["nuforc", "catalog"], str(year) if year else None,
                    "https://github.com/rfordatascience/tidytuesday/tree/main/data/2023/2023-06-20",
                    json.dumps({"catalog": "nuforc", "reports": sum(len(p[2]) for p in pages), "licence": LICENCE}),
                    coll.id)
                await conn.executemany("INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,$2,$3,$4)",
                                       [(doc, i, lab, text) for i, (lab, text, _) in enumerate(pages)])
                await conn.executemany(
                    "INSERT INTO sightings(document_id,page_idx,case_ref,date,year,time_of_day,location,region,country,"
                    "lat,lon,geo_label,geo_precision,geo_source,duration,shape,summary,quote,quote_located,model,"
                    "source_class) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,true,"
                    "'catalog: nuforc',$19)",
                    [(doc, i, f"NUFORC {c['date'] or 'undated'} {c['city'] or ''}".strip(), c["date"], c["year"],
                      c["time"], c["city"], c["state"], c["country"], c["lat"], c["lon"],
                      ", ".join(x for x in (c["city"], c["state"], c["country"]) if x) if c["lat"] is not None else None,
                      "place" if c["lat"] is not None else "none", GEO_SOURCE if c["lat"] is not None else None,
                      c["duration"], c["shape"], c["summary"][:2000], _line(c)[:1000], SOURCE_CLASS)
                     for i, (_, _, cs) in enumerate(pages) for c in cs])
        docs += 1
        n += sum(len(p[2]) for p in pages)
        batch.extend((doc, i, text[:4000]) for i, (_, text, _) in enumerate(pages))
        if len(batch) >= 32:
            await flush()
        if progress and (docs % 10 == 0 or year and year >= 2015):
            await progress(f"  {label}: {sum(len(p[2]) for p in pages)} report(s)")
    await flush()
    return {"collection": coll.name, "documents": docs, "rows": n, "replaced_documents": old}


async def embed_missing(repo, batch: int = 64, progress=None) -> dict:
    """Index the NUFORC month pages for search: every page split into normal chunks and embedded. Resumable:
    a page that already has chunks is skipped, so the run can be stopped and started again."""
    from pgvector import Vector
    from . import llm
    from .config import settings
    from .rag import chunk_text
    async with repo.db.acquire() as c:
        pages = await c.fetch(
            "SELECT p.document_id, p.idx, p.text FROM doc_pages p JOIN documents d ON d.id=p.document_id "
            "WHERE d.source LIKE 'catalog://nuforc/%' AND NOT EXISTS (SELECT 1 FROM chunks k WHERE "
            "k.document_id=p.document_id AND k.page_idx=p.idx) ORDER BY p.document_id, p.idx")
        start = {r["document_id"]: r["n"] for r in await c.fetch(
            "SELECT document_id, coalesce(max(idx), -1) + 1 AS n FROM chunks k JOIN documents d ON d.id=k.document_id "
            "WHERE d.source LIKE 'catalog://nuforc/%' GROUP BY document_id")}
    done_pages = n_chunks = 0
    for p in pages:
        parts = chunk_text(p["text"])
        for i in range(0, len(parts), batch):
            part = parts[i:i + batch]
            vecs = await llm._retry(lambda: llm.embed(settings.dixie_embedding_model, part), attempts=4, base=10)
            k0 = start.get(p["document_id"], 0)
            async with repo.db.acquire() as c:
                await c.executemany(
                    "INSERT INTO chunks(document_id,idx,content,embedding,page_idx) VALUES($1,$2,$3,$4,$5)",
                    [(p["document_id"], k0 + j, t, Vector(v), p["idx"]) for j, (t, v) in enumerate(zip(part, vecs))])
            start[p["document_id"]] = k0 + len(part)
            n_chunks += len(part)
        done_pages += 1
        if progress and (done_pages % 10 == 0 or done_pages == len(pages)):
            await progress(f"  {done_pages}/{len(pages)} pages indexed · {n_chunks} chunks")
    return {"pages": done_pages, "chunks": n_chunks}
