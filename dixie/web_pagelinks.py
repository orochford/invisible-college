"""Web UI: the graph entities cited on a document page.

GET /doc/<id>/entities/<idx>   entities whose evidence quotes this page, directly or through a relation
                               (both ends count), most-cited first. The page view lists them under
                               "On this page", each linking to /graph/entity/<id>.
"""
from __future__ import annotations

LIMIT = 60

SQL = """
WITH ev AS (
    SELECT e.entity_id AS eid, e.quote, NULL::text AS rel FROM evidence e
     WHERE e.document_id = $1 AND e.page_idx = $2 AND e.entity_id IS NOT NULL
    UNION ALL
    SELECT r.src_id, e.quote, r.rel FROM evidence e JOIN relations r ON r.id = e.relation_id
     WHERE e.document_id = $1 AND e.page_idx = $2
    UNION ALL
    SELECT r.dst_id, e.quote, r.rel FROM evidence e JOIN relations r ON r.id = e.relation_id
     WHERE e.document_id = $1 AND e.page_idx = $2 AND r.dst_id <> r.src_id
)
SELECT en.id, en.name, en.type, count(*) AS n,
       count(ev.rel) AS rels,
       (array_agg(ev.quote ORDER BY length(ev.quote) DESC) FILTER (WHERE ev.quote <> ''))[1] AS quote
  FROM ev JOIN entities en ON en.id = ev.eid
 GROUP BY en.id, en.name, en.type
 ORDER BY n DESC, lower(en.name)
"""


async def page_entities(repo, doc_id: int, idx: int, limit: int = LIMIT) -> dict:
    async with repo.db.acquire() as c:
        rows = await c.fetch(SQL, doc_id, idx)
    return {"total": len(rows),
            "entities": [{"id": r["id"], "name": r["name"], "type": r["type"], "cites": r["n"],
                          "relations": r["rels"], "quote": (r["quote"] or "")[:300]} for r in rows[:limit]]}


def routes(env) -> list:
    from starlette.responses import JSONResponse
    from starlette.routing import Route

    async def entities(request):
        if not env.authorized(request):
            return env.denied()
        doc_id, idx = request.path_params["doc_id"], request.path_params["idx"]
        return JSONResponse(await page_entities(await env.repo(), doc_id, idx), headers=env.headers)

    # the reader's highlights and notes live in web_annotations; mounted here with the reader's other page routes
    from . import web_annotations
    return [Route("/doc/{doc_id:int}/entities/{idx:int}", entities), *web_annotations.routes(env)]
