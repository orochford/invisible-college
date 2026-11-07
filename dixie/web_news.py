"""Web page: the news feeds (/news). Subscribe by URL (a feed, or a page that advertises one), edit, pause,
remove, refresh, OPML in and out, and the latest items with their relevance score.

Routes (all need the token; POSTs also this page's own origin and a JSON body, OPML import the file's bytes):
  GET  /news                        the page
  GET  /news/feeds                  feeds as JSON
  GET  /news/items?feed=&min=       latest items (60)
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

PAGE = ("news", "News feeds", "Subscribe to RSS/Atom feeds by URL, pause or remove them, refresh, import or export "
                              "OPML, and read the latest items with their relevance score.")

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
        t = request.query_params["t"]
        html = (NEWS.replace("__STYLE__", STYLE).replace("__TITLE__", _h(env.title)).replace("__T__", _h(t))
                .replace("__CFG__", json.dumps({"token": t}).replace("<", "\\u003c")))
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
        f = int(qp["feed"]) if qp.get("feed", "").isdigit() else None
        m = int(qp["min"]) if qp.get("min", "") in ("0", "1", "2", "3") else None
        rows = await rss.list_items(repo, feed_id=f, limit=60, min_relevance=m)
        keep = ("id", "title", "link", "published", "created_at", "feed_title", "relevance", "relevance_why",
                "document_id", "read", "sightings_rows", "sightings_doc")
        return JSONResponse([_jsonable({k: r.get(k) for k in keep}) for r in rows], headers=env.headers)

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


NEWS = """<title>News feeds · __TITLE__</title>
<style>__STYLE__
main { max-width: 1150px; margin: 0 auto; padding: 24px 16px 60px; display: grid; gap: 16px }
h1 { margin: 0; font-size: 22px; text-transform: uppercase; letter-spacing: .02em }
h2 { margin: 0 0 8px; font-size: 13px; text-transform: uppercase; letter-spacing: .05em; color: var(--ink-2) }
.panel { background: var(--surface); border: 1px solid var(--rule); border-radius: 6px; padding: 12px 14px }
.k { font-size: 13px; color: var(--ink-2) }
form.add { display: grid; grid-template-columns: 2fr 1fr 110px 1fr auto; gap: 8px; align-items: end }
@media (max-width: 800px) { form.add { grid-template-columns: 1fr } }
label { display: grid; gap: 3px; font-size: 12px; color: var(--ink-2) }
table { border-collapse: collapse; width: 100% }
th, td { text-align: left; padding: 5px 8px; border-bottom: 1px solid var(--rule); vertical-align: top; font-size: 14px }
th { font-size: 12px; text-transform: uppercase; letter-spacing: .04em; color: var(--ink-2) }
td.n { text-align: right; font-variant-numeric: tabular-nums } td input { width: 100% } td input.num { width: 70px }
.err { color: #b03a2e } @media (prefers-color-scheme: dark) { .err { color: #ff8a80 } }
.bar { display: flex; gap: 8px; flex-wrap: wrap; align-items: center }
.rel { display: inline-block; min-width: 1.6em; text-align: center; border-radius: 3px; font-size: 12px; border: 1px solid var(--rule) }
.rel.r3 { border-color: #2e8b57 } .rel.r2 { border-color: var(--accent) } .rel.r0 { opacity: .6 }
#msg { min-height: 1.4em }
</style>
<main>
  <div><a href="/?t=__T__">← __TITLE__</a> · <a href="/add?t=__T__">Add documents</a> · <a href="/library?t=__T__">Library</a></div>
  <h1>News feeds</h1>
  <form class="add panel" id="addf">
    <label>Feed or website address<input id="a-url" type="url" required placeholder="https://example.org/feed or a site's home page"></label>
    <label>Folder<input id="a-folder" placeholder="UAP"></label>
    <label>Check every (min)<input id="a-every" type="number" min="5" max="10080" value="60"></label>
    <label>Save items into collection (optional)<input id="a-coll" placeholder="leave empty to only read"></label>
    <button id="a-go">Subscribe</button>
  </form>
  <div id="msg" class="k" role="status" aria-live="polite"></div>
  <div class="panel">
    <div class="bar" style="justify-content:space-between"><h2>Subscriptions</h2>
      <div class="bar"><button id="r-all">Refresh all</button>
        <a href="/news/opml?t=__T__" download>Export OPML</a>
        <label style="display:inline-flex;gap:6px;align-items:center">Import OPML <input id="opml" type="file" accept=".opml,.xml,text/xml"></label></div></div>
    <table><thead><tr><th>feed</th><th>folder</th><th>every (min)</th><th>on</th><th>saves into</th><th class="n">items</th>
      <th>last checked</th><th></th></tr></thead><tbody id="feeds"></tbody></table>
  </div>
  <div class="panel">
    <div class="bar" style="justify-content:space-between"><h2>Latest items</h2>
      <div class="bar"><label style="display:inline-flex;gap:6px;align-items:center">feed <select id="i-feed"><option value="">all</option></select></label>
        <label style="display:inline-flex;gap:6px;align-items:center">relevance <select id="i-min">
          <option value="">any</option><option value="2" selected>2+ (relevant)</option><option value="3">3 only</option></select></label></div></div>
    <p class="k" style="margin:0 0 6px">Relevance is the model's 0–3 score for how much an item is about the research topic; unscored
      items show "–" and are kept in every view.</p>
    <table><thead><tr><th>rel</th><th>when</th><th>feed</th><th>title</th></tr></thead><tbody id="items"></tbody></table>
  </div>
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
let FEEDS = [];
async function loadFeeds() {
  FEEDS = await (await fetch(q("/news/feeds"))).json();
  $("feeds").innerHTML = FEEDS.map(f => `<tr data-id="${f.id}">
    <td><a href="${esc(f.site || f.url)}" rel="noreferrer" target="_blank">${esc(f.title)}</a><div class="k">${esc(f.url)}</div>
      ${f.last_error ? `<div class="k err">last error: ${esc(f.last_error)}</div>` : ""}</td>
    <td><input data-k="folder" value="${esc(f.folder)}" aria-label="folder of ${esc(f.title)}"></td>
    <td><input class="num" data-k="every_minutes" type="number" min="5" value="${f.every_minutes}" aria-label="minutes between checks of ${esc(f.title)}"></td>
    <td><input data-k="enabled" type="checkbox" ${f.enabled ? "checked" : ""} aria-label="${esc(f.title)} enabled"></td>
    <td><input data-k="auto_collection" value="${esc(f.auto_collection || "")}" placeholder="—" aria-label="collection for ${esc(f.title)}"></td>
    <td class="n">${f.items}<div class="k">${f.unread} unread</div></td>
    <td class="k">${when(f.last_checked)}</td>
    <td><button data-act="refresh">refresh</button> <button data-act="remove">remove</button></td></tr>`).join("")
    || `<tr><td colspan="8" class="k">no feeds yet: add one above</td></tr>`;
  const sel = $("i-feed"), cur = sel.value;
  sel.innerHTML = `<option value="">all</option>` + FEEDS.map(f => `<option value="${f.id}">${esc(f.title)}</option>`).join("");
  sel.value = cur;
}
async function loadItems() {
  const x = {}; if ($("i-feed").value) x.feed = $("i-feed").value; if ($("i-min").value) x.min = $("i-min").value;
  const rows = await (await fetch(q("/news/items", x))).json();
  $("items").innerHTML = rows.map(i => `<tr><td><span class="rel r${i.relevance ?? ""}" title="${esc(i.relevance_why || "not scored yet")}">${i.relevance ?? "–"}</span></td>
    <td class="k">${when(i.published || i.created_at)}</td><td class="k">${esc(i.feed_title)}</td>
    <td><a href="${esc(i.link)}" rel="noreferrer" target="_blank">${esc(i.title)}</a>
      ${i.document_id ? ` · <a href="${q(`/doc/${i.document_id}`)}">saved copy</a>` : ""}
      ${i.sightings_rows ? ` · <a href="${q(`/doc/${i.sightings_doc}`)}" title="sightings extracted from this article">→ ${i.sightings_rows} sighting(s) extracted</a>` : ""}</td></tr>`).join("")
    || `<tr><td colspan="4" class="k">no items</td></tr>`;
}
$("addf").onsubmit = async e => {
  e.preventDefault(); $("a-go").disabled = true; say("looking for the feed (a page is searched for the feed it advertises)…");
  try {
    const r = await post("/news/add", {url: $("a-url").value, folder: $("a-folder").value, every_minutes: +$("a-every").value,
                                       auto_collection: $("a-coll").value});
    say(`subscribed to “${r.feed.title}” at ${r.found_at}${r.found_at !== r.asked ? " (found from the page you gave)" : ""}: ${r.new} item(s)` +
        (r.scored != null ? `, ${r.scored} scored` : ""));
    $("a-url").value = ""; await loadFeeds(); await loadItems();
  } catch (err) { say(err.message, true); }
  $("a-go").disabled = false;
};
$("feeds").addEventListener("change", async e => {
  const tr = e.target.closest("tr"), k = e.target.dataset.k; if (!tr || !k) return;
  const v = e.target.type === "checkbox" ? e.target.checked : e.target.type === "number" ? +e.target.value : e.target.value;
  try { await post(`/news/feed/${tr.dataset.id}`, {[k]: v}); say("saved"); } catch (err) { say(err.message, true); }
});
$("feeds").addEventListener("click", async e => {
  const b = e.target.closest("button"); if (!b) return;
  const tr = b.closest("tr"), id = +tr.dataset.id, f = FEEDS.find(x => x.id === id);
  if (b.dataset.act === "remove") {
    if (!confirm(`Remove “${f.title}” and its items? Articles already saved to the library stay.`)) return;
    try { await post(`/news/feed/${id}/remove`); say(`removed ${f.title}`); await loadFeeds(); await loadItems(); } catch (err) { say(err.message, true); }
  } else if (b.dataset.act === "refresh") {
    b.disabled = true; say(`refreshing ${f.title}…`);
    try { const r = await post("/news/refresh", {ids: [id]}); say(r.text); await loadFeeds(); await loadItems(); } catch (err) { say(err.message, true); }
    b.disabled = false;
  }
});
$("r-all").onclick = async () => {
  $("r-all").disabled = true; say("refreshing every enabled feed…");
  try { const r = await post("/news/refresh", {}); say(r.skipped ? "another refresh is running; try again in a minute" : r.text); await loadFeeds(); await loadItems(); }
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
    await loadFeeds(); await loadItems();
  } catch (err) { say(err.message, true); }
  $("opml").value = "";
};
$("i-feed").onchange = loadItems; $("i-min").onchange = loadItems;
loadFeeds().then(loadItems);
})();
</script>"""
