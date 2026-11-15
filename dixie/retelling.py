"""Retelling chains: which documents tell the same incident in the same words, and who cites whom.

Many documents about one incident are often one account copied or retold: a book quotes another book, a file
copies a memo, two writers quote the same witness statement word for word. Within each incident (events table)
with reports from two or more documents, this compares the passages around the reports' quotes:

- "shared wording": a run of at least MIN_RUN consecutive words (after normalising case, accents, punctuation,
  hyphenation and common OCR noise) appears in both passages. That is copying, quoting or a common source; it is
  never inferred from topic or vocabulary alone. Directed from the earlier document to the later one when their
  dates differ, else undirected.
- "cites": the later text names the earlier one (a "(Keyhoe, 1953)" reference, its title, or a 'cites' link in
  the graph), via claims.citation_edges.

Independent accounts are the connected groups of documents left when documents joined by either kind of edge
count as one account. The "echo factor" is documents / independent accounts.
"""
from __future__ import annotations

import json
import re
import unicodedata
from difflib import SequenceMatcher

MIN_RUN = 12          # consecutive shared words that count as shared wording (calibrated on a hand-checked sample)
SHORT_RUN = 9         # OCR noise breaks real copies into shorter runs: 9-11 words also count when at least
MIN_OVERLAP = 0.04    # this share of the shorter passage's 5-word shingles is found in the other


def is_shared(words: int, score: float, min_run: int = MIN_RUN) -> bool:
    """The calibrated rule. On the hand-checked sample (20 random passing pairs from the real library) every pair
    was a real copy or a quotation of a common text; runs of 6-8 words were often stock phrases."""
    return words >= min_run or (words >= min(SHORT_RUN, min_run) and score >= MIN_OVERLAP)
WINDOW = 1500         # characters of page text on each side of a report's quote
TABLES = """
CREATE TABLE IF NOT EXISTS retell_edges (
  id SERIAL PRIMARY KEY,
  event_id INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
  from_doc INTEGER NOT NULL,
  to_doc INTEGER NOT NULL,
  kind TEXT NOT NULL,                -- 'shared wording' | 'cites'
  directed BOOLEAN NOT NULL,         -- false: same date or unknown dates, direction not known
  words INTEGER,                     -- length of the longest shared run, in words
  score REAL,                        -- share of the shorter passage's 5-word shingles found in the other
  passage_from TEXT, passage_to TEXT,
  from_page INTEGER, to_page INTEGER,
  how TEXT NOT NULL DEFAULT '',
  built_at TIMESTAMPTZ NOT NULL DEFAULT now());
CREATE INDEX IF NOT EXISTS retell_edges_event ON retell_edges(event_id);
CREATE TABLE IF NOT EXISTS incident_independence (
  event_id INTEGER PRIMARY KEY REFERENCES events(id) ON DELETE CASCADE,
  n_documents INTEGER NOT NULL,
  n_independent INTEGER NOT NULL,
  echo REAL NOT NULL,
  earliest_doc INTEGER, earliest_year INTEGER,
  groups JSONB NOT NULL DEFAULT '[]',
  built_at TIMESTAMPTZ NOT NULL DEFAULT now());
"""

OCR_FIX = [(r"(\w)-\s*\n\s*(\w)", r"\1\2"), (r"\bl(?=\d)", "1"), (r"(?<=\d)O\b", "0"), (r"[|]", "l")]


async def ensure_tables(repo) -> None:
    async with repo.db.acquire() as c:
        if await c.fetchval("SELECT to_regclass('incident_independence') IS NOT NULL AND "
                            "to_regclass('retell_edges') IS NOT NULL"):
            return
        await c.execute(TABLES)


def norm_words(text: str) -> list[str]:
    """Lower-case words with accents, punctuation, hyphenation and common OCR noise removed."""
    t = text or ""
    for pat, rep in OCR_FIX:
        t = re.sub(pat, rep, t)
    t = unicodedata.normalize("NFKD", t).encode("ascii", "ignore").decode().lower()
    t = t.replace("’", "'")
    return re.findall(r"[a-z0-9]+", t)


def shingles(words: list[str], n: int = 5) -> set[tuple]:
    return {tuple(words[i:i + n]) for i in range(max(0, len(words) - n + 1))}


def longest_run(a: list[str], b: list[str]) -> tuple[int, int, int]:
    """(start in a, start in b, length) of the longest run of words common to both."""
    sm = SequenceMatcher(None, a, b, autojunk=False)
    m = sm.find_longest_match(0, len(a), 0, len(b))
    return m.a, m.b, m.size


def window(text: str, quote: str, width: int = WINDOW) -> str:
    """The page text around the quote (whole page when the quote can't be found)."""
    if not text:
        return ""
    q = re.sub(r"\s+", " ", quote or "").strip()
    flat = re.sub(r"\s+", " ", text)
    i = flat.lower().find(q[:60].lower()) if len(q) >= 20 else -1
    if i < 0:
        return flat
    return flat[max(0, i - width):i + len(q) + width]


def compare(a: str, b: str) -> dict:
    """Shared wording between two passages: longest common run (words, and its text in each) and shingle overlap."""
    wa, wb = norm_words(a), norm_words(b)
    if not wa or not wb:
        return {"words": 0, "score": 0.0, "text": ""}
    i, j, n = longest_run(wa, wb)
    sa, sb = shingles(wa), shingles(wb)
    score = len(sa & sb) / max(1, min(len(sa), len(sb)))
    return {"words": n, "score": round(score, 3), "text": " ".join(wa[i:i + n])}


def _excerpt(raw: str, run_text: str, pad: int = 120) -> str:
    """The shared run as it appears in the raw passage, with a little context (best effort)."""
    words = run_text.split()
    if not words:
        return ""
    flat = unicodedata.normalize("NFKD", re.sub(r"\s+", " ", raw)).encode("ascii", "ignore").decode()
    m = None
    for k in (min(10, len(words)), 6, 4):          # the longest start of the run that occurs in the passage
        m = re.search(r"\W+".join(re.escape(w) for w in words[:k]), flat, re.I)
        if m:
            break
    if not m:
        return run_text[:600]
    end = m.start() + len(run_text) + 40
    return ("…" if m.start() > pad else "") + flat[max(0, m.start() - pad):min(len(flat), end + pad)] + "…"


class _UF:
    def __init__(self, items):
        self.p = {i: i for i in items}

    def find(self, x):
        while self.p[x] != x:
            self.p[x] = self.p[self.p[x]]
            x = self.p[x]
        return x

    def union(self, a, b):
        self.p[self.find(a)] = self.find(b)


INCIDENT_SQL = """
SELECT es.event_id, s.id AS sid, s.document_id AS doc, s.page_idx AS page, s.quote, d.title, d.author, d.published,
       c.kind AS coll_kind
FROM event_sightings es JOIN events e ON e.id=es.event_id
JOIN sightings s ON s.id=es.sighting_id AND s.review IS DISTINCT FROM 'dropped'
JOIN documents d ON d.id=s.document_id LEFT JOIN collections c ON c.id=d.collection_id
WHERE e.n_documents >= 2 AND ($1::int[] IS NULL OR es.event_id = ANY($1::int[]))
ORDER BY es.event_id, s.document_id, s.id"""


async def analyse_incident(repo, event_id: int, rows: list[dict], years: dict[int, int], min_run: int = MIN_RUN,
                           citations: bool = True) -> dict:
    """Edges and independent accounts for one incident. rows: its reports (see INCIDENT_SQL)."""
    from .claims import citation_edges, year_of
    docs: dict[int, dict] = {}
    for r in rows:
        d = docs.setdefault(r["doc"], {"doc": r["doc"], "title": r["title"], "author": r["author"],
                                       "year": years.get(r["doc"]) or year_of(r["published"]), "items": [],
                                       "passages": []})
        d["items"].append({"page": r["page"], "sid": r["sid"]})
    async with repo.db.acquire() as c:
        for d in docs.values():
            pages = sorted({i["page"] for i in d["items"] if i["page"] is not None})
            texts = {p["idx"]: p["text"] for p in await c.fetch(
                "SELECT idx, text FROM doc_pages WHERE document_id=$1 AND idx = ANY($2::int[])", d["doc"], pages)}
            for r in rows:
                if r["doc"] == d["doc"] and r["page"] in texts:
                    d["passages"].append((r["page"], window(texts[r["page"]], r["quote"] or "")))
    ids = sorted(docs)
    edges: list[dict] = []
    for x in range(len(ids)):
        for y in range(x + 1, len(ids)):
            a, b = docs[ids[x]], docs[ids[y]]
            best = None
            for pa, ta in a["passages"]:
                for pb, tb in b["passages"]:
                    cmp = compare(ta, tb)
                    if best is None or cmp["words"] > best[0]["words"]:
                        best = (cmp, pa, pb, ta, tb)
            if not best or not is_shared(best[0]["words"], best[0]["score"], min_run):
                continue
            cmp, pa, pb, ta, tb = best
            ya, yb = a["year"], b["year"]
            directed = bool(ya and yb and ya != yb)
            first, then = (a, b) if not directed or ya < yb else (b, a)
            fp, tp, ft, tt = (pa, pb, ta, tb) if first is a else (pb, pa, tb, ta)
            edges.append({"from_doc": first["doc"], "to_doc": then["doc"], "kind": "shared wording",
                          "directed": directed, "words": cmp["words"], "score": cmp["score"],
                          "passage_from": _excerpt(ft, cmp["text"]), "passage_to": _excerpt(tt, cmp["text"]),
                          "from_page": fp, "to_page": tp,
                          "how": f"{cmp['words']} consecutive words in common"})
    if citations and len(docs) >= 2:
        try:
            for e in await citation_edges(repo, list(docs.values())):
                a, b = docs.get(e["from"]), docs.get(e["to"])
                if not a or not b:
                    continue
                # citing doc -> cited doc; store as cited (earlier) -> citing (later)
                edges.append({"from_doc": b["doc"], "to_doc": a["doc"], "kind": "cites", "directed": True,
                              "words": None, "score": None, "passage_from": None,
                              "passage_to": (e.get("detail") or "")[:300], "from_page": None, "to_page": None,
                              "how": f"{e['how']} ({e['confidence']})"})
        except Exception as exc:          # citations are a bonus; shared wording stands on its own
            edges.append({"error": f"citation check failed: {type(exc).__name__}: {exc}"})
    uf = _UF(ids)
    for e in edges:
        if "error" not in e:
            uf.union(e["from_doc"], e["to_doc"])
    groups: dict[int, list[int]] = {}
    for d in ids:
        groups.setdefault(uf.find(d), []).append(d)
    dated = [d for d in ids if docs[d]["year"]]
    earliest = min(dated, key=lambda d: docs[d]["year"]) if dated else None
    glist = []
    for members in groups.values():
        ys = [docs[m]["year"] for m in members if docs[m]["year"]]
        glist.append({"docs": sorted(members, key=lambda m: docs[m]["year"] or 9999),
                      "earliest_year": min(ys) if ys else None})
    glist.sort(key=lambda g: (g["earliest_year"] or 9999))
    return {"event_id": event_id, "docs": docs, "edges": [e for e in edges if "error" not in e],
            "errors": [e["error"] for e in edges if "error" in e], "n_documents": len(ids),
            "n_independent": len(groups), "echo": round(len(ids) / max(1, len(groups)), 2),
            "earliest_doc": earliest, "earliest_year": docs[earliest]["year"] if earliest else None,
            "groups": glist}


async def build(repo, event_ids: list[int] | None = None, min_run: int = MIN_RUN, citations: bool = True,
                progress=None) -> dict:
    """(Re)build edges and independence for every incident told in 2+ documents (or just these)."""
    import collections
    from .claims import record_years
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        rows = [dict(r) for r in await c.fetch(INCIDENT_SQL, event_ids)]
        years = await record_years(c, list({r["doc"] for r in rows}))
    by_event: dict[int, list[dict]] = collections.defaultdict(list)
    for r in rows:
        by_event[r["event_id"]].append(r)
    results = []
    for i, (eid, rs) in enumerate(by_event.items(), 1):
        if len({r["doc"] for r in rs}) < 2:
            continue
        results.append(await analyse_incident(repo, eid, rs, years, min_run, citations))
        if progress and i % 50 == 0:
            await progress(f"  {i}/{len(by_event)} incidents compared")
    async with repo.db.acquire() as c:
        async with c.transaction():
            if event_ids is None:
                await c.execute("DELETE FROM retell_edges")
                await c.execute("DELETE FROM incident_independence")
            else:
                await c.execute("DELETE FROM retell_edges WHERE event_id = ANY($1::int[])", event_ids)
                await c.execute("DELETE FROM incident_independence WHERE event_id = ANY($1::int[])", event_ids)
            for r in results:
                await c.executemany(
                    "INSERT INTO retell_edges(event_id,from_doc,to_doc,kind,directed,words,score,passage_from,"
                    "passage_to,from_page,to_page,how) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)",
                    [(r["event_id"], e["from_doc"], e["to_doc"], e["kind"], e["directed"], e["words"], e["score"],
                      e["passage_from"], e["passage_to"], e["from_page"], e["to_page"], e["how"])
                     for e in r["edges"]])
                await c.execute(
                    "INSERT INTO incident_independence(event_id,n_documents,n_independent,echo,earliest_doc,"
                    "earliest_year,groups) VALUES($1,$2,$3,$4,$5,$6,$7::jsonb)", r["event_id"], r["n_documents"],
                    r["n_independent"], r["echo"], r["earliest_doc"], r["earliest_year"], json.dumps(r["groups"]))
    kinds = collections.Counter(e["kind"] for r in results for e in r["edges"])
    return {"incidents": len(results), "edges": dict(kinds),
            "with_echo": sum(1 for r in results if r["n_independent"] < r["n_documents"]),
            "errors": sum(len(r["errors"]) for r in results)}


async def independence(repo, event_ids: list[int]) -> dict[int, dict]:
    """For Trends, dossiers and others: {event_id: {n_documents, n_independent, echo, earliest_year}}.
    Incidents not analysed (told in one document, or before a build) are absent."""
    async with repo.db.acquire() as c:
        if not await c.fetchval("SELECT to_regclass('incident_independence') IS NOT NULL"):
            return {}
        rows = await c.fetch("SELECT event_id, n_documents, n_independent, echo, earliest_year FROM "
                             "incident_independence WHERE event_id = ANY($1::int[])", event_ids)
    return {r["event_id"]: dict(r) for r in rows}


async def top(repo, limit: int = 100, min_docs: int = 2) -> list[dict]:
    async with repo.db.acquire() as c:
        if not await c.fetchval("SELECT to_regclass('incident_independence') IS NOT NULL"):
            return []
        rows = await c.fetch(
            "SELECT i.*, e.date, e.year, e.place, e.country, e.summary, "
            "(SELECT count(*) FROM retell_edges r WHERE r.event_id=i.event_id AND r.kind='shared wording') AS n_shared, "
            "(SELECT count(*) FROM retell_edges r WHERE r.event_id=i.event_id AND r.kind='cites') AS n_cites "
            "FROM incident_independence i JOIN events e ON e.id=i.event_id WHERE i.n_documents >= $2 "
            "ORDER BY (i.n_documents - i.n_independent) DESC, i.echo DESC, i.n_documents DESC LIMIT $1", limit, min_docs)
    return [dict(r) for r in rows]


async def incident(repo, event_id: int) -> dict | None:
    """One incident's documents (with dates, groups) and edges, for the web page."""
    async with repo.db.acquire() as c:
        if not await c.fetchval("SELECT to_regclass('incident_independence') IS NOT NULL"):
            return None
        ind = await c.fetchrow("SELECT * FROM incident_independence WHERE event_id=$1", event_id)
        ev = await c.fetchrow("SELECT * FROM events WHERE id=$1", event_id)
        if ind is None or ev is None:
            return None
        edges = [dict(r) for r in await c.fetch("SELECT * FROM retell_edges WHERE event_id=$1 ORDER BY kind, words "
                                                "DESC NULLS LAST", event_id)]
        groups = json.loads(ind["groups"]) if isinstance(ind["groups"], str) else ind["groups"]
        doc_ids = [d for g in groups for d in g["docs"]]
        docs = {r["id"]: dict(r) for r in await c.fetch(
            "SELECT d.id, d.title, d.author, d.published, c.name AS collection, c.kind AS coll_kind, "
            "(SELECT min(s.page_idx) FROM sightings s JOIN event_sightings es ON es.sighting_id=s.id "
            " AND es.event_id=$2 WHERE s.document_id=d.id) AS page "
            "FROM documents d LEFT JOIN collections c ON c.id=d.collection_id WHERE d.id = ANY($1::int[])",
            doc_ids, event_id)}
        from .claims import record_years, year_of
        ry = await record_years(c, doc_ids)
    for d in docs.values():
        d["year"] = ry.get(d["id"]) or year_of(d["published"])
        d["dated_by"] = "record's own date" if d["id"] in ry else "publication year"
    return {"event": dict(ev), "independence": dict(ind) | {"groups": groups}, "edges": edges, "docs": docs}


def describe(res: dict) -> str:
    e = res["edges"]
    return (f"{res['incidents']} incident(s) told in 2+ documents compared: {e.get('shared wording', 0)} shared-wording "
            f"edge(s), {e.get('cites', 0)} citation edge(s); {res['with_echo']} incident(s) have fewer independent "
            f"accounts than documents" + (f"; {res['errors']} citation check error(s)" if res["errors"] else ""))
