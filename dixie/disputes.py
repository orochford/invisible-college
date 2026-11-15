"""Open disputes: claims that some sources assert and others contradict, side by side.

A dispute is one of:
  - contested: a claim (a claim thread, or a single claim entity outside any thread) that has both asserting and
    contradicting sources (graph relations reported/supports/claimed/... vs contradicts/denied/refuted/disputes,
    from a person, organisation, programme or document);
  - rival: two claims of which one contradicts the other in the graph (claim -contradicts-> claim), each with the
    sources that state it;
  - verdicts: an incident (events table) whose reports carry different official outcomes in different collections
    (e.g. a Blue Book verdict "explained" against a document calling it unexplained).

For each position: the sources and actors with their quotes and pages, the first and latest year, and how many of
its sources are independent (claims.py's citation logic: a source counts unless it cites another source of the same
position). A neutral summary of each position is written by the small model from the numbered quotes only and every
sentence is checked against them (dossier.check_sentence); sentences that fail are dropped and kept aside.

Tables (rebuilt by build(); the graph is never changed): disputes, dispute_positions, dispute_assertions.
"""
from __future__ import annotations

import asyncio
import json
import re
from collections import Counter, defaultdict
from datetime import date

from . import claims as cl

MODEL = "small"
LIVE_SINCE = date.today().year - 10          # a position asserted this recently counts as still live
MAX_RIVALS = 3                               # rival claims shown beside a contested one
MAX_QUOTES = 8                               # quotes per position given to the model

OUTCOME_GROUP = {"resolved": "explained", "hoax": "explained", "insufficient data": "insufficient data",
                 "insufficient_data": "insufficient data", "unresolved": "unexplained"}

SUMMARY_PROMPT = """Below are the positions in a dispute found in UAP/UFO records and books, each with numbered \
quotes from the sources that take it. For each position, write a neutral one- to three-sentence summary of what \
its sources say, using ONLY the quotes. Cite the quotes you use with their numbers in square brackets, e.g. [3] or \
[2, 5]. Do not judge which side is right, do not add facts, names, dates or numbers that are not in the quotes. \
Also give the dispute a short neutral title (what the disagreement is about, not who is right).

{positions}

Reply with JSON only:
{{"title": "...", "positions": [{{"n": 1, "summary": ["sentence [1]", "sentence [2, 3]"]}}, ...]}}"""


# ------------------------------------------------------------------ tables
async def ensure_tables(repo) -> None:
    async with repo.db.acquire() as c:
        await c.execute("""
            CREATE TABLE IF NOT EXISTS disputes (
                id SERIAL PRIMARY KEY,
                kind TEXT NOT NULL,
                title TEXT NOT NULL,
                unit_key TEXT NOT NULL UNIQUE,
                thread_id INTEGER,
                event_id INTEGER,
                community_cid INTEGER,
                community TEXT,
                n_positions INTEGER NOT NULL DEFAULT 0,
                n_sources INTEGER NOT NULL DEFAULT 0,
                first_year INTEGER,
                last_year INTEGER,
                live BOOLEAN NOT NULL DEFAULT false,
                activity REAL NOT NULL DEFAULT 0,
                summarised BOOLEAN NOT NULL DEFAULT false,
                created_at TIMESTAMPTZ NOT NULL DEFAULT now());
            CREATE TABLE IF NOT EXISTS dispute_positions (
                id SERIAL PRIMARY KEY,
                dispute_id INTEGER NOT NULL REFERENCES disputes(id) ON DELETE CASCADE,
                idx INTEGER NOT NULL,
                stance TEXT NOT NULL,
                label TEXT NOT NULL,
                claim_ids INTEGER[] NOT NULL DEFAULT '{}',
                thread_id INTEGER,
                n_sources INTEGER NOT NULL DEFAULT 0,
                independent INTEGER,
                first_year INTEGER,
                last_year INTEGER,
                summary JSONB NOT NULL DEFAULT '[]'::jsonb,
                dropped JSONB NOT NULL DEFAULT '[]'::jsonb);
            CREATE TABLE IF NOT EXISTS dispute_assertions (
                id SERIAL PRIMARY KEY,
                dispute_id INTEGER NOT NULL REFERENCES disputes(id) ON DELETE CASCADE,
                position_id INTEGER NOT NULL REFERENCES dispute_positions(id) ON DELETE CASCADE,
                n INTEGER NOT NULL,
                stance TEXT NOT NULL,
                rel TEXT,
                actor_id INTEGER,
                actor TEXT,
                actor_type TEXT,
                document_id INTEGER,
                page_idx INTEGER,
                title TEXT,
                author TEXT,
                collection TEXT,
                quote TEXT NOT NULL DEFAULT '',
                year INTEGER,
                date_basis TEXT);
            CREATE INDEX IF NOT EXISTS dispute_positions_dispute ON dispute_positions(dispute_id);
            CREATE INDEX IF NOT EXISTS dispute_assertions_dispute ON dispute_assertions(dispute_id);""")


# ------------------------------------------------------------------ candidates
CONTESTED_SQL = """
SELECT r.dst_id AS claim,
       count(*) FILTER (WHERE r.rel = ANY($1::text[])) AS a,
       count(*) FILTER (WHERE r.rel = ANY($2::text[])) AS d
FROM relations r
JOIN entities c ON c.id = r.dst_id AND c.type = 'claim'
JOIN entities o ON o.id = r.src_id AND o.type = ANY($3::text[])
GROUP BY r.dst_id"""

RIVAL_SQL = """
SELECT r.id, r.src_id, r.dst_id FROM relations r
JOIN entities a ON a.id = r.src_id AND a.type = 'claim'
JOIN entities b ON b.id = r.dst_id AND b.type = 'claim'
WHERE r.rel = ANY($1::text[]) AND r.src_id <> r.dst_id"""


async def _units(c) -> tuple[dict[int, str], dict[str, list[int]], dict[str, int | None]]:
    """entity -> unit key; unit key -> member claim ids; unit key -> thread id."""
    of: dict[int, str] = {}
    members: dict[str, list[int]] = defaultdict(list)
    thread: dict[str, int | None] = {}
    if await c.fetchval("SELECT to_regclass('claim_thread_members') IS NOT NULL"):
        for r in await c.fetch("SELECT thread_id, entity_id FROM claim_thread_members"):
            k = f"t{r['thread_id']}"
            of[r["entity_id"]] = k
            members[k].append(r["entity_id"])
            thread[k] = r["thread_id"]
    return of, members, thread


def _unit(eid: int, of: dict, members: dict, thread: dict) -> str:
    k = of.get(eid)
    if k:
        return k
    k = f"c{eid}"
    members.setdefault(k, [eid])
    thread.setdefault(k, None)
    return k


async def unit_attestations(repo, members: list[int]) -> tuple[str, list[dict]]:
    """Every attestation of a claim unit, with its stance and a dated source (claims.py's rules)."""
    async with repo.db.acquire() as c:
        rows = [dict(r) for r in await c.fetch(cl.ATTEST_SQL, members)]
        names = [r["name"] for r in await c.fetch(
            "SELECT e.name FROM entities e WHERE e.id = ANY($1::int[]) ORDER BY (SELECT count(*) FROM relations r "
            "WHERE r.src_id=e.id OR r.dst_id=e.id) DESC", members)]
        rec = await cl.record_years(c, list({r["doc"] for r in rows}))
    out = []
    for r in rows:
        st = cl.stance(r["rel"], r["claim_is_dst"], r["other_type"])
        if st == "context" or (r["other_type"] == "claim" and r["rel"] in cl.DISPUTE):
            continue                    # claim against claim: a rival position, not this source stating the claim
        y = cl.year_of(r["published"])
        basis = "publication year" if y else None
        if r["doc"] in rec:
            basis = f"the record's own date (released {y or '?'})"
            y = rec[r["doc"]]
        elif y and r["collection"] and r["collection"] != "UFO books":
            basis = "publication or release year"
        if y is None and (qy := cl._quote_year(r["quote"])):
            y, basis = qy, "a year named in the quote"
        out.append({**r, "stance": "states" if st == "mentions" else st, "year": y, "date_basis": basis})
    return (names[0] if names else "claim"), out


def _sources(atts: list[dict]) -> list[dict]:
    """One source per document, in claims.py's shape (for citation_edges)."""
    src: dict[int, dict] = {}
    for a in atts:
        if a.get("doc") is None:
            continue
        s = src.setdefault(a["doc"], {"doc": a["doc"], "title": a["title"], "author": a["author"],
                                      "collection": a["collection"], "year": a["year"], "items": []})
        if s["year"] is None and a["year"] is not None:
            s["year"] = a["year"]
        s["items"].append({"page": a["page"]})
    return list(src.values())


async def independent(repo, atts: list[dict]) -> int:
    sources = _sources(atts)
    if len(sources) <= 1:
        return len(sources)
    out = {"sources": sources, "edges": await cl.citation_edges(repo, sources)}
    cl._analyse(out)
    return out["independent"]


def _dedupe(atts: list[dict]) -> list[dict]:
    seen, out = set(), []
    for a in sorted(atts, key=lambda a: (a["year"] is None, a["year"] or 0, a.get("doc") or 0)):
        k = (a.get("doc"), a.get("page"), (a.get("quote") or "")[:120], a.get("other_id"))
        if k in seen:
            continue
        seen.add(k)
        out.append(a)
    return out


def _split(atts: list[dict]) -> tuple[list[dict], list[dict], list[dict]]:
    """For / against / merely stating a claim. Only explicit assertions (reported, supports, claimed…) count for a
    side: a source that just mentions the claim may be quoting it to criticise it, so it's on neither side."""
    against = [a for a in atts if a["stance"] == "disputes"]
    pro = [a for a in atts if a["stance"] == "asserts"]
    taken = {a["doc"] for a in against + pro}
    states = [a for a in atts if a["stance"] == "states" and a["doc"] not in taken]
    return _dedupe(pro), _dedupe(against), _dedupe(states)


# ------------------------------------------------------------------ building
async def collect(repo, progress=None) -> list[dict]:
    """The disputes, with positions and attestations, before summaries."""
    async def say(m):
        if progress:
            await progress(m)

    async with repo.db.acquire() as c:
        of, members, thread = await _units(c)
        contested_claims = [r["claim"] for r in await c.fetch(
            CONTESTED_SQL, sorted(cl.ASSERT), sorted(cl.DISPUTE), sorted(cl.ACTOR_TYPES)) if r["d"] > 0]
        rivals = [dict(r) for r in await c.fetch(RIVAL_SQL, sorted(cl.DISPUTE))]
    units_contested = {_unit(e, of, members, thread) for e in contested_claims}
    rival_pairs: dict[tuple[str, str], list[int]] = defaultdict(list)
    for r in rivals:
        a, b = _unit(r["src_id"], of, members, thread), _unit(r["dst_id"], of, members, thread)
        if a != b:
            rival_pairs[tuple(sorted((a, b)))].append(r["id"])
    needed = units_contested | {u for p in rival_pairs for u in p}
    await say(f"{len(units_contested)} contested claim unit(s), {len(rival_pairs)} rival pair(s); "
              f"reading {len(needed)} unit(s)…")
    info: dict[str, dict] = {}
    sem = asyncio.Semaphore(6)

    async def load(k: str) -> None:
        async with sem:
            title, atts = await unit_attestations(repo, members[k])
        if thread.get(k):
            async with repo.db.acquire() as c:
                title = await c.fetchval("SELECT title FROM claim_threads WHERE id=$1", thread[k]) or title
        pro, against, states = _split(atts)
        info[k] = {"key": k, "title": title, "members": members[k], "thread_id": thread.get(k), "pro": pro,
                   "against": against, "stated": pro or states}     # a rival claim stands on whoever states it

    ks = sorted(needed)
    for i in range(0, len(ks), 200):
        await asyncio.gather(*(load(k) for k in ks[i:i + 200]))
        await say(f"  {min(i + 200, len(ks))}/{len(ks)} units read")

    rivals_of: dict[str, list[str]] = defaultdict(list)
    for a, b in rival_pairs:
        rivals_of[a].append(b)
        rivals_of[b].append(a)
    out: list[dict] = []
    covered: set[tuple[str, str]] = set()
    for k in sorted(units_contested):
        u = info[k]
        if not u["pro"] or not u["against"]:
            continue                            # a thread can lose a side once its wordings are pooled
        positions = [{"stance": "for", "label": u["title"], "unit": u, "atts": u["pro"]},
                     {"stance": "against", "label": f"Disputes: {u['title']}", "unit": u, "atts": u["against"]}]
        for r in sorted(rivals_of.get(k, []), key=lambda r: -len(info[r]["stated"]))[:MAX_RIVALS]:
            if info[r]["stated"]:
                positions.append({"stance": "rival", "label": info[r]["title"], "unit": info[r],
                                  "atts": info[r]["stated"]})
                covered.add(tuple(sorted((k, r))))
        out.append({"kind": "contested", "key": k, "title": u["title"], "thread_id": u["thread_id"],
                    "positions": positions})
    for (a, b), rel_ids in rival_pairs.items():
        if (a, b) in covered:
            continue
        if not info[a]["stated"] or not info[b]["stated"]:
            continue
        out.append({"kind": "rival", "key": f"{a}|{b}", "title": f"{info[a]['title']} — or — {info[b]['title']}",
                    "thread_id": None,
                    "positions": [{"stance": "rival", "label": info[a]["title"], "unit": info[a],
                                   "atts": info[a]["stated"]},
                                  {"stance": "rival", "label": info[b]["title"], "unit": info[b],
                                   "atts": info[b]["stated"]}]})
    out += await verdict_disputes(repo)
    await say(f"{len(out)} dispute(s) found")
    return out


VERDICT_SQL = """
SELECT es.event_id, e.date AS edate, e.place, s.id AS sid, s.outcome, s.explanation, s.source_class, s.quote,
       s.document_id AS doc, s.page_idx AS page, d.title, d.author, d.published, c.name AS collection, s.year
FROM event_sightings es JOIN events e ON e.id = es.event_id
JOIN sightings s ON s.id = es.sighting_id AND s.review IS DISTINCT FROM 'dropped'
JOIN documents d ON d.id = s.document_id LEFT JOIN collections c ON c.id = d.collection_id
WHERE es.event_id IN (
  SELECT es2.event_id FROM event_sightings es2 JOIN sightings s2 ON s2.id = es2.sighting_id
  JOIN documents d2 ON d2.id = s2.document_id
  WHERE s2.outcome IS NOT NULL AND s2.outcome <> '' AND s2.outcome <> 'under analysis'
  GROUP BY es2.event_id HAVING count(DISTINCT d2.collection_id) >= 2)
  AND s.outcome IS NOT NULL AND s.outcome <> '' AND s.outcome <> 'under analysis'"""


async def verdict_disputes(repo) -> list[dict]:
    """Incidents whose reports carry different official outcomes in different collections."""
    async with repo.db.acquire() as c:
        if not await c.fetchval("SELECT to_regclass('event_sightings') IS NOT NULL"):
            return []
        rows = [dict(r) for r in await c.fetch(VERDICT_SQL)]
    by_event: dict[int, list[dict]] = defaultdict(list)
    for r in rows:
        r["group"] = OUTCOME_GROUP.get((r["outcome"] or "").strip().lower())
        if r["group"]:
            by_event[r["event_id"]].append(r)
    out = []
    for eid, rs in by_event.items():
        groups: dict[str, list[dict]] = defaultdict(list)
        for r in rs:
            groups[r["group"]].append(r)
        colls = {g: {r["collection"] for r in v} for g, v in groups.items()}
        if len(groups) < 2 or len(set().union(*colls.values())) < 2:
            continue
        place = re.split(r"\s*[(;]", rs[0]["place"] or "?")[0].strip()
        place = place if len(place) <= 60 else place[:58].rsplit(" ", 1)[0] + "…"
        title = f"Verdicts disagree: {place}, {rs[0]['edate'] or '?'}"
        positions = []
        for g, v in sorted(groups.items(), key=lambda kv: -len(kv[1])):
            atts = [{"stance": "verdict", "rel": "outcome", "other_id": None,
                     "other": r["collection"], "other_type": "collection", "doc": r["doc"], "page": r["page"],
                     "title": r["title"], "author": r["author"], "collection": r["collection"],
                     "quote": r["quote"] or "",
                     "year": cl.year_of(r["published"]) or r["year"],
                     "date_basis": "publication year" if cl.year_of(r["published"]) else "year of the report",
                     "claim_id": None, "verdict": f"{r['outcome']}" + (f" ({r['explanation']})" if r["explanation"] else "")}
                    for r in v]
            label = f"{g}: " + ", ".join(sorted({a["verdict"] for a in atts})[:3])
            positions.append({"stance": "outcome", "label": label, "unit": None, "atts": _dedupe(atts)})
        out.append({"kind": "verdicts", "key": f"e{eid}", "title": title, "thread_id": None, "event_id": eid,
                    "positions": positions})
    return out


# ------------------------------------------------------------------ summaries
def _numbered(d: dict) -> tuple[str, dict[int, dict]]:
    """The prompt's positions block, and n -> quote record (in dossier.check_sentence's report shape)."""
    lines, by_n, n = [], {}, 0
    for i, p in enumerate(d["positions"], 1):
        lines.append(f"Position {i}: {p['label']}")
        for a in p["atts"][:MAX_QUOTES]:
            if not (a.get("quote") or "").strip():
                continue
            n += 1
            who = a.get("other") or a.get("author") or "the source"
            lines.append(f"  [{n}] {who}, \"{a['title'] or '?'}\" ({a['year'] or '?'}): "
                         f"\"{re.sub(r'\\s+', ' ', a['quote'])[:500]}\"")
            by_n[n] = {"n": n, "quote": a["quote"], "summary": a.get("verdict") or "", "document_id": a["doc"],
                       "page_idx": a["page"], "doc_title": a["title"], "doc_author": a["author"],
                       "collection": a["collection"], "quote_located": False, "position": i,
                       "date": None, "year": a["year"], "location": a.get("other") or ""}
        lines.append("")
    return "\n".join(lines), by_n


async def _pages(repo, by_n: dict[int, dict]) -> dict:
    keys = {(r["document_id"], r["page_idx"]) for r in by_n.values() if r["page_idx"] is not None}
    pages = {}
    async with repo.db.acquire() as c:
        for d, p in keys:
            pages[(d, p)] = await c.fetchval("SELECT text FROM doc_pages WHERE document_id=$1 AND idx=$2", d, p) or ""
    return pages


async def summarise(repo, d: dict, model: str = MODEL) -> None:
    """Fill d['title'] (neutral) and each position's summary / dropped sentences."""
    from . import llm
    from .dossier import check_sentence
    from .graph_tools import _json_object
    block, by_n = _numbered(d)
    if not by_n:
        return
    ref = await llm.resolve(repo, model)
    raw = await llm._retry(lambda: llm.complete(
        ref, [{"role": "user", "content": SUMMARY_PROMPT.format(positions=block)}], temperature=0,
        max_tokens=8000, usage_meta=("disputes", None, None)), attempts=3, base=10)
    ans = _json_object(raw) if (raw or "").strip() else {}
    pages = await _pages(repo, by_n)
    if isinstance(ans.get("title"), str) and 8 <= len(ans["title"].strip()) <= 160:
        d["neutral_title"] = ans["title"].strip()
    for p in ans.get("positions") or []:
        try:
            i = int(p.get("n")) - 1
        except (TypeError, ValueError):
            continue
        if not 0 <= i < len(d["positions"]):
            continue
        pos = d["positions"][i]
        own = {n: r for n, r in by_n.items() if r["position"] == i + 1}
        kept, dropped = [], []
        for s in p.get("summary") or []:
            s = str(s).strip()
            if not s:
                continue
            res = check_sentence(s, own, pages)       # only this position's own quotes can support its summary
            (dropped if res["verdict"] == "unsupported" else kept).append({"text": s, **res})
        pos["summary"], pos["dropped"] = kept, dropped


# ------------------------------------------------------------------ store
async def _community(c, actor_ids: list[int]) -> tuple[int | None, str | None]:
    if not actor_ids or not await c.fetchval("SELECT to_regclass('entity_community') IS NOT NULL"):
        return None, None
    run = await c.fetchval("SELECT max(id) FROM graph_community_runs")
    if not run:
        return None, None
    r = await c.fetchrow(
        "SELECT ec.cid, gc.name, count(*) n FROM entity_community ec JOIN graph_communities gc "
        "ON gc.run_id=ec.run_id AND gc.cid=ec.cid WHERE ec.run_id=$1 AND ec.entity_id = ANY($2::int[]) "
        "GROUP BY ec.cid, gc.name ORDER BY n DESC LIMIT 1", run, actor_ids)
    return (r["cid"], r["name"]) if r else (None, None)


async def store(repo, disputes: list[dict]) -> int:
    await ensure_tables(repo)
    n = 0
    async with repo.db.acquire() as c:
        async with c.transaction():
            await c.execute("DELETE FROM disputes")
            for d in disputes:
                actors = [a["other_id"] for p in d["positions"] for a in p["atts"]
                          if a.get("other_id") and a.get("other_type") in ("person", "org", "program")]
                cid, cname = await _community(c, actors)
                docs = {a["doc"] for p in d["positions"] for a in p["atts"] if a.get("doc")}
                years = [a["year"] for p in d["positions"] for a in p["atts"] if a.get("year")]
                live_sides = sum(1 for p in d["positions"] if p.get("last_year") and p["last_year"] >= LIVE_SINCE)
                last = max(years) if years else None
                activity = len(docs) * (1.0 + 0.5 * (len(d["positions"]) - 1)) + (2.0 if live_sides else 0.0)
                did = await c.fetchval(
                    "INSERT INTO disputes(kind,title,unit_key,thread_id,event_id,community_cid,community,n_positions,"
                    "n_sources,first_year,last_year,live,activity,summarised) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,"
                    "$11,$12,$13,$14) RETURNING id",
                    d["kind"], (d.get("neutral_title") or d["title"])[:300], d["key"], d.get("thread_id"),
                    d.get("event_id"), cid, cname, len(d["positions"]), len(docs), min(years) if years else None,
                    last, bool(live_sides), activity, any(p.get("summary") for p in d["positions"]))
                k = 0
                for i, p in enumerate(d["positions"]):
                    unit = p.get("unit") or {}
                    pid = await c.fetchval(
                        "INSERT INTO dispute_positions(dispute_id,idx,stance,label,claim_ids,thread_id,n_sources,"
                        "independent,first_year,last_year,summary,dropped) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,"
                        "$11::jsonb,$12::jsonb) RETURNING id",
                        did, i, p["stance"], p["label"][:300], unit.get("members") or [], unit.get("thread_id"),
                        len({a["doc"] for a in p["atts"] if a.get("doc")}), p.get("independent"),
                        p.get("first_year"), p.get("last_year"), json.dumps(p.get("summary") or []),
                        json.dumps(p.get("dropped") or []))
                    rows = []
                    for a in p["atts"]:
                        k += 1
                        rows.append((did, pid, k, a["stance"], a.get("rel"), a.get("other_id"), a.get("other"),
                                     a.get("other_type"), a.get("doc"), a.get("page"), a.get("title"),
                                     a.get("author"), a.get("collection"), (a.get("quote") or "")[:2000],
                                     a.get("year"), a.get("date_basis")))
                    await c.executemany(
                        "INSERT INTO dispute_assertions(dispute_id,position_id,n,stance,rel,actor_id,actor,actor_type,"
                        "document_id,page_idx,title,author,collection,quote,year,date_basis) VALUES($1,$2,$3,$4,$5,$6,"
                        "$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)", rows)
                n += 1
    return n


async def build(repo, model: str = MODEL, summaries: bool = True, min_sources: int = 2, concurrency: int = 4,
                progress=None) -> dict:
    """Find the disputes, measure each position, summarise (disputes with at least min_sources sources), store."""
    import time
    t0 = time.monotonic()

    async def say(m):
        if progress:
            await progress(m)

    found = await collect(repo, progress)
    sem = asyncio.Semaphore(concurrency)

    async def measure(d: dict) -> None:
        for p in d["positions"]:
            years = [a["year"] for a in p["atts"] if a.get("year")]
            p["first_year"], p["last_year"] = (min(years), max(years)) if years else (None, None)
            async with sem:
                p["independent"] = await independent(repo, p["atts"]) if d["kind"] != "verdicts" else \
                    len({a["collection"] for a in p["atts"]})
    await asyncio.gather(*(measure(d) for d in found))
    await say(f"positions measured ({time.monotonic() - t0:.0f} s)")
    failed = 0
    if summaries:
        todo = [d for d in found if d["kind"] != "verdicts"
                and len({a["doc"] for p in d["positions"] for a in p["atts"] if a.get("doc")}) >= min_sources]
        done = 0

        async def one(d: dict) -> None:
            nonlocal done, failed
            async with sem:
                try:
                    await summarise(repo, d, model)
                except Exception as exc:          # the dispute is kept; its positions just have no summary
                    d["summary_error"] = f"{type(exc).__name__}: {exc}"
                    failed += 1
            done += 1
            if done % 25 == 0:
                await say(f"  {done}/{len(todo)} disputes summarised")
        await asyncio.gather(*(one(d) for d in todo))
        await say(f"summaries written for {len(todo) - failed} of {len(todo)} dispute(s) with {min_sources}+ sources")
    n = await store(repo, found)
    kinds = Counter(d["kind"] for d in found)
    return {"disputes": n, "kinds": dict(kinds), "summary_failures": failed,
            "runtime_s": round(time.monotonic() - t0, 1)}


# ------------------------------------------------------------------ reading
async def list_disputes(repo, q: str | None = None, kind: str | None = None, community: int | None = None,
                        live: bool | None = None, order: str = "activity", limit: int = 50, offset: int = 0) -> list[dict]:
    await ensure_tables(repo)
    cond, args = [], []
    if q:
        args.append(f"%{q}%")
        cond.append(f"(d.title ILIKE ${len(args)} OR EXISTS (SELECT 1 FROM dispute_positions p WHERE "
                    f"p.dispute_id=d.id AND p.label ILIKE ${len(args)}))")
    if kind:
        args.append(kind)
        cond.append(f"d.kind = ${len(args)}")
    if community is not None:
        args.append(community)
        cond.append(f"d.community_cid = ${len(args)}")
    if live is not None:
        args.append(live)
        cond.append(f"d.live = ${len(args)}")
    by = {"activity": "d.activity DESC, d.n_sources DESC", "sources": "d.n_sources DESC, d.activity DESC",
          "recent": "d.last_year DESC NULLS LAST, d.activity DESC", "oldest": "d.first_year NULLS LAST"}.get(order)
    args += [limit, offset]
    async with repo.db.acquire() as c:
        rows = await c.fetch(
            f"SELECT d.* FROM disputes d {'WHERE ' + ' AND '.join(cond) if cond else ''} ORDER BY {by or 'd.activity DESC'} "
            f"LIMIT ${len(args) - 1} OFFSET ${len(args)}", *args)
        out = [dict(r) for r in rows]
        if out:
            pos = await c.fetch("SELECT dispute_id, idx, stance, label, n_sources, independent FROM dispute_positions "
                                "WHERE dispute_id = ANY($1::int[]) ORDER BY dispute_id, idx", [d["id"] for d in out])
            by_d = defaultdict(list)
            for p in pos:
                by_d[p["dispute_id"]].append(dict(p))
            for d in out:
                d["positions"] = by_d[d["id"]]
    return out


async def communities(repo) -> list[dict]:
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        return [dict(r) for r in await c.fetch(
            "SELECT community_cid AS cid, community AS name, count(*) n FROM disputes WHERE community_cid IS NOT NULL "
            "GROUP BY 1, 2 ORDER BY n DESC")]


async def get(repo, dispute_id: int) -> dict | None:
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        d = await c.fetchrow("SELECT * FROM disputes WHERE id=$1", dispute_id)
        if d is None:
            return None
        d = dict(d)
        d["positions"] = [dict(p) for p in await c.fetch(
            "SELECT * FROM dispute_positions WHERE dispute_id=$1 ORDER BY idx", dispute_id)]
        ass = await c.fetch("SELECT * FROM dispute_assertions WHERE dispute_id=$1 ORDER BY year NULLS LAST, n",
                            dispute_id)
    by_p = defaultdict(list)
    for a in ass:
        by_p[a["position_id"]].append(dict(a))
    for p in d["positions"]:
        p["summary"] = json.loads(p["summary"]) if isinstance(p["summary"], str) else p["summary"]
        p["dropped"] = json.loads(p["dropped"]) if isinstance(p["dropped"], str) else p["dropped"]
        p["assertions"] = by_p[p["id"]]
    return d


def describe(d: dict, quotes: int = 4) -> str:
    """Plain text for the CLI and the agent tool."""
    head = (f"Dispute {d['id']} ({d['kind']}): {d['title']}\n"
            f"{d['n_sources']} source(s) · {d['first_year'] or '?'}–{d['last_year'] or '?'} · "
            f"{'still live' if d['live'] else 'quiet since ' + str(d['last_year'] or '?')}"
            + (f" · topic: {d['community']}" if d.get("community") else ""))
    lines = [head]
    for i, p in enumerate(d["positions"], 1):
        lines.append(f"\nPosition {i} [{p['stance']}]: {p['label']}")
        ind = p['independent'] if p['independent'] is not None else '?'
        lines.append(f"  {p['n_sources']} source(s), {ind} {'collection(s)' if p['stance'] == 'outcome' else 'independent'}, "
                     f"{p['first_year'] or '?'}–{p['last_year'] or '?'}")
        for s in p.get("summary") or []:
            lines.append(f"  · {s['text']}" + (" (partly verified)" if s.get("verdict") == "partial" else ""))
        for a in (p.get("assertions") or [])[:quotes]:
            who = a["actor"] or a["author"] or "?"
            q = re.sub(r"\s+", " ", a["quote"] or "")[:180]
            lines.append(f"  - {a['year'] or '?'} {who} in \"{a['title'] or '?'}\" [doc {a['document_id']}, page "
                         f"{(a['page_idx'] or 0) + 1}]: \"{q}\"")
    return "\n".join(lines)


def describe_list(rows: list[dict]) -> str:
    if not rows:
        return "No disputes match. (Run `invisible-college disputes --rebuild` if none were built yet.)"
    out = []
    for d in rows:
        sides = " vs ".join(f"{p['n_sources']}" for p in d["positions"])
        out.append(f"[{d['id']}] {d['title'][:110]} — {d['kind']}, sources {sides}, "
                   f"{d['first_year'] or '?'}–{d['last_year'] or '?'}{', live' if d['live'] else ''}")
    return "\n".join(out)


# ------------------------------------------------------------------ agent tool
from .tools import ToolContext, ToolError, tool  # noqa: E402


@tool("disputes", "Open disputes in the library: claims that some sources assert and others contradict, rival "
      "claims that contradict each other, and incidents whose official verdicts disagree between collections. "
      "Without an id: a ranked list (most active first), optionally filtered by words. With an id: both (or all) "
      "positions side by side, with a neutral summary of each checked against its quotes, who takes each side and "
      "when, how many of each side's sources are independent, and the quotes with document and page.",
      {"query": {"type": "string", "description": "Words to look for in disputes (optional)"},
       "id": {"type": "integer", "description": "A dispute id, to see it in full"},
       "limit": {"type": "integer", "description": "How many disputes to list (default 20)"}},
      summary_keys=("query", "id"))
async def disputes_tool(ctx: ToolContext, query: str = "", id: int | None = None, limit: int = 20) -> str:
    if id:
        d = await get(ctx.repo, int(id))
        if d is None:
            raise ToolError(f"no dispute {id}")
        return describe(d)
    rows = await list_disputes(ctx.repo, q=(query or "").strip() or None, limit=max(1, min(int(limit or 20), 100)))
    return describe_list(rows)
