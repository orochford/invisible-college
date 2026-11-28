"""Web UI: cross-references for the page being read, shown in the reader's side panel.

GET /doc/<id>/xref/<idx>   where else in the library this page's content comes up, from the database only
                           (no model calls, so it is free and works offline):
  incidents  the sightings on this page belong to events (reports of one incident joined across documents);
             the other reports of those events, with their document, page and quote
  entities   the graph entities cited on this page (with the quote that cites them here), and for each the
             other documents whose evidence cites it directly (not through a relation); [] when none
  similar    passages in other documents closest to this page (the page's stored chunk vectors, averaged;
             no embedding call), best passage per document
  families   the report family of each sighting on the page, and the most similar reports in that family

GET /atlas/sky/<sighting id>   {sky}: a sighting's sky-check text, for the atlas case card (the web UI's atlas
                               is sent without it to keep the page small)

Each item carries the document id, page index and a short quote, so the panel can link to
/doc/<id>?p=<idx>&q=<words> (or &s=<sighting id>), which opens the page with the passage highlighted.
"""
from __future__ import annotations

from collections import OrderedDict

ENTITIES = 40         # entities from this page (chips in the panel)
DOCS_PER_ENTITY = 5
SIMILAR = 8
POOL = 60             # nearest chunks fetched before grouping by document
CACHE_SIZE = 256
_cache: OrderedDict = OrderedDict()

INCIDENTS = """
SELECT es.event_id, ev.date AS ev_date, ev.place AS ev_place, ev.n_documents,
       s2.id AS sighting_id, s2.document_id, d.title, s2.page_idx, pg.label, s2.quote, s2.date, s2.location
  FROM sightings s
  JOIN event_sightings me ON me.sighting_id = s.id
  JOIN events ev ON ev.id = me.event_id
  JOIN event_sightings es ON es.event_id = me.event_id
  JOIN sightings s2 ON s2.id = es.sighting_id
  JOIN documents d ON d.id = s2.document_id
  LEFT JOIN doc_pages pg ON pg.document_id = s2.document_id AND pg.idx = s2.page_idx
 WHERE s.document_id = $1 AND s.page_idx = $2 AND s2.document_id <> $1
   AND coalesce(s.review, '') <> 'dropped' AND coalesce(s2.review, '') <> 'dropped'
 ORDER BY es.event_id, s2.date NULLS LAST, s2.id
"""

ELSEWHERE = """
WITH ev AS (       -- direct citations only: relation evidence (both ends) is too loose to say "named in"
    SELECT e.entity_id AS eid, e.document_id, e.page_idx, e.quote FROM evidence e
     WHERE e.entity_id = ANY($1::int[]) AND e.document_id <> $2
), per AS (
    SELECT eid, document_id, count(*) AS n, min(page_idx) AS first_page,
           (array_agg(quote ORDER BY length(quote) DESC) FILTER (WHERE quote <> ''))[1] AS quote,
           row_number() OVER (PARTITION BY eid ORDER BY count(*) DESC, document_id) AS rk,
           count(*) OVER (PARTITION BY eid) AS n_docs
      FROM ev WHERE document_id IS NOT NULL GROUP BY eid, document_id
)
SELECT per.*, d.title, pg.label
  FROM per JOIN documents d ON d.id = per.document_id
  LEFT JOIN doc_pages pg ON pg.document_id = per.document_id AND pg.idx = per.first_page
 WHERE rk <= $3
 ORDER BY eid, rk
"""


def _short(s: str | None, n: int = 240) -> str:
    s = " ".join((s or "").split())
    return s if len(s) <= n else s[:n - 1].rsplit(" ", 1)[0] + "…"


async def incidents(repo, doc_id: int, idx: int) -> list[dict]:
    async with repo.db.acquire() as c:
        rows = await c.fetch(INCIDENTS, doc_id, idx)
    out: dict[int, dict] = {}
    for r in rows:
        ev = out.setdefault(r["event_id"], {"event": r["event_id"], "date": r["ev_date"], "place": r["ev_place"],
                                            "documents": r["n_documents"], "reports": []})
        ev["reports"].append({"sighting": r["sighting_id"], "doc": r["document_id"], "title": r["title"],
                              "idx": r["page_idx"], "label": r["label"], "date": r["date"],
                              "place": r["location"], "quote": _short(r["quote"])})
    return list(out.values())


async def entities_elsewhere(repo, doc_id: int, idx: int) -> list[dict]:
    from .web_pagelinks import page_entities
    here = (await page_entities(repo, doc_id, idx, limit=ENTITIES))["entities"]
    if not here:
        return []
    async with repo.db.acquire() as c:
        rows = await c.fetch(ELSEWHERE, [e["id"] for e in here], doc_id, DOCS_PER_ENTITY)
    by: dict[int, list] = {}
    total: dict[int, int] = {}
    for r in rows:
        total[r["eid"]] = r["n_docs"]
        by.setdefault(r["eid"], []).append({"doc": r["document_id"], "title": r["title"], "idx": r["first_page"],
                                           "label": r["label"], "cites": r["n"], "quote": _short(r["quote"])})
    return [{"id": e["id"], "name": e["name"], "type": e["type"], "cites": e["cites"], "quote": e["quote"],
             "documents": total.get(e["id"], 0), "in": by.get(e["id"], [])} for e in here]


async def similar(repo, doc_id: int, idx: int, limit: int = SIMILAR) -> list[dict]:
    """Nearest passages in other documents to this page's (averaged, stored) chunk vectors."""
    async with repo.db.acquire() as c:
        vec = await c.fetchval("SELECT avg(embedding)::text FROM chunks WHERE document_id=$1 AND page_idx=$2",
                               doc_id, idx)
        if vec is None:
            return []
        title = await c.fetchval("SELECT title FROM documents WHERE id=$1", doc_id)
        async with c.transaction():
            await c.execute("SET LOCAL hnsw.iterative_scan = relaxed_order")
            await c.execute("SET LOCAL hnsw.ef_search = 200")
            rows = await c.fetch(
                "SELECT * FROM (SELECT ch.document_id, d.title, ch.page_idx, pg.label, ch.content, "
                "ch.embedding <=> $1::text::vector AS distance FROM chunks ch "
                "JOIN documents d ON d.id = ch.document_id "
                "LEFT JOIN doc_pages pg ON pg.document_id = ch.document_id AND pg.idx = ch.page_idx "
                "WHERE ch.document_id <> $2 ORDER BY ch.embedding <=> $1::text::vector LIMIT $3) s "
                "ORDER BY distance", vec, doc_id, POOL)
    out, seen = [], {(title or "").strip().lower()}
    for r in rows:
        key = (r["title"] or "").strip().lower()       # one passage per document; skip duplicate copies of
        if key in seen:                                 # this document under another id
            continue
        seen.add(key)
        out.append({"doc": r["document_id"], "title": r["title"], "idx": r["page_idx"], "label": r["label"],
                    "score": round(1 - float(r["distance"]), 3), "quote": _short(r["content"], 300)})
        if len(out) >= limit:
            break
    return out


async def page_families(repo, doc_id: int, idx: int) -> list[dict]:
    """The report family of each sighting on the page, with the most similar reports in that family."""
    from . import families as fm
    async with repo.db.acquire() as c:
        if not await c.fetchval("SELECT to_regclass('sighting_family') IS NOT NULL"):
            return []
        ids = [r["id"] for r in await c.fetch("SELECT id FROM sightings WHERE document_id=$1 AND page_idx=$2 "
                                             "AND coalesce(review, '') <> 'dropped' ORDER BY id", doc_id, idx)]
    if not ids:
        return []
    try:
        got = await fm.similar_reports(repo, ids, 3)
    except Exception:
        return []
    out = []
    for sid in ids:
        g = got.get(sid)
        if g:
            out.append({"sighting": sid, "family_id": g["family_id"], "family": g["family"], "kind": g["kind"],
                        "similar": [{"sighting": x["id"], "doc": x["document_id"], "idx": x["page_idx"],
                                     "title": x["title"], "date": x["date"], "place": ", ".join(
                                         v for v in (x["location"], x["country"]) if v), "quote": _short(x["summary"])}
                                    for x in g["similar"]]})
    return out


async def crossrefs(repo, doc_id: int, idx: int) -> dict:
    key = (id(repo.db), doc_id, idx)
    if key in _cache:
        _cache.move_to_end(key)
        return _cache[key]
    res = {"incidents": await incidents(repo, doc_id, idx),
           "entities": await entities_elsewhere(repo, doc_id, idx),
           "similar": await similar(repo, doc_id, idx),
           "families": await page_families(repo, doc_id, idx)}
    _cache[key] = res
    while len(_cache) > CACHE_SIZE:
        _cache.popitem(last=False)
    return res


def routes(env) -> list:
    from starlette.responses import JSONResponse
    from starlette.routing import Route

    async def xref(request):
        if not env.authorized(request):
            return env.denied()
        doc_id, idx = request.path_params["doc_id"], request.path_params["idx"]
        return JSONResponse(await crossrefs(await env.repo(), doc_id, idx), headers=env.headers)

    async def atlas_sky(request):
        # the atlas served here is sent without its sky-check text (the biggest part of it); its case card asks here
        if not env.authorized(request):
            return env.denied()
        from .atlas import sky_text
        return JSONResponse({"sky": await sky_text(await env.repo(), request.path_params["sid"])}, headers=env.headers)

    return [Route("/doc/{doc_id:int}/xref/{idx:int}", xref), Route("/atlas/sky/{sid:int}", atlas_sky)]
