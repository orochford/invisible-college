"""The front page and the site-wide search.

/          the pages grouped by what they are for, live counts, what needs attention, and a search box
/search    one query over document titles, graph entities and incidents, with a link to full-text search

The page list comes from webui.PAGES and the page modules' PAGE tuples; GROUPS only orders them. A page module
not named in GROUPS still shows, under "More". Counts are cached for a minute, so reloading is cheap.
"""
from __future__ import annotations

import html
import time
from urllib.parse import urlencode

PAGE = None          # the index itself is not listed on the index

GROUPS = [("Start here", ["whatsnew", "review", "chat"]),
          ("Sources", ["library", "add", "news"]),
          ("Explore", ["atlas", "trends", "graph", "timelines", "families", "flaps"]),
          ("Weigh the evidence", ["dossier", "claims", "disputes", "retellings", "resemblance"])]

_cache: dict[str, tuple[float, dict]] = {}


def _h(v) -> str:
    return html.escape(str(v), quote=True)


def _q(token: str, path: str, **kw) -> str:
    return f"/{path}?" + urlencode({"t": token, **{k: v for k, v in kw.items() if v not in (None, "")}})


async def status(repo, days: int = 7, ttl: float = 60.0) -> dict:
    """Counts for the stats strip and the attention list. Tables a profile doesn't have count as None."""
    hit = _cache.get(id(repo.db))
    if hit and time.monotonic() - hit[0] < ttl:
        return hit[1]
    out: dict = {"days": days}
    async with repo.db.acquire() as c:
        reg = lambda t: c.fetchval("SELECT to_regclass($1) IS NOT NULL", t)
        out["docs"] = await c.fetchval("SELECT count(*) FROM documents")
        out["sightings"] = await c.fetchval("SELECT count(*) FROM sightings")
        out["new_docs"] = await c.fetchval(
            "SELECT count(*) FROM documents WHERE created_at >= now() - make_interval(days => $1)", days)
        out["new_sightings"] = await c.fetchval(
            "SELECT count(*) FROM sightings WHERE created_at >= now() - make_interval(days => $1)", days)
        out["review"] = await c.fetchval("SELECT count(*) FROM sightings WHERE NOT quote_located AND review IS NULL")
        last = await c.fetchrow(
            "SELECT coalesce(c.name, '(no collection)') AS coll, d.created_at FROM documents d "
            "LEFT JOIN collections c ON c.id = d.collection_id ORDER BY d.created_at DESC NULLS LAST LIMIT 1")
        if last:
            out["last_coll"], out["last_at"] = last["coll"], last["created_at"]
            out["last_n"] = await c.fetchval(
                "SELECT count(*) FROM documents d LEFT JOIN collections c ON c.id = d.collection_id "
                "WHERE coalesce(c.name, '(no collection)') = $1 AND d.created_at >= $2::timestamptz - interval '1 day'",
                last["coll"], last["created_at"])
        out["multi"] = out["new_incidents"] = out["joined"] = None
        if await reg("events") and await reg("event_sightings"):
            out["multi"] = await c.fetchval("SELECT count(*) FROM events WHERE n_documents >= 2")
            r = await c.fetchrow(
                "SELECT count(*) FILTER (WHERE first >= now() - make_interval(days => $1)) AS new, "
                "count(*) FILTER (WHERE first < now() - make_interval(days => $1) "
                "AND latest >= now() - make_interval(days => $1)) AS joined FROM ("
                "SELECT min(s.created_at) AS first, max(s.created_at) AS latest FROM event_sightings es "
                "JOIN sightings s ON s.id = es.sighting_id GROUP BY es.event_id) x", days)
            out["new_incidents"], out["joined"] = r["new"], r["joined"]
        out["news_unscored"] = out["news_relevant"] = None
        if await reg("rss_items"):
            cols = {r["column_name"] for r in await c.fetch(
                "SELECT column_name FROM information_schema.columns WHERE table_name = 'rss_items'")}
            if "relevance" in cols:
                r = await c.fetchrow(
                    "SELECT count(*) FILTER (WHERE relevance IS NULL) AS unscored, count(*) FILTER (WHERE "
                    "relevance >= 2 AND created_at >= now() - make_interval(days => $1)) AS relevant FROM rss_items",
                    days)
                out["news_unscored"], out["news_relevant"] = r["unscored"], r["relevant"]
    _cache[id(repo.db)] = (time.monotonic(), out)
    return out


def _clip(text: str, n: int = 120) -> str:
    """Shorten at a word boundary with an ellipsis."""
    text = " ".join((text or "").split())
    return text if len(text) <= n else text[:n].rsplit(" ", 1)[0].rstrip(",;:.") + "…"


def _n(v) -> str:
    return f"{v:,}" if isinstance(v, int) else "–"


def _attention(s: dict, t: str) -> list[str]:
    """One line each for what changed this week and what is waiting; links go where it can be dealt with."""
    rows = []
    d = s["days"]
    if s.get("new_incidents") is not None:
        rows.append((_q(t, "whatsnew"), f"<b>{_n(s['new_incidents'])}</b> new incidents and "
                     f"<b>{_n(s['joined'])}</b> new accounts of known ones in the last {d} days"))
    else:
        rows.append((_q(t, "whatsnew"), f"<b>{_n(s['new_sightings'])}</b> new sightings in the last {d} days"))
    rows.append((_q(t, "review"), f"<b>{_n(s['review'])}</b> sightings waiting for review "
                 "(quote not found on its page)"))
    if s.get("news_unscored") is not None:
        rows.append((_q(t, "news"), f"<b>{_n(s['news_relevant'])}</b> relevant news items this week · "
                     f"<b>{_n(s['news_unscored'])}</b> not yet scored"))
    if s.get("last_at"):
        when = s["last_at"].strftime("%-d %b %Y")
        rows.append((_q(t, "library", sort="added"), f"Last added: <b>{_h(s['last_coll'])}</b>, {when} "
                     f"({_n(s['last_n'])} documents) · {_n(s['new_docs'])} documents added this week"))
    hues = {"whatsnew": 1, "review": 4, "news": 2, "library": 3}
    return [f'<li class="g{hues.get(href[1:].split("?")[0], 3)}"><a href="{href}">{txt}</a></li>' for href, txt in rows]


def index_html(title: str, t: str, pages: list[tuple[str, str, str]], s: dict) -> str:
    by_slug = {slug: (name, blurb) for slug, name, blurb in pages}
    placed: set[str] = set()
    sections = []
    for gi, (head, slugs) in enumerate(GROUPS + [("More", [p[0] for p in pages])]):
        cards = []
        for slug in slugs:
            if slug in placed or slug not in by_slug:
                continue
            placed.add(slug)
            name, blurb = by_slug[slug]
            cards.append(f'<a class="page" href="{_q(t, slug)}"><b>{_h(name)}</b><span>{_h(blurb)}</span></a>')
        if cards:
            sections.append(f'<section class="g{gi + 1}"><h2>{_h(head)}</h2><div class="cards">{"".join(cards)}</div></section>')
    stats = [(_q(t, "library"), s["docs"], "documents"), (_q(t, "atlas"), s["sightings"], "sightings")]
    if s.get("multi") is not None:
        stats.append((_q(t, "atlas"), s["multi"], "incidents in 2+ documents"))
    strip = "".join(f'<a href="{href}"><b>{_n(v)}</b><span>{label}</span></a>' for href, v, label in stats)
    return (INDEX.replace("__TITLE__", _h(title)).replace("__T__", _h(t)).replace("__STATS__", strip)
            .replace("__ATTN__", "".join(_attention(s, t))).replace("__SECTIONS__", "".join(sections))
            .replace("__STYLE__", _style()).replace("__THEME__", THEME_JS))


async def search(repo, q: str, limit: int = 12) -> dict:
    from .web_graph import search as graph_search
    q = " ".join(q.split())[:200]
    out: dict = {"q": q, "docs": [], "entities": [], "incidents": []}
    if len(q) < 2:
        return out
    async with repo.db.acquire() as c:
        out["docs"] = [dict(r) for r in await c.fetch(
            "SELECT d.id, d.title, d.author, coalesce(c.name, '') AS coll FROM documents d "
            "LEFT JOIN collections c ON c.id = d.collection_id "
            "WHERE d.title ILIKE '%'||$1||'%' OR d.author ILIKE '%'||$1||'%' "
            "ORDER BY (lower(d.title) = lower($1)) DESC, length(d.title), d.id LIMIT $2", q, limit)]
        out["entities"] = (await graph_search(c, q, limit=limit))
        if await c.fetchval("SELECT to_regclass('events') IS NOT NULL"):
            out["incidents"] = [dict(r) for r in await c.fetch(
                "SELECT ev.id, ev.date, ev.place, ev.country, ev.n_documents, ev.summary, "
                "(SELECT min(es.sighting_id) FROM event_sightings es WHERE es.event_id = ev.id) AS sighting "
                "FROM events ev WHERE ev.place ILIKE '%'||$1||'%' OR ev.summary ILIKE '%'||$1||'%' "
                "ORDER BY ev.n_documents DESC, ev.date DESC NULLS LAST LIMIT $2", q, limit)]
    return out


def search_html(title: str, t: str, r: dict) -> str:
    q = r["q"]

    def block(head, rows, more=""):
        body = "".join(rows) or '<li class="none">nothing</li>'
        return f'<section><h2>{head}</h2><ul class="hits">{body}</ul>{more}</section>'

    docs = [f'<li><a href="/doc/{d["id"]}?t={_h(t)}">{_h(d["title"])}</a>'
            f'<span>{_h(" · ".join(x for x in (d["author"] or "", d["coll"]) if x))}</span></li>' for d in r["docs"]]
    ents = [f'<li><a href="/graph/entity/{e["id"]}?t={_h(t)}">{_h(e["name"])}</a>'
            f'<span>{_h(e["type"])} · {e["degree"]:,} links{" · alias " + _h(e["via"]) if e.get("via") else ""}'
            f'</span></li>' for e in r["entities"]]
    incs = [f'<li><a href="{_q(t, "atlas", s=i["sighting"])}">'
            f'{_h(i["place"] or "(no place)")}{", " + _h(i["country"]) if i.get("country") else ""}</a>'
            f'<span>{_h(i["date"] or "undated")} · {i["n_documents"]} document{"s" if i["n_documents"] != 1 else ""}'
            f'{" · " + _h(_clip(i["summary"])) if i.get("summary") else ""}</span></li>' for i in r["incidents"]]
    full = (f'<p class="more"><a href="{_q(t, "library", q=q, **{"in": "text"})}">Search the full text of every '
            f'document for “{_h(q)}” →</a></p>') if q else ""
    body = ((block("Documents", docs, full) + block("Graph", ents,
             f'<p class="more"><a href="{_q(t, "graph", q=q)}">All graph matches →</a></p>') +
             block("Incidents", incs)) if q else "")
    return (SEARCH.replace("__TITLE__", _h(title)).replace("__T__", _h(t)).replace("__Q__", _h(q))
            .replace("__BODY__", body).replace("__STYLE__", _style()).replace("__THEME__", THEME_JS))


def _style() -> str:
    from .pageview import STYLE as BASE
    return "<style>" + BASE + CSS + "</style>"


CSS = """
body { padding: 0 0 56px }
.band { background: var(--band); color: var(--band-ink); padding: 26px 16px 22px;
  border-bottom: 3px solid var(--accent-2) }
.band > div { max-width: 1080px; margin: 0 auto; display: grid; gap: 16px }
main { max-width: 1112px; margin: 0 auto; padding: 22px 16px 0; display: grid; gap: 26px }
header { display: flex; align-items: baseline; justify-content: space-between; gap: 12px }
h1 { margin: 0; font-size: 24px; letter-spacing: .06em; text-transform: uppercase }
h1 a { color: inherit; text-decoration: none }
h2 { margin: 0 0 10px; font-size: 12px; letter-spacing: .1em; text-transform: uppercase; color: var(--hue, var(--ink-2));
  display: flex; align-items: center; gap: 8px }
h2::before { content: ""; width: 10px; height: 10px; border-radius: 2px; background: var(--hue, var(--ink-3)) }
a:focus-visible, button:focus-visible, input:focus-visible { outline: 2px solid var(--accent-2); outline-offset: 2px }
#theme { font: 12px ui-monospace, Menlo, monospace; background: none; border: 1px solid rgba(255,255,255,.25);
  color: var(--band-ink); border-radius: 4px; padding: 3px 8px; cursor: pointer; opacity: .8; white-space: nowrap }
.stats { display: flex; flex-wrap: wrap; gap: 8px 34px }
.stats a { color: var(--band-ink); text-decoration: none } .stats a:hover span { text-decoration: underline }
.stats b { display: block; font-size: 28px; font-variant-numeric: tabular-nums; line-height: 1.15; color: var(--accent-2) }
.stats a:nth-child(2) b { color: #6fd3b4 } .stats a:nth-child(3) b { color: #a9c1ff }
.stats span { opacity: .8; font-size: 13px }
form.search { display: flex; gap: 8px }
form.search input { flex: 1; min-width: 0; font: inherit; padding: 11px 14px; border: 1px solid var(--rule);
  border-radius: 6px; background: var(--surface); color: var(--ink) }
.band form.search input { border-color: transparent }
form.search button { font: inherit; font-weight: 600; padding: 10px 18px; border: 0; border-radius: 6px;
  background: var(--accent-2); color: #1b1d24; cursor: pointer }
ul.attn { list-style: none; margin: 0; padding: 0; display: grid; gap: 8px }
@media (min-width: 900px) { ul.attn { grid-template-columns: 1fr 1fr } }
ul.attn a { display: block; height: 100%; padding: 11px 14px; background: var(--surface); color: var(--ink);
  text-decoration: none; border: 1px solid var(--rule); border-left: 4px solid var(--hue, var(--accent)); border-radius: 6px }
ul.attn a:hover { border-color: var(--hue, var(--accent)) }
ul.attn b { font-variant-numeric: tabular-nums; color: var(--hue, var(--accent)); font-size: 16px }
.cards { display: grid; gap: 10px }
@media (min-width: 900px) { .cards { grid-template-columns: 1fr 1fr } }
a.page { display: grid; align-content: start; gap: 2px; padding: 14px 16px; background: var(--surface); border: 1px solid var(--rule);
  border-top: 3px solid var(--hue, var(--accent)); border-radius: 6px; color: var(--ink); text-decoration: none;
  transition: transform .12s ease, box-shadow .12s ease }
a.page:hover { transform: translateY(-1px); box-shadow: 0 4px 14px rgba(0,0,0,.08); border-color: var(--hue, var(--accent)) }
a.page b { font-size: 16px; color: var(--ink) } a.page span { color: var(--ink-2); font-size: 14px }
.g1 { --hue: var(--hue-1) } .g2 { --hue: var(--hue-2) } .g3 { --hue: var(--hue-3) } .g4 { --hue: var(--hue-4) }
ul.hits { list-style: none; margin: 0; padding: 0; display: grid; gap: 8px }
ul.hits a { text-decoration: none; font-weight: 600 } ul.hits a:hover { text-decoration: underline }
ul.hits li { display: grid; gap: 1px; padding: 8px 10px; background: var(--surface); border: 1px solid var(--rule);
  border-radius: 6px } ul.hits span, .none { color: var(--ink-2); font-size: 13px }
p.more { margin: 8px 0 0; font-size: 14px }
.results { display: grid; gap: 24px }
@media (min-width: 900px) { .results { grid-template-columns: repeat(3, 1fr) } }
.results section:nth-child(1) { --hue: var(--hue-2) } .results section:nth-child(2) { --hue: var(--hue-3) }
.results section:nth-child(3) { --hue: var(--hue-1) }
"""

THEME_JS = """<script>
(function () {
  var KEY = "dixie-theme", root = document.documentElement, order = ["auto", "light", "dark"];
  function get() { try { return localStorage.getItem(KEY) || "auto" } catch (e) { return "auto" } }
  function apply(v) { if (v === "auto") root.removeAttribute("data-theme"); else root.setAttribute("data-theme", v);
    var b = document.getElementById("theme"); if (b) b.textContent = "theme: " + v }
  apply(get());
  document.addEventListener("click", function (e) {
    if (e.target.id !== "theme") return;
    var v = order[(order.indexOf(get()) + 1) % 3];
    try { localStorage.setItem(KEY, v) } catch (err) {}
    apply(v);
  });
})();
</script>"""

INDEX = """<title>__TITLE__</title>
__STYLE__
<div class="band"><div>
  <header><h1>__TITLE__</h1><button id="theme" type="button">theme: auto</button></header>
  <div class="stats">__STATS__</div>
  <form class="search" action="/search" method="get" role="search">
    <input type="hidden" name="t" value="__T__">
    <input type="search" name="q" placeholder="Search documents, people, places and incidents" aria-label="Search">
    <button type="submit">Search</button>
  </form>
</div></div>
<main>
  <ul class="attn">__ATTN__</ul>
  __SECTIONS__
</main>
__THEME__"""

SEARCH = """<title>Search · __TITLE__</title>
__STYLE__
<div class="band"><div>
  <header><h1><a href="/?t=__T__">__TITLE__</a></h1><button id="theme" type="button">theme: auto</button></header>
  <form class="search" action="/search" method="get" role="search">
    <input type="hidden" name="t" value="__T__">
    <input type="search" name="q" value="__Q__" placeholder="Search documents, people, places and incidents"
      aria-label="Search" autofocus>
    <button type="submit">Search</button>
  </form>
</div></div>
<main>
  <div class="results">__BODY__</div>
</main>
__THEME__"""


def routes(env) -> list:
    from starlette.responses import HTMLResponse
    from starlette.routing import Route

    async def search_page(request):
        if not env.authorized(request):
            return env.denied()
        r = await search(await env.repo(), request.query_params.get("q", ""))
        return HTMLResponse(env.skeleton(search_html(env.title, request.query_params["t"], r)), headers=env.headers)

    return [Route("/search", search_page)]
