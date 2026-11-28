"""Web UI: fix things in the browser.

/review                       the doubtful-sightings queue: sightings whose quote wasn't found on their page
                              (PURSUE first), one at a time beside the source page. Keep, fix, drop or skip.
POST /review/s/<id>           {action: ok|fix|drop|reopen|undo, fields: {...}}
POST /doc/<id>/edit/<idx>     {text}: replace a page's text by hand (old text kept in page_history)
POST /doc/<id>/reread/<idx>   transcribe the page again with the vision model
POST /doc/<id>/revert/<idx>   put back the page's previous text

Every route needs the token (`t` in the query string); POSTs must also be JSON, which a plain cross-site form
can't send. Dropped sightings are kept in the table but left out of searches, stats, the atlas and events.
"""
from __future__ import annotations

import json

from . import pageview as pv
from . import sightings as sg
from .assets import asset

PAGE = ("review", "Review", "Doubtful sightings one at a time beside their page: keep, fix or drop.")


def _jsonable(d):
    return json.loads(json.dumps(d, default=str))


def ints_q(v) -> int:
    try:
        return int(v)
    except (TypeError, ValueError):
        return 0


def routes(env) -> list:
    from starlette.responses import HTMLResponse, JSONResponse, PlainTextResponse
    from starlette.routing import Route

    from .pagefix import PageFixError, replace_page_text, reread_page, revert_page

    def bad(msg: str, code: int = 400):
        return JSONResponse({"error": msg}, status_code=code, headers=env.headers)

    async def body(request) -> dict | None:
        if not request.headers.get("content-type", "").startswith("application/json"):
            return None
        try:
            data = await request.json()
        except ValueError:
            return None
        return data if isinstance(data, dict) else None

    def ints(request, *names) -> list[int] | None:
        try:
            return [int(request.path_params[n]) for n in names]
        except (KeyError, ValueError):
            return None

    async def review_page(request):
        if not env.authorized(request):
            return env.denied()
        scope = request.query_params.get("scope", "unlocated")
        from .web_nav import TOPBAR_CSS, topbar
        html = (REVIEW.replace("__STYLE__", pv.STYLE).replace("__TITLE__", pv._h(env.title))
                .replace("__TOPBAR__", TOPBAR_CSS + topbar(request.query_params["t"], "Review", active="review",
                                                            site=env.title))
                .replace("__T__", pv._h(request.query_params["t"]))
                .replace("__TOKEN__", json.dumps(request.query_params["t"]))
                .replace("__SCOPE__", json.dumps(scope if scope in ("unlocated", "unplaced", "both") else "unlocated"))
                .replace("__START__", str(max(0, ints_q(request.query_params.get("s"))))))
        return HTMLResponse(env.skeleton(html), headers=env.headers)

    async def queue(request):
        if not env.authorized(request):
            return env.denied()
        qp = request.query_params
        scope = qp.get("scope", "unlocated")
        try:
            rows = await sg.review_queue((await env.repo()).db, scope, include_reviewed=qp.get("all") == "1")
            counts = await sg.review_counts((await env.repo()).db, scope)
        except ValueError as exc:
            return bad(str(exc))
        return JSONResponse({"ids": [r["id"] for r in rows], "counts": counts}, headers=env.headers)

    async def one(request):
        if not env.authorized(request):
            return env.denied()
        (sid,) = ints(request, "sid") or [0]
        r = await env.repo()
        s = await sg.get_sighting(r.db, sid)
        if s is None:
            return bad(f"no sighting {sid}", 404)
        info = await pv.doc_info(r, s["document_id"])
        s["view"] = info["view"] if info else "text"
        s["pages"] = info["pages"] if info else []
        s.pop("embedding", None)
        return JSONResponse(_jsonable(s), headers=env.headers)

    async def act(request):
        if not env.authorized(request):
            return env.denied()
        data = await body(request)
        if data is None:
            return bad("send JSON")
        (sid,) = ints(request, "sid") or [0]
        try:
            res = await sg.review_sighting(await env.repo(), sid, str(data.get("action", "")),
                                           data.get("fields") or {})
        except (ValueError, TypeError) as exc:
            return bad(str(exc))
        return JSONResponse(_jsonable(res), headers=env.headers)

    async def page_change(request, what: str):
        if not env.authorized(request):
            return env.denied()
        data = await body(request)
        if data is None:
            return bad("send JSON")
        got = ints(request, "doc_id", "idx")
        if not got:
            return bad("bad page")
        doc_id, idx = got
        r = await env.repo()
        try:
            if what == "edit":
                text = data.get("text")
                if not isinstance(text, str):
                    return bad("text is required")
                res = await replace_page_text(r, doc_id, idx, text, "hand edit (web)")
            elif what == "reread":
                res = await reread_page(r, doc_id, idx)
            else:
                res = await revert_page(r, doc_id, idx)
        except PageFixError as exc:
            return bad(str(exc), 409)
        return JSONResponse(_jsonable(res), headers=env.headers)

    async def edit(request):
        return await page_change(request, "edit")

    async def reread(request):
        return await page_change(request, "reread")

    async def revert(request):
        return await page_change(request, "revert")

    async def nope(request):
        return PlainTextResponse("POST only", 405)

    return [Route("/review", review_page), Route("/review/queue", queue),
            Route("/review/s/{sid:int}", one, methods=["GET"]), Route("/review/s/{sid:int}/act", act, methods=["POST"]),
            Route("/doc/{doc_id:int}/edit/{idx:int}", edit, methods=["POST"]),
            Route("/doc/{doc_id:int}/reread/{idx:int}", reread, methods=["POST"]),
            Route("/doc/{doc_id:int}/revert/{idx:int}", revert, methods=["POST"])]


REVIEW = asset("review.html")   # the page template (shared with the Go server)
