"""Import GEIPAN's public case file (CNES, France) as a collection plus sightings rows.

GEIPAN's case search (cnes-geipan.fr, "csv files" -> "All cases") offers the whole case base as one CSV; its
site refuses automated downloads, so the file is downloaded in a browser and imported from disk.

Each case becomes:
  - a document in the "GEIPAN" collection (the case summary as its text, the raw CSV row in meta);
  - one sightings row read straight from the CSV columns (no model): date, place, département, region,
    summary, and GEIPAN's own classification in source_class (A identified, B probably identified,
    C not identified for lack of data, D/D1/D2 not identified after investigation).
The outcome column follows GEIPAN's verdict: A and B -> resolved, C -> insufficient data, D -> unresolved.

The file's layout has changed over the years (with or without a header row, '|' or ';' separated, Latin-1 or
UTF-8), so columns are found by header name when there is one, else by the known 15-column order. Run
without --apply first: it shows how the first rows were read.
"""
from __future__ import annotations

import csv
import io
import json
import re
from pathlib import Path

NO_HEADER = ["id", "name", "date", "code", "region", "province", "area", "place", "summary", "observation",
             "type", "category", "class", "class_date", "extra"]
# header words -> our field (old open-data files use names like cas_AAAA, cas_zone_nom, cas_classification)
HEADER_MAP = [(r"^id(_cas)?$|^cas_id$|numetude|^id$|^id [ée]tude", "id"),
              (r"nom_dossier|^name$|^titre|^nom$", "name"),
              (r"aaaa|ann[ée]e|year", "year"), (r"^cas_mm$|mois|month", "month"), (r"^cas_jj$|jour|^day", "day"),
              (r"^(cas_)?date(_obs|_observation)?$|^date$|^date d.observation", "date"),
              (r"^code d[ée]partement|zone_code|^code$", "code"),
              (r"zone_nom|d[ée]partement|province", "province"),
              (r"r[ée]gion", "region"), (r"commune|lieu|place|ville", "place"),
              (r"resume_web|resume|summary|synthese|^d[ée]tails$", "summary"),
              (r"classification|^class(e)?$", "class"), (r"^identification$", "identification"),
              (r"^latitude$", "lat"), (r"^longitude$", "lon"),
              (r"date_maj|class_date|date_class", "class_date"), (r"temoignages_nb|nb_temoin", "witnesses_n")]
OUTCOME = {"A": "resolved", "B": "resolved", "C": "insufficient data", "D": "unresolved", "D1": "unresolved",
           "D2": "unresolved"}


def _decode(raw: bytes) -> str:
    for enc in ("utf-8-sig", "cp1252", "latin-1"):
        try:
            return raw.decode(enc)
        except UnicodeDecodeError:
            continue
    return raw.decode("latin-1", errors="replace")


def read_cases(path: Path) -> tuple[list[dict], dict]:
    """Parse the file into case dicts. Returns (cases, info about how it was read)."""
    text = _decode(path.read_bytes())
    sample = text[:20000]
    delim = max("|;,\t", key=lambda d: sample.count(d))
    rows = [r for r in csv.reader(io.StringIO(text), delimiter=delim) if any(x.strip() for x in r)]
    if not rows:
        return [], {"delimiter": delim, "header": False, "columns": []}
    first = [x.strip().lower() for x in rows[0]]
    header = sum(1 for x in first if re.search(r"cas|class|date|resume|region|id", x)) >= 3 and \
        not any(re.fullmatch(r"\d{4}-\d{2}-\d{2}.*", x) for x in first)
    if header:
        cols = []
        for h in first:
            cols.append(next((f for pat, f in HEADER_MAP if re.search(pat, h)), h))
        body = rows[1:]
    else:
        cols, body = NO_HEADER, rows
    cases = []
    for r in body:
        c = {cols[i] if i < len(cols) else f"col{i}": v.strip() for i, v in enumerate(r)}
        cases.append(c)
    return cases, {"delimiter": delim, "header": header, "columns": cols}


def _date(c: dict) -> str | None:
    raw = (c.get("date") or "").strip()           # the export's own observation date beats a bare year
    full = re.match(r"(\d{4})-(\d{2})-(\d{2})", raw)
    if full and full.group(2) != "00":
        return full.group(0) if full.group(3) != "00" else full.group(0)[:7]
    dmy = re.match(r"(\d{1,2})[/.](\d{1,2})[/.](\d{4})$", raw)
    if dmy and int(dmy.group(2)):
        return f"{dmy.group(3)}-{int(dmy.group(2)):02d}" + (f"-{int(dmy.group(1)):02d}" if int(dmy.group(1)) else "")
    y, m, d = c.get("year"), c.get("month"), c.get("day")
    if y and re.fullmatch(r"\d{4}", y):
        if m and m.isdigit() and int(m) and d and d.isdigit() and int(d):
            return f"{y}-{int(m):02d}-{int(d):02d}"
        return f"{y}-{int(m):02d}" if m and m.isdigit() and int(m) else y
    s = c.get("date") or ""
    if (mm := re.match(r"(\d{4})-(\d{2})-(\d{2})", s)):
        return mm.group(0)
    if (mm := re.match(r"(\d{1,2})[/.](\d{1,2})[/.](\d{4})", s)):
        return f"{mm.group(3)}-{int(mm.group(2)):02d}-{int(mm.group(1)):02d}"
    if (mm := re.match(r"(\d{4})[/.-](\d{1,2})$", s)):
        return f"{mm.group(1)}-{int(mm.group(2)):02d}"
    if (mm := re.match(r"^(\d{4})$", s)):
        return mm.group(1)
    return None


def _class(c: dict) -> str | None:
    v = (c.get("class") or "").strip().upper()
    m = re.match(r"^(D[12]|[ABCD])\b", v)
    return m.group(1) if m else None


def to_sighting(c: dict) -> dict:
    from .sightings import _year
    summary = re.sub(r"\s+", " ", c.get("summary") or c.get("observation") or "").strip()
    cls = _class(c)
    date = _date(c)
    name = c.get("name") or ""
    place = c.get("place") or (re.sub(r"\s*\(\d+\)\s*", " ", name).split(" ")[0] if name and not c.get("place")
                               else "")
    def num(v):
        try:
            x = float(str(v).replace(",", "."))
            return x if x else None
        except (TypeError, ValueError):
            return None
    lat, lon = num(c.get("lat")), num(c.get("lon"))
    abroad = name.startswith("[AERO]") or bool(re.search(r"[A-Z]{2}\.\d", c.get("code") or ""))
    if place.startswith("["):                     # "[AERO] de X vers Y": an in-flight report, no single place
        place = ""
    ident = re.sub(r"\s+", " ", c.get("identification") or "").strip()
    return {"case_ref": f"GEIPAN {c.get('id') or name}".strip(), "date": date, "year": _year(date),
            "lat": lat if lat is not None and -90 <= lat <= 90 else None,
            "lon": lon if lon is not None and -180 <= lon <= 180 else None,
            "explanation": ident[:200] or None,
            "location": place or None, "region": c.get("province") or c.get("region") or None,
            "country": None if abroad else "France",
            "summary": summary[:600], "quote": summary[:400], "outcome": OUTCOME.get(cls or "", None),
            "source_class": cls, "witnesses": (f"{c['witnesses_n']} witness(es)" if c.get("witnesses_n") else None)}


def preview(path: Path, n: int = 5) -> str:
    cases, info = read_cases(path)
    lines = [f"{len(cases)} case(s); delimiter {info['delimiter']!r}; "
             f"{'header row' if info['header'] else 'no header (15-column order)'}",
             "columns: " + ", ".join(info["columns"][:20])]
    from collections import Counter
    classes = Counter(_class(c) or "?" for c in cases)
    lines.append("classes: " + ", ".join(f"{k} {v}" for k, v in sorted(classes.items())))
    for c in cases[:n]:
        s = to_sighting(c)
        lines.append(f"- {s['case_ref']} · {s['date']} · {s['location']} / {s['region']} · class {s['source_class']} "
                     f"→ {s['outcome']} · {s['summary'][:90]}")
    return "\n".join(lines)


async def import_geipan(repo, path: Path, collection: str = "GEIPAN", progress=None) -> dict:
    """Create (or refresh) one document and one sighting per case. Cases already imported are updated."""
    from . import llm
    from .config import settings
    from pgvector import Vector
    cases, info = read_cases(path)
    coll = await repo.ensure_collection(
        collection, "records", description="GEIPAN (CNES) public case base: one document and one sighting per "
        "case, with GEIPAN's A/B/C/D classification.", source_url="https://www.cnes-geipan.fr/")
    made = updated = 0
    batch: list[tuple[int, str]] = []

    async def flush() -> None:
        if not batch:
            return
        vecs = await llm.embed(settings.dixie_embedding_model, [t for _, t in batch])
        async with repo.db.acquire() as c:
            await c.executemany("INSERT INTO chunks(document_id,idx,content,embedding,page_idx) VALUES($1,0,$2,$3,0)",
                                [(d, t, Vector(v)) for (d, t), v in zip(batch, vecs)])
        batch.clear()

    for i, c in enumerate(cases):
        s = to_sighting(c)
        ref = c.get("id") or c.get("name")
        if not ref:
            continue
        source = f"geipan://{ref}"
        title = f"GEIPAN {c.get('name') or ref}" + (f" (class {s['source_class']})" if s["source_class"] else "")
        text = "\n".join(x for x in [title, f"Date: {s['date'] or 'unknown'}",
                                     f"Place: {', '.join(x for x in (s['location'], s['region']) if x) or 'unknown'}",
                                     f"GEIPAN classification: {s['source_class'] or 'not given'}", "",
                                     c.get("summary") or c.get("observation") or ""] if x is not None)
        async with repo.db.acquire() as conn:
            async with conn.transaction():
                old = await conn.fetchval("SELECT id FROM documents WHERE source=$1", source)
                if old:
                    await conn.execute("DELETE FROM documents WHERE id=$1", old)   # pages, chunks, sightings cascade
                    updated += 1
                else:
                    made += 1
                doc = await conn.fetchval(
                    "INSERT INTO documents(title,source,tags,created_by,kind,published,url,meta,collection_id) "
                    "VALUES($1,$2,$3,'geipan import','text',$4,$5,$6::jsonb,$7) RETURNING id",
                    title, source, ["geipan", f"geipan-{(s['source_class'] or 'x').lower()}"], s["date"],
                    "https://www.cnes-geipan.fr/", json.dumps({"geipan": c, "imported_from": path.name}), coll.id)
                await conn.execute("INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,0,'1',$2)", doc, text)
                await conn.execute(
                    "INSERT INTO sightings(document_id,page_idx,case_ref,date,year,location,region,country,witnesses,"
                    "outcome,summary,quote,quote_located,model,source_class,explanation,lat,lon,geo_label,"
                    "geo_precision,geo_source) VALUES($1,0,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,'geipan csv',$13,$14,"
                    "$15,$16,$17,$18,$19)", doc, s["case_ref"], s["date"], s["year"], s["location"], s["region"],
                    s["country"], s["witnesses"], s["outcome"], s["summary"] or title, s["quote"],
                    bool(s["quote"]), s["source_class"], s["explanation"], s["lat"], s["lon"],
                    s["location"] if s["lat"] is not None else None, "place" if s["lat"] is not None else None,
                    "geipan" if s["lat"] is not None else None)
        batch.append((doc, text[:4000]))
        if len(batch) >= 32:
            await flush()
        if progress and (i % 200 == 0 or i == len(cases) - 1):
            await progress(f"[{i + 1}/{len(cases)}] GEIPAN cases: {made} new, {updated} updated")
    await flush()
    return {"cases": len(cases), "new": made, "updated": updated, "collection": coll.name, "read": info}
