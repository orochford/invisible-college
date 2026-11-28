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


NEWS = r"""<title>News · __TITLE__</title>
<style>__STYLE__
body { padding-bottom: 48px; overflow-wrap: anywhere }
.k { font-size: 13px; color: var(--ink-2) }
.err { color: var(--bad) }
main.nw { max-width: 1320px; margin: 0 auto; padding: 20px 24px 0; min-width: 0 }
[role="tabpanel"][hidden], [hidden] { display: none !important }
.phead { margin-bottom: 16px }
.phead .seg .n { font-weight: 400; color: var(--ink-2); font-size: 12px; margin-left: 3px }
svg.i { width: 16px; height: 16px; flex: none; fill: none; stroke: currentColor; stroke-width: 1.8; stroke-linecap: round;
  stroke-linejoin: round; vertical-align: -3px }
/* controls */
.ctl { display: flex; flex-wrap: wrap; gap: 10px 12px; align-items: center; justify-content: space-between;
  padding: 10px 0 14px; position: sticky; top: var(--bar-h, 52px); z-index: 6; background: var(--paper) }
.ctl .views { max-width: 100%; overflow-x: auto; scrollbar-width: none }
.ctl .views::-webkit-scrollbar { display: none }
.ctl .views b { font-weight: 500; font-variant-numeric: tabular-nums; margin-left: 5px; color: var(--ink-2); font-size: 12px }
.ctl .views [aria-pressed="true"] b { color: var(--accent) }
.ctl .views .short { display: none }
.ctl .filters { flex: 1 1 auto; justify-content: flex-start }
.ctl .search { display: flex; align-items: center; gap: 6px; height: 34px; padding: 0 10px; border: 1px solid var(--rule);
  border-radius: 8px; background: var(--surface); color: var(--ink-2); flex: 0 1 260px; min-width: 0 }
.ctl .search:focus-within { border-color: var(--accent) }
.ctl .search input { border: 0; background: none; padding: 0; outline: none; flex: 1; min-width: 0; height: 32px }
.ctl select { max-width: 220px; height: 34px; border-radius: 8px; padding: 0 8px }
.ctl #layout button { display: inline-flex; align-items: center; gap: 5px }
.ctl .btn { height: 34px } .ctl #readall .short { display: none }
/* the list */
#list { min-width: 0 }
h3.day { grid-column: 1 / -1; margin: 10px 0 -4px; font-size: 13px; font-weight: 600; color: var(--ink-2); display: flex;
  align-items: center; gap: 10px }
h3.day::after { content: ""; flex: 1; height: 1px; background: var(--rule) }
h3.day:first-child { margin-top: 0 }
.nc { position: relative; display: flex; flex-direction: column; min-width: 0; background: var(--surface);
  border: 1px solid var(--rule); border-radius: 12px; overflow: hidden; cursor: pointer;
  transition: border-color .12s, box-shadow .12s, transform .12s }
.nc:hover { border-color: color-mix(in srgb, var(--accent) 45%, var(--rule)); box-shadow: 0 4px 14px rgba(0, 0, 0, .07) }
.nc.sel { border-color: var(--accent); box-shadow: 0 0 0 2px color-mix(in srgb, var(--accent) 35%, transparent) }
.nc:focus-visible { outline: 2px solid var(--accent-2); outline-offset: 2px }
.ph { position: relative; aspect-ratio: 16 / 9; overflow: hidden; flex: none; background: var(--paper) }
.ph img.pic { position: absolute; inset: 0; width: 100%; height: 100%; object-fit: cover; display: block }
.ph .ph0 { position: absolute; inset: 0; display: grid; place-items: center; align-content: center; gap: 8px; padding: 10px;
  text-align: center; background: linear-gradient(135deg, color-mix(in srgb, var(--h) 24%, var(--surface)),
  color-mix(in srgb, var(--h) 7%, var(--surface))); color: color-mix(in srgb, var(--h) 70%, var(--ink)) }
.ph .ph0 .mono { display: grid; place-items: center; width: 46px; height: 46px; border-radius: 12px; background: var(--surface);
  box-shadow: 0 1px 3px rgba(0, 0, 0, .12); font: 700 22px/1 "Helvetica Neue", Arial, sans-serif; overflow: hidden }
.ph .ph0 .mono img { width: 32px; height: 32px }
.ph .ph0 .pub { font-size: 13px; font-weight: 600; max-width: 90%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap }
.nc .bd { display: flex; flex-direction: column; gap: 7px; padding: 12px 14px 10px; flex: 1; min-width: 0 }
.src { display: flex; align-items: center; gap: 6px; font-size: 12.5px; color: var(--ink-2); min-width: 0 }
.src .fav { width: 16px; height: 16px; border-radius: 4px; flex: none }
.src .nm { font-weight: 600; color: var(--ink); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; min-width: 0 }
.src .tm { white-space: nowrap; flex: none }
.src .ud { width: 8px; height: 8px; border-radius: 50%; background: var(--accent); flex: none; margin-left: auto }
.nc h3 { margin: 0; font-size: 16px; line-height: 1.35; font-weight: 600; display: -webkit-box; -webkit-line-clamp: 3;
  -webkit-box-orient: vertical; overflow: hidden }
.nc h3 a { color: var(--ink); text-decoration: none }
.nc h3 a:hover { color: var(--accent) }
.nc.read h3 a { color: var(--ink-2); font-weight: 500 }
.nc.read .ph { opacity: .72 }
.nc .sum { margin: 0; font-size: 13.5px; line-height: 1.45; color: var(--ink-2); display: -webkit-box; -webkit-line-clamp: 2;
  -webkit-box-orient: vertical; overflow: hidden }
.pills { display: flex; flex-wrap: wrap; gap: 5px }
.pills a.pill { text-decoration: none }
.acts { display: flex; align-items: center; gap: 2px; margin-top: auto; padding-top: 4px; border-top: 1px solid var(--rule) }
.acts button, .acts a { display: inline-flex; align-items: center; gap: 5px; height: 30px; padding: 0 8px; border: 0;
  border-radius: 7px; background: none; color: var(--ink-2); font-size: 12.5px; text-decoration: none; white-space: nowrap }
.acts button:hover, .acts a:hover { background: var(--paper); color: var(--ink) }
.acts .grow { flex: 1 }
.acts .on-star { color: var(--hue-1) } .acts .on-star svg { fill: currentColor }
.acts .lbl { display: none }
/* cards */
#list.v-cards { display: grid; gap: 16px; grid-template-columns: repeat(auto-fill, minmax(min(100%, 290px), 1fr)) }
/* magazine: a lead story, then large cards */
#list.v-mag { display: grid; gap: 20px; grid-template-columns: repeat(auto-fill, minmax(min(100%, 340px), 1fr)) }
#list.v-mag .ph { aspect-ratio: 3 / 2 }
#list.v-mag .nc h3 { font-size: 18px; font-family: Georgia, "Times New Roman", serif; line-height: 1.3 }
#list.v-mag .nc .sum { -webkit-line-clamp: 4; font-size: 14px }
#list.v-mag article.nc:first-of-type { grid-column: 1 / -1; flex-direction: row }
#list.v-mag article.nc:first-of-type .ph { flex: 1.35 1 0; aspect-ratio: auto; min-height: 320px }
#list.v-mag article.nc:first-of-type .bd { flex: 1 1 0; padding: 22px 24px 14px; gap: 10px }
#list.v-mag article.nc:first-of-type h3 { font-size: 28px; -webkit-line-clamp: 4 }
#list.v-mag article.nc:first-of-type .sum { -webkit-line-clamp: 7; font-size: 15px }
/* list: compact rows */
#list.v-list { display: grid; gap: 0; background: var(--surface); border: 1px solid var(--rule); border-radius: 12px; overflow: hidden }
#list.v-list h3.day { margin: 0; padding: 10px 14px 6px; background: var(--paper); border-bottom: 1px solid var(--rule) }
#list.v-list h3.day::after { display: none }
#list.v-list .nc { flex-direction: row; align-items: center; border: 0; border-bottom: 1px solid var(--rule); border-radius: 0;
  box-shadow: none; gap: 0 }
#list.v-list .nc:hover { background: color-mix(in srgb, var(--paper) 55%, var(--surface)) }
#list.v-list .nc.sel { box-shadow: inset 3px 0 0 var(--accent) }
#list.v-list .ph { width: 112px; aspect-ratio: 4 / 3; margin: 10px 0 10px 12px; border-radius: 8px }
#list.v-list .ph .ph0 .mono { width: 34px; height: 34px; font-size: 16px; border-radius: 9px }
#list.v-list .ph .ph0 .mono img { width: 22px; height: 22px }
#list.v-list .ph .ph0 .pub { display: none }
#list.v-list .bd { padding: 10px 12px; gap: 4px }
#list.v-list .nc h3 { font-size: 15px; -webkit-line-clamp: 2 }
#list.v-list .sum { -webkit-line-clamp: 1 }
#list.v-list .bd { display: grid; grid-template-columns: minmax(0, 1fr) auto; column-gap: 12px; align-content: center }
#list.v-list .bd > * { grid-column: 1 }
#list.v-list .acts { grid-column: 2; grid-row: 1 / span 4; align-self: center; border-top: 0; padding-top: 0; margin-top: 0 }
#list.v-list .acts .grow { display: none }
#list.v-list .acts a span { display: none }
.empty { padding: 40px 20px; text-align: center; color: var(--ink-2) }
#more { display: flex; margin: 18px auto 0 }
.legend { margin-top: 22px; line-height: 1.9 }
kbd { font: 11px ui-monospace, Menlo, monospace; border: 1px solid var(--rule); border-bottom-width: 2px; border-radius: 4px;
  padding: 0 5px; background: var(--surface); color: var(--ink) }
/* the reading pane */
.scrim { position: fixed; inset: 0; z-index: 48; background: rgba(10, 12, 18, .38) }
.drawer { position: fixed; top: 0; right: 0; bottom: 0; z-index: 50; width: min(720px, 100%); display: flex; flex-direction: column;
  background: var(--surface); border-left: 1px solid var(--rule); box-shadow: -12px 0 32px rgba(0, 0, 0, .18);
  animation: dslide .16s ease-out }
@keyframes dslide { from { transform: translateX(24px); opacity: .4 } to { transform: none; opacity: 1 } }
.drawer .dbar { display: flex; align-items: center; gap: 6px; padding: 10px 14px; border-bottom: 1px solid var(--rule); flex-wrap: wrap }
.drawer .dbar .grow { flex: 1 }
.drawer .dbar button, .drawer .dbar a.btn { height: 32px; display: inline-flex; align-items: center; gap: 6px; border-radius: 8px }
.drawer .dbar button.ic { width: 32px; padding: 0; justify-content: center }
.drawer .dbar .on-star { color: var(--hue-1) } .drawer .dbar .on-star svg { fill: currentColor }
.drawer .dscroll { overflow-y: auto; flex: 1; overscroll-behavior: contain }
.rd { max-width: 640px; margin: 0 auto; padding: 22px 24px 40px }
.rd .hero { width: 100%; max-height: 360px; object-fit: cover; border-radius: 10px; display: block; margin-bottom: 18px;
  background: var(--paper) }
.rd h2 { font: 600 26px/1.25 Georgia, "Times New Roman", serif; margin: 8px 0 12px }
.rd .whys { display: grid; gap: 6px; margin: 14px 0; padding: 10px 12px; border-radius: 10px; background: var(--paper);
  font-size: 13.5px; color: var(--ink-2) }
.rd .whys b { color: var(--ink); font-weight: 600 }
.rd .text { font: 17px/1.65 Georgia, "Times New Roman", serif; color: var(--ink) }
.rd .text p { margin: 0 0 1em }
.rd .note { font-size: 13.5px; color: var(--ink-2); padding: 10px 12px; border: 1px dashed var(--rule); border-radius: 10px }
.rd .links { display: flex; flex-wrap: wrap; gap: 8px; margin-top: 22px; padding-top: 16px; border-top: 1px solid var(--rule) }
/* feeds tab */
.panels { display: grid; gap: 16px }
.card h2 { margin: 0 0 12px; font-size: 15px }
#msg { margin: 0 0 12px } #msg:empty { display: none }
form.add { display: grid; grid-template-columns: 2fr 1fr 120px 1fr auto; gap: 10px; align-items: end }
form.add h2 { grid-column: 1 / -1; margin: 0 }
form.add input { height: 34px; border-radius: 8px; width: 100%; min-width: 0 }
label { display: grid; gap: 4px; font-size: 12.5px; color: var(--ink-2); min-width: 0 }
.fhead { display: flex; flex-wrap: wrap; gap: 10px; align-items: center; justify-content: space-between; margin-bottom: 12px }
.fhead h2 { margin: 0 } .fhead .bar { display: flex; flex-wrap: wrap; gap: 8px; align-items: center }
.fhead input[type=file] { max-width: 200px; font-size: 12.5px; border: 0; padding: 0; background: none }
.fhead label.imp { display: inline-flex; align-items: center; gap: 8px; font-size: 13px }
table.tbl.feeds td { vertical-align: middle }
table.tbl.feeds .name { display: flex; align-items: center; gap: 8px; font-weight: 600; color: var(--ink); text-decoration: none }
table.tbl.feeds .name img { width: 18px; height: 18px; border-radius: 4px }
table.tbl.feeds tr.off .name { color: var(--ink-2); text-decoration: line-through }
table.tbl.feeds .url { font-size: 12px; color: var(--ink-2); max-width: 260px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap }
table.tbl.feeds input { height: 30px; border-radius: 7px; font-size: 13px }
table.tbl.feeds .folder { width: 100px } table.tbl.feeds .every { width: 64px } table.tbl.feeds .coll { width: 120px }
table.tbl.feeds th, table.tbl.feeds td { padding-left: 8px; padding-right: 8px }
table.tbl.feeds .nums .k { font-size: 12px; margin-top: 3px }
table.tbl.feeds .nums { white-space: nowrap; font-size: 13px; font-variant-numeric: tabular-nums }
table.tbl.feeds .acts2 { display: flex; gap: 4px; justify-content: flex-end; white-space: nowrap }
table.tbl.feeds .acts2 button, table.tbl.feeds .acts2 a { font-size: 12.5px; height: 30px; padding: 0 10px; border-radius: 7px;
  display: inline-flex; align-items: center; text-decoration: none; border: 1px solid var(--rule); background: var(--surface); color: var(--ink) }
label.sw { display: inline-flex; align-items: center; gap: 6px; font-size: 13px; color: var(--ink); white-space: nowrap }
label.sw input { margin: 0 }
/* narrower screens */
@media (max-width: 1100px) {
  table.tbl.feeds thead { display: none }
  table.tbl.feeds, table.tbl.feeds tbody, table.tbl.feeds tr, table.tbl.feeds td { display: block; width: 100% }
  table.tbl.feeds tr { border-bottom: 1px solid var(--rule); padding: 8px 0 }
  table.tbl.feeds td { border: 0; padding: 4px 12px }
  table.tbl.feeds td[data-l] { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 8px }
  table.tbl.feeds td[data-l]::before { content: attr(data-l); flex: none; width: 90px; font-size: 12px; color: var(--ink-2) }
  table.tbl.feeds .url { max-width: 100% }
  table.tbl.feeds .acts2 { justify-content: flex-start }
}
@media (max-width: 900px) {
  #list.v-mag article.nc:first-of-type { flex-direction: column }
  #list.v-mag article.nc:first-of-type .ph { aspect-ratio: 16 / 9; min-height: 0; flex: none }
  #list.v-mag article.nc:first-of-type h3 { font-size: 22px }
  form.add { grid-template-columns: 1fr 1fr } form.add .wide { grid-column: 1 / -1 }
}
@media (max-width: 600px) {
  main.nw { padding: 14px 12px 0 }
  .phead h1 { font-size: 20px }
  .ctl { position: static; padding-top: 4px }
  .ctl .views { width: 100% } .ctl .views button { flex: 1 0 auto; padding: 5px 7px }
  .ctl .views button:not([aria-pressed="true"]) b { display: none }
  .ctl #readall .lbl { display: none } .ctl #readall .short { display: inline }
  .nc .ph.noimg { aspect-ratio: 3 / 1 }
  .nc .ph.noimg .ph0 { display: flex; justify-content: center; gap: 12px }
  .ctl .views .long { display: none } .ctl .views .short { display: inline }
  .ctl .filters { width: 100% }
  .ctl .search { flex: 1 1 100% }
  .ctl select { flex: 1 1 0; min-width: 120px; max-width: none }
  .ctl #layout .lbl { display: none }
  #list.v-list .ph { width: 76px; margin-left: 10px }
  #list.v-list .acts { display: none }
  .rd { padding: 16px 16px 40px } .rd h2 { font-size: 22px } .rd .text { font-size: 16px }
  .drawer .dbar .lbl { display: none }
}
</style>
__TOPBAR__
<main class="nw">
  <div class="phead">
    <div><h1>News</h1><p id="sub">Loading the latest items…</p></div>
    <div class="seg" role="tablist" aria-label="News sections">
      <button role="tab" id="t-read" data-tab="read" aria-controls="p-read">Latest news</button>
      <button role="tab" id="t-feeds" data-tab="feeds" aria-controls="p-feeds">Feeds<span class="n" id="nfeeds"></span></button>
    </div>
  </div>
  <section id="p-read" role="tabpanel" aria-labelledby="t-read">
    <div class="ctl">
      <div class="seg views" id="views" role="group" aria-label="Show">
        <button data-view="sightings" title="items the sighting check said report a sighting (new or a retelling)"><span class="long">Reported sightings</span><span class="short">Sightings</span><b id="c-sightings"></b></button>
        <button data-view="relevant" title="relevance 2 or 3, plus items not scored yet">Relevant<b id="c-relevant"></b></button>
        <button data-view="all">All<b id="c-all"></b></button>
        <button data-view="starred">Starred<b id="c-starred"></b></button>
        <button data-view="unread">Unread<b id="c-unread"></b></button>
      </div>
      <div class="filters">
        <label class="search"><svg class="i" viewBox="0 0 24 24"><circle cx="11" cy="11" r="7"/><path d="m20 20-3.5-3.5"/></svg>
          <input id="q" type="search" placeholder="Search titles and summaries" aria-label="Search the news" autocomplete="off"></label>
        <select id="i-feed" aria-label="Feed"><option value="">All feeds</option></select>
        <div class="seg" id="layout" role="group" aria-label="Layout">
          <button data-layout="cards" title="Cards"><svg class="i" viewBox="0 0 24 24"><rect x="3" y="3" width="7.5" height="7.5" rx="1.5"/><rect x="13.5" y="3" width="7.5" height="7.5" rx="1.5"/><rect x="3" y="13.5" width="7.5" height="7.5" rx="1.5"/><rect x="13.5" y="13.5" width="7.5" height="7.5" rx="1.5"/></svg><span class="lbl">Cards</span></button>
          <button data-layout="list" title="List"><svg class="i" viewBox="0 0 24 24"><path d="M9 6h12M9 12h12M9 18h12"/><rect x="3" y="4.5" width="3" height="3" rx=".5"/><rect x="3" y="10.5" width="3" height="3" rx=".5"/><rect x="3" y="16.5" width="3" height="3" rx=".5"/></svg><span class="lbl">List</span></button>
          <button data-layout="mag" title="Magazine"><svg class="i" viewBox="0 0 24 24"><rect x="3" y="3" width="18" height="9" rx="1.5"/><path d="M3 16h7M3 20h7M14 16h7M14 20h7"/></svg><span class="lbl">Magazine</span></button>
        </div>
        <button class="btn ghost" id="readall" title="mark read every item the current filters show"><svg class="i" viewBox="0 0 24 24"><path d="m4 12 5 5L20 6"/></svg><span class="lbl">Mark all read</span><span class="short">All read</span></button>
      </div>
    </div>
    <div id="list" class="v-cards" aria-live="polite"></div>
    <button id="more" class="btn ghost" hidden>Load more</button>
    <p class="k legend">Keys: <kbd>j</kbd> <kbd>k</kbd> next / previous · <kbd>o</kbd> open · <kbd>m</kbd> read / unread ·
      <kbd>s</kbd> star · <kbd>v</kbd> original article · <kbd>Esc</kbd> close.
      Relevance is the model's 0–3 score for how much an item is about the research topic
      (<span class="pill ok dot">High</span> <span class="pill info">Relevant</span> <span class="pill warn">Low</span>
      <span class="pill muted">Off-topic</span>; unscored items show in every view). The sighting check marks items that
      report a <span class="pill h1 dot">sighting</span> or <span class="pill h4 dot">retell one</span>.</p>
  </section>
  <section id="p-feeds" role="tabpanel" aria-labelledby="t-feeds" hidden>
    <div id="msg" class="k" role="status" aria-live="polite"></div>
    <div class="panels">
      <form class="add card" id="addf">
        <h2>Subscribe</h2>
        <label class="wide">Feed or website address<input id="a-url" type="url" required placeholder="https://example.org/feed or a site's home page"></label>
        <label>Folder<input id="a-folder" placeholder="UAP"></label>
        <label>Check every (min)<input id="a-every" type="number" min="5" max="10080" value="60"></label>
        <label class="wide">Save items into collection (optional)<input id="a-coll" placeholder="leave empty to only read"></label>
        <button id="a-go" class="btn">Subscribe</button>
      </form>
      <div class="card">
        <div class="fhead"><h2>Subscriptions</h2>
          <div class="bar"><button id="r-all" class="btn ghost" title="fetch every enabled feed now; new items are scored by the model">Refresh all</button>
            <a class="btn ghost" href="/news/opml?t=__T__" download>Export OPML</a>
            <label class="imp">Import OPML <input id="opml" type="file" accept=".opml,.xml,text/xml"></label></div></div>
        <div id="feeds"></div>
      </div>
    </div>
  </section>
</main>
<div class="scrim" id="scrim" hidden></div>
<aside class="drawer" id="rd" role="dialog" aria-modal="true" aria-label="Article" hidden></aside>
<script>
(() => {
const CFG = __CFG__, T = CFG.token;
const $ = id => document.getElementById(id);
const esc = s => String(s ?? "").replace(/[&<>"']/g, c => ({"&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;"}[c]));
const q = (p, x = {}) => `${p}?${new URLSearchParams({t: T, ...x})}`;
const say = (t, err) => { $("msg").textContent = t; $("msg").className = "k" + (err ? " err" : ""); };
async function post(path, data) {
  const r = await fetch(q(path), {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(data || {})});
  const j = await r.json().catch(() => ({error: `HTTP ${r.status}`}));
  if (!r.ok || j.error) throw new Error(j.error || `HTTP ${r.status}`);
  return j;
}
const store = {get(k) { try { return localStorage.getItem(k); } catch (e) { return null; } },
               set(k, v) { try { localStorage.setItem(k, v); } catch (e) {} }};
const when = s => s ? new Date(s).toLocaleString([], {dateStyle: "medium", timeStyle: "short"}) : "never";
function ago(s) {
  const d = new Date(s), m = (Date.now() - d) / 6e4;
  if (m < 1) return "just now";
  if (m < 60) return `${Math.round(m)}m ago`;
  if (m < 24 * 60) return `${Math.round(m / 60)}h ago`;
  if (m < 7 * 24 * 60) return `${Math.round(m / 1440)}d ago`;
  return d.toLocaleDateString([], {day: "numeric", month: "short", year: m > 300 * 1440 ? "numeric" : undefined});
}
function dayOf(s) {
  const d = new Date(s), today = new Date(); today.setHours(0, 0, 0, 0);
  const diff = Math.round((today - new Date(d.getFullYear(), d.getMonth(), d.getDate())) / 864e5);
  return diff <= 0 ? "Today" : diff === 1 ? "Yesterday"
    : d.toLocaleDateString([], {weekday: "long", day: "numeric", month: "long", year: diff > 300 ? "numeric" : undefined});
}
const IC = {
  star: '<svg class="i" viewBox="0 0 24 24"><path d="m12 3 2.7 5.6 6.1.9-4.4 4.3 1 6.1L12 17l-5.4 2.9 1-6.1-4.4-4.3 6.1-.9z"/></svg>',
  read: '<svg class="i" viewBox="0 0 24 24"><circle cx="12" cy="12" r="8.5"/><path d="m8.5 12 2.5 2.5 4.5-5"/></svg>',
  unread: '<svg class="i" viewBox="0 0 24 24"><circle cx="12" cy="12" r="8.5"/><circle cx="12" cy="12" r="3" fill="currentColor"/></svg>',
  ext: '<svg class="i" viewBox="0 0 24 24"><path d="M14 4h6v6M20 4l-9 9M18 14v5a1 1 0 0 1-1 1H5a1 1 0 0 1-1-1V7a1 1 0 0 1 1-1h5"/></svg>',
  book: '<svg class="i" viewBox="0 0 24 24"><path d="M4 5a2 2 0 0 1 2-2h13v16H6a2 2 0 0 0-2 2z"/><path d="M4 21V5"/></svg>',
  close: '<svg class="i" viewBox="0 0 24 24"><path d="M6 6l12 12M18 6 6 18"/></svg>',
  prev: '<svg class="i" viewBox="0 0 24 24"><path d="m15 6-6 6 6 6"/></svg>',
  next: '<svg class="i" viewBox="0 0 24 24"><path d="m9 6 6 6-6 6"/></svg>'};

// where an item comes from: Google News items carry the publisher at the end of the title ("… - Variety")
const hostOf = u => { try { return new URL(u).hostname.replace(/^www\./, ""); } catch (e) { return ""; } };
function source(i) {
  const gnews = /(^|\.)news\.google\.com$/.test(hostOf(i.feed_site || "")) || /(^|\.)news\.google\.com$/.test(hostOf(i.link || ""));
  let title = i.title || "(untitled)", pub = "";
  if (gnews) { const m = /^(.*\S)\s+[-–—]\s+([^-–—]{2,80})$/.exec(title); if (m) { title = m[1]; pub = m[2].trim(); } }
  const host = hostOf(i.resolved_link || "") || (gnews ? "" : hostOf(i.link || "") || hostOf(i.feed_site || ""));
  return {title, pub, host, name: pub || i.feed_title || host, via: gnews ? i.feed_title : ""};
}
const fav = (host, sz = 64) => host ? `https://www.google.com/s2/favicons?domain=${encodeURIComponent(host)}&sz=${sz}` : "";
const HUES = ["var(--hue-1)", "var(--hue-2)", "var(--hue-3)", "var(--hue-4)"];
const hueOf = s => { let h = 0; for (const c of String(s)) h = (h * 31 + c.charCodeAt(0)) >>> 0; return HUES[h % 4]; };
const IMG = 'referrerpolicy="no-referrer" loading="lazy" decoding="async"';
function picture(i, src) {
  const initial = esc((src.name || "?").replace(/^(the|a)\s+/i, "").trim().charAt(0).toUpperCase() || "?");
  // Google's stand-in for an unknown site is a 16px globe: show the initial instead
  const back = `this.replaceWith(document.createTextNode('${initial}'))`;
  const mono = src.host ? `<img src="${esc(fav(src.host))}" alt="" ${IMG} onerror="${back}" onload="if (this.naturalWidth < 32) ${back}">` : initial;
  return `<div class="ph${i.image ? "" : " noimg"}" style="--h:${hueOf(src.name)}"><div class="ph0" aria-hidden="true"><span class="mono">${mono}</span><span class="pub">${esc(src.name)}</span></div>`
    + (i.image ? `<img class="pic" src="${esc(i.image)}" alt="" ${IMG} onerror="this.remove()">` : "") + `</div>`;
}
const REL = {3: ["ok dot", "High relevance"], 2: ["info", "Relevant"], 1: ["warn", "Low relevance"], 0: ["muted", "Off-topic"]};
function pills(i) {
  const r = REL[i.relevance] || ["muted", "Not scored"];
  let h = `<span class="pill ${r[0]}" title="${esc(i.relevance_why || "not scored yet")}">${r[1]}</span>`;
  if (i.sighting_kind === "new") h += `<span class="pill h1 dot" title="${esc(i.sighting_why || "")}">Sighting reported</span>`;
  else if (i.sighting_kind === "retelling") h += `<span class="pill h4 dot" title="${esc(i.sighting_why || "")}">Retells a sighting</span>`;
  if (i.sightings_rows && i.sightings_doc)
    h += `<a class="pill h2" href="${q(`/doc/${i.sightings_doc}`)}" title="sightings extracted from this article">${i.sightings_rows} sighting${i.sightings_rows > 1 ? "s" : ""} →</a>`;
  return h;
}
const href = i => i.resolved_link || i.link || "";
function summaryOf(i, src) {
  const s = (i.summary || "").trim();
  if (!s) return "";
  const norm = x => x.toLowerCase().replace(/\W+/g, "");
  return norm(s).startsWith(norm(src.title).slice(0, 40)) ? "" : s;   // Google News repeats the title
}
function cardHtml(i) {
  const src = source(i), sum = summaryOf(i, src), at = i.published || i.created_at;
  return `<article class="nc${i.read ? " read" : ""}" data-id="${i.id}" tabindex="-1">
    ${picture(i, src)}
    <div class="bd">
      <div class="src">${src.host ? `<img class="fav" src="${esc(fav(src.host, 32))}" alt="" ${IMG} onerror="this.remove()">` : ""}<span class="nm">${esc(src.name)}</span>
        <span class="tm" title="${esc(when(at))}">· ${esc(ago(at))}</span>${i.read ? "" : `<span class="ud" title="unread"></span>`}</div>
      <h3><a href="${esc(href(i))}" rel="noreferrer" target="_blank" data-act="open">${esc(src.title)}</a></h3>
      ${sum ? `<p class="sum">${esc(sum)}</p>` : ""}
      <div class="pills">${pills(i)}</div>
      <div class="acts">
        <button data-act="star" class="${i.starred ? "on-star" : ""}" title="${i.starred ? "Unstar" : "Star"} (s)" aria-pressed="${!!i.starred}">${IC.star}<span class="lbl">Star</span></button>
        <button data-act="read" title="Mark ${i.read ? "unread" : "read"} (m)">${i.read ? IC.unread : IC.read}<span class="lbl">${i.read ? "Unread" : "Read"}</span></button>
        ${i.document_id ? `<a href="${q(`/doc/${i.document_id}`)}" title="the article in the library">${IC.book}<span>Library</span></a>` : ""}
        <span class="grow"></span>
        ${href(i) ? `<a href="${esc(href(i))}" rel="noreferrer" target="_blank" title="the original article (v)">${IC.ext}<span>Open</span></a>` : ""}
      </div>
    </div></article>`;
}

// state: tab, filter, feed and search in the URL; the layout in localStorage
const P = new URLSearchParams(location.search);
const VIEWS = ["sightings", "relevant", "all", "starred", "unread"];
const S = {tab: P.get("tab") === "feeds" ? "feeds" : "read",
           view: VIEWS.includes(P.get("view")) ? P.get("view") : "relevant",
           feed: /^\d+$/.test(P.get("feed") || "") ? P.get("feed") : "",
           q: (P.get("q") || "").slice(0, 300),
           layout: ["cards", "list", "mag"].includes(store.get("dixie-news-layout")) ? store.get("dixie-news-layout") : "cards"};
function syncUrl() {
  const u = new URLSearchParams({t: T});
  if (S.tab !== "read") u.set("tab", S.tab);
  if (S.view !== "relevant") u.set("view", S.view);
  if (S.feed) u.set("feed", S.feed);
  if (S.q) u.set("q", S.q);
  history.replaceState(null, "", `${location.pathname}?${u}`);
}
function showTab(tab) {
  S.tab = tab;
  document.querySelectorAll("[data-tab]").forEach(b => b.setAttribute("aria-selected", b.dataset.tab === tab));
  $("p-read").hidden = tab !== "read"; $("p-feeds").hidden = tab !== "feeds";
  if (tab !== "read") closeReader();
  syncUrl();
}
document.querySelectorAll("[data-tab]").forEach(b => b.onclick = () => { showTab(b.dataset.tab); window.scrollTo(0, 0); });

let ITEMS = [], COUNTS = {}, offset = 0, lastDay = null, loading = 0, more = false, busy = false, SEL = -1;
const EMPTY = {sightings: "No item has been marked as reporting a sighting yet.",
               relevant: "No relevant items. Try “All”, or refresh the feeds.",
               all: "No items yet: subscribe to a feed in the Feeds tab.",
               starred: "Nothing starred yet: press the star on an item (or s) to keep it here.",
               unread: "All caught up: nothing unread."};
const fmt = n => (n ?? 0).toLocaleString();
function renderCounts() {
  for (const k of VIEWS) $("c-" + k).textContent = fmt(COUNTS[k]);
  const c = COUNTS;
  $("sub").textContent = `${fmt(c.all)} item${c.all === 1 ? "" : "s"} · ${fmt(c.unread)} unread · ${fmt(c.relevant)} relevant · `
    + `${fmt(c.sightings)} reported sighting${c.sightings === 1 ? "" : "s"}` + (S.q ? ` matching “${S.q}”` : "")
    + (S.feed && FEEDS.length ? ` in ${(FEEDS.find(f => String(f.id) === S.feed) || {}).title || "this feed"}` : "");
}
async function loadItems(append) {
  const my = ++loading;
  if (!append) { offset = 0; lastDay = null; ITEMS = []; SEL = -1; }
  const x = {view: S.view, offset}; if (S.feed) x.feed = S.feed; if (S.q) x.q = S.q;
  busy = true; $("more").disabled = true;
  let j;
  try { j = await (await fetch(q("/news/items", x))).json(); } finally { if (my === loading) busy = false; }
  if (my !== loading) return;
  COUNTS = j.counts; renderCounts();
  let h = "";
  for (const i of j.items) {
    const d = dayOf(i.published || i.created_at);
    if (d !== lastDay && S.layout !== "mag") { h += `<h3 class="day">${esc(d)}</h3>`; }
    lastDay = d;
    h += cardHtml(i);
  }
  ITEMS = ITEMS.concat(j.items);
  if (append) $("list").insertAdjacentHTML("beforeend", h);
  else $("list").innerHTML = h || `<div class="empty card">${S.q ? `Nothing matches “${esc(S.q)}” here.` : EMPTY[S.view]}</div>`;
  offset += j.items.length; more = j.more;
  $("more").hidden = !j.more; $("more").disabled = false;
  $("more").textContent = `Load more (${fmt((j.counts[S.view] || 0) - offset)} older)`;
}
const cardOf = id => $("list").querySelector(`.nc[data-id="${id}"]`);
function rerender(i) {
  const old = cardOf(i.id); if (!old) return;
  const sel = old.classList.contains("sel");
  old.insertAdjacentHTML("afterend", cardHtml(i)); old.remove();
  if (sel) cardOf(i.id).classList.add("sel");
  if (RD === i.id) renderReader(i);
}
async function setFlags(i, flags) {
  const was = {read: i.read, starred: i.starred};
  Object.assign(i, flags); rerender(i);
  try {
    const r = await post(`/news/item/${i.id}`, flags);
    if ("read" in flags && was.read !== r.read) COUNTS.unread += r.read ? -1 : 1;
    if ("starred" in flags && was.starred !== r.starred) COUNTS.starred += r.starred ? 1 : -1;
    i.read = r.read; i.starred = r.starred; renderCounts();
  } catch (err) { Object.assign(i, was); rerender(i); alert(`Could not save: ${err.message}`); }
}
function select(n, scroll = true) {
  if (!ITEMS.length) return;
  SEL = Math.max(0, Math.min(ITEMS.length - 1, n));
  $("list").querySelectorAll(".nc.sel").forEach(c => c.classList.remove("sel"));
  const c = cardOf(ITEMS[SEL].id); if (!c) return;
  c.classList.add("sel");
  if (scroll) c.scrollIntoView({block: "nearest", behavior: "smooth"});
  if (SEL >= ITEMS.length - 3 && more && !busy) loadItems(true);
}
async function step(d) {
  if (SEL + d >= ITEMS.length && more) await loadItems(true);
  select(SEL < 0 ? 0 : SEL + d);
  if (RD != null && SEL >= 0) openReader(ITEMS[SEL]);
}

// the reading pane
let RD = null, lastFocus = null;
function renderReader(i, full) {
  full = full || i.full;                    // a re-render keeps the full text once fetched
  const src = source(i), at = i.published || i.created_at;
  const text = (full && (full.content || full.summary)) || i.summary || "";
  const body = summaryOf({...i, summary: text}, src)
    ? text.split(/\n{2,}/).map(p => `<p>${esc(p).replace(/\n/g, "<br>")}</p>`).join("")
    : "";
  const whys = [i.relevance_why ? `<div><b>Relevance:</b> ${esc(i.relevance_why)}</div>` : "",
                i.sighting_why && i.sighting_kind ? `<div><b>Sighting check:</b> ${esc(i.sighting_why)}</div>` : ""].join("");
  const ix = ITEMS.findIndex(x => x.id === i.id);
  $("rd").innerHTML = `<div class="dbar">
      <button class="ic" data-act="prev" title="Previous (k)" ${ix <= 0 ? "disabled" : ""}>${IC.prev}</button>
      <button class="ic" data-act="next" title="Next (j)" ${ix >= ITEMS.length - 1 && !more ? "disabled" : ""}>${IC.next}</button>
      <span class="grow"></span>
      <button data-act="star" class="${i.starred ? "on-star" : ""}" aria-pressed="${!!i.starred}" title="Star (s)">${IC.star}<span class="lbl">${i.starred ? "Starred" : "Star"}</span></button>
      <button data-act="read" title="Mark ${i.read ? "unread" : "read"} (m)">${i.read ? IC.unread : IC.read}<span class="lbl">${i.read ? "Mark unread" : "Mark read"}</span></button>
      ${href(i) ? `<a class="btn" href="${esc(href(i))}" rel="noreferrer" target="_blank" title="the original article (v)">${IC.ext}<span class="lbl">Open article</span></a>` : ""}
      <button class="ic" data-act="close" title="Close (Esc)" aria-label="Close">${IC.close}</button>
    </div>
    <div class="dscroll"><article class="rd">
      ${i.image ? `<img class="hero" src="${esc(i.image)}" alt="" ${IMG} onerror="this.remove()">` : ""}
      <div class="src">${src.host ? `<img class="fav" src="${esc(fav(src.host, 32))}" alt="" ${IMG} onerror="this.remove()">` : ""}<span class="nm">${esc(src.name)}</span>
        <span class="tm">· ${esc(when(at))}</span>${full && full.author ? `<span class="tm">· ${esc(full.author)}</span>` : ""}</div>
      <h2>${esc(src.title)}</h2>
      <div class="pills">${pills(i)}${src.via ? `<span class="pill muted">via ${esc(src.via)}</span>` : ""}</div>
      ${whys ? `<div class="whys">${whys}</div>` : ""}
      <div class="text">${body || (full ? `<p class="note">The feed gives no text for this item: open the article to read it${i.document_id ? ", or read the copy in the library" : ""}.</p>` : `<p class="k">Loading…</p>`)}</div>
      <div class="links">
        ${href(i) ? `<a class="btn" href="${esc(href(i))}" rel="noreferrer" target="_blank">${IC.ext}Read the article</a>` : ""}
        ${i.document_id ? `<a class="btn ghost" href="${q(`/doc/${i.document_id}`)}">${IC.book}In the library</a>` : ""}
        ${i.sightings_rows && i.sightings_doc ? `<a class="btn ghost" href="${q(`/doc/${i.sightings_doc}`)}">${i.sightings_rows} sighting${i.sightings_rows > 1 ? "s" : ""} extracted →</a>` : ""}
      </div>
    </article></div>`;
}
async function openReader(i) {
  if (RD == null) lastFocus = document.activeElement;
  RD = i.id; $("rd").hidden = false; $("scrim").hidden = false;
  document.documentElement.style.overflow = "hidden";
  renderReader(i);
  $("rd").querySelector(".dscroll").scrollTop = 0;
  $("rd").querySelector('[data-act="close"]').focus({preventScroll: true});
  const ix = ITEMS.findIndex(x => x.id === i.id); if (ix >= 0 && ix !== SEL) select(ix, true);
  if (!i.read) setFlags(i, {read: true});
  try {
    const full = await (await fetch(q(`/news/item/${i.id}`))).json();
    if (RD === i.id && !full.error) { i.full = full; renderReader(i, full); }
  } catch (e) {}
}
function closeReader() {
  if (RD == null) return;
  RD = null; $("rd").hidden = true; $("scrim").hidden = true; $("rd").innerHTML = "";
  document.documentElement.style.overflow = "";
  const c = SEL >= 0 && ITEMS[SEL] ? cardOf(ITEMS[SEL].id) : null;
  (c || lastFocus || document.body).focus?.({preventScroll: true});
}
$("scrim").onclick = closeReader;
$("rd").addEventListener("click", e => {
  const b = e.target.closest("button[data-act]"); if (!b) return;
  const i = ITEMS.find(x => x.id === RD); if (!i) return;
  const a = b.dataset.act;
  if (a === "close") closeReader();
  else if (a === "prev") step(-1);
  else if (a === "next") step(1);
  else if (a === "star") setFlags(i, {starred: !i.starred});
  else if (a === "read") setFlags(i, {read: !i.read});
});

$("list").addEventListener("click", e => {
  const card = e.target.closest(".nc"); if (!card) return;
  const i = ITEMS.find(x => x.id === +card.dataset.id); if (!i) return;
  const b = e.target.closest("[data-act]");
  if (b && b.dataset.act === "star") { e.preventDefault(); setFlags(i, {starred: !i.starred}); return; }
  if (b && b.dataset.act === "read") { e.preventDefault(); setFlags(i, {read: !i.read}); return; }
  const a = e.target.closest("a");
  if (a && !(b && b.dataset.act === "open")) return;                 // other links do what links do
  if (e.ctrlKey || e.metaKey || e.shiftKey || e.button) return;      // a new tab for the article
  e.preventDefault(); openReader(i);
});
document.addEventListener("keydown", e => {
  if (S.tab !== "read" || e.ctrlKey || e.metaKey || e.altKey) return;
  const t = e.target, tag = (t.tagName || "").toLowerCase();
  if (tag === "input" || tag === "textarea" || tag === "select" || t.isContentEditable) {
    if (e.key === "Escape" && t.id === "q") t.blur();
    return;
  }
  const cur = SEL >= 0 ? ITEMS[SEL] : null;
  if (e.key === "j") { e.preventDefault(); step(1); }
  else if (e.key === "k") { e.preventDefault(); step(-1); }
  else if (e.key === "o" || (e.key === "Enter" && t.classList?.contains("nc"))) { if (cur) { e.preventDefault(); openReader(cur); } }
  else if (e.key === "m") { if (cur) setFlags(cur, {read: !cur.read}); }
  else if (e.key === "s") { if (cur) setFlags(cur, {starred: !cur.starred}); }
  else if (e.key === "v") { if (cur && href(cur)) window.open(href(cur), "_blank", "noreferrer"); }
  else if (e.key === "Escape") closeReader();
});

function setView(v) {
  S.view = v;
  document.querySelectorAll("#views [data-view]").forEach(b => b.setAttribute("aria-pressed", b.dataset.view === v));
  syncUrl(); loadItems(false);
}
function setLayout(l) {
  S.layout = l; store.set("dixie-news-layout", l);
  $("list").className = "v-" + l;
  document.querySelectorAll("#layout [data-layout]").forEach(b => b.setAttribute("aria-pressed", b.dataset.layout === l));
}
document.querySelectorAll("#views [data-view]").forEach(b => b.onclick = () => { setView(b.dataset.view); window.scrollTo(0, 0); });
document.querySelectorAll("#layout [data-layout]").forEach(b => b.onclick = () => { setLayout(b.dataset.layout); loadItems(false); });
$("more").onclick = () => loadItems(true);
if ("IntersectionObserver" in window)
  new IntersectionObserver(es => { if (es[0].isIntersecting && more && !busy) loadItems(true); }, {rootMargin: "600px"}).observe($("more"));
$("i-feed").onchange = () => { S.feed = $("i-feed").value; syncUrl(); loadItems(false); };
let qt;
$("q").value = S.q;
$("q").addEventListener("input", () => { clearTimeout(qt); qt = setTimeout(() => { S.q = $("q").value.trim().slice(0, 300); syncUrl(); loadItems(false); }, 300); });
$("readall").onclick = async () => {
  const label = document.querySelector(`#views [data-view="${S.view}"] .long, #views [data-view="${S.view}"]`).firstChild.textContent.trim();
  const scope = `“${label}”` + (S.feed ? " in this feed" : "") + (S.q ? ` matching “${S.q}”` : "");
  if (!confirm(`Mark every item in ${scope} as read?`)) return;
  $("readall").disabled = true;
  try { const r = await post("/news/read-all", {view: S.view, feed: S.feed || null, q: S.q}); await loadItems(false);
        $("sub").textContent += ` · marked ${fmt(r.marked)} read`; }
  catch (err) { alert(err.message); }
  $("readall").disabled = false;
};

// feeds
let FEEDS = [];
async function loadFeeds() {
  FEEDS = await (await fetch(q("/news/feeds"))).json();
  $("nfeeds").textContent = FEEDS.length;
  $("feeds").innerHTML = FEEDS.length ? `<table class="tbl feeds"><thead><tr><th>Feed</th><th>Folder</th><th>Every (min)</th>
      <th>Saves into</th><th>On</th><th>Items</th><th></th></tr></thead><tbody>` + FEEDS.map(f => {
    const host = hostOf(f.site || f.url);
    return `<tr class="feed${f.enabled ? "" : " off"}" data-id="${f.id}">
      <td><a class="name" href="${esc(f.site || f.url)}" rel="noreferrer" target="_blank">${host ? `<img src="${esc(fav(host, 32))}" alt="" ${IMG} onerror="this.remove()">` : ""}${esc(f.title)}</a>
        <div class="url" title="${esc(f.url)}">${esc(f.url)}</div>
        ${f.last_error ? `<div class="k err">last error: ${esc(f.last_error)}</div>` : ""}</td>
      <td data-l="Folder"><input class="folder" data-k="folder" value="${esc(f.folder)}" aria-label="folder of ${esc(f.title)}"></td>
      <td data-l="Every (min)"><input class="every" data-k="every_minutes" type="number" min="5" value="${f.every_minutes}" aria-label="minutes between checks of ${esc(f.title)}"></td>
      <td data-l="Saves into"><input class="coll" data-k="auto_collection" value="${esc(f.auto_collection || "")}" placeholder="—" aria-label="collection for ${esc(f.title)}"></td>
      <td data-l="On"><label class="sw"><input data-k="enabled" type="checkbox" ${f.enabled ? "checked" : ""} aria-label="${esc(f.title)} enabled">${f.enabled ? "on" : "off"}</label></td>
      <td data-l="Items" class="nums">${fmt(f.items)} <span class="pill ${f.unread ? "info" : "muted"}">${fmt(f.unread)} unread</span>
        <div class="k" title="${esc(when(f.last_checked))}">checked ${esc(f.last_checked ? ago(f.last_checked) : "never")}</div></td>
      <td><div class="acts2"><a href="#" data-act="show">Items →</a><button data-act="refresh">Refresh</button><button data-act="remove">Remove</button></div></td>
    </tr>`; }).join("") + "</tbody></table>"
    : `<p class="k">No feeds yet: subscribe to one above.</p>`;
  const sel = $("i-feed");
  sel.innerHTML = `<option value="">All feeds</option>` + FEEDS.map(f => `<option value="${f.id}">${esc(f.title)}${f.unread ? ` (${f.unread})` : ""}</option>`).join("");
  sel.value = S.feed;
}
$("addf").onsubmit = async e => {
  e.preventDefault(); $("a-go").disabled = true; say("looking for the feed (a page is searched for the feed it advertises)…");
  try {
    const r = await post("/news/add", {url: $("a-url").value, folder: $("a-folder").value, every_minutes: +$("a-every").value,
                                       auto_collection: $("a-coll").value});
    say(`subscribed to “${r.feed.title}” at ${r.found_at}${r.found_at !== r.asked ? " (found from the page you gave)" : ""}: ${r.new} item(s)` +
        (r.scored != null ? `, ${r.scored} scored` : ""));
    $("a-url").value = ""; await loadFeeds(); await loadItems(false);
  } catch (err) { say(err.message, true); }
  $("a-go").disabled = false;
};
$("feeds").addEventListener("change", async e => {
  const row = e.target.closest(".feed"), k = e.target.dataset.k; if (!row || !k) return;
  const v = e.target.type === "checkbox" ? e.target.checked : e.target.type === "number" ? +e.target.value : e.target.value;
  try { await post(`/news/feed/${row.dataset.id}`, {[k]: v}); say("saved");
        if (k === "enabled") { row.classList.toggle("off", !v); e.target.nextSibling.textContent = v ? "on" : "off"; } }
  catch (err) { say(err.message, true); }
});
$("feeds").addEventListener("click", async e => {
  const b = e.target.closest("[data-act]"); if (!b) return;
  const row = b.closest(".feed"), id = +row.dataset.id, f = FEEDS.find(x => x.id === id);
  if (b.dataset.act === "show") {
    e.preventDefault(); S.feed = String(id); $("i-feed").value = S.feed; showTab("read"); setView("all"); window.scrollTo(0, 0);
  } else if (b.dataset.act === "remove") {
    if (!confirm(`Remove “${f.title}” and its items? Articles already saved to the library stay.`)) return;
    try { await post(`/news/feed/${id}/remove`); say(`removed ${f.title}`); if (S.feed === String(id)) S.feed = "";
          await loadFeeds(); await loadItems(false); } catch (err) { say(err.message, true); }
  } else if (b.dataset.act === "refresh") {
    b.disabled = true; say(`refreshing ${f.title}…`);
    try { const r = await post("/news/refresh", {ids: [id]}); say(r.text); await loadFeeds(); await loadItems(false); } catch (err) { say(err.message, true); }
    b.disabled = false;
  }
});
$("r-all").onclick = async () => {
  $("r-all").disabled = true; say("refreshing every enabled feed…");
  try { const r = await post("/news/refresh", {}); say(r.skipped ? "another refresh is running; try again in a minute" : r.text); await loadFeeds(); await loadItems(false); }
  catch (err) { say(err.message, true); }
  $("r-all").disabled = false;
};
$("opml").onchange = async () => {
  const f = $("opml").files[0]; if (!f) return;
  say(`importing ${f.name}…`);
  try {
    const r = await fetch(q("/news/opml"), {method: "POST", headers: {"Content-Type": "application/octet-stream"}, body: f});
    const j = await r.json(); if (!r.ok) throw new Error(j.error || `HTTP ${r.status}`);
    say(`OPML: ${j.subscribed} of ${j.total} subscribed` + (j.failed.length ? `; failed: ${j.failed.map(x => x[0] + " (" + x[1] + ")").join(", ")}` : ""), j.failed.length > 0);
    await loadFeeds(); await loadItems(false);
  } catch (err) { say(err.message, true); }
  $("opml").value = "";
};
showTab(S.tab);
setLayout(S.layout);
document.querySelectorAll("#views [data-view]").forEach(b => b.setAttribute("aria-pressed", b.dataset.view === S.view));
loadFeeds().then(() => loadItems(false));
})();
</script>"""
