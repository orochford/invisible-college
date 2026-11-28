"""Web page: the news (/news), a news reader. Items show as cards with the feed's picture (or the publisher's icon),
a list, or a magazine layout (remembered in localStorage), filtered to reported sightings, relevant (the default),
all, starred or unread, by feed and by a search; tab, filter, feed and search live in the URL (?tab=feeds, ?view=,
?feed=, ?q=). An item opens in a reading pane beside the list; star and read flags are kept in rss_items. Keys:
j/k next/previous, o open, m read/unread, s star, v the original article, Esc close. The Feeds tab subscribes by URL
(a feed, or a page that advertises one), edits, pauses, removes and refreshes feeds, and imports and exports OPML.

Routes (all need the token; POSTs also this page's own origin and a JSON body, OPML import the file's bytes):
  GET  /news                        the page
  GET  /news/feeds                  feeds as JSON
  GET  /news/items?view=&feed=&q=&offset=&limit=   {items, more, counts}: view sightings|relevant|all|starred|unread,
                                    q searches titles and summaries, 40 a page
  GET  /news/item/<id>              one item in full (summary and content) for the reading pane
  POST /news/item/<id>              {read?, starred?}  -> {id, read, starred}
  POST /news/read-all               {view, feed?, q?}  mark read what those filters show -> {marked}
  POST /news/add                    {url, folder, every_minutes, auto_collection}
  POST /news/feed/<id>              {title?, folder?, every_minutes?, enabled?, auto_collection?}
  POST /news/feed/<id>/remove       {}
  POST /news/refresh                {ids?: [..]}   (all enabled feeds when empty)
  POST /news/opml                   body: an OPML file (≤ 2 MB)
  GET  /news/opml                   download the subscriptions as OPML
"""
from __future__ import annotations

import ipaddress
import json
import socket
from datetime import datetime
from urllib.parse import urlsplit

from .assets import asset

PAGE = ("news", "News", "The latest from RSS and Atom feeds, scored for relevance and checked for reported sightings; manage the feeds.")

OPML_MAX = 2 * 1024 * 1024


def public_url(url: str) -> str | None:
    """Why a feed URL is refused, or None. Only http(s); not this machine or link-local addresses (the server
    fetches the URL, so a LAN page must not be able to point it at local services)."""
    try:
        parts = urlsplit(url.strip())
    except ValueError:
        return "not a URL"
    if parts.scheme not in ("http", "https") or not parts.hostname:
        return "only http:// and https:// feed addresses"
    try:
        infos = socket.getaddrinfo(parts.hostname, None)
    except OSError:
        return f"can't find {parts.hostname}"
    for info in infos:
        ip = ipaddress.ip_address(info[4][0].split("%")[0])
        if ip.is_loopback or ip.is_link_local or ip.is_unspecified or ip.is_multicast:
            return f"{parts.hostname} is a local address"
    return None


# The reading filters: an item reported a sighting (the sighting check said new or retelling, or sightings were
# extracted from it); is relevant (score 2+, or not scored yet, so nothing new is hidden); anything; starred; unread.
VIEWS = {"sightings": "(i.sighting_kind IN ('new', 'retelling') OR coalesce(i.sightings_rows, 0) > 0)",
         "relevant": "coalesce(i.relevance, 3) >= 2",
         "all": "true",
         "starred": "i.starred",
         "unread": "NOT i.read"}
PER_PAGE = 40
SUMMARY_CHARS = 600         # the list carries the start of the summary; the reading pane fetches the whole item
ITEM_KEYS = ("id", "title", "link", "resolved_link", "published", "created_at", "feed_id", "feed_title", "feed_site",
             "relevance", "relevance_why", "document_id", "read", "starred", "sighting_kind", "sighting_why",
             "sightings_rows", "sightings_doc", "image", "author", "summary")
DETAIL_KEYS = ITEM_KEYS + ("content", "guid")


def _filters(feed_id: int | None, q: str | None, args: list) -> list[str]:
    """WHERE parts for a feed and a search (every word in the title or summary), adding their values to args."""
    def arg(v):
        args.append(v)
        return f"${len(args)}"
    where = []
    if feed_id is not None:
        where.append(f"i.feed_id = {arg(feed_id)}")
    for w in (q or "").split()[:8]:
        p = arg("%" + w.replace("\\", "\\\\").replace("%", "\\%").replace("_", "\\_")[:100] + "%")
        where.append(f"(i.title ILIKE {p} OR i.summary ILIKE {p})")
    return where or ["true"]


async def list_items(repo, view: str = "all", feed_id: int | None = None, offset: int = 0,
                     limit: int = PER_PAGE, q: str | None = None) -> dict:
    """One page of items for a view (and optional search), newest first, with each view's count (for the filter
    chips) and whether there is more. The columns from news_intel and news_sightings must exist (ensure_tables)."""
    args: list = []
    where = " AND ".join(_filters(feed_id, q, args))
    async with repo.db.acquire() as c:
        counts = dict(await c.fetchrow(
            "SELECT " + ", ".join(f"count(*) FILTER (WHERE {w}) AS {k}" for k, w in VIEWS.items())
            + f" FROM rss_items i WHERE {where}", *args))
        n = len(args)
        rows = await c.fetch(
            f"SELECT i.*, left(i.summary, {SUMMARY_CHARS}) AS summary_head, f.title AS feed_title, f.site AS feed_site "
            f"FROM rss_items i JOIN rss_feeds f ON f.id = i.feed_id WHERE {where} AND {VIEWS[view]} "
            f"ORDER BY coalesce(i.published, i.created_at) DESC, i.id DESC LIMIT ${n + 1} OFFSET ${n + 2}",
            *args, limit + 1, offset)
    items = [_jsonable({k: r.get("summary_head" if k == "summary" else k) for k in ITEM_KEYS}) for r in rows[:limit]]
    return {"view": view, "items": items, "offset": offset, "more": len(rows) > limit, "counts": counts}


async def get_item(repo, item_id: int) -> dict | None:
    async with repo.db.acquire() as c:
        r = await c.fetchrow("SELECT i.*, f.title AS feed_title, f.site AS feed_site FROM rss_items i "
                             "JOIN rss_feeds f ON f.id = i.feed_id WHERE i.id = $1", item_id)
    return _jsonable({k: r.get(k) for k in DETAIL_KEYS}) if r else None


async def mark_all_read(repo, view: str = "all", feed_id: int | None = None, q: str | None = None) -> int:
    """Mark read every unread item the current filters show (view, feed, search). Returns how many."""
    args: list = []
    where = " AND ".join(_filters(feed_id, q, args))
    async with repo.db.acquire() as c:
        res = await c.execute(f"UPDATE rss_items i SET read = true WHERE {where} AND {VIEWS[view]} AND NOT i.read",
                              *args)
    return int(res.split()[-1])


def _jsonable(d: dict) -> dict:
    return {k: (v.isoformat() if isinstance(v, datetime) else v) for k, v in d.items()}


def routes(env) -> list:
    import asyncio

    from starlette.responses import HTMLResponse, JSONResponse, Response
    from starlette.routing import Route

    from . import rss
    from .pageview import STYLE, _h
    from .profile import load_profile
    from .rag import RAG
    from .web_chat import same_origin

    state: dict = {}

    def bad(msg: str, code: int = 400):
        return JSONResponse({"error": msg}, status_code=code, headers=env.headers)

    async def ctx():
        repo = await env.repo()
        if "rag" not in state:
            state["rag"] = RAG(repo, (env.profile or load_profile(None)).workspace_path)
        return repo, state["rag"]

    async def body(request) -> dict | None:
        if not env.authorized(request) or not same_origin(request):
            return None
        if not request.headers.get("content-type", "").startswith("application/json"):
            return None
        try:
            data = await request.json()
        except ValueError:
            return None
        return data if isinstance(data, dict) else None

    def fid(request) -> int:
        try:
            return int(request.path_params["fid"])
        except (KeyError, ValueError):
            return 0

    async def page(request):
        if not env.authorized(request):
            return env.denied()
        from .web_nav import TOPBAR_CSS, topbar
        t = request.query_params["t"]
        html = (NEWS.replace("__STYLE__", STYLE).replace("__TITLE__", _h(env.title)).replace("__T__", _h(t))
                .replace("__TOPBAR__", TOPBAR_CSS + topbar(t, "News", active="news", site=env.title))
                .replace("__CFG__", json.dumps({"token": t, "per": PER_PAGE}).replace("<", "\\u003c")))
        # pictures are hot-linked from the publishers (no referrer is sent: Referrer-Policy and referrerpolicy)
        csp = env.headers.get("Content-Security-Policy", "")
        hdrs = {**env.headers, "Content-Security-Policy": csp.replace("img-src 'self' data:",
                                                                      "img-src 'self' data: https: http:")}
        return HTMLResponse(env.skeleton(html), headers=hdrs)

    async def feeds(request):
        if not env.authorized(request):
            return env.denied()
        repo, _ = await ctx()
        return JSONResponse([_jsonable(f) for f in await rss.list_feeds(repo)], headers=env.headers)

    async def cols_repo():
        repo, _ = await ctx()
        if not state.get("cols"):
            from . import news_intel, news_sightings
            await news_intel.ensure_tables(repo)        # relevance, relevance_why
            await news_sightings.ensure_tables(repo)    # sighting_kind, sighting_why, sightings_*, resolved_link
            state["cols"] = True
        return repo

    def feed_of(v) -> int | None:
        return int(v) if str(v or "").isdigit() else None

    async def items(request):
        if not env.authorized(request):
            return env.denied()
        qp = request.query_params
        repo = await cols_repo()
        view = qp.get("view") if qp.get("view") in VIEWS else "all"
        offset = min(int(qp["offset"]), 100000) if qp.get("offset", "").isdigit() else 0
        limit = max(1, min(int(qp["limit"]), 200)) if qp.get("limit", "").isdigit() else PER_PAGE
        return JSONResponse(await list_items(repo, view, feed_of(qp.get("feed")), offset, limit,
                                             (qp.get("q") or "")[:300]), headers=env.headers)

    def iid(request) -> int:
        try:
            return int(request.path_params["iid"])
        except (KeyError, ValueError):
            return 0

    async def item_get(request):
        if not env.authorized(request):
            return env.denied()
        it = await get_item(await cols_repo(), iid(request))
        return JSONResponse(it, headers=env.headers) if it else bad("no such item", 404)

    async def item_mark(request):
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        flags = {k: bool(data[k]) for k in ("read", "starred") if k in data}
        if not flags:
            return bad("give read and/or starred")
        repo = await cols_repo()
        async with repo.db.acquire() as c:
            row = await c.fetchrow("SELECT id FROM rss_items WHERE id = $1", iid(request))
        if not row:
            return bad("no such item", 404)
        await rss.mark(repo, [iid(request)], **flags)
        async with repo.db.acquire() as c:
            row = await c.fetchrow("SELECT id, read, starred FROM rss_items WHERE id = $1", iid(request))
        return JSONResponse({"ok": True, **dict(row)}, headers=env.headers)

    async def read_all(request):
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        view = data.get("view") if data.get("view") in VIEWS else "all"
        n = await mark_all_read(await cols_repo(), view, feed_of(data.get("feed")), str(data.get("q") or "")[:300])
        return JSONResponse({"ok": True, "marked": n}, headers=env.headers)

    async def add(request):
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        url = str(data.get("url") or "").strip()[:2000]
        why = await asyncio.to_thread(public_url, url) if url else "give a feed or page address"
        if why:
            return bad(why)
        try:
            every = max(5, min(10080, int(data.get("every_minutes") or 60)))
        except (TypeError, ValueError):
            return bad("every_minutes must be a number")
        repo, _ = await ctx()
        try:
            f = await rss.subscribe(repo, url, str(data.get("folder") or "").strip()[:80], None, every,
                                    (str(data.get("auto_collection") or "").strip()[:120] or None))
        except Exception as exc:
            return bad(f"no feed found there: {type(exc).__name__}: {exc}"[:300], 422)
        f.pop("new_ids", None)
        tri = f.pop("triage", None) or {}
        return JSONResponse({"feed": _jsonable(f), "new": f.get("new", 0), "scored": tri.get("scored"),
                             "found_at": f["url"], "asked": url}, headers=env.headers)

    async def edit(request):
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        repo, _ = await ctx()
        if not (await rss.find_feed(repo, str(fid(request)))):
            return bad("no such feed", 404)
        fields = {}
        if "title" in data:
            fields["title"] = str(data["title"]).strip()[:300] or None
        if "folder" in data:
            fields["folder"] = str(data["folder"] or "").strip()[:80]
        if "every_minutes" in data:
            try:
                fields["every_minutes"] = max(5, min(10080, int(data["every_minutes"])))
            except (TypeError, ValueError):
                return bad("every_minutes must be a number")
        if "enabled" in data:
            fields["enabled"] = bool(data["enabled"])
        if "auto_collection" in data:
            fields["auto_collection"] = str(data["auto_collection"] or "").strip()[:120] or None
        fields = {k: v for k, v in fields.items() if not (k == "title" and v is None)}
        await rss.update_feed(repo, fid(request), **fields)
        return JSONResponse({"ok": True, "feed": _jsonable(await rss.find_feed(repo, str(fid(request))))},
                            headers=env.headers)

    async def remove(request):
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        repo, _ = await ctx()
        return JSONResponse({"removed": await rss.unsubscribe(repo, fid(request))}, headers=env.headers)

    async def refresh(request):
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        ids = [int(i) for i in (data.get("ids") or []) if str(i).isdigit()][:500]
        repo, rag = await ctx()
        res = await rss.refresh(repo, rag, feed_ids=ids or None)
        return JSONResponse({"text": rss.describe_refresh(res), "new": res.get("new", 0),
                             "errors": res.get("errors", []), "skipped": res.get("skipped", False)},
                            headers=env.headers)

    async def opml_in(request):
        if not env.authorized(request) or not same_origin(request):
            return bad("needs the token and this page's origin", 403)
        try:
            length = int(request.headers.get("content-length") or -1)
        except ValueError:
            length = -1
        if length < 0:
            return bad("the size must be given (Content-Length)", 411)
        if length > OPML_MAX:
            return bad("an OPML file over 2 MB is not a feed list", 413)
        raw = b""
        async for chunk in request.stream():
            raw += chunk
            if len(raw) > OPML_MAX:
                return bad("an OPML file over 2 MB is not a feed list", 413)
        text = raw.decode("utf-8", errors="replace")
        try:
            entries = rss.read_opml(text)
        except Exception as exc:
            return bad(f"not an OPML file: {type(exc).__name__}"[:200])
        if not entries:
            return bad("no feeds found in that OPML file")
        repo, _ = await ctx()
        ok, failed = 0, []
        for e in entries[:500]:
            why = await asyncio.to_thread(public_url, e["url"])
            if why:
                failed.append([e["url"], why])
                continue
            try:
                await rss.subscribe(repo, e["url"], e.get("folder") or "", e.get("title"))
                ok += 1
            except Exception as exc:
                failed.append([e["url"], f"{type(exc).__name__}: {exc}"[:160]])
        return JSONResponse({"subscribed": ok, "failed": failed, "total": len(entries)}, headers=env.headers)

    async def opml_out(request):
        if not env.authorized(request):
            return env.denied()
        repo, _ = await ctx()
        return Response(await rss.export_opml(repo), media_type="text/x-opml",
                        headers={**env.headers, "Content-Disposition": 'attachment; filename="feeds.opml"'})

    return [Route("/news", page), Route("/news/feeds", feeds), Route("/news/items", items),
            Route("/news/item/{iid:int}", item_get, methods=["GET"]),
            Route("/news/item/{iid:int}", item_mark, methods=["POST"]),
            Route("/news/read-all", read_all, methods=["POST"]),
            Route("/news/add", add, methods=["POST"]), Route("/news/feed/{fid:int}", edit, methods=["POST"]),
            Route("/news/feed/{fid:int}/remove", remove, methods=["POST"]),
            Route("/news/refresh", refresh, methods=["POST"]),
            Route("/news/opml", opml_in, methods=["POST"]), Route("/news/opml", opml_out, methods=["GET"])]


NEWS = asset("news.html")   # the page template (shared with the Go server)
