"""The front page and the site-wide search.

/          the pages grouped by what they are for, live counts, what needs attention, and a search box
/search    one query over document titles, graph entities and incidents, with a link to full-text search

The page list comes from webui.PAGES and the page modules' PAGE tuples; GROUPS only orders them. A page module
not named in GROUPS still shows, under "More". Counts are cached for a minute, so reloading is cheap.
"""
from __future__ import annotations

from .assets import asset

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
        out["jobs"] = []
        if await reg("jobs"):
            out["jobs"] = [dict(r) for r in await c.fetch(
                "SELECT id, kind, status, created_by, coalesce(finished_at, started_at, created_at) AS at, "
                "coalesce(result->>'summary', error, '') AS outcome FROM jobs ORDER BY id DESC LIMIT 8")]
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


ICONS = {
    "docs": '<path d="M4 19.5A2.5 2.5 0 0 1 6.5 17H20"/><path d="M6.5 2H20v20H6.5A2.5 2.5 0 0 1 4 19.5v-15A2.5 2.5 0 0 1 6.5 2z"/>',
    "sightings": '<circle cx="12" cy="12" r="10"/><line x1="2" y1="12" x2="22" y2="12"/><path d="M12 2a15.3 15.3 0 0 1 4 10 15.3 15.3 0 0 1-4 10 15.3 15.3 0 0 1-4-10 15.3 15.3 0 0 1 4-10z"/>',
    "multi": '<polyline points="17 1 21 5 17 9"/><path d="M3 11V9a4 4 0 0 1 4-4h14"/><polyline points="7 23 3 19 7 15"/><path d="M21 13v2a4 4 0 0 1-4 4H3"/>',
    "new": '<polygon points="12 2 15 9 22 9 16.5 13.5 18.5 21 12 16.5 5.5 21 7.5 13.5 2 9 9 9"/>',
    "review": '<polyline points="9 11 12 14 22 4"/><path d="M21 12v7a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h11"/>',
}


def _stat(href: str, label: str, value, icon: str, hue: int, sub: str = "") -> str:
    return (f'<a class="stat g{hue}" href="{href}"><span class="lab">{_h(label)}</span><span class="val">'
            f'<svg viewBox="0 0 24 24" aria-hidden="true">{ICONS[icon]}</svg>{_n(value)}</span>'
            + (f'<span class="sub">{_h(sub)}</span>' if sub else "") + "</a>")


def _jobs(rows: list[dict]) -> str:
    if not rows:
        return '<p class="none">No background jobs yet.</p>'
    trs = "".join(
        f'<tr><td class="k">{_h(r["kind"])}</td><td><span class="pill {_h(r["status"])}">{_h(r["status"])}</span></td>'
        f'<td class="w">{r["at"].strftime("%-d %b %H:%M") if r.get("at") else ""}</td>'
        f'<td class="o">{_h(_clip(r["outcome"] or "", 110))}</td></tr>' for r in rows)
    return ('<table class="jobs"><thead><tr><th>Job</th><th>Status</th><th>When (UTC)</th><th>Outcome</th></tr></thead>'
            f"<tbody>{trs}</tbody></table>")


def index_html(title: str, t: str, pages: list[tuple[str, str, str]], s: dict) -> str:
    from .web_nav import TOPBAR_CSS, topbar
    stats = [_stat(_q(t, "library"), "Documents", s["docs"], "docs", 3, f"{_n(s['new_docs'])} added this week"),
             _stat(_q(t, "atlas"), "Sightings", s["sightings"], "sightings", 2,
                   f"{_n(s['new_sightings'])} new this week")]
    if s.get("multi") is not None:
        stats.append(_stat(_q(t, "atlas"), "Incidents in 2+ documents", s["multi"], "multi", 4))
    if s.get("new_incidents") is not None:
        stats.append(_stat(_q(t, "whatsnew"), f"New incidents ({s['days']} days)", s["new_incidents"], "new", 1,
                           f"{_n(s['joined'])} new accounts of known ones"))
    stats.append(_stat(_q(t, "review"), "Waiting for review", s["review"], "review", 1, "quote not found on its page"))
    nav = TOPBAR_CSS + topbar(t, "Dashboard", active="home", site=title)
    return (INDEX.replace("__TITLE__", _h(title)).replace("__T__", _h(t)).replace("__STATS__", "".join(stats))
            .replace("__ATTN__", "".join(_attention(s, t))).replace("__JOBS__", _jobs(s.get("jobs") or []))
            .replace("__STYLE__", _style()).replace("__NAV__", nav))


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
    from .web_nav import TOPBAR_CSS, topbar
    nav = TOPBAR_CSS + topbar(t, "Search", site=title)
    return (SEARCH.replace("__TITLE__", _h(title)).replace("__T__", _h(t)).replace("__Q__", _h(q))
            .replace("__BODY__", body).replace("__STYLE__", _style()).replace("__NAV__", nav))


def _style() -> str:
    from .pageview import STYLE as BASE
    return "<style>" + BASE + CSS + "</style>"


CSS = asset("home.css")


INDEX = asset("home_index.html")

SEARCH = asset("home_search.html")


def routes(env) -> list:
    from starlette.responses import HTMLResponse
    from starlette.routing import Route

    async def search_page(request):
        if not env.authorized(request):
            return env.denied()
        r = await search(await env.repo(), request.query_params.get("q", ""))
        return HTMLResponse(env.skeleton(search_html(env.title, request.query_params["t"], r)), headers=env.headers)

    return [Route("/search", search_page)]
