"""Graph explorer for the web UI: search the research graph, open an entity with its relations, the quotes
behind them (each linked into the page view) and its neighbourhood, and see audit warnings for bad merges.

  /graph?q=&type=                 search by name or alias; with no query, the most connected entities per type
  /graph/entity/<id>              one entity: names, warnings, relations by type, evidence, neighbourhood, news
  /graph/entity/<id>/rel.json     more of one relation group (?rel=&dir=out|in&offset=)
  /graph/entity/<id>/evidence.json   more evidence quotes (?offset=, or ?relation=<id> for one relation)

Read-only. Large entities (thousands of links) show counts and the first rows of each group, with "more".
"""
from __future__ import annotations

import asyncio
import json
import time

from .assets import asset
from .pageview import STYLE, _h

PAGE = ("graph", "Graph", "People, organisations, places and cases, with the quotes behind every link.")

GROUP_ROWS = 12          # rows per relation group before "more"
EVIDENCE_ROWS = 25
NEIGHBOURS = 40
_cache: dict[str, tuple[float, object]] = {}


# ------------------------------------------------------------------ data
async def _types(c) -> list[tuple[str, int]]:
    hit = _cache.get("types")
    if hit and time.monotonic() - hit[0] < 300:
        return hit[1]  # type: ignore[return-value]
    rows = [(r["type"], r["n"]) for r in await c.fetch("SELECT type, count(*) n FROM entities GROUP BY 1 ORDER BY 2 DESC")]
    _cache["types"] = (time.monotonic(), rows)
    return rows


async def top_per_type(c, per_type: int = 10, type_: str | None = None) -> list[dict]:
    """The most connected entities of each type (cached for five minutes; the global count takes a moment)."""
    key = f"top:{per_type}:{type_}"
    hit = _cache.get(key)
    if hit and time.monotonic() - hit[0] < 300:
        return hit[1]  # type: ignore[return-value]
    rows = await c.fetch(
        "WITH d AS (SELECT id, count(*) n FROM (SELECT src_id id FROM relations UNION ALL "
        "           SELECT dst_id FROM relations) x GROUP BY id), "
        "r AS (SELECT e.id, e.name, e.type, coalesce(array_length(e.aliases, 1), 0) aliases, d.n degree, "
        "      row_number() OVER (PARTITION BY e.type ORDER BY d.n DESC, e.name) k "
        "      FROM entities e JOIN d ON d.id=e.id WHERE ($2::text IS NULL OR e.type=$2)) "
        "SELECT id, name, type, aliases, degree FROM r WHERE k <= $1 ORDER BY type, degree DESC",
        per_type, type_)
    out = [dict(r) for r in rows]
    _cache[key] = (time.monotonic(), out)
    return out


# ------------------------------------------------------------------ outliers
RECENT_DAYS = 14         # "rising": quotes added within this many days
OUTLIER_TTL = 600        # seconds the outlier lists are kept before a background refresh
OUTLIER_ROWS = 10        # per list with all types; OUTLIER_TYPE_ROWS when filtered to one type
OUTLIER_TYPE_ROWS = 25
AUDIT_CANDIDATES = 1200  # the most connected entities with 2+ aliases that the merge audit checks
_tasks: dict[int, "object"] = {}

# (key, title, one line on what it measures, hue token, types left out of the all-types list)
MEASURES = [
    ("wide", "Widely cited, thinly linked",
     "Named in many documents (and collections) but tied to few other entities: it comes up more often "
     "than the graph shows.", "--hue-2", {"date"}),
    ("single", "Single source",
     "Quoted many times, every time in the same document: nothing elsewhere corroborates it yet.",
     "--hue-1", {"date", "document"}),
    ("rising", "Rising",
     f"Most of its quotes were added in the last {RECENT_DAYS} days: new material is pulling it in.", "--hue-3", set()),
    ("time", "Odd time spread for its type",
     "Dated links over many more decades than is usual for its type; a person active over a century is "
     "probably two people merged.", "--hue-4", {"document"}),
    ("bridge", "Between communities",
     "Ties spread evenly over several communities of the community analysis, out of proportion to its "
     "number of links: a go-between for groups that otherwise don't meet.", "--hue-2", set()),
    ("loose", "Loose ends",
     "Quoted or described at length but linked to at most one other entity: a lead nobody followed.",
     "--hue-1", {"date"}),
    ("merge", "Possible bad merges",
     "Names the graph audit thinks belong to different people or things; the entity page shows the "
     "warning and lets you split it.", "--bad", set()),
]

OUTLIER_SQL = """
WITH ed AS (
  SELECT x.eid, v.document_id doc, count(*) n,
         count(*) FILTER (WHERE v.created_at > now() - make_interval(days => $1)) nr
  FROM evidence v LEFT JOIN relations r ON r.id = v.relation_id
  CROSS JOIN LATERAL unnest(CASE WHEN v.entity_id IS NOT NULL THEN ARRAY[v.entity_id]
    WHEN r.src_id = r.dst_id THEN ARRAY[r.src_id] ELSE ARRAY[r.src_id, r.dst_id] END) x(eid)
  GROUP BY 1, 2),
ev AS (
  SELECT eid, sum(n)::int nev, count(doc)::int ndocs, count(DISTINCT d.collection_id)::int ncoll,
         sum(nr)::int nrecent, (array_agg(doc ORDER BY n DESC, doc))[1] top_doc
  FROM ed LEFT JOIN documents d ON d.id = ed.doc GROUP BY eid),
dg AS (
  SELECT id, count(*)::int degree FROM (SELECT src_id id FROM relations UNION ALL
    SELECT dst_id FROM relations WHERE dst_id <> src_id) x GROUP BY id),
yr AS (
  SELECT x.eid, min(d.y)::int y0, max(d.y)::int y1, count(DISTINCT d.y)::int ny, count(DISTINCT d.y / 10)::int nd
  FROM relations r CROSS JOIN LATERAL (VALUES (r.src_id), (r.dst_id)) x(eid)
  CROSS JOIN LATERAL (SELECT substring(f FROM '^[12][0-9]{3}')::int y FROM unnest(ARRAY[r.date_from, r.date_to]) f) d
  WHERE d.y BETWEEN 1800 AND 2035 GROUP BY 1)
SELECT e.id, e.type, length(e.description) dlen, cardinality(e.aliases) naliases,
  e.created_at > now() - make_interval(days => $1) AS new,
  coalesce(dg.degree, 0) degree, coalesce(ev.nev, 0) nev, coalesce(ev.ndocs, 0) ndocs, coalesce(ev.ncoll, 0) ncoll,
  coalesce(ev.nrecent, 0) nrecent, ev.top_doc, yr.y0, yr.y1, coalesce(yr.ny, 0) ny, coalesce(yr.nd, 0) nd
FROM entities e LEFT JOIN dg ON dg.id = e.id LEFT JOIN ev ON ev.eid = e.id LEFT JOIN yr ON yr.eid = e.id
"""


def _plural(n: int, word: str) -> str:
    return f"{n:,} {word}{'' if n == 1 else 's'}"


def rank_outliers(stats: list[dict], merges: list[dict] | None = None, bridges: list[dict] | None = None) -> dict:
    """Each measure's candidates, best first: {key: [{id, type, n, unit, why, ...}]} (all of them, not cut)."""
    import statistics
    by = {s["id"]: s for s in stats}
    out: dict[str, list[dict]] = {}

    def item(s, n, unit, why, **kw):
        return {"id": s["id"], "type": s["type"], "n": n, "unit": unit, "why": why, **kw}

    wide = [s for s in stats if s["ndocs"] >= 4 and s["ndocs"] > 2 * s["degree"]]
    wide.sort(key=lambda s: (-s["ndocs"] * max(1, s["ncoll"]) / (s["degree"] + 1), -s["ndocs"], s["id"]))
    out["wide"] = [item(s, s["ndocs"], "documents", f'{_plural(s["ncoll"], "collection")} · only '
                        f'{_plural(s["degree"], "link")}') for s in wide]

    single = [s for s in stats if s["ndocs"] == 1 and s["nev"] >= 8]
    single.sort(key=lambda s: (-s["nev"], s["id"]))
    out["single"] = [item(s, s["nev"], "quotes", "all in one document", doc=s["top_doc"]) for s in single]

    rising = [s for s in stats if s["nrecent"] >= 3 and s["nrecent"] >= 0.6 * s["nev"]]
    rising.sort(key=lambda s: (-s["nrecent"], s["id"]))
    out["rising"] = [item(s, s["nrecent"], "new quotes", (f'of {s["nev"]:,} in all' if s["nrecent"] < s["nev"]
                                                          else "all of its quotes")
                          + (" · new entity" if s["new"] else "")) for s in rising]

    # decades with dated links, as a z-score within the type: unusual for a person, normal for a country
    spread: dict[str, list[int]] = {}
    for s in stats:
        if s["ny"]:
            spread.setdefault(s["type"], []).append(s["nd"])
    norm = {t: (statistics.fmean(v), statistics.pstdev(v) or 1.0) for t, v in spread.items() if len(v) >= 5}
    timed = [(s, (s["nd"] - norm[s["type"]][0]) / norm[s["type"]][1]) for s in stats
             if s["ny"] >= 3 and s["nd"] >= 3 and s["type"] in norm]
    timed = [(s, z) for s, z in timed if z >= 2]
    timed.sort(key=lambda x: (-x[1], x[0]["id"]))
    out["time"] = [item(s, s["nd"], "decades", f'{s["y0"]}–{s["y1"]}; a typical {s["type"]} spans '
                        f'{norm[s["type"]][0]:.1f} decades') for s, z in timed]

    loose = [s for s in stats if s["degree"] <= 1 and (s["nev"] >= 3 or s["dlen"] >= 80)]
    loose.sort(key=lambda s: (-s["nev"], -s["dlen"], s["id"]))
    out["loose"] = [item(s, s["nev"], "quotes", _plural(s["degree"], "link") + (" · described" if s["dlen"] >= 80 else ""),
                         desc=True) for s in loose]

    import math
    brs = [b for b in (bridges or []) if b["id"] in by]
    brs.sort(key=lambda b: (-b["participation"] / math.log10(by[b["id"]]["degree"] + 10), b["id"]))
    out["bridge"] = [item(by[b["id"]], by[b["id"]]["degree"], "links", f'participation {b["participation"]:.2f}') for b in brs]
    out["merge"] = [item(by[m["id"]], by[m["id"]]["degree"], "links", m["why"], warn=True)
                    for m in (merges or []) if m["id"] in by]
    return out


def cut_outliers(ranked: dict) -> dict:
    """The top of each list for all types (leaving out each measure's dull types) and for each single type."""
    skip = {k: s for k, _, _, _, s in MEASURES}
    res = {}
    for k, xs in ranked.items():
        by_type: dict[str, list] = {}
        for x in xs:
            lst = by_type.setdefault(x["type"], [])
            if len(lst) < OUTLIER_TYPE_ROWS:
                lst.append(x)
        res[k] = {"all": [x for x in xs if x["type"] not in skip.get(k, set())][:OUTLIER_ROWS], "by_type": by_type,
                  "total": len(xs)}
    return res


async def _merge_candidates(c, stats: list[dict]) -> list[dict]:
    """Run the graph audit's name checks over the most connected entities with two or more aliases."""
    from .graph_audit import check_entity
    deg = {s["id"]: s["degree"] for s in stats if s["naliases"] >= 2}
    ids = sorted(deg, key=lambda i: -deg[i])[:AUDIT_CANDIDATES]
    rows = [dict(r) for r in await c.fetch("SELECT id, name, type, aliases FROM entities WHERE id = ANY($1::int[])", ids)]
    weight = {"different surnames": 3, "catch-all": 3, "unrelated aliases": 3, "descriptions as aliases": 1}

    def run():
        found = []
        for r in rows:
            try:
                probs = check_entity(r)
            except Exception:
                continue
            if probs:
                w = max(weight.get(p["kind"], 2) for p in probs)
                if w >= 2:       # aliases that are mere descriptions are too common to be an outlier
                    found.append({"id": r["id"], "score": deg[r["id"]] * w, "why": "; ".join(p["kind"] for p in probs)})
        found.sort(key=lambda f: (-f["score"], f["id"]))
        return found
    return await asyncio.to_thread(run)


async def _bridges(c) -> list[dict]:
    if not await c.fetchval("SELECT to_regclass('public.entity_community') IS NOT NULL"):
        return []
    rows = await c.fetch(
        "SELECT entity_id id, participation FROM entity_community "
        "WHERE run_id = (SELECT max(run_id) FROM entity_community) AND role = 'bridge'")
    return [{"id": r["id"], "participation": r["participation"] or 0.0} for r in rows]


async def compute_outliers(db) -> dict:
    """Every outlier list, with names and document titles for the rows shown. Read-only; a few seconds on 100k entities."""
    t0 = time.monotonic()
    async with db.acquire() as c:
        async with c.transaction(readonly=True):
            await c.execute("SET LOCAL jit = off; SET LOCAL work_mem = '64MB'")
            stats = [dict(r) for r in await c.fetch(OUTLIER_SQL, RECENT_DAYS)]
        t1 = time.monotonic()
        merges = await _merge_candidates(c, stats)
        bridges = await _bridges(c)
        lists = cut_outliers(rank_outliers(stats, merges, bridges))
        ids, docs = set(), set()
        for v in lists.values():
            for x in v["all"] + [y for ys in v["by_type"].values() for y in ys]:
                ids.add(x["id"])
                if x.get("doc"):
                    docs.add(x["doc"])
        ents = {r["id"]: dict(r) for r in await c.fetch(
            "SELECT id, name, type, left(description, 160) description FROM entities WHERE id = ANY($1::int[])", list(ids))}
        titles = {r["id"]: r["title"] for r in await c.fetch(
            "SELECT id, title FROM documents WHERE id = ANY($1::int[])", list(docs))}
    return {"lists": lists, "ents": ents, "titles": titles, "at": time.time(),
            "secs": {"stats": round(t1 - t0, 2), "total": round(time.monotonic() - t0, 2)}}


async def outliers(db, wait: bool = True, timeout: float | None = None) -> dict | None:
    """The cached outlier lists. Stale lists are served while a refresh runs in the background; with nothing
    cached, waits for the first computation (at most `timeout` seconds; with wait=False, just starts it), and
    returns None if it isn't ready."""
    key = f"outliers:{id(db)}"
    hit = _cache.get(key)
    if hit and time.monotonic() - hit[0] < OUTLIER_TTL:
        return hit[1]  # type: ignore[return-value]
    task = _tasks.get(id(db))
    if task is None or task.done():
        async def job():
            res = await compute_outliers(db)
            _cache[key] = (time.monotonic(), res)
            return res
        task = asyncio.ensure_future(job())
        task.add_done_callback(lambda t: t.cancelled() or t.exception())   # never "exception was never retrieved"
        _tasks[id(db)] = task
    if hit:
        return hit[1]  # type: ignore[return-value]
    if not wait:
        return None
    try:
        return await asyncio.wait_for(asyncio.shield(task), timeout)
    except asyncio.TimeoutError:
        return None


async def search(c, q: str, type_: str | None = None, limit: int = 100) -> list[dict]:
    """Entities whose name or an alias contains the words, most connected first."""
    q = " ".join(q.split())
    ids = [r["id"] for r in await c.fetch(
        "SELECT e.id FROM entities e WHERE ($2::text IS NULL OR e.type=$2) AND (e.name ILIKE '%'||$1||'%' OR "
        "EXISTS (SELECT 1 FROM unnest(e.aliases) a WHERE a ILIKE '%'||$1||'%')) "
        "ORDER BY (lower(e.name)=lower($1)) DESC, length(e.name) LIMIT 600", q, type_)]
    if not ids:
        return []
    rows = await c.fetch(
        "SELECT e.id, e.name, e.type, coalesce(array_length(e.aliases, 1), 0) aliases, "
        "(SELECT count(*) FROM relations r WHERE r.src_id=e.id) + (SELECT count(*) FROM relations r WHERE r.dst_id=e.id) degree, "
        "(lower(e.name)=lower($2)) exact, "
        "(SELECT a FROM unnest(e.aliases) a WHERE a ILIKE '%'||$2||'%' AND e.name NOT ILIKE '%'||$2||'%' LIMIT 1) via "
        "FROM entities e WHERE e.id = ANY($1::int[])", ids, q)
    out = sorted((dict(r) for r in rows), key=lambda r: (not r["exact"], -r["degree"], r["name"]))
    return out[:limit]


async def entity(c, entity_id: int) -> dict | None:
    r = await c.fetchrow("SELECT id, name, type, aliases, description, attrs, wikidata_id, created_by, created_at "
                         "FROM entities WHERE id=$1", entity_id)
    if r is None:
        return None
    e = dict(r)
    e["aliases"] = list(e["aliases"] or [])
    e["attrs"] = json.loads(e["attrs"]) if isinstance(e["attrs"], str) else (e["attrs"] or {})
    return e


async def relation_groups(c, entity_id: int, per_group: int = GROUP_ROWS) -> list[dict]:
    """Relations by (rel, direction): the count and the first rows, best-evidenced first."""
    counts = await c.fetch(
        "SELECT rel, CASE WHEN src_id=$1 THEN 'out' ELSE 'in' END dir, count(*) n FROM relations "
        "WHERE (src_id=$1 OR dst_id=$1) AND src_id <> dst_id GROUP BY 1, 2 ORDER BY 3 DESC, 1", entity_id)
    rows = await _rel_rows(c, entity_id, None, None, 0, per_group, per_group_window=True)
    by: dict[tuple, list] = {}
    for r in rows:
        by.setdefault((r["rel"], r["dir"]), []).append(r)
    return [{"rel": g["rel"], "dir": g["dir"], "n": g["n"], "rows": by.get((g["rel"], g["dir"]), [])} for g in counts]


async def _rel_rows(c, entity_id: int, rel: str | None, dir_: str | None, offset: int, limit: int,
                    per_group_window: bool = False) -> list[dict]:
    base = ("SELECT r.id, r.rel, CASE WHEN r.src_id=$1 THEN 'out' ELSE 'in' END dir, o.id other_id, o.name other_name, "
            "o.type other_type, r.note, r.date_from, r.date_to, "
            "(SELECT count(*) FROM evidence v WHERE v.relation_id=r.id) sources "
            "FROM relations r JOIN entities o ON o.id = CASE WHEN r.src_id=$1 THEN r.dst_id ELSE r.src_id END "
            "WHERE (r.src_id=$1 OR r.dst_id=$1) AND r.src_id <> r.dst_id")
    if per_group_window:
        rows = await c.fetch(f"SELECT * FROM (SELECT x.*, row_number() OVER (PARTITION BY rel, dir ORDER BY sources DESC, "
                             f"other_name) k FROM ({base}) x) y WHERE k <= $2", entity_id, limit)
    else:
        rows = await c.fetch(f"SELECT * FROM ({base}) x WHERE rel=$2 AND dir=$3 ORDER BY sources DESC, other_name "
                             f"OFFSET $4 LIMIT $5", entity_id, rel, dir_, offset, limit)
    return [{k: r[k] for k in ("id", "rel", "dir", "other_id", "other_name", "other_type", "note", "date_from",
                               "date_to", "sources")} for r in rows]


async def evidence(c, entity_id: int, offset: int = 0, limit: int = EVIDENCE_ROWS,
                   relation_id: int | None = None) -> tuple[int, list[dict]]:
    """Quotes behind the entity and its relations (or one relation), with document title and page label."""
    if relation_id is not None:
        cond, args = "v.relation_id=$1 AND EXISTS (SELECT 1 FROM relations r WHERE r.id=$1 AND (r.src_id=$2 OR r.dst_id=$2))", \
            [relation_id, entity_id]
    else:
        cond, args = ("(v.entity_id=$1 OR v.relation_id IN (SELECT id FROM relations WHERE src_id=$1 OR dst_id=$1))",
                      [entity_id])
    n = await c.fetchval(f"SELECT count(*) FROM evidence v WHERE {cond}", *args)
    rows = await c.fetch(
        f"SELECT v.id, v.quote, v.url, v.document_id, v.page_idx, v.relation_id, d.title doc_title, p.label page_label, "
        f"r.rel, s.name src_name, t.name dst_name "
        f"FROM evidence v LEFT JOIN documents d ON d.id=v.document_id "
        f"LEFT JOIN doc_pages p ON p.document_id=v.document_id AND p.idx=v.page_idx "
        f"LEFT JOIN relations r ON r.id=v.relation_id LEFT JOIN entities s ON s.id=r.src_id "
        f"LEFT JOIN entities t ON t.id=r.dst_id WHERE {cond} "
        f"ORDER BY (v.quote <> '') DESC, (v.entity_id IS NOT NULL) DESC, v.document_id NULLS LAST, v.page_idx NULLS LAST, v.id "
        f"OFFSET {int(offset)} LIMIT {int(limit)}", *args)
    out = []
    for r in rows:
        d = {k: r[k] for k in ("id", "quote", "url", "document_id", "page_idx", "relation_id", "doc_title",
                               "page_label", "rel", "src_name", "dst_name")}
        out.append(d)
    return n, out


async def neighbourhood(c, entity_id: int, limit: int = NEIGHBOURS) -> dict:
    """The entity, its most strongly tied neighbours, and the links among them, for the force layout."""
    nb = await c.fetch(
        "SELECT o.id, o.name, o.type, count(*) n, array_agg(DISTINCT r.rel) rels "
        "FROM relations r JOIN entities o ON o.id = CASE WHEN r.src_id=$1 THEN r.dst_id ELSE r.src_id END "
        "WHERE (r.src_id=$1 OR r.dst_id=$1) AND r.src_id <> r.dst_id GROUP BY o.id, o.name, o.type "
        "ORDER BY count(*) DESC, o.name LIMIT $2", entity_id, limit)
    ids = [r["id"] for r in nb]
    degree = {r["id"]: r["d"] for r in await c.fetch(
        "SELECT id, (SELECT count(*) FROM relations r WHERE r.src_id=x.id) + "
        "(SELECT count(*) FROM relations r WHERE r.dst_id=x.id) d FROM unnest($1::int[]) AS x(id)", ids + [entity_id])}
    among = await c.fetch(
        "SELECT src_id, dst_id, min(rel) rel, count(*) n FROM relations WHERE src_id = ANY($1::int[]) AND "
        "dst_id = ANY($1::int[]) AND src_id <> dst_id GROUP BY src_id, dst_id", ids)
    me = await c.fetchrow("SELECT id, name, type FROM entities WHERE id=$1", entity_id)
    nodes = [{"id": me["id"], "name": me["name"], "type": me["type"], "degree": degree.get(entity_id, 0), "center": True}]
    nodes += [{"id": r["id"], "name": r["name"], "type": r["type"], "degree": degree.get(r["id"], 0)} for r in nb]
    links = [{"source": entity_id, "target": r["id"], "n": r["n"], "rel": ", ".join(sorted(r["rels"])[:4])} for r in nb]
    links += [{"source": r["src_id"], "target": r["dst_id"], "n": r["n"], "rel": r["rel"], "among": True} for r in among]
    return {"nodes": nodes, "links": links}


async def news(c, entity_id: int, limit: int = 12) -> list[dict]:
    if not await c.fetchval("SELECT to_regclass('public.rss_item_entities') IS NOT NULL"):
        return []
    rows = await c.fetch(
        "SELECT i.id, i.title, i.link, coalesce(i.published, i.created_at) at, f.title feed "
        "FROM rss_item_entities x JOIN rss_items i ON i.id=x.item_id JOIN rss_feeds f ON f.id=i.feed_id "
        "WHERE x.entity_id=$1 ORDER BY coalesce(i.published, i.created_at) DESC LIMIT $2", entity_id, limit)
    return [dict(r) for r in rows]


def warnings(e: dict) -> list[dict]:
    from .graph_audit import check_entity
    try:
        return check_entity({"name": e["name"], "type": e["type"], "aliases": e["aliases"]})
    except Exception:
        return []


# ------------------------------------------------------------------ HTML
CSS = asset("graph.css")


def _tc(type_: str) -> str:
    """The CSS class that colours an entity type."""
    return "tc-" + "".join(ch for ch in (type_ or "").lower() if ch.isalnum())


def _type(type_: str) -> str:
    return f'<span class="type {_tc(type_)}">{_h(type_)}</span>'


def _shell(env, title: str, body: str, token: str, here: str = "Graph", active: str | None = None) -> str:
    """Page frame for the graph pages and pages that borrow it (timelines): `active` is the topbar pill to
    highlight; by default "graph" for the graph pages and none for borrowers."""
    from .web_nav import TOPBAR_CSS, topbar
    if active is None:
        active = "graph" if here in ("Graph", "Communities") else ""
    page = (f"<title>{_h(title)} · {_h(env.title)}</title><style>{STYLE}{CSS}</style>{TOPBAR_CSS}"
            f'{topbar(token, here, active=active, site=env.title)}<main>{body}</main>')
    return env.skeleton(page)


def _elink(token: str, eid: int, name: str, anchor: str = "") -> str:
    return f'<a href="/graph/entity/{eid}?t={_h(token)}{anchor}">{_h(name)}</a>'


def _gq(token: str, **kw) -> str:
    from urllib.parse import urlencode
    return "/graph?" + _h(urlencode({"t": token, **{k: v for k, v in kw.items() if v}}))


STAT_TYPES = [("person", "People", "g1"), ("org", "Organisations", "g3"), ("program", "Programmes", "g4"),
              ("place", "Places", "g2")]


def search_html(env, token: str, q: str, type_: str, types: list[tuple[str, int]], rows: list[dict] | None,
                top: list[dict] | None, view: str = "top", out: dict | None = None) -> str:
    opts = "".join(f'<option value="{_h(t)}"{" selected" if t == type_ else ""}>{_h(t)} ({n:,})</option>'
                   for t, n in types)
    v = "outliers" if view == "outliers" else ""
    total = sum(n for _, n in types)
    seg = (f'<nav class="seg" aria-label="Views"><a href="{_gq(token, type=type_)}"{"" if v or rows is not None else " class=on"}>'
           f'Most connected</a><a href="{_gq(token, view="outliers", type=type_)}"{" class=on" if v else ""}>Outliers</a>'
           f'<a href="/graph/communities?t={_h(token)}">Communities</a></nav>')
    body = [f'<div class="phead"><div><h1>Graph</h1><p>{total:,} people, organisations, places and cases, with the quotes '
            f'behind every link</p></div>{seg}</div>']
    counts = dict(types)
    cards = [f'<a class="stat" href="{_gq(token, view=v)}"><span class="lab">Entities</span>'
             f'<span class="val">{total:,}</span><span class="sub">{len(types)} types</span></a>']
    for t, lab, g in STAT_TYPES:
        if t in counts:
            cards.append(f'<a class="stat {g}{" on" if t == type_ else ""}" href="{_gq(token, view=v, type="" if t == type_ else t)}">'
                         f'<span class="lab">{lab}</span><span class="val">{counts[t]:,}</span>'
                         f'<span class="sub">{"showing only these" if t == type_ else "show only " + lab.lower()}</span></a>')
    body.append(f'<div class="statgrid">{"".join(cards)}</div>')
    body.append(f'<form class="s filters" method="get" action="/graph" role="search"><input type="hidden" name="t" value="{_h(token)}">'
                f'<input type="search" name="q" value="{_h(q)}" placeholder="Name or alias: Hynek, Nimitz, Project Blue Book" '
                f'aria-label="Search the graph"><select name="type" aria-label="type"><option value="">All types</option>{opts}'
                f'</select><button class="btn">Search</button></form>')
    if rows is not None:
        trs = "".join(
            f'<tr><td>{_elink(token, r["id"], r["name"])}'
            + (f' <span class="k">as “{_h(r["via"])}”</span>' if r.get("via") else "")
            + f'</td><td>{_type(r["type"])}</td><td class="n">{r["degree"]:,}</td>'
            f'<td class="n">{r["aliases"]:,}</td></tr>' for r in rows)
        body.append(f'<div class="k">{len(rows)} match(es){" (the first 100)" if len(rows) >= 100 else ""}</div>'
                    f'<div class="tblwrap"><table class="tbl"><thead><tr><th>Entity</th><th>Type</th><th class="n">Links</th>'
                    f'<th class="n">Aliases</th></tr></thead><tbody>{trs or "<tr><td colspan=4>nothing matches</td></tr>"}'
                    f'</tbody></table></div>')
        return _shell(env, "Graph", "".join(body), token)
    chips = (f'<div class="chips" aria-label="Filter by type"><a href="{_gq(token, view=v)}"{"" if type_ else " class=on"}>'
             f'all types</a>' + "".join(
                 f'<a class="{_tc(t)}{" on" if t == type_ else ""}" href="{_gq(token, view=v, type=t)}">{_h(t)} <b>{n:,}</b></a>'
                 for t, n in types) + "</div>")
    body.append(chips)
    if v:
        body.append(outliers_html(token, type_, out))
    elif type_:
        trs = "".join(f'<tr><td class="rank">{i}</td><td>{_elink(token, r["id"], r["name"])}</td>'
                      f'<td>{_type(r["type"])}</td><td class="n">{r["degree"]:,}</td></tr>'
                      for i, r in enumerate(top or [], 1))
        body.append(f'<p class="note">The most connected entities of type {_h(type_)}. For the ones this hides, see '
                    f'<a href="{_gq(token, view="outliers", type=type_)}">Outliers</a>.</p>'
                    f'<div class="tblwrap"><table class="tbl"><thead><tr><th>#</th><th>Entity</th><th>Type</th>'
                    f'<th class="n">Links</th></tr></thead><tbody>{trs or "<tr><td colspan=4>none</td></tr>"}</tbody></table></div>')
    else:
        by: dict[str, list] = {}
        for r in top or []:
            by.setdefault(r["type"], []).append(r)
        cards = "".join(
            f'<div class="panel {_tc(t)}"><h2><a href="{_gq(token, type=t)}" style="color:inherit;text-decoration:none">{_h(t)}</a>'
            f' <span class="k">{counts.get(t, 0):,}</span></h2><ol>' + "".join(
                f'<li>{_elink(token, r["id"], r["name"])} <span class="k">{r["degree"]:,} links</span></li>' for r in rs)
            + "</ol></div>" for t, rs in by.items())
        body.append(f'<p class="note">The most connected entities of each type. For the ones this hides, see '
                    f'<a href="{_gq(token, view="outliers", type=type_)}">Outliers</a>.</p><div class="topgrid">{cards}</div>')
    return _shell(env, "Graph" + (" outliers" if v else ""), "".join(body), token)


def outliers_html(token: str, type_: str, out: dict | None) -> str:
    if out is None:
        return ('<meta http-equiv="refresh" content="4"><div class="panel"><p>Working out the outliers over the '
                'whole graph; this takes a few seconds the first time and the page reloads itself.</p></div>')
    cards = []
    for key, title, what, hue, _skip in MEASURES:
        m = out["lists"].get(key) or {"all": [], "by_type": {}, "total": 0}
        xs = m["by_type"].get(type_, []) if type_ else m["all"]
        lis = []
        for x in xs:
            e = out["ents"].get(x["id"])
            if not e:
                continue
            why = _h(x["why"])
            if x.get("doc"):
                why = (f'all in <a href="/doc/{x["doc"]}?t={_h(token)}">'
                       f'{_h((out["titles"].get(x["doc"]) or "document " + str(x["doc"]))[:90])}</a>')
            if x.get("desc") and e.get("description"):
                why += f' · <q>{_h(e["description"][:110])}</q>'
            lis.append(f'<li><span>{_elink(token, e["id"], e["name"], "#warnings" if x.get("warn") else "")} '
                       f'{_type(e["type"])}</span><span class="num">{x["n"]:,}<small>{_h(x["unit"])}</small></span>'
                       f'<span class="why">{why}</span></li>')
        extra = (f' <a href="/graph/communities?t={_h(token)}">All brokers</a>.' if key == "bridge" else "")
        empty = ("Not computed yet: run the community analysis." if key == "bridge" and not m["total"]
                 else "None of this type." if type_ else "None.")
        cards.append(f'<section class="panel" style="--hue: var({hue})" id="o-{key}"><h2>{_h(title)}</h2>'
                     f'<p class="k">{_h(what)}{extra}</p>'
                     + (f'<ol class="olist">{"".join(lis)}</ol>' if lis else f'<p class="empty">{empty}</p>')
                     + (f'<div class="k" style="margin-top:8px">{m["total"]:,} in all</div>' if m["total"] > len(lis) else "")
                     + '</section>')
    at = time.strftime("%H:%M", time.localtime(out["at"]))
    return (f'<p class="note">Entities worth a look that the most-connected lists hide. '
            f'Computed at {at} over the whole graph (refreshed every {OUTLIER_TTL // 60} minutes).</p>'
            '<p class="jump">' + "".join(f'<a href="#o-{k}" style="--hue: var({hue})">{_h(t)}</a>'
                                         for k, t, _w, hue, _s in MEASURES) + '</p>'
            f'<div class="cols">{"".join(cards)}</div>')


def _quote_link(token: str, ev: dict) -> str:
    from urllib.parse import urlencode
    if ev.get("document_id") is None:
        return (f'<a href="{_h(ev["url"])}" rel="noreferrer" target="_blank">{_h(ev["url"][:80])}</a>'
                if ev.get("url") else "no source recorded")
    words = " ".join((ev.get("quote") or "").split()[:12])
    params = {"t": token, **({"p": ev["page_idx"]} if ev.get("page_idx") is not None else {}), **({"q": words} if words else {})}
    label = ev.get("page_label")
    where = (f"p. {label}" if label and label.isdigit() else label) if label else (
        f"page {ev['page_idx'] + 1}" if ev.get("page_idx") is not None else "")
    return (f'<a href="/doc/{ev["document_id"]}?{_h(urlencode(params))}">{_h(ev.get("doc_title") or "doc " + str(ev["document_id"]))}'
            f'{", " + _h(where) if where else ""}</a>')


def evidence_items(token: str, evs: list[dict]) -> str:
    out = []
    for ev in evs:
        about = (f'{_h(ev["src_name"])} <b>{_h(ev["rel"])}</b> {_h(ev["dst_name"])} · ' if ev.get("rel") else "")
        q = " ".join((ev.get("quote") or "").split())
        out.append(f'<li>{f"<q>{_h(q[:600])}</q>" if q else "<span class=k>(no quote)</span>"}'
                   f'<div class="k">{about}{_quote_link(token, ev)}</div></li>')
    return "".join(out)


def _rel_li(token: str, r: dict) -> str:
    when = " – ".join(x for x in (r.get("date_from"), r.get("date_to")) if x)
    return (f'<li data-rid="{r["id"]}">{_elink(token, r["other_id"], r["other_name"])} {_type(r["other_type"])}'
            + (f' <span class="k">{_h(when)}</span>' if when else "")
            + (f' <span class="k">· {_h(r["note"][:120])}</span>' if r.get("note") else "")
            + (f' <a class="k evq" href="#" data-rid="{r["id"]}">{r["sources"]} quote(s)</a>' if r["sources"] else "")
            + "</li>")


ROLE_TEXT = {"core": "one of its most connected members", "bridge": "a bridge to other communities",
             "member": "a member"}


def _bridge_quote(token: str, ev: dict | None) -> str:
    if not ev:
        return ""
    q = " ".join((ev.get("quote") or "").split())
    link = _quote_link(token, {"document_id": ev.get("document_id"), "page_idx": ev.get("page_idx"),
                               "quote": q, "doc_title": ev.get("title")}) if ev.get("document_id") else ""
    return (f' <span class="k">({_h(ev.get("src", ""))} <b>{_h(ev.get("rel", ""))}</b> {_h(ev.get("dst", ""))}'
            + (f": “{_h(q[:140])}”" if q else "") + (f" — {link}" if link else "") + ")</span>")


def community_panel(token: str, comm: dict | None) -> str:
    """The entity's community: name and role are in the stat card; this card adds the measures and its bridges."""
    if not comm:
        return ""
    name = comm.get("cname") or f"community {comm['cid']}"
    out = (f'<div class="panel"><h2>Community <span class="pill h3">{comm["size"]:,} members</span></h2>'
           f'<p style="margin:0"><a href="/graph/communities?t={_h(token)}#c{comm["cid"]}">{_h(name)}</a> · '
           f'{_h(ROLE_TEXT.get(comm["role"], comm["role"]))}</p><div class="k">participation across communities '
           f'{comm["participation"]:.2f} · betweenness {comm["betweenness"]:.4f}</div>')
    if comm.get("bridges"):
        out += '<ul style="margin:8px 0 0">' + "".join(
            f'<li>to <a href="/graph/communities?t={_h(token)}#c{b["to_cid"]}">{_h(b.get("to_name") or "community " + str(b["to_cid"]))}</a>'
            f' via {_elink(token, b["via"], b["via_name"])}{_bridge_quote(token, b.get("evidence"))}</li>'
            for b in comm["bridges"]) + "</ul>"
    return out + "</div>"


def entity_html(env, token: str, e: dict, groups: list[dict], warns: list[dict], ev_n: int, evs: list[dict],
                hood: dict, items: list[dict], comm: dict | None = None) -> str:
    js = lambda v: json.dumps(v, ensure_ascii=False, default=str).replace("</", "<\\/")
    total = sum(g["n"] for g in groups)
    desc = _h(e["description"]) if e.get("description") else f'entity {e["id"]}'
    head = (f'<div class="phead"><div><h1>{_h(e["name"])} {_type(e["type"])}</h1><p>{desc}</p></div>'
            f'<div class="acts"><a class="btn ghost" href="/timelines?t={_h(token)}&amp;e={e["id"]}">Timeline</a>'
            + (f'<a class="btn ghost" href="#split">Split</a>' if e["aliases"] else "") + '</div></div>')
    cards = [("Links", f"{total:,}", f"in {len(groups)} relation group{'s' if len(groups) != 1 else ''}", "#relations", "g2"),
             ("Quotes", f"{ev_n:,}", "evidence behind the links", "#evidence", "g1"),
             ("Aliases", f"{len(e['aliases']):,}", "other names merged in", "#aliases" if e["aliases"] else "", "g4")]
    if comm:
        cards.append(("Community", _h(comm.get("cname") or f"community {comm['cid']}"),
                      _h(ROLE_TEXT.get(comm["role"], comm["role"])), f'/graph/communities?t={_h(token)}#c{comm["cid"]}', "g3"))
    stat = lambda lab, v, sub, href, g: (
        (f'<a class="stat {g}" href="{href}">' if href else f'<div class="stat {g}">')
        + f'<span class="lab">{lab}</span><span class="val{" txt" if lab == "Community" else ""}">{v}</span>'
        f'<span class="sub">{sub}</span>' + ("</a>" if href else "</div>"))
    head += '<div class="statgrid">' + "".join(stat(*c) for c in cards) + "</div>"
    if warns:
        head += ('<div class="panel warn" id="warnings"><h2>Possible bad merge</h2><ul style="margin:0">' + "".join(
            f'<li><b>{_h(w["kind"])}</b>: {_h(w["detail"])}</li>' for w in warns)
            + '</ul><div class="k">From the graph audit. Use <a href="#split">Split this entity</a> below to sort '
              'its names.</div></div>')
    extra = {k: v for k, v in (e.get("attrs") or {}).items() if v not in (None, "", [], {})}
    if extra or e.get("wikidata_id"):
        head += '<div class="k">' + " · ".join(
            [f'{_h(k)}: {_h(v if isinstance(v, str) else json.dumps(v, ensure_ascii=False))[:160]}' for k, v in list(extra.items())[:12]]
            + ([f'<a href="https://www.wikidata.org/wiki/{_h(e["wikidata_id"])}" rel="noreferrer" target="_blank">'
                f'wikidata {_h(e["wikidata_id"])}</a>'] if e.get("wikidata_id") else [])) + "</div>"
    parts = [head]
    if comm:
        parts.append(community_panel(token, comm))
    if e["aliases"]:
        parts.append(f'<div class="panel" id="aliases"><h2>Also known as <span class="pill muted">{len(e["aliases"])}</span></h2><div class="aliases">'
                     + "".join(f"<span>{_h(a)}</span>" for a in e["aliases"]) + "</div></div>")
        parts.append(split_panel(e, bool(warns)))
    if len(hood["nodes"]) > 1:
        legend = "".join(f'<span class="{_tc(t)}"><i></i>{_h(t)}</span>' for t in
                         sorted({n["type"] for n in hood["nodes"]}))
        parts.append('<div class="panel"><h2>Neighbourhood</h2><div class="k">The '
                     f'{len(hood["nodes"]) - 1} most strongly tied entities (more links, thicker line; larger circle, more '
                     'links overall). Lines between neighbours are links among them. Click a circle to open it; drag to '
                     'move; scroll to zoom.</div><div id="hood"><svg role="img" aria-label="network of '
                     f'{_h(e["name"])} and its neighbours"></svg><div id="tip"></div></div>'
                     f'<div class="legend">{legend}</div></div>')
    grp_html = []
    for g in groups:
        arrow = "→" if g["dir"] == "out" else "←"
        lab = f'{_h(e["name"])} <b>{_h(g["rel"])}</b> {arrow}' if g["dir"] == "out" else f'{arrow} <b>{_h(g["rel"])}</b> {_h(e["name"])}'
        more = (f'<button class="more" data-rel="{_h(g["rel"])}" data-dir="{g["dir"]}" data-off="{len(g["rows"])}" '
                f'data-n="{g["n"]}">show more ({g["n"] - len(g["rows"]):,})</button>' if g["n"] > len(g["rows"]) else "")
        grp_html.append(f'<div class="grp"><h3>{lab} <span class="k">{g["n"]:,}</span></h3><ul>'
                        + "".join(_rel_li(token, r) for r in g["rows"]) + f"</ul>{more}</div>")
    parts.append('<div class="panel" id="relations"><h2>Relations <span class="pill h2">' + f'{total:,}</span></h2><div class="rels">'
                 + ("".join(grp_html) or '<span class="k">no relations</span>') + '</div></div>'
                 f'<div class="panel" id="evidence"><h2>Evidence <span class="pill h1">{ev_n:,}</span></h2><ul class="ev" id="ev">{evidence_items(token, evs)}</ul>'
                 + (f'<button class="more" id="evmore" data-off="{len(evs)}">show more ({ev_n - len(evs):,})</button>'
                    if ev_n > len(evs) else "")
                 + ("".join(['<h2 style="margin-top:16px">In the news</h2><ul>'] + [
                     f'<li><a href="{_h(i["link"])}" rel="noreferrer" target="_blank">{_h(i["title"])}</a> '
                     f'<span class="k">{_h(i["feed"])} · {str(i["at"])[:10]}</span></li>' for i in items] + ["</ul>"])
                    if items else "") + "</div>")
    script = SCRIPT.replace("__TOKEN__", js(token)).replace("__EID__", str(e["id"])).replace("__HOOD__", js(hood))
    if e["aliases"]:
        script += (SPLIT_SCRIPT.replace("__TOKEN__", js(token)).replace("__EID__", str(e["id"]))
                   .replace("__ALIASES__", js(e["aliases"])).replace("__TYPE__", js(e["type"]))
                   .replace("__TYPES__", js(SPLIT_TYPES)))
    return _shell(env, e["name"], "".join(parts) + script, token)


SPLIT_TYPES = ["person", "org", "program", "place", "event", "artifact", "document", "concept", "claim"]


def split_panel(e: dict, open_: bool) -> str:
    return asset("graph_split.html").replace("__OPEN__", " open" if open_ else "")


SPLIT_SCRIPT = asset("graph_split.js.html")


SCRIPT = asset("graph_entity.js.html")


# ---------------------------------------------------------------- communities
def communities_html(env, token: str, o: dict | None) -> str:
    from .graph_analysis import label
    js = lambda v: json.dumps(v, ensure_ascii=False, default=str).replace("</", "<\\/")
    if not o:
        return _shell(env, "Communities", '<div class="phead"><div><h1>Communities</h1><p>Who clusters with whom in the '
                                          'graph, and who brokers between clusters</p></div></div><div class="panel">Not '
                                          'computed yet. Run <code>invisible-college graph-communities</code>.</div>', token,
                      here="Communities")
    run, comms = o["run"], o["communities"]
    pr = run["params"]
    seg = (f'<nav class="seg" aria-label="Views"><a href="/graph?t={_h(token)}">Most connected</a>'
           f'<a href="/graph?t={_h(token)}&amp;view=outliers">Outliers</a><a class="on" href="/graph/communities?t={_h(token)}">'
           f'Communities</a></nav>')
    head = (f'<div class="phead"><div><h1>Communities</h1><p>Who clusters with whom in the graph, and who brokers between '
            f'clusters · run {run["id"]}, {str(run["created_at"])[:16]}</p></div>{seg}</div>'
            '<div class="statgrid">'
            f'<a class="stat g3" href="#list"><span class="lab">Communities</span><span class="val">{len(o["names"]):,}</span>'
            f'<span class="sub">largest first below</span></a>'
            f'<div class="stat"><span class="lab">Entities</span><span class="val">{run["n_nodes"]:,}</span>'
            f'<span class="sub">{_h(", ".join(pr.get("types", [])))}</span></div>'
            f'<div class="stat"><span class="lab">Ties</span><span class="val">{run["n_edges"]:,}</span>'
            f'<span class="sub">quoted relations</span></div>'
            f'<a class="stat g1" href="#brokers"><span class="lab">Brokers</span><span class="val">{len(o["brokers"]):,}</span>'
            f'<span class="sub">between communities</span></a>'
            f'<div class="stat g2"><span class="lab">Modularity</span><span class="val">{run["modularity"]:.3f}</span>'
            f'<span class="sub">stability {run["stability"]:.2f}</span></div></div>'
            f'<details class="note"><summary>How this is worked out</summary>People, organisations and programmes '
            f'({_h(", ".join(pr.get("types", [])))}) '
            f'linked by relations quoted from documents; ties weighted by the number of relations plus the number of '
            f'documents behind them. Louvain communities (seed {pr.get("louvain_seed")}), modularity '
            f'{run["modularity"]:.3f}; membership stability {run["stability"]:.2f} (best-match overlap with '
            f'{len(pr.get("stability_seeds", []))} other seeds, 1 = identical). Names were written by the model from '
            f'each community\'s top members and documents; check them against the members. Brokers: betweenness '
            f'sampled from {pr.get("betweenness_k")} sources, and how evenly a member\'s ties spread across '
            f'communities (participation, 0–1).</details>')
    nodes = [{"id": c["cid"], "name": label(c), "size": c["size"]} for c in comms]
    shown = {c["cid"] for c in comms}
    links, seen = [], set()
    for c in comms:
        for l in c["links"]:
            k = tuple(sorted((c["cid"], l["cid"])))
            if l["cid"] in shown and k not in seen:
                seen.add(k)
                links.append({"source": k[0], "target": k[1], "weight": l["weight"]})
    mapp = ('<div class="panel"><h2>Community map</h2><div class="k">The largest communities: circle size is '
            'members, line width the ties between them. Click a circle to jump to its list.</div><div id="hood">'
            '<svg role="img" aria-label="map of communities and the ties between them"></svg><div id="tip"></div>'
            '</div></div>')
    rows = []
    for c in comms:
        members = ", ".join(_elink(token, m["id"], m["name"]) for m in c["top_members"][:12])
        docs = "; ".join(f'<a href="/doc/{d["id"]}?t={_h(token)}">{_h(d["title"][:70])}</a> '
                         f'<span class="k">({d["links"]})</span>' for d in c["key_docs"][:5])
        tied = ", ".join(f'<a href="#c{l["cid"]}">{_h(o["names"].get(l["cid"]) or "community " + str(l["cid"]))}</a>'
                         for l in c["links"][:4])
        stab = c.get("stability")
        rows.append(f'<div class="grp" id="c{c["cid"]}"><h3>{_h(label(c))} <span class="pill h3">{c["size"]:,} members</span>'
                    + (f' <span class="pill {"warn" if stab < 0.5 else "muted"}">stability {stab:.2f}'
                       + (' (unstable)' if stab < 0.5 else '') + '</span>' if stab is not None else '')
                    + '</h3>' + (f'<div>{_h(c["summary"])}</div>' if c.get("summary") else "")
                    + f'<div class="k">top members:</div><div>{members}</div>'
                    + (f'<div class="k">documents that tie them:</div><div>{docs}</div>' if docs else "")
                    + (f'<div class="k">most tied to: {tied}</div>' if tied else "") + "</div>")
    brk = []
    for b in o["brokers"]:
        via = "; ".join(f'<a href="#c{x["to_cid"]}">{_h(x.get("to_name") or "community " + str(x["to_cid"]))}</a> via '
                        f'{_elink(token, x["via"], x["via_name"])}{_bridge_quote(token, x.get("evidence"))}'
                        for x in b["bridges"])
        brk.append(f'<tr data-type="{_h(b["type"])}"><td>{_elink(token, b["entity_id"], b["name"])} '
                   f'{_type(b["type"])}</td><td><a href="#c{b["cid"]}">'
                   f'{_h(b.get("cname") or "community " + str(b["cid"]))}</a></td>'
                   f'<td class="n">{b["betweenness"]:.4f}</td><td class="n">{b["participation"]:.2f}</td><td>{via}</td></tr>')
    brokers = ('<section id="brokers" style="display:grid;gap:10px"><div class="phead"><div><h2 style="margin:0">Brokers</h2>'
               '<p class="k" style="font-size:13px">Entities that sit between communities: high betweenness (many shortest '
               'paths run through them) and ties spread across communities. Each bridge shows the strongest tie to the '
               'other community and a quote behind it.</p></div>'
               '<span class="seg" role="radiogroup" aria-label="Broker type">'
               '<label><input type="radio" name="bt" value="" checked>All</label>'
               '<label><input type="radio" name="bt" value="person">People</label>'
               '<label><input type="radio" name="bt" value="org">Organisations</label>'
               '<label><input type="radio" name="bt" value="program">Programmes</label></span></div>'
               '<div class="tblwrap"><table class="tbl" id="brk"><thead><tr><th>Entity</th><th>Own community</th>'
               '<th class="n">Betweenness</th><th class="n">Participation</th><th>Bridges to</th></tr></thead><tbody>'
               + "".join(brk) + '</tbody></table></div></section>')
    excl = run.get("excluded") or []
    exc_html = ('<details class="panel"><summary><h2 style="display:inline">Left out of the analysis '
                f'({len(excl):,} shown)</h2></summary><div class="k">Catch-alls, descriptions ("the committee", '
                '"Subject (interrogated pilot)") and single short names ("Al", "Jose") would join unrelated '
                'communities, so they are not in the analysis graph. Their links are still in the graph.</div><div class="tblwrap"><table>'
                '<thead><tr><th>entity</th><th>links</th><th>why</th></tr></thead><tbody>'
                + "".join(f'<tr><td>{_elink(token, x["id"], x["name"])}</td><td class="n">{x["degree"]:,}</td>'
                          f'<td>{_h(x["why"])}</td></tr>' for x in excl[:200]) + '</tbody></table></div></details>')
    body = (head + mapp + brokers + '<div class="panel" id="list"><h2>Communities, largest first</h2>' + "".join(rows)
            + "</div>" + exc_html)
    script = COMM_SCRIPT.replace("__TOKEN__", js(token)).replace("__DATA__", js({"nodes": nodes, "links": links}))
    return _shell(env, "Communities", body + script, token, here="Communities")


COMM_SCRIPT = asset("graph_communities.js.html")


# ---------------------------------------------------------------- routes
def routes(env) -> list:
    from starlette.responses import HTMLResponse, JSONResponse, PlainTextResponse
    from starlette.routing import Route

    def _int(v, default: int = 0) -> int:
        try:
            return int(v)
        except (TypeError, ValueError):
            return default

    async def graph_index(request):
        if not env.authorized(request):
            return env.denied()
        qp = request.query_params
        q, type_ = qp.get("q", "").strip()[:200], qp.get("type", "").strip() or None
        view = "outliers" if qp.get("view") == "outliers" and not q else "top"
        r = await env.repo()
        top = out = None
        async with r.db.acquire() as c:
            types = await _types(c)
            rows = await search(c, q, type_) if q else None
            if not q and view == "top":
                top = await top_per_type(c, 30 if type_ else 10, type_)
        if view == "outliers":
            out = await outliers(r.db, timeout=2.0)
        elif not q:
            await outliers(r.db, wait=False)        # start working them out, so the Outliers tab opens at once
        return HTMLResponse(search_html(env, qp["t"], q, type_ or "", types, rows, top, view, out), headers=env.headers)

    async def graph_entity(request):
        if not env.authorized(request):
            return env.denied()
        eid = _int(request.path_params["eid"])
        r = await env.repo()
        async with r.db.acquire() as c:
            e = await entity(c, eid)
            if e is None:
                return PlainTextResponse(f"no entity {eid}", 404)
            groups = await relation_groups(c, eid)
            ev_n, evs = await evidence(c, eid)
            hood = await neighbourhood(c, eid)
            items = await news(c, eid)
            try:
                from .graph_analysis import entity_info
                comm = await entity_info(c, eid)
            except Exception:
                comm = None
        html = entity_html(env, request.query_params["t"], e, groups, warnings(e), ev_n, evs, hood, items, comm)
        return HTMLResponse(html, headers=env.headers)

    async def graph_communities(request):
        if not env.authorized(request):
            return env.denied()
        from .graph_analysis import overview
        r = await env.repo()
        async with r.db.acquire() as c:
            o = await overview(c)
        return HTMLResponse(communities_html(env, request.query_params["t"], o), headers=env.headers)

    async def rel_json(request):
        if not env.authorized(request):
            return env.denied()
        qp = request.query_params
        r = await env.repo()
        async with r.db.acquire() as c:
            rows = await _rel_rows(c, _int(request.path_params["eid"]), qp.get("rel", ""),
                                   "in" if qp.get("dir") == "in" else "out", max(0, _int(qp.get("offset"))), 100)
        return JSONResponse(rows, headers=env.headers)

    async def evidence_json(request):
        if not env.authorized(request):
            return env.denied()
        qp = request.query_params
        rel = _int(qp.get("relation"), -1)
        r = await env.repo()
        async with r.db.acquire() as c:
            n, evs = await evidence(c, _int(request.path_params["eid"]), max(0, _int(qp.get("offset"))),
                                    50, rel if rel >= 0 else None)
        return JSONResponse({"total": n, "count": len(evs), "html": evidence_items(qp["t"], evs)}, headers=env.headers)

    import asyncio
    lock = asyncio.Lock()

    async def split_body(request):
        """The entity and the JSON body of a split POST, or an error response."""
        from .web_chat import same_origin
        if not env.authorized(request) or not same_origin(request):
            return None, None, JSONResponse({"error": "needs the token and this page's origin"}, 403)
        if "application/json" not in request.headers.get("content-type", ""):
            return None, None, JSONResponse({"error": "send JSON"}, 415)
        try:
            data = await request.json()
        except ValueError:
            return None, None, JSONResponse({"error": "bad JSON"}, 400)
        if not isinstance(data, dict):
            return None, None, JSONResponse({"error": "bad JSON"}, 400)
        r = await env.repo()
        async with r.db.acquire() as c:
            e = await entity(c, _int(request.path_params["eid"]))
        if e is None:
            return None, None, JSONResponse({"error": "no such entity"}, 404)
        return e, data, None

    async def split_suggest(request):
        from .graph_audit import plan_fix
        e, data, err = await split_body(request)
        if err:
            return err
        try:
            p = await plan_fix(await env.repo(), e["id"])
        except Exception as exc:
            return JSONResponse({"error": f"{type(exc).__name__}: {exc}"}, 502)
        return JSONResponse(p, headers=env.headers)

    async def split_preview(request):
        from .graph_audit import clean_plan, preview_plan
        e, data, err = await split_body(request)
        if err:
            return err
        try:
            p = clean_plan(e, data)
            return JSONResponse(await preview_plan(await env.repo(), p), headers=env.headers)
        except ValueError as exc:
            return JSONResponse({"error": str(exc)}, 400)

    async def split_apply(request):
        from datetime import datetime
        from .graph import GraphStore
        from .graph_audit import apply_plan, clean_plan
        from .graph_clean import backup_graph
        from .profile import load_profile
        e, data, err = await split_body(request)
        if err:
            return err
        if data.get("confirm") is not True:
            return JSONResponse({"error": "not confirmed"}, 400)
        try:
            p = clean_plan(e, data)
        except ValueError as exc:
            return JSONResponse({"error": str(exc)}, 400)
        if not p["groups"] and not p["drop"]:
            return JSONResponse({"error": "nothing to change"}, 400)
        if lock.locked():
            return JSONResponse({"error": "another split is running"}, 409)
        async with lock:
            repo = await env.repo()
            ws = (env.profile or load_profile(None)).workspace_path
            bk = ws / "graph" / f"backup-before-websplit-{datetime.now():%Y%m%d-%H%M%S}.json.gz"
            await backup_graph(repo.db, bk)
            res = await apply_plan(repo, p)
            g = GraphStore(repo.db)
            targets = []
            for grp in p["groups"]:
                t = await g.find(grp["name"], grp["type"])
                if t:
                    targets.append({"id": t.id, "name": t.name})
        return JSONResponse({"result": res, "targets": targets, "backup": str(bk)}, headers=env.headers)

    return [Route("/graph/entity/{eid:int}/split/suggest", split_suggest, methods=["POST"]),
            Route("/graph/entity/{eid:int}/split/preview", split_preview, methods=["POST"]),
            Route("/graph/entity/{eid:int}/split/apply", split_apply, methods=["POST"]),
            Route("/graph/communities", graph_communities),
            Route("/graph", graph_index), Route("/graph/entity/{eid:int}", graph_entity),
            Route("/graph/entity/{eid:int}/rel.json", rel_json),
            Route("/graph/entity/{eid:int}/evidence.json", evidence_json)]
