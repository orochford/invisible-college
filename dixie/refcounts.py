"""Reference counts: yearly (or point-in-time) report totals from official and survey sources.

These are counts, not report rows, used as reference points beside the library's own reports (e.g. on the
Trends timeline). The figures live in dixie/data/reference_counts.json so every one is reviewable in git, with
the URL it was read from and a note on its period; `dixie refcounts` loads them into the reference_counts table
(replacing what was there). Sources that couldn't be read are listed under "not_included" with the reason.
"""
from __future__ import annotations

import json
from datetime import date
from pathlib import Path

DATA = Path(__file__).resolve().parent.parent / "internal" / "clijobs" / "data" / "reference_counts.json"
REQUIRED = ("source", "year", "count", "kind")


def read(path: Path = DATA) -> dict:
    data = json.loads(path.read_text(encoding="utf-8"))
    for i, c in enumerate(data.get("counts", [])):
        missing = [k for k in REQUIRED if c.get(k) in (None, "")]
        if missing:
            raise ValueError(f"reference count #{i} lacks {', '.join(missing)}")
        if not c.get("url"):
            raise ValueError(f"reference count #{i} ({c['source']} {c['year']}) has no citation url")
        if int(c["count"]) < 0:
            raise ValueError(f"reference count #{i} is negative")
    return data


async def load(repo, path: Path = DATA) -> int:
    data = read(path)
    rows = [(c["source"], int(c["year"]), int(c["count"]), c.get("scope") or "", c["kind"], c["url"],
             c.get("note") or "", date.fromisoformat(c["retrieved_at"]) if c.get("retrieved_at") else None)
            for c in data["counts"]]
    async with repo.db.acquire() as conn:
        async with conn.transaction():
            await conn.execute("DELETE FROM reference_counts")
            await conn.executemany(
                "INSERT INTO reference_counts(source,year,count,scope,kind,url,note,retrieved_at) "
                "VALUES($1,$2,$3,$4,$5,$6,$7,$8)", rows)
    return len(rows)


async def listing(repo) -> list[dict]:
    async with repo.db.acquire() as conn:
        return [dict(r) for r in await conn.fetch(
            "SELECT * FROM reference_counts ORDER BY source, year, kind")]


def describe(rows: list[dict], not_included: list[dict] | None = None) -> str:
    from collections import defaultdict
    by = defaultdict(list)
    for r in rows:
        by[(r["source"], r["kind"], r["scope"])].append(r)
    lines = []
    for (src, kind, scope), rs in by.items():
        yrs = sorted(r["year"] for r in rs)
        lines.append(f"{src} · {kind}{' · ' + scope if scope else ''}: {len(rs)} figure(s), {yrs[0]}–{yrs[-1]}, "
                     f"total {sum(r['count'] for r in rs):,}")
        if len(rs) <= 3:
            lines += [f"    {r['year']}: {r['count']:,} — {r['note'][:160]}" for r in rs]
    for n in not_included or []:
        lines.append(f"not included: {n['source']} ({n['why']})")
    return "\n".join(lines)
