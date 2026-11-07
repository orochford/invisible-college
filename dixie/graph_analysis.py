"""Communities and brokers in the research graph.

Builds an analysis graph of people, organisations and programmes (events and documents optional), weighted by
how many relations and how many distinct documents tie two entities. Catch-all and description entities are
left out and listed. Louvain finds the communities (fixed seed; a few other seeds measure how stable membership
is); the small model names each larger community from its members and the documents that tie them. Brokers are
ranked by sampled betweenness and by their participation coefficient across communities; each bridge keeps the
relation and quote that makes it.

Results are written to graph_community_runs / graph_communities / entity_community; the rest of the graph is
only read.
"""
from __future__ import annotations

import json
import re
import time
from collections import Counter, defaultdict

from .graph_audit import check_entity, is_description

DEFAULT_TYPES = ("person", "org", "program")
KNOWN_CATCHALLS = ("U.S. Navy F/A-18F pilot", "Al Taqaddum Object Sighting", "The Al Taqaddum Object")
MIN_NAMED = 5            # communities of at least this many members get a name from the model
NAME_TOP = 40            # ...at most this many of them
BETWEENNESS_K = 500      # sampled sources for betweenness
SEEDS = (0, 1, 2, 3, 4)  # seed 0 is kept; the others measure stability

NAME_PROMPT = """These are communities found in a research graph about UFO/UAP history (people, organisations and \
programmes linked by relations quoted from documents). For each numbered community, give a short descriptive \
name (3-8 words) from what its members have in common, and one plain sentence saying what ties them. Describe \
only what the members and documents show; no speculation or judgement.

{items}

Reply with JSON only: {{"1": {{"name": "...", "summary": "..."}}, "2": ...}}"""


async def ensure_tables(repo) -> None:
    async with repo.db.acquire() as c:
        await c.execute("""
            CREATE TABLE IF NOT EXISTS graph_community_runs (
                id SERIAL PRIMARY KEY, created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
                method TEXT NOT NULL, params JSONB NOT NULL DEFAULT '{}'::jsonb, modularity REAL, stability REAL,
                n_nodes INTEGER, n_edges INTEGER, excluded JSONB NOT NULL DEFAULT '[]'::jsonb, runtime_s REAL);
            CREATE TABLE IF NOT EXISTS graph_communities (
                run_id INTEGER NOT NULL REFERENCES graph_community_runs(id) ON DELETE CASCADE,
                cid INTEGER NOT NULL, name TEXT, summary TEXT, size INTEGER NOT NULL,
                top_members JSONB NOT NULL DEFAULT '[]'::jsonb, key_docs JSONB NOT NULL DEFAULT '[]'::jsonb,
                links JSONB NOT NULL DEFAULT '[]'::jsonb, stability REAL, PRIMARY KEY (run_id, cid));
            CREATE TABLE IF NOT EXISTS entity_community (
                run_id INTEGER NOT NULL REFERENCES graph_community_runs(id) ON DELETE CASCADE,
                entity_id INTEGER NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
                cid INTEGER NOT NULL, role TEXT NOT NULL, strength REAL, participation REAL, betweenness REAL,
                bridges JSONB NOT NULL DEFAULT '[]'::jsonb, PRIMARY KEY (run_id, entity_id));
            CREATE INDEX IF NOT EXISTS entity_community_entity ON entity_community(entity_id);""")


HEAD = re.compile(r"^(the|a|an|this|that|these|those|unnamed|unidentified|anonymous|unknown|subject|witness|"
                  r"person|individual|redacted|some|several|two|three|four|other)\b", re.I)
TITLES = {"dr", "mr", "mrs", "ms", "miss", "prof", "professor", "col", "colonel", "capt", "captain", "maj", "major",
          "gen", "general", "lt", "lieutenant", "sgt", "sergeant", "adm", "admiral", "cdr", "commander", "sen",
          "senator", "rep", "rev", "father", "sir", "dame", "cpl", "pvt", "officer", "agent", "deputy", "chief"}


def _proper_words(name: str) -> list[str]:
    from .graph_audit import GENERIC_WORDS
    return [w for w in re.findall(r"[A-Za-zÀ-ÿ][\w'’-]*", name)
            if w[:1].isupper() and w.lower().rstrip(".") not in TITLES and w.lower() not in GENERIC_WORDS]


def exclusion_reason(e: dict) -> str | None:
    """Why an entity is left out of the analysis graph, or None."""
    name = (e["name"] or "").strip()
    if name in KNOWN_CATCHALLS:
        return "known catch-all"
    if is_description(name) or (HEAD.match(name) and not _proper_words(HEAD.sub("", name))):
        return "a description, not a name"
    proper = _proper_words(name)
    if not proper:
        return "a description, not a name"
    single = len(proper) == 1 and not re.search(r"[A-Z]{2,}", name)      # acronyms (NICAP, AARO) are fine
    if e["type"] == "person" and single and len(proper[0]) < 5:
        return "single short name (ambiguous)"
    if single and any(p["kind"].startswith("catch-all") for p in check_entity(e)):
        return "catch-all (many unrelated names)"
    return None


async def load(repo, types=DEFAULT_TYPES) -> tuple[dict, dict, list[dict]]:
    """(nodes {id: {name, type, degree}}, edges {(a, b): {rels, docs, weight, rel_ids}}, excluded [..])"""
    types = list(types)
    async with repo.db.acquire() as c:
        ents = await c.fetch(
            "SELECT e.id, e.name, e.type, e.aliases, (SELECT count(*) FROM relations r WHERE r.src_id=e.id OR "
            "r.dst_id=e.id) AS degree FROM entities e WHERE e.type = ANY($1::text[])", types)
        rows = await c.fetch(
            "SELECT r.id, r.src_id, r.dst_id, array_agg(DISTINCT v.document_id) FILTER (WHERE v.document_id IS NOT "
            "NULL) AS docs FROM relations r JOIN entities a ON a.id=r.src_id JOIN entities b ON b.id=r.dst_id "
            "LEFT JOIN evidence v ON v.relation_id=r.id WHERE a.type = ANY($1::text[]) AND b.type = ANY($1::text[]) "
            "AND r.src_id <> r.dst_id GROUP BY r.id", types)
    nodes, excluded = {}, []
    for e in ents:
        d = dict(e)
        why = exclusion_reason(d)
        if why:
            if d["degree"]:
                excluded.append({"id": d["id"], "name": d["name"], "type": d["type"], "degree": d["degree"],
                                 "why": why})
            continue
        nodes[d["id"]] = {"name": d["name"], "type": d["type"], "degree": d["degree"]}
    edges: dict = {}
    for r in rows:
        a, b = sorted((r["src_id"], r["dst_id"]))
        if a not in nodes or b not in nodes:
            continue
        slot = edges.setdefault((a, b), {"rels": 0, "docs": set(), "rel_ids": []})
        slot["rels"] += 1
        slot["docs"].update(r["docs"] or [])
        slot["rel_ids"].append(r["id"])
    for s in edges.values():
        s["docs"] = sorted(s["docs"])
        s["weight"] = s["rels"] + len(s["docs"])
    excluded.sort(key=lambda x: -x["degree"])
    return nodes, edges, excluded


def build_graph(nodes: dict, edges: dict):
    import networkx as nx
    g = nx.Graph()
    for (a, b), s in edges.items():
        g.add_edge(a, b, weight=float(s["weight"]), distance=1.0 / s["weight"])
    return g


def stability(base: list[set], others: list[list[set]]) -> tuple[float, dict[int, float]]:
    """For each base community (index), the mean over other seeds of the best Jaccard overlap with any
    community there; overall = size-weighted mean."""
    per: dict[int, float] = {}
    for i, comm in enumerate(base):
        scores = []
        for part in others:
            best = 0.0
            for other in part:
                inter = len(comm & other)
                if inter:
                    best = max(best, inter / len(comm | other))
            scores.append(best)
        per[i] = sum(scores) / len(scores) if scores else 1.0
    total = sum(len(c) for c in base) or 1
    return sum(per[i] * len(c) for i, c in enumerate(base)) / total, per


def participation(g, member: dict[int, int]) -> dict[int, float]:
    """1 - sum over communities of (weight to that community / total weight)^2."""
    out = {}
    for n in g.nodes:
        by = Counter()
        tot = 0.0
        for m, d in g[n].items():
            by[member[m]] += d["weight"]
            tot += d["weight"]
        out[n] = 1.0 - sum((w / tot) ** 2 for w in by.values()) if tot else 0.0
    return out


async def _bridge_evidence(repo, rel_ids: list[int]) -> dict | None:
    async with repo.db.acquire() as c:
        r = await c.fetchrow(
            "SELECT r.id, r.rel, s.name AS src, d.name AS dst, v.quote, v.document_id, v.page_idx, doc.title "
            "FROM relations r JOIN entities s ON s.id=r.src_id JOIN entities d ON d.id=r.dst_id "
            "LEFT JOIN evidence v ON v.relation_id=r.id AND v.quote <> '' LEFT JOIN documents doc ON doc.id=v.document_id "
            "WHERE r.id = ANY($1::int[]) ORDER BY (v.quote IS NULL), length(v.quote) DESC LIMIT 1", rel_ids)
    return dict(r) if r else None


async def name_communities(repo, comms: list[dict], model: str = "small", progress=None) -> None:
    from . import llm
    from .graph_tools import _json_object
    todo = [c for c in comms if c["size"] >= MIN_NAMED][:NAME_TOP]
    if not todo:
        return
    ref = await llm.resolve(repo, model)
    for i in range(0, len(todo), 8):
        chunk = todo[i:i + 8]
        items = "\n\n".join(
            f"{n}. members ({c['size']}): " + "; ".join(f"{m['name']} ({m['type']})" for m in c["top_members"][:12])
            + ("\n   documents that tie them: " + "; ".join(d["title"][:90] for d in c["key_docs"][:5])
               if c["key_docs"] else "")
            for n, c in enumerate(chunk, 1))
        try:
            raw = await llm._retry(lambda: llm.complete(
                ref, [{"role": "user", "content": NAME_PROMPT.format(items=items)}], temperature=0, max_tokens=12000,
                usage_meta=("graph_communities", None, None)), attempts=3, base=10)
            ans = _json_object(raw) if raw and raw.strip() else {}
        except Exception as exc:
            ans = {}
            if progress:
                await progress(f"  naming failed for communities {i + 1}-{i + len(chunk)}: {type(exc).__name__}")
        for n, c in enumerate(chunk, 1):
            a = ans.get(str(n)) if isinstance(ans.get(str(n)), dict) else {}
            c["name"] = (str(a.get("name") or "").strip()[:120]) or None
            c["summary"] = (str(a.get("summary") or "").strip()[:400]) or None


async def build(repo, types=DEFAULT_TYPES, model: str = "small", name: bool = True, progress=None,
                k: int = BETWEENNESS_K, keep_runs: int = 3) -> dict:
    """Compute communities and brokers and store them as a new run. Returns a summary."""
    import networkx as nx
    from networkx.algorithms.community import louvain_communities, modularity

    async def say(m):
        if progress:
            await progress(m)
    t0 = time.monotonic()
    await ensure_tables(repo)
    nodes, edges, excluded = await load(repo, types)
    g = build_graph(nodes, edges)
    await say(f"analysis graph: {g.number_of_nodes():,} entities, {g.number_of_edges():,} ties "
              f"({len(excluded):,} linked entities left out)")
    parts = [louvain_communities(g, weight="weight", seed=s, resolution=1.0) for s in SEEDS]
    base = sorted(parts[0], key=len, reverse=True)
    mod = modularity(g, base, weight="weight")
    stab, per = stability(base, parts[1:])
    member = {n: i for i, c in enumerate(base) for n in c}
    await say(f"{len(base):,} communities, modularity {mod:.3f}, membership stability {stab:.2f} "
              f"over {len(SEEDS) - 1} other seeds")
    kk = min(k, g.number_of_nodes())
    btw = nx.betweenness_centrality(g, k=kk, weight="distance", seed=0, normalized=True) if kk else {}
    part = participation(g, member)
    strength = dict(g.degree(weight="weight"))

    # communities: top members, key documents, links to other communities
    comms = []
    cross: dict[tuple[int, int], float] = defaultdict(float)
    for (a, b), s in edges.items():
        ca, cb = member.get(a), member.get(b)
        if ca is not None and cb is not None and ca != cb:
            cross[tuple(sorted((ca, cb)))] += s["weight"]
    for i, c in enumerate(base):
        top = sorted(c, key=lambda n: -strength.get(n, 0))
        docs = Counter()
        for (a, b), s in edges.items():
            if a in c and b in c:
                docs.update(s["docs"])
        comms.append({"cid": i, "size": len(c), "stability": per[i],
                      "top_members": [{"id": n, "name": nodes[n]["name"], "type": nodes[n]["type"],
                                       "strength": strength.get(n, 0)} for n in top[:25]],
                      "doc_counts": docs.most_common(8), "key_docs": [], "name": None, "summary": None,
                      "links": sorted([{"cid": (y if x == i else x), "weight": w} for (x, y), w in cross.items()
                                       if i in (x, y)], key=lambda l: -l["weight"])[:12]})
    doc_ids = {d for cm in comms[:NAME_TOP * 2] for d, _ in cm["doc_counts"]}
    async with repo.db.acquire() as conn:
        titles = {r["id"]: r["title"] for r in await conn.fetch(
            "SELECT id, title FROM documents WHERE id = ANY($1::int[])", list(doc_ids))}
    for cm in comms:
        cm["key_docs"] = [{"id": d, "title": titles.get(d, f"document {d}"), "links": n}
                          for d, n in cm.pop("doc_counts") if d in titles]
    if name:
        await say("naming the larger communities…")
        await name_communities(repo, comms, model, progress)

    # roles and bridges
    ranked = sorted(g.nodes, key=lambda n: -btw.get(n, 0))
    top_btw = set(ranked[:max(50, len(ranked) // 100)])
    core = {n for cm in comms for n in [m["id"] for m in cm["top_members"][:5]]}
    rows = []
    bridge_rows = []
    for n in g.nodes:
        role = "core" if n in core else "member"
        bridges = []
        if n in top_btw and part.get(n, 0) >= 0.3:
            role = "bridge"
            own = member[n]
            by = defaultdict(list)
            for m, d in g[n].items():
                if member[m] != own:
                    by[member[m]].append((d["weight"], m))
            for other, lst in sorted(by.items(), key=lambda kv: -sum(w for w, _ in kv[1]))[:3]:
                w, via = max(lst)
                ev = await _bridge_evidence(repo, edges[tuple(sorted((n, via)))]["rel_ids"])
                bridges.append({"to_cid": other, "via": via, "via_name": nodes[via]["name"], "weight": w,
                                "evidence": ev})
            bridge_rows.append(n)
        rows.append((n, member[n], role, float(strength.get(n, 0)), float(part.get(n, 0)), float(btw.get(n, 0)),
                     json.dumps(bridges, default=str)))
    runtime = time.monotonic() - t0
    params = {"types": list(types), "weight": "relations + distinct documents", "louvain_seed": SEEDS[0],
              "resolution": 1.0, "betweenness_k": kk, "betweenness_weight": "1/weight",
              "stability_seeds": list(SEEDS[1:]), "bridge_rule": "top 1% betweenness (min 50) and participation >= 0.3"}
    async with repo.db.acquire() as conn:
        async with conn.transaction():
            run = await conn.fetchval(
                "INSERT INTO graph_community_runs(method,params,modularity,stability,n_nodes,n_edges,excluded,runtime_s)"
                " VALUES('louvain',$1::jsonb,$2,$3,$4,$5,$6::jsonb,$7) RETURNING id", json.dumps(params), mod, stab,
                g.number_of_nodes(), g.number_of_edges(), json.dumps(excluded[:500]), runtime)
            await conn.executemany(
                "INSERT INTO graph_communities(run_id,cid,name,summary,size,top_members,key_docs,links,stability) "
                "VALUES($1,$2,$3,$4,$5,$6::jsonb,$7::jsonb,$8::jsonb,$9)",
                [(run, cm["cid"], cm["name"], cm["summary"], cm["size"], json.dumps(cm["top_members"]),
                  json.dumps(cm["key_docs"]), json.dumps(cm["links"]), cm["stability"]) for cm in comms])
            await conn.executemany(
                "INSERT INTO entity_community(run_id,entity_id,cid,role,strength,participation,betweenness,bridges) "
                "VALUES($1,$2,$3,$4,$5,$6,$7,$8::jsonb)", [(run, *r) for r in rows])
            await conn.execute("DELETE FROM graph_community_runs WHERE id NOT IN (SELECT id FROM graph_community_runs "
                               "ORDER BY id DESC LIMIT $1)", keep_runs)
    brokers = sorted(bridge_rows, key=lambda n: -btw.get(n, 0))[:10]
    return {"run": run, "nodes": g.number_of_nodes(), "edges": g.number_of_edges(), "communities": len(base),
            "modularity": mod, "stability": stab, "excluded": len(excluded), "runtime_s": runtime,
            "top": [{"cid": c["cid"], "name": c["name"], "size": c["size"], "stability": c["stability"]}
                    for c in comms[:10]],
            "brokers": [{"id": n, "name": nodes[n]["name"], "betweenness": btw.get(n, 0),
                         "participation": part.get(n, 0)} for n in brokers]}


async def latest_run(c) -> dict | None:
    if not await c.fetchval("SELECT to_regclass('graph_community_runs') IS NOT NULL"):
        return None
    r = await c.fetchrow("SELECT * FROM graph_community_runs ORDER BY id DESC LIMIT 1")
    return dict(r) if r else None


async def entity_info(c, entity_id: int) -> dict | None:
    """The entity's community and role in the latest run, for its graph page."""
    run = await latest_run(c)
    if not run:
        return None
    r = await c.fetchrow(
        "SELECT ec.*, gc.name AS cname, gc.size FROM entity_community ec JOIN graph_communities gc "
        "ON gc.run_id=ec.run_id AND gc.cid=ec.cid WHERE ec.run_id=$1 AND ec.entity_id=$2", run["id"], entity_id)
    if not r:
        return None
    d = dict(r)
    d["bridges"] = json.loads(d["bridges"]) if isinstance(d["bridges"], str) else d["bridges"]
    if d["bridges"]:
        names = {x["cid"]: x["name"] for x in await c.fetch(
            "SELECT cid, name FROM graph_communities WHERE run_id=$1 AND cid = ANY($2::int[])", run["id"],
            [b["to_cid"] for b in d["bridges"]])}
        for b in d["bridges"]:
            b["to_name"] = names.get(b["to_cid"])
    return d


async def overview(c, communities: int = 60, brokers: int = 40) -> dict | None:
    run = await latest_run(c)
    if not run:
        return None
    load_j = lambda v: json.loads(v) if isinstance(v, str) else v
    comms = [dict(r) for r in await c.fetch(
        "SELECT * FROM graph_communities WHERE run_id=$1 ORDER BY size DESC LIMIT $2", run["id"], communities)]
    for cm in comms:
        for k in ("top_members", "key_docs", "links"):
            cm[k] = load_j(cm[k])
    names = {r["cid"]: r["name"] for r in await c.fetch(
        "SELECT cid, name FROM graph_communities WHERE run_id=$1", run["id"])}
    brk = [dict(r) for r in await c.fetch(
        "SELECT ec.*, e.name, e.type FROM entity_community ec JOIN entities e ON e.id=ec.entity_id "
        "WHERE ec.run_id=$1 AND ec.role='bridge' ORDER BY ec.betweenness DESC LIMIT $2", run["id"], brokers)]
    for b in brk:
        b["bridges"] = load_j(b["bridges"])
        b["cname"] = names.get(b["cid"])
        for x in b["bridges"]:
            x["to_name"] = names.get(x["to_cid"])
    run["params"] = load_j(run["params"])
    run["excluded"] = load_j(run["excluded"])
    return {"run": run, "communities": comms, "brokers": brk, "names": names}


def label(cm: dict) -> str:
    return cm.get("name") or (", ".join(m["name"] for m in cm["top_members"][:3]) if cm.get("top_members")
                              else f"community {cm['cid']}")


__all__ = ["build", "overview", "entity_info", "exclusion_reason", "stability", "participation", "label", "re"]
