"""Web page: the news (/news). Leads with the latest items to read, filtered to reported sightings, relevant (the
default) or all, with relevance and sighting badges, day headings and "load more"; tab and filters live in the URL
(?tab=feeds, ?view=, ?feed=). The Feeds tab subscribes by URL (a feed, or a page that advertises one), edits,
pauses, removes and refreshes feeds, and imports and exports OPML.

Routes (all need the token; POSTs also this page's own origin and a JSON body, OPML import the file's bytes):
  GET  /news                        the page
  GET  /news/feeds                  feeds as JSON
  GET  /news/items?view=&feed=&offset=&limit=   {items, more, counts}: view sightings|relevant|all, 40 a page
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
# extracted from it); is relevant (score 2+, or not scored yet, so nothing new is hidden); or anything.
VIEWS = {"sightings": "(i.sighting_kind IN ('new', 'retelling') OR coalesce(i.sightings_rows, 0) > 0)",
         "relevant": "coalesce(i.relevance, 3) >= 2",
         "all": "true"}
PER_PAGE = 40
ITEM_KEYS = ("id", "title", "link", "resolved_link", "published", "created_at", "feed_id", "feed_title", "relevance",
             "relevance_why", "document_id", "read", "sighting_kind", "sighting_why", "sightings_rows", "sightings_doc")


async def list_items(repo, view: str = "all", feed_id: int | None = None, offset: int = 0,
                     limit: int = PER_PAGE) -> dict:
    """One page of items for a view, newest first, with each view's count (for the filter chips) and whether
    there is more. The columns from news_intel and news_sightings must exist (their ensure_tables)."""
    feed = "i.feed_id = $1" if feed_id is not None else "$1::int IS NULL"
    async with repo.db.acquire() as c:
        counts = dict(await c.fetchrow(
            "SELECT " + ", ".join(f"count(*) FILTER (WHERE {w}) AS {k}" for k, w in VIEWS.items())
            + f" FROM rss_items i WHERE {feed}", feed_id))
        rows = await c.fetch(
            "SELECT i.*, f.title AS feed_title FROM rss_items i JOIN rss_feeds f ON f.id = i.feed_id "
            f"WHERE {feed} AND {VIEWS[view]} ORDER BY coalesce(i.published, i.created_at) DESC, i.id DESC "
            "LIMIT $2 OFFSET $3", feed_id, limit + 1, offset)
    items = [_jsonable({k: r.get(k) for k in ITEM_KEYS}) for r in rows[:limit]]
    return {"view": view, "items": items, "offset": offset, "more": len(rows) > limit, "counts": counts}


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
        return HTMLResponse(env.skeleton(html), headers=env.headers)

    async def feeds(request):
        if not env.authorized(request):
            return env.denied()
        repo, _ = await ctx()
        return JSONResponse([_jsonable(f) for f in await rss.list_feeds(repo)], headers=env.headers)

    async def items(request):
        if not env.authorized(request):
            return env.denied()
        qp = request.query_params
        repo, _ = await ctx()
        if not state.get("cols"):
            from . import news_intel, news_sightings
            await news_intel.ensure_tables(repo)        # relevance, relevance_why
            await news_sightings.ensure_tables(repo)    # sighting_kind, sighting_why, sightings_*, resolved_link
            state["cols"] = True
        f = int(qp["feed"]) if qp.get("feed", "").isdigit() else None
        view = qp.get("view") if qp.get("view") in VIEWS else "all"
        offset = min(int(qp["offset"]), 100000) if qp.get("offset", "").isdigit() else 0
        limit = max(1, min(int(qp["limit"]), 200)) if qp.get("limit", "").isdigit() else PER_PAGE
        return JSONResponse(await list_items(repo, view, f, offset, limit), headers=env.headers)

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
            Route("/news/add", add, methods=["POST"]), Route("/news/feed/{fid:int}", edit, methods=["POST"]),
            Route("/news/feed/{fid:int}/remove", remove, methods=["POST"]),
            Route("/news/refresh", refresh, methods=["POST"]),
            Route("/news/opml", opml_in, methods=["POST"]), Route("/news/opml", opml_out, methods=["GET"])]


NEWS = """<title>News · __TITLE__</title>
<style>__STYLE__
body { padding-bottom: 48px; overflow-wrap: anywhere }
.k { font-size: 13px; color: var(--ink-2) }
.err { color: var(--bad) }
/* tabs and filters stay at the top while the list scrolls under them */
.sticky { position: sticky; top: 0; z-index: 5; background: var(--surface); border-bottom: 1px solid var(--rule);
  box-shadow: 0 2px 8px rgba(0,0,0,.05) }
.sticky > div { max-width: 980px; margin: 0 auto; padding: 0 16px }
.tabs, .filters { display: flex; gap: 6px; align-items: center; overflow-x: auto; scrollbar-width: none;
  -webkit-overflow-scrolling: touch }
.tabs::-webkit-scrollbar, .filters::-webkit-scrollbar { display: none }
.tabs { gap: 0; border-bottom: 1px solid var(--rule) }
.tabs button { flex: none; border: 0; border-bottom: 3px solid transparent; border-radius: 0; background: none;
  color: var(--ink-2); padding: 10px 14px 8px; font-weight: 600; font-size: 14px; white-space: nowrap }
.tabs button:hover { color: var(--ink) }
.tabs button[aria-selected="true"] { color: var(--ink); border-bottom-color: var(--accent-2) }
.tabs .n { font-weight: 400; color: var(--ink-3); font-size: 12px; margin-left: 4px }
.filters { padding: 8px 0 }
.filters[hidden] { display: none }
.chip { flex: none; white-space: nowrap; border-radius: 15px; padding: 4px 12px; font-size: 13px; background: var(--paper);
  color: var(--ink-2); --c: var(--accent) }
.chip b { font-weight: 600; font-variant-numeric: tabular-nums; margin-left: 3px; color: var(--ink-3) }
.chip[aria-pressed="true"] { background: var(--c); border-color: var(--c); color: #fff }
.chip[aria-pressed="true"] b { color: inherit; opacity: .85 }
.chip.v-sightings { --c: var(--hue-1) } .chip.v-relevant { --c: var(--hue-2) } .chip.v-all { --c: var(--hue-3) }
:root[data-theme="dark"] .chip[aria-pressed="true"] { color: #12151c }
@media (prefers-color-scheme: dark) { :root:not([data-theme="light"]) .chip[aria-pressed="true"] { color: #12151c } }
.filters select { flex: 0 1 auto; min-width: 90px; max-width: 210px; font-size: 13px; margin-left: auto }
.chip .short { display: none }
@media (max-width: 520px) { .chip .long { display: none } .chip .short { display: inline } .chip { padding: 4px 10px } }
main { max-width: 980px; margin: 0 auto; padding: 16px 16px 0 }
[role="tabpanel"][hidden] { display: none }
/* items */
h3.day { margin: 18px 0 8px; font-size: 12px; letter-spacing: .1em; text-transform: uppercase; color: var(--ink-3) }
h3.day:first-child { margin-top: 2px }
.it { background: var(--surface); border: 1px solid var(--rule); border-left: 4px solid var(--c, var(--rule));
  border-radius: 6px; padding: 10px 14px; margin-bottom: 8px; display: grid; gap: 4px; min-width: 0 }
.it.r3 { --c: var(--ok) } .it.r2 { --c: var(--accent) } .it.r1 { --c: var(--warn) } .it.r0 { --c: var(--rule) }
.it.s-new { --c: var(--hue-1) } .it.s-retelling { --c: var(--hue-4) }
.it.r0 .t, .it.r1 .t { color: var(--ink-2) }
.meta { display: flex; flex-wrap: wrap; gap: 4px 8px; align-items: center; font-size: 12px; color: var(--ink-3) }
.badge { --c: var(--ink-3); display: inline-flex; align-items: center; gap: 4px; padding: 0 7px; border-radius: 10px;
  font-size: 11.5px; font-weight: 600; line-height: 19px; white-space: nowrap; color: var(--c);
  background: color-mix(in srgb, var(--c) 13%, transparent); border: 1px solid color-mix(in srgb, var(--c) 40%, transparent) }
.badge.r3 { --c: var(--ok) } .badge.r2 { --c: var(--accent) } .badge.r1 { --c: var(--warn) } .badge.r0 { --c: var(--ink-3) }
.badge.rn { border-style: dashed }
.badge.new { --c: var(--hue-1) } .badge.retelling { --c: var(--hue-4) }
.badge.new, .badge.retelling { color: var(--ink); }
.badge.new::before, .badge.retelling::before { content: ""; width: 7px; height: 7px; border-radius: 50%; background: var(--c) }
.meta .src { color: var(--ink-2) }
a.t { color: var(--ink); font-weight: 600; font-size: 16px; line-height: 1.35; text-decoration: none }
a.t:hover { color: var(--accent); text-decoration: underline }
a.t:visited { color: var(--ink-2) }
.why { font-size: 13px; color: var(--ink-2) }
.links { display: flex; flex-wrap: wrap; gap: 4px 14px; font-size: 13px }
.links a { text-decoration: none } .links a:hover { text-decoration: underline }
.links a.sx { color: var(--hue-1); font-weight: 600 }
#more { display: block; margin: 14px auto 0; padding: 8px 22px }
.empty { padding: 22px; text-align: center; background: var(--surface); border: 1px dashed var(--rule); border-radius: 6px }
.legend { margin-top: 18px }
/* feeds */
.panel { background: var(--surface); border: 1px solid var(--rule); border-top: 3px solid var(--hue, var(--accent));
  border-radius: 6px; padding: 12px 14px; margin-bottom: 14px; min-width: 0 }
.panel h2 { margin: 0 0 10px; font-size: 12px; letter-spacing: .1em; text-transform: uppercase; color: var(--hue, var(--ink-2)) }
.g1 { --hue: var(--hue-1) } .g2 { --hue: var(--hue-2) } .g3 { --hue: var(--hue-3) }
form.add { display: grid; grid-template-columns: 2fr 1fr 110px 1fr auto; gap: 8px; align-items: end }
@media (max-width: 800px) { form.add { grid-template-columns: 1fr 1fr } form.add .wide { grid-column: 1 / -1 } }
label { display: grid; gap: 3px; font-size: 12px; color: var(--ink-2); min-width: 0 }
label input { min-width: 0; width: 100% }
.bar { display: flex; gap: 8px 12px; flex-wrap: wrap; align-items: center }
button.primary { background: var(--accent); border-color: var(--accent); color: #fff; font-weight: 600 }
#msg { margin: 0 0 10px } #msg:empty { display: none }
.feed { border-top: 1px solid var(--rule); padding: 10px 0; display: grid; gap: 6px }
.feed:first-child { border-top: 0; padding-top: 0 }
.feed .fh { display: flex; flex-wrap: wrap; gap: 2px 10px; align-items: baseline }
.feed .fh a.name { font-weight: 600; font-size: 15px; color: var(--ink) }
.feed.off .fh a.name { color: var(--ink-3); text-decoration: line-through }
.feed .url { font-size: 12px; color: var(--ink-3) }
.feed .fields { display: flex; flex-wrap: wrap; gap: 6px 10px; align-items: end }
.feed .fields label { grid-auto-flow: row } .feed .fields input { font-size: 13px; padding: 3px 7px }
.feed .fields .folder { width: 120px } .feed .fields .every { width: 80px } .feed .fields .coll { width: 160px }
.feed .fields label.on { display: flex; align-items: center; gap: 5px; padding-bottom: 6px; white-space: nowrap }
.feed .fields label.on input { width: auto; margin: 0 }
.feed .fh .show { font-size: 13px }
.feed .fields .acts { display: flex; gap: 6px; margin-left: auto }
.feed .fields .acts button { font-size: 13px }
@media (max-width: 520px) { .feed .fields .coll { width: 100% } .feed .fields label.cl { flex: 1 1 100% } .feed .fields .acts { margin-left: 0 } }
</style>
__TOPBAR__
<div class="sticky"><div>
  <div class="tabs" role="tablist" aria-label="News sections">
    <button role="tab" id="t-read" data-tab="read" aria-controls="p-read">Latest news</button>
    <button role="tab" id="t-feeds" data-tab="feeds" aria-controls="p-feeds">Feeds<span class="n" id="nfeeds"></span></button>
  </div>
  <div class="filters" id="filters" aria-label="Filter items">
    <button class="chip v-sightings" data-view="sightings" title="items the sighting check said report a sighting (new or a retelling)"><span class="long">Reported sightings</span><span class="short">Sightings</span><b id="c-sightings"></b></button>
    <button class="chip v-relevant" data-view="relevant" title="relevance 2 or 3, plus items not scored yet">Relevant<b id="c-relevant"></b></button>
    <button class="chip v-all" data-view="all">All<b id="c-all"></b></button>
    <select id="i-feed" aria-label="Feed"><option value="">all feeds</option></select>
  </div>
</div></div>
<main>
  <section id="p-read" role="tabpanel" aria-labelledby="t-read">
    <div id="list" aria-live="polite"></div>
    <button id="more" hidden>Load more</button>
    <p class="k legend">Relevance is the model's 0–3 score for how much an item is about the research topic
      (<span class="badge r3">3 high</span> <span class="badge r2">2 relevant</span> <span class="badge r1">1 low</span>
      <span class="badge r0">0 off-topic</span>; unscored items show in every view). The sighting check marks items that
      report a <span class="badge new">sighting</span> or <span class="badge retelling">retell one</span>.</p>
  </section>
  <section id="p-feeds" role="tabpanel" aria-labelledby="t-feeds" hidden>
    <div id="msg" class="k" role="status" aria-live="polite"></div>
    <form class="add panel g2" id="addf">
      <h2 style="grid-column:1/-1;margin:0">Subscribe</h2>
      <label class="wide">Feed or website address<input id="a-url" type="url" required placeholder="https://example.org/feed or a site's home page"></label>
      <label>Folder<input id="a-folder" placeholder="UAP"></label>
      <label>Check every (min)<input id="a-every" type="number" min="5" max="10080" value="60"></label>
      <label class="wide">Save items into collection (optional)<input id="a-coll" placeholder="leave empty to only read"></label>
      <button id="a-go" class="primary">Subscribe</button>
    </form>
    <div class="panel g1">
      <div class="bar" style="justify-content:space-between;margin-bottom:10px"><h2 style="margin:0">Subscriptions</h2>
        <div class="bar"><button id="r-all" title="fetch every enabled feed now; new items are scored by the model">Refresh all</button>
          <a href="/news/opml?t=__T__" download>Export OPML</a>
          <label style="display:inline-flex;gap:6px;align-items:center">Import OPML <input id="opml" type="file" accept=".opml,.xml,text/xml" style="max-width:190px"></label></div></div>
      <div id="feeds"></div>
    </div>
  </section>
</main>
<script>
(() => {
const CFG = __CFG__, T = CFG.token;
const $ = id => document.getElementById(id);
const esc = s => String(s ?? "").replace(/[&<>"]/g, c => ({"&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;"}[c]));
const q = (p, x = {}) => `${p}?${new URLSearchParams({t: T, ...x})}`;
const say = (t, err) => { $("msg").textContent = t; $("msg").className = "k" + (err ? " err" : ""); };
async function post(path, data) {
  const r = await fetch(q(path), {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(data || {})});
  const j = await r.json().catch(() => ({error: `HTTP ${r.status}`}));
  if (!r.ok || j.error) throw new Error(j.error || `HTTP ${r.status}`);
  return j;
}
const when = s => s ? new Date(s).toLocaleString([], {dateStyle: "medium", timeStyle: "short"}) : "never";
const time = s => new Date(s).toLocaleTimeString([], {hour: "2-digit", minute: "2-digit"});
function dayOf(s) {
  const d = new Date(s), today = new Date(); today.setHours(0, 0, 0, 0);
  const diff = Math.round((today - new Date(d.getFullYear(), d.getMonth(), d.getDate())) / 864e5);
  return diff <= 0 ? "Today" : diff === 1 ? "Yesterday"
    : d.toLocaleDateString([], {weekday: "long", day: "numeric", month: "long", year: diff > 300 ? "numeric" : undefined});
}
// filters live in the URL (tab, view, feed) so a reload or a shared link shows the same list
const P = new URLSearchParams(location.search);
const S = {tab: P.get("tab") === "feeds" ? "feeds" : "read",
           view: ["sightings", "relevant", "all"].includes(P.get("view")) ? P.get("view") : "relevant",
           feed: /^\\d+$/.test(P.get("feed") || "") ? P.get("feed") : ""};
function syncUrl() {
  const u = new URLSearchParams({t: T});
  if (S.tab !== "read") u.set("tab", S.tab);
  if (S.view !== "relevant") u.set("view", S.view);
  if (S.feed) u.set("feed", S.feed);
  history.replaceState(null, "", `${location.pathname}?${u}`);
}
function showTab(tab) {
  S.tab = tab;
  document.querySelectorAll(".tabs button").forEach(b => b.setAttribute("aria-selected", b.dataset.tab === tab));
  $("p-read").hidden = tab !== "read"; $("p-feeds").hidden = tab !== "feeds"; $("filters").hidden = tab !== "read";
  syncUrl();
}
document.querySelectorAll(".tabs button").forEach(b => b.onclick = () => { showTab(b.dataset.tab); window.scrollTo(0, 0); });

const REL = {3: "3 · high", 2: "2 · relevant", 1: "1 · low", 0: "0 · off-topic"};
function itemHtml(i) {
  const r = i.relevance, rc = r == null ? "rn" : "r" + r, sk = i.sighting_kind;
  const sight = sk === "new" ? `<span class="badge new" title="${esc(i.sighting_why || "")}">Sighting reported</span>`
    : sk === "retelling" ? `<span class="badge retelling" title="${esc(i.sighting_why || "")}">Retells a sighting</span>` : "";
  const href = i.resolved_link || i.link;
  const links = [`<a href="${esc(href)}" rel="noreferrer" target="_blank">Read article ↗</a>`];
  if (i.document_id) links.push(`<a href="${q(`/doc/${i.document_id}`)}">In the library</a>`);
  if (i.sightings_rows && i.sightings_doc)
    links.push(`<a class="sx" href="${q(`/doc/${i.sightings_doc}`)}" title="sightings extracted from this article">${i.sightings_rows} sighting${i.sightings_rows > 1 ? "s" : ""} extracted →</a>`);
  const why = sk === "new" || sk === "retelling" ? i.sighting_why : "";
  return `<article class="it ${r == null ? "" : "r" + r} ${sk ? "s-" + esc(sk) : ""}">
    <div class="meta"><span class="badge ${rc}" title="${esc(i.relevance_why || "not scored yet")}">${r == null ? "not scored" : REL[r] || r}</span>${sight}
      <span class="src">${esc(i.feed_title)}</span><span>${time(i.published || i.created_at)}</span></div>
    <a class="t" href="${esc(href)}" rel="noreferrer" target="_blank">${esc(i.title)}</a>
    ${why ? `<div class="why">${esc(why)}</div>` : ""}
    <div class="links">${links.join("")}</div></article>`;
}
let offset = 0, lastDay = null, loading = 0;
const EMPTY = {sightings: "No item has been marked as reporting a sighting yet.",
               relevant: "No relevant items. Try “All”, or refresh the feeds.", all: "No items yet: subscribe to a feed in the Feeds tab."};
async function loadItems(append) {
  const my = ++loading;
  if (!append) { offset = 0; lastDay = null; }
  const x = {view: S.view, offset}; if (S.feed) x.feed = S.feed;
  $("more").disabled = true;
  const j = await (await fetch(q("/news/items", x))).json();
  if (my !== loading) return;
  for (const k of ["sightings", "relevant", "all"]) $("c-" + k).textContent = (j.counts[k] ?? 0).toLocaleString();
  let h = "";
  for (const i of j.items) {
    const d = dayOf(i.published || i.created_at);
    if (d !== lastDay) { h += `<h3 class="day">${esc(d)}</h3>`; lastDay = d; }
    h += itemHtml(i);
  }
  if (append) $("list").insertAdjacentHTML("beforeend", h);
  else $("list").innerHTML = h || `<div class="empty k">${EMPTY[S.view]}</div>`;
  offset += j.items.length;
  $("more").hidden = !j.more; $("more").disabled = false;
  $("more").textContent = `Load more (${(j.counts[S.view] - offset).toLocaleString()} older)`;
}
function setView(v) {
  S.view = v;
  document.querySelectorAll(".chip").forEach(b => b.setAttribute("aria-pressed", b.dataset.view === v));
  syncUrl(); loadItems(false);
}
document.querySelectorAll(".chip").forEach(b => b.onclick = () => { setView(b.dataset.view); window.scrollTo(0, 0); });
$("more").onclick = () => loadItems(true);
$("i-feed").onchange = () => { S.feed = $("i-feed").value; syncUrl(); loadItems(false); };

let FEEDS = [];
async function loadFeeds() {
  FEEDS = await (await fetch(q("/news/feeds"))).json();
  $("nfeeds").textContent = FEEDS.length;
  $("feeds").innerHTML = FEEDS.map(f => `<div class="feed${f.enabled ? "" : " off"}" data-id="${f.id}">
    <div class="fh"><a class="name" href="${esc(f.site || f.url)}" rel="noreferrer" target="_blank">${esc(f.title)}</a>
      <span class="k">${f.items} items · ${f.unread} unread · checked ${when(f.last_checked)}</span>
      <a class="show" href="#" data-act="show">show its items →</a></div>
    <div class="url">${esc(f.url)}</div>
    ${f.last_error ? `<div class="k err">last error: ${esc(f.last_error)}</div>` : ""}
    <div class="fields">
      <label>folder<input class="folder" data-k="folder" value="${esc(f.folder)}" aria-label="folder of ${esc(f.title)}"></label>
      <label>every (min)<input class="every" data-k="every_minutes" type="number" min="5" value="${f.every_minutes}" aria-label="minutes between checks of ${esc(f.title)}"></label>
      <label class="cl">saves into<input class="coll" data-k="auto_collection" value="${esc(f.auto_collection || "")}" placeholder="—" aria-label="collection for ${esc(f.title)}"></label>
      <label class="on"><input data-k="enabled" type="checkbox" ${f.enabled ? "checked" : ""} aria-label="${esc(f.title)} enabled"> on</label>
      <span class="acts"><button data-act="refresh">refresh</button><button data-act="remove">remove</button></span>
    </div></div>`).join("")
    || `<p class="k">No feeds yet: subscribe to one above.</p>`;
  const sel = $("i-feed");
  sel.innerHTML = `<option value="">all feeds</option>` + FEEDS.map(f => `<option value="${f.id}">${esc(f.title)}</option>`).join("");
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
  try { await post(`/news/feed/${row.dataset.id}`, {[k]: v}); say("saved"); if (k === "enabled") row.classList.toggle("off", !v); }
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
document.querySelectorAll(".chip").forEach(b => b.setAttribute("aria-pressed", b.dataset.view === S.view));
loadFeeds().then(() => loadItems(false));
})();
</script>"""
