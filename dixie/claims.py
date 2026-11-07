"""Claim lineage: who said a claim, in which source, when, citing whom — back to the earliest attestation.

The graph holds ~27k "claim" entities, many of them the same assertion worded differently. build_threads()
groups those into claim threads (lexical candidates, confirmed by the model; the graph itself is not changed).
lineage() collects every attestation of a thread: the relations and quotes that tie it to a library document,
who asserted, supported or disputed it there, and the document's date. Citation edges between those sources are
drawn only where evidence shows them:
  - a "cites" link in the graph between entities that stand for the two sources (document title or author),
  - a reference on the citing page to the cited source's author and year ("Keyhoe, 1953"),
  - the cited source's title named on the citing page.
Similar wording alone is never treated as copying. Cycles and citations of a later-dated source are flagged
(dates are publication or release years, so an edition date can make an old source look young).
"""
from __future__ import annotations

import asyncio
import collections
import re
from typing import Any

STOP = set("""the a an of and or to in on at for from with by is are was were be been being that this these those
it its as not no but into over under than then there their they them he she his her we our you your i my me which
who whom whose what when where why how all any some such can could would should may might will shall do does did has
have had also only very more most less many much one two three about after before during claim claims""".split())

ASSERT = {"reported", "supports", "claimed", "testified_to", "authored", "accused", "stated", "asserted"}
DISPUTE = {"contradicts", "denied", "refuted", "disputes"}
ACTOR_TYPES = {"person", "org", "document", "program"}

REVIEW_PROMPT = """Below are pairs of claims extracted from UAP/UFO records and books. For each numbered pair, \
decide whether both state the SAME claim: the same assertion about the same subject, possibly worded differently \
or with more or less detail. Pairs that are merely on the same topic, about different subjects or instances \
(e.g. different addresses, aircraft, dates or places), or that say opposite things, are NOT the same.

{pairs}

Reply with JSON only: {{"same": [numbers of the pairs that are the same claim]}}"""


# ------------------------------------------------------------------ tables
async def ensure_tables(repo) -> None:
    async with repo.db.acquire() as c:
        await c.execute("""
            CREATE TABLE IF NOT EXISTS claim_threads (
                id SERIAL PRIMARY KEY,
                title TEXT NOT NULL,
                method TEXT NOT NULL DEFAULT '',
                n_claims INTEGER NOT NULL DEFAULT 0,
                n_sources INTEGER NOT NULL DEFAULT 0,
                n_asserts INTEGER NOT NULL DEFAULT 0,
                n_disputes INTEGER NOT NULL DEFAULT 0,
                earliest_year INTEGER,
                created_at TIMESTAMPTZ NOT NULL DEFAULT now());
            CREATE TABLE IF NOT EXISTS claim_thread_members (
                thread_id INTEGER NOT NULL REFERENCES claim_threads(id) ON DELETE CASCADE,
                entity_id INTEGER NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
                PRIMARY KEY (thread_id, entity_id));
            CREATE INDEX IF NOT EXISTS claim_thread_members_entity ON claim_thread_members(entity_id);
        """)


# ------------------------------------------------------------------ grouping
def tokens(text: str) -> set[str]:
    out = set()
    for w in re.findall(r"[a-z0-9']+", (text or "").lower()):
        w = w.strip("'")
        if len(w) < 3 or w in STOP:
            continue
        for suf in ("ing", "ed", "es", "s"):
            if len(w) > 5 and w.endswith(suf):
                w = w[:-len(suf)]
                break
        out.add(w)
    return out


def candidate_pairs(claims: list[dict], max_df: int = 80) -> list[tuple[float, dict, dict]]:
    """Pairs of claims that share at least two uncommon words and overlap enough to be worth asking about."""
    toks = {c["id"]: tokens(c["name"]) for c in claims}
    by_id = {c["id"]: c for c in claims}
    df = collections.Counter(w for s in toks.values() for w in s)
    index: dict[str, list[int]] = collections.defaultdict(list)
    for i, s in toks.items():
        for w in s:
            if df[w] <= max_df:
                index[w].append(i)
    out = []
    for i, s in toks.items():
        shared = collections.Counter()
        for w in s:
            if df[w] <= max_df:
                for j in index[w]:
                    if j > i:
                        shared[j] += 1
        for j, k in shared.items():
            if k < 2:
                continue
            t = toks[j]
            inter, union, small = len(s & t), len(s | t), min(len(s), len(t))
            jac, cont = inter / union, inter / max(1, small)
            if jac >= 0.45 or (cont >= 0.75 and small >= 3) or (k >= 3 and jac >= 0.3):
                out.append((jac, by_id[i], by_id[j]))
    out.sort(key=lambda x: -x[0])
    return out


async def review(repo, pairs: list[tuple[float, dict, dict]], model: str = "small", batch: int = 30,
                 concurrency: int = 6, progress=None) -> list[tuple[dict, dict]]:
    from . import llm
    from .graph_tools import _json_object
    ref = await llm.resolve(repo, model)
    sem = asyncio.Semaphore(concurrency)
    confirmed: list[tuple[dict, dict]] = []
    done = 0

    async def one(chunk):
        nonlocal done
        text = "\n".join(f"{i}. \"{a['name'][:300]}\"  vs  \"{b['name'][:300]}\"" for i, (_, a, b) in enumerate(chunk, 1))
        async with sem:
            try:
                raw = await llm._retry(lambda: llm.complete(
                    ref, [{"role": "user", "content": REVIEW_PROMPT.format(pairs=text)}], temperature=0,
                    max_tokens=6000, usage_meta=("claim_threads", None, None)), attempts=3, base=10)
                same = {int(n) for n in (_json_object(raw).get("same") or []) if str(n).isdigit()}
            except Exception:
                same = set()                  # unanswered batch: its pairs stay apart
        confirmed.extend((chunk[n - 1][1], chunk[n - 1][2]) for n in sorted(same) if 1 <= n <= len(chunk))
        done += len(chunk)
        if progress and (done // batch) % 10 == 0:
            await progress(f"  reviewed {done}/{len(pairs)} pairs, {len(confirmed)} confirmed")

    await asyncio.gather(*(one(pairs[i:i + batch]) for i in range(0, len(pairs), batch)))
    return confirmed


def components(pairs: list[tuple[dict, dict]], max_size: int = 30) -> list[list[dict]]:
    """Union the confirmed pairs into threads; a union that would make a thread bigger than max_size is skipped
    (chains of "same" answers can drift)."""
    parent: dict[int, int] = {}
    size: dict[int, int] = {}
    node: dict[int, dict] = {}

    def find(x):
        while parent[x] != x:
            parent[x] = parent[parent[x]]
            x = parent[x]
        return x
    for a, b in pairs:
        for n in (a, b):
            if n["id"] not in parent:
                parent[n["id"]], size[n["id"]], node[n["id"]] = n["id"], 1, n
        ra, rb = find(a["id"]), find(b["id"])
        if ra == rb or size[ra] + size[rb] > max_size:
            continue
        if size[ra] < size[rb]:
            ra, rb = rb, ra
        parent[rb] = ra
        size[ra] += size[rb]
    groups: dict[int, list[dict]] = collections.defaultdict(list)
    for i in parent:
        groups[find(i)].append(node[i])
    return [g for g in groups.values() if len(g) > 1]


async def build_threads(repo, model: str = "small", progress=None) -> dict:
    """Rebuild the claim threads. Returns counts."""
    async def say(m):
        if progress:
            await progress(m)
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        claims = [dict(r) for r in await c.fetch(
            "SELECT e.id, e.name, (SELECT count(*) FROM relations r WHERE r.src_id=e.id OR r.dst_id=e.id) AS n "
            "FROM entities e WHERE e.type='claim'")]
    pairs = candidate_pairs(claims)
    await say(f"{len(claims)} claims, {len(pairs)} candidate pairs; asking the model which are the same claim…")
    confirmed = await review(repo, pairs, model, progress=progress) if pairs else []
    groups = components(confirmed)
    async with repo.db.acquire() as c:
        async with c.transaction():
            await c.execute("DELETE FROM claim_threads")
            for g in groups:
                title = max(g, key=lambda x: (x["n"], -len(x["name"])))["name"]
                tid = await c.fetchval("INSERT INTO claim_threads(title, method, n_claims) VALUES($1,$2,$3) "
                                       "RETURNING id", title, f"lexical candidates + {model} review", len(g))
                await c.executemany("INSERT INTO claim_thread_members(thread_id, entity_id) VALUES($1,$2)",
                                    [(tid, x["id"]) for x in g])
    await say(f"{len(confirmed)} pairs confirmed → {len(groups)} thread(s); computing their sources…")
    await refresh_stats(repo)
    return {"claims": len(claims), "pairs": len(pairs), "confirmed": len(confirmed), "threads": len(groups)}


async def refresh_stats(repo) -> None:
    """Fill each thread's counts (sources, assertions, disputes, earliest year) for the listing pages."""
    async with repo.db.acquire() as c:
        tids = [r["id"] for r in await c.fetch("SELECT id FROM claim_threads")]
    for tid in tids:
        lin = await lineage(repo, thread_id=tid, citations=False)
        async with repo.db.acquire() as c:
            await c.execute("UPDATE claim_threads SET n_sources=$2, n_asserts=$3, n_disputes=$4, earliest_year=$5 "
                            "WHERE id=$1", tid, len(lin["sources"]), lin["counts"]["asserts"],
                            lin["counts"]["disputes"], lin["earliest_year"])


# ------------------------------------------------------------------ lineage
def year_of(published: str | None) -> int | None:
    m = re.search(r"\b(1[6-9]\d\d|20\d\d)\b", published or "")
    return int(m.group(1)) if m else None


async def record_years(c, docs: list[int]) -> dict[int, int]:
    """For official records (collections of kind 'records'), whose publication field is the release date: the most
    common year on their first three pages that is before the release. Books keep their publication year."""
    rows = await c.fetch(
        "SELECT d.id, d.published, string_agg(p.text, ' ') AS txt FROM documents d "
        "JOIN collections c ON c.id=d.collection_id AND c.kind='records' "
        "JOIN doc_pages p ON p.document_id=d.id AND p.idx < 3 WHERE d.id = ANY($1::int[]) GROUP BY d.id, d.published",
        docs)
    out = {}
    for r in rows:
        release = year_of(r["published"]) or 2100
        ys = [int(y) for y in re.findall(r"\b(19[2-9]\d|20[0-2]\d)\b", r["txt"] or "") if int(y) < release]
        if ys:
            out[r["id"]] = collections.Counter(ys).most_common(1)[0][0]
    return out


def _quote_year(quote: str) -> int | None:
    ys = [int(y) for y in re.findall(r"\b(19\d\d|20[0-2]\d)\b", quote or "")]
    return min(ys) if ys else None


def _norm_title(t: str) -> str:
    return re.sub(r"[^a-z0-9 ]+", " ", (t or "").lower()).split(":")[0].strip()


def _surname(author: str | None) -> str | None:
    if not author:
        return None
    first = re.split(r"[;,&]| and ", author)[0].strip()
    first = re.sub(r"\(.*?\)", "", first).strip()
    words = [w for w in re.findall(r"[A-Za-zÀ-ÿ'-]+", first) if len(w) > 1]
    return words[-1] if words else None


async def resolve(repo, ref: str | int) -> tuple[int | None, list[int]]:
    """A thread id, a claim entity id, or text → (thread_id or None, member entity ids)."""
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        if isinstance(ref, int) or str(ref).strip().isdigit():
            n = int(ref)
            members = [r["entity_id"] for r in await c.fetch(
                "SELECT entity_id FROM claim_thread_members WHERE thread_id=$1", n)]
            if members:
                return n, members
            tid = await c.fetchval("SELECT thread_id FROM claim_thread_members WHERE entity_id=$1", n)
            if tid:
                return tid, [r["entity_id"] for r in await c.fetch(
                    "SELECT entity_id FROM claim_thread_members WHERE thread_id=$1", tid)]
            if await c.fetchval("SELECT 1 FROM entities WHERE id=$1 AND type='claim'", n):
                return None, [n]
            return None, []
        row = await c.fetchrow(
            "SELECT e.id, m.thread_id FROM entities e LEFT JOIN claim_thread_members m ON m.entity_id=e.id "
            "WHERE e.type='claim' AND e.name ILIKE '%' || $1 || '%' ORDER BY (SELECT count(*) FROM relations r "
            "WHERE r.src_id=e.id OR r.dst_id=e.id) DESC LIMIT 1", str(ref).strip())
    if not row:
        return None, []
    return await resolve(repo, row["thread_id"]) if row["thread_id"] else (None, [row["id"]])


ATTEST_SQL = """
SELECT r.id AS rid, r.rel, (r.dst_id = ANY($1::int[])) AS claim_is_dst,
       o.id AS other_id, o.name AS other, o.type AS other_type, cl.id AS claim_id, cl.name AS claim,
       v.document_id AS doc, v.page_idx AS page, v.quote, d.title, d.author, d.published, c.name AS collection
FROM relations r
JOIN entities cl ON cl.id = CASE WHEN r.dst_id = ANY($1::int[]) THEN r.dst_id ELSE r.src_id END
JOIN entities o ON o.id = CASE WHEN r.dst_id = ANY($1::int[]) THEN r.src_id ELSE r.dst_id END
JOIN evidence v ON v.relation_id = r.id
JOIN documents d ON d.id = v.document_id
LEFT JOIN collections c ON c.id = d.collection_id
WHERE (r.src_id = ANY($1::int[]) OR r.dst_id = ANY($1::int[])) AND r.src_id <> r.dst_id
UNION ALL
SELECT NULL, 'mentions', true, NULL, NULL, NULL, cl.id, cl.name, v.document_id, v.page_idx, v.quote, d.title,
       d.author, d.published, c.name
FROM evidence v JOIN entities cl ON cl.id = v.entity_id JOIN documents d ON d.id = v.document_id
LEFT JOIN collections c ON c.id = d.collection_id
WHERE v.entity_id = ANY($1::int[])
"""


def stance(rel: str, claim_is_dst: bool, other_type: str | None) -> str:
    if claim_is_dst and other_type in ACTOR_TYPES:
        if rel in ASSERT:
            return "asserts"
        if rel in DISPUTE:
            return "disputes"
    if not claim_is_dst and rel in DISPUTE and other_type == "claim":
        return "context"          # this claim contradicts another one
    return "mentions"


async def lineage(repo, ref: Any = None, thread_id: int | None = None, citations: bool = True) -> dict:
    """Everything known about where a claim (thread) comes from. `ref`: thread id, claim entity id or text."""
    if thread_id is not None:
        tid, members = await resolve(repo, thread_id)
    else:
        tid, members = await resolve(repo, ref)
    if not members:
        raise ValueError(f"no claim matches {ref!r}")
    async with repo.db.acquire() as c:
        claims = [dict(r) for r in await c.fetch("SELECT id, name FROM entities WHERE id = ANY($1::int[])", members)]
        rows = [dict(r) for r in await c.fetch(ATTEST_SQL, members)]
        title = await c.fetchval("SELECT title FROM claim_threads WHERE id=$1", tid) if tid else None
        rec = await record_years(c, list({r["doc"] for r in rows}))
    title = title or (claims[0]["name"] if claims else str(ref))
    atts, contra = [], []
    for r in rows:
        st = stance(r["rel"], r["claim_is_dst"], r["other_type"])
        if st == "context":
            contra.append({"claim_id": r["claim_id"], "other_id": r["other_id"], "other": r["other"]})
            continue
        y = year_of(r["published"])
        basis = "publication year" if y else None
        if r["doc"] in rec:
            basis = f"the record's own date (most common earlier year on its first pages; released {y or '?'})"
            y = rec[r["doc"]]
        elif y and r["collection"] and r["collection"] != "UFO books":
            basis = "publication or release year"
        if y is None and (qy := _quote_year(r["quote"])):
            y, basis = qy, "a year named in the quote"
        atts.append({**r, "stance": st, "year": y, "date_basis": basis})
    # one entry per source document
    src: dict[int, dict] = {}
    for a in atts:
        s = src.setdefault(a["doc"], {"doc": a["doc"], "title": a["title"], "author": a["author"],
                                      "collection": a["collection"], "year": a["year"],
                                      "date_basis": a["date_basis"], "asserts": 0, "disputes": 0, "mentions": 0,
                                      "actors": {}, "items": []})
        if s["year"] is None and a["year"] is not None:
            s["year"], s["date_basis"] = a["year"], a["date_basis"]
        s[a["stance"] if a["stance"] in ("asserts", "disputes") else "mentions"] += 1
        if a["other_id"]:
            s["actors"][a["other_id"]] = {"id": a["other_id"], "name": a["other"], "type": a["other_type"],
                                          "stance": a["stance"]}
        s["items"].append({k: a[k] for k in ("rid", "rel", "stance", "page", "quote", "claim_id", "claim",
                                              "other_id", "other")})
    sources = sorted(src.values(), key=lambda s: (s["year"] is None, s["year"] or 0, s["title"] or ""))
    for s in sources:
        s["actors"] = list(s["actors"].values())
    years = [s["year"] for s in sources if s["year"] is not None]
    earliest_year = min(years) if years else None
    out = {"thread_id": tid, "title": title, "claims": claims, "sources": sources,
           "earliest_year": earliest_year,
           "earliest": [s["doc"] for s in sources if s["year"] == earliest_year] if earliest_year else [],
           "counts": {"asserts": sum(s["asserts"] for s in sources), "disputes": sum(s["disputes"] for s in sources),
                      "mentions": sum(s["mentions"] for s in sources)},
           "contradicts": contra, "edges": [], "cycles": [], "anachronisms": [], "independent": None}
    if citations and len(sources) > 1:
        out["edges"] = await citation_edges(repo, sources)
        _analyse(out)
    else:
        out["independent"] = len(sources)
    return out


async def citation_edges(repo, sources: list[dict]) -> list[dict]:
    """Citation edges between a thread's sources (citing doc → cited doc), each with how it was established."""
    from .graph_audit import fold
    docs = {s["doc"]: s for s in sources}
    edges: dict[tuple[int, int], dict] = {}

    def add(a, b, how, conf, detail):
        if a == b:
            return
        e = edges.get((a, b))
        rank = {"high": 2, "medium": 1, "low": 0}
        if e is None or rank[conf] > rank[e["confidence"]]:
            edges[(a, b)] = {"from": a, "to": b, "how": how, "confidence": conf, "detail": detail}

    async with repo.db.acquire() as c:
        # entities that stand for each source: a document entity with its title, or a person who is its author
        rep: dict[int, set[int]] = {}
        for d, s in docs.items():
            t = _norm_title(s["title"])
            ids = set()
            if len(t) >= 8:
                ids |= {r["id"] for r in await c.fetch(
                    "SELECT id FROM entities WHERE type='document' AND (lower(regexp_replace(name,'[^a-zA-Z0-9 ]+',' ','g')) "
                    "LIKE $1 || '%')", t[:60])}
            if s["author"]:
                first = re.split(r"[;&]| and ", s["author"])[0].strip()
                ids |= {r["id"] for r in await c.fetch(
                    "SELECT id FROM entities WHERE type='person' AND lower(name)=lower($1)", first)}
            rep[d] = ids
        owner = collections.defaultdict(set)
        for d, ids in rep.items():
            for i in ids:
                owner[i].add(d)
        all_ids = list(owner)
        if all_ids:
            for r in await c.fetch(
                    "SELECT r.src_id, r.dst_id, (SELECT v.quote FROM evidence v WHERE v.relation_id=r.id LIMIT 1) q "
                    "FROM relations r WHERE r.rel='cites' AND r.src_id = ANY($1::int[]) AND r.dst_id = ANY($1::int[])",
                    all_ids):
                for a in owner[r["src_id"]]:
                    for b in owner[r["dst_id"]]:
                        add(a, b, "a 'cites' link in the graph", "medium", (r["q"] or "")[:160])
        # references on the pages that carry the claim
        pages: dict[int, str] = {}
        for d, s in docs.items():
            idxs = sorted({i["page"] for i in s["items"] if i["page"] is not None})
            if idxs:
                rows = await c.fetch("SELECT text FROM doc_pages WHERE document_id=$1 AND idx = ANY($2::int[])", d, idxs)
                pages[d] = "\n".join(r["text"] for r in rows)
    for a, text in pages.items():
        ftext = fold(text)
        for b, sb in docs.items():
            if a == b:
                continue
            sn = _surname(sb["author"])
            if sn and len(sn) >= 3 and sb["year"]:
                pat = rf"\b{re.escape(fold(sn))}\b[^()\n]{{0,40}}?[ ,(]\(?{sb['year']}[a-z]?\b"
                m = re.search(pat, ftext)
                if m:
                    add(a, b, "a reference on the page", "high", text[max(0, m.start() - 10):m.end() + 10][:120])
                    continue
            t = _norm_title(sb["title"])
            if len(t) >= 14 and fold(t) in re.sub(r"[^a-z0-9 ]+", " ", ftext):
                add(a, b, "the title named on the page", "medium", sb["title"][:120])
    return list(edges.values())


def _analyse(out: dict) -> None:
    import networkx as nx
    g = nx.DiGraph()
    g.add_nodes_from(s["doc"] for s in out["sources"])
    for e in out["edges"]:
        g.add_edge(e["from"], e["to"])
    yr = {s["doc"]: s["year"] for s in out["sources"]}
    out["cycles"] = [c for c in nx.simple_cycles(g, length_bound=6)][:20] if g.number_of_edges() else []
    out["anachronisms"] = [e for e in out["edges"] if yr.get(e["to"]) and yr.get(e["from"])
                           and yr[e["to"]] > yr[e["from"]]]
    # independent: sources that cite (directly or not) no other source of this thread
    out["independent"] = sum(1 for n in g.nodes if not any(m != n for m in nx.descendants(g, n)))
    for s in out["sources"]:
        s["cites"] = sorted(g.successors(s["doc"]))
        s["cited_by"] = sorted(g.predecessors(s["doc"]))


def describe(lin: dict, limit: int = 25) -> str:
    """Plain text for the CLI and the agent tool."""
    head = (f"Claim{' thread ' + str(lin['thread_id']) if lin['thread_id'] else ''}: {lin['title']}\n"
            f"{len(lin['claims'])} wording(s) · {len(lin['sources'])} source(s) · asserted {lin['counts']['asserts']}, "
            f"disputed {lin['counts']['disputes']}, mentioned {lin['counts']['mentions']}")
    lines = [head]
    if lin["earliest_year"]:
        first = [s for s in lin["sources"] if s["doc"] in lin["earliest"]]
        lines.append(f"Earliest attestation: {lin['earliest_year']} ({first[0]['date_basis']}) — " +
                     "; ".join(f"{s['title']} [doc {s['doc']}]" for s in first[:3]))
    if lin["independent"] is not None:
        lines.append(f"Independent attestations: {lin['independent']} of {len(lin['sources'])} "
                     f"(sources citing no other source of this claim; only citations found in the evidence count)")
    for e in lin["edges"][:10]:
        lines.append(f"  doc {e['from']} cites doc {e['to']} — {e['how']} ({e['confidence']}): {e['detail'][:90]}")
    for cyc in lin["cycles"][:5]:
        lines.append("  CIRCULAR: " + " → ".join(f"doc {d}" for d in cyc + cyc[:1]))
    for e in lin["anachronisms"][:5]:
        lines.append(f"  doc {e['from']} cites doc {e['to']}, which is dated later (an edition date?)")
    lines.append("Sources, oldest first (dates are approximate):")
    for s in lin["sources"][:limit]:
        who = ", ".join(f"{a['name']} ({a['stance']})" for a in s["actors"][:3])
        q = next((i["quote"] for i in s["items"] if i["quote"]), "")
        lines.append(f"  {s['year'] or '????'} · {s['title'][:70]} [doc {s['doc']}] · {s['asserts']} assert, "
                     f"{s['disputes']} dispute{(' · ' + who) if who else ''}\n      “{q[:160]}”")
    if len(lin["sources"]) > limit:
        lines.append(f"  … and {len(lin['sources']) - limit} more source(s)")
    return "\n".join(lines)


async def list_threads(repo, q: str | None = None, order: str = "sources", limit: int = 50) -> list[dict]:
    await ensure_tables(repo)
    col = {"sources": "n_sources", "disputed": "n_disputes", "asserted": "n_asserts", "oldest": "earliest_year"}[order]
    direction = "ASC NULLS LAST" if order == "oldest" else "DESC"
    async with repo.db.acquire() as c:
        if q:
            rows = await c.fetch(
                f"SELECT DISTINCT t.* FROM claim_threads t JOIN claim_thread_members m ON m.thread_id=t.id "
                f"JOIN entities e ON e.id=m.entity_id WHERE e.name ILIKE '%' || $1 || '%' ORDER BY t.{col} {direction} "
                f"LIMIT $2", q, limit)
        else:
            rows = await c.fetch(f"SELECT * FROM claim_threads ORDER BY {col} {direction} LIMIT $1", limit)
    return [dict(r) for r in rows]


async def search_claims(repo, q: str, limit: int = 50) -> list[dict]:
    """Single claims (in a thread or not) whose wording matches."""
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        return [dict(r) for r in await c.fetch(
            "SELECT e.id, e.name, m.thread_id, (SELECT count(*) FROM relations r WHERE r.src_id=e.id OR r.dst_id=e.id) "
            "AS n FROM entities e LEFT JOIN claim_thread_members m ON m.entity_id=e.id WHERE e.type='claim' AND "
            "e.name ILIKE '%' || $1 || '%' ORDER BY n DESC LIMIT $2", q, limit)]


# ------------------------------------------------------------------ agent tool
from .tools import ToolContext, ToolError, tool  # noqa: E402


@tool("claim_lineage", "Trace a claim back to its sources: every document that asserts, disputes or mentions it "
      "(rewordings of the same claim are grouped into one thread), oldest first, with who said it, the earliest "
      "attestation, citation links between the sources (only where the evidence shows one), circular sourcing, and "
      "how many attestations are independent. Dates are approximate (publication year; for official records, the "
      "record's own date where its first pages give one). Give a thread id, a claim entity id, or words of the claim.",
      {"claim": {"type": "string", "description": "Thread id, claim entity id, or words of the claim"},
       "limit": {"type": "integer", "description": "How many sources to list (default 25)"}},
      required=["claim"], summary_keys=("claim",))
async def claim_lineage(ctx: ToolContext, claim: str, limit: int = 25) -> str:
    try:
        lin = await lineage(ctx.repo, claim)
    except ValueError as exc:
        raise ToolError(str(exc))
    return describe(lin, limit=max(1, min(int(limit or 25), 100)))
