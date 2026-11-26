"""What's new: /whatsnew?days=N, a digest of what arrived in the library in the last N days (default 7).

- new incidents: incidents (events) all of whose reports were added in the window
- incidents with new reports: older incidents that a new document now also reports (a new account joins)
- documents added, by collection; sightings added, by collection and by the model that extracted them
- news: relevant items in the window, whether they report a new sighting, retell an old one, or neither

Incidents are as of the last events build (shown at the top); sightings added after it aren't grouped yet.
"""
from __future__ import annotations

from urllib.parse import urlencode

from .pageview import STYLE, _h

PAGE = ("whatsnew", "What's new", "What arrived lately: new incidents, new accounts of old ones, new documents and "
                                  "sightings by collection, and the news that reported sightings.")

CSS = """
main { max-width: 1100px; margin: 0 auto; padding: 22px 16px 60px; display: grid; gap: 16px }
h1 { margin: 0; font-size: 22px } h1 small { font-size: 13px; color: var(--ink-2); font-weight: 400 }
h2 { margin: 0 0 8px; font-size: 13px; text-transform: uppercase; letter-spacing: .05em; color: var(--ink-2) }
.panel { background: var(--surface); border: 1px solid var(--rule); border-radius: 6px; padding: 12px 14px }
table { border-collapse: collapse; width: 100% }
th, td { text-align: left; padding: 5px 8px; border-bottom: 1px solid var(--rule); vertical-align: top }
th { font-size: 12px; text-transform: uppercase; letter-spacing: .04em; color: var(--ink-2); font-weight: 600 }
td.n { text-align: right; font-variant-numeric: tabular-nums; color: var(--ink-2); white-space: nowrap }
.k { font-size: 12px; color: var(--ink-3) } .tag { font-size: 11px; border: 1px solid var(--rule); border-radius: 9px; padding: 0 6px }
.tag.new { color: #2e8b57; border-color: #2e8b57 } .tag.retelling { color: #8a5a00; border-color: #c98500 }
.stats { display: flex; gap: 22px; flex-wrap: wrap } .stats b { display: block; font-size: 22px; font-variant-numeric: tabular-nums }
.days a { margin-right: 8px }
"""

NEW_INCIDENTS = """
SELECT ev.id, ev.date, ev.place, ev.country, ev.summary, ev.n_documents, ev.n_reports,
       min(s.id) AS sighting, array_agg(DISTINCT d.title) AS titles
  FROM events ev JOIN event_sightings es ON es.event_id = ev.id JOIN sightings s ON s.id = es.sighting_id
  JOIN documents d ON d.id = s.document_id
 GROUP BY ev.id
HAVING min(s.created_at) >= now() - make_interval(days => $1)
 ORDER BY ev.n_documents DESC, ev.date DESC NULLS LAST LIMIT 100
"""

JOINED = """
SELECT ev.id, ev.date, ev.place, ev.country, ev.n_documents,
       min(s.id) FILTER (WHERE s.created_at >= now() - make_interval(days => $1)) AS sighting,
       array_agg(DISTINCT d.title) FILTER (WHERE s.created_at >= now() - make_interval(days => $1)) AS new_titles,
       array_agg(DISTINCT d.title) FILTER (WHERE s.created_at < now() - make_interval(days => $1)) AS old_titles
  FROM events ev JOIN event_sightings es ON es.event_id = ev.id JOIN sightings s ON s.id = es.sighting_id
  JOIN documents d ON d.id = s.document_id
 GROUP BY ev.id
HAVING min(s.created_at) < now() - make_interval(days => $1)
   AND max(s.created_at) >= now() - make_interval(days => $1)
 ORDER BY ev.n_documents DESC LIMIT 100
"""


async def digest(repo, days: int = 7) -> dict:
    async with repo.db.acquire() as c:
        built = await c.fetchval("SELECT max(built_at) FROM events")
        docs = await c.fetch(
            "SELECT coalesce(c.name, '(no collection)') AS coll, count(*) AS n, "
            "(array_agg(d.id ORDER BY d.id DESC))[1:12] AS ids, (array_agg(d.title ORDER BY d.id DESC))[1:12] AS titles "
            "FROM documents d LEFT JOIN collections c ON c.id = d.collection_id "
            "WHERE d.created_at >= now() - make_interval(days => $1) GROUP BY 1 ORDER BY 2 DESC", days)
        sights = await c.fetch(
            "SELECT coalesce(c.name, '(no collection)') AS coll, coalesce(split_part(s.model, '→', 1), '?') AS model, "
            "count(*) AS n, count(*) FILTER (WHERE es.sighting_id IS NULL) AS ungrouped "
            "FROM sightings s JOIN documents d ON d.id = s.document_id LEFT JOIN collections c ON c.id = d.collection_id "
            "LEFT JOIN (SELECT DISTINCT sighting_id FROM event_sightings) es ON es.sighting_id = s.id "
            "WHERE s.created_at >= now() - make_interval(days => $1) GROUP BY 1, 2 ORDER BY 3 DESC", days)
        new = [dict(r) for r in await c.fetch(NEW_INCIDENTS, days)]
        joined = [dict(r) for r in await c.fetch(JOINED, days)]
        has_news = await c.fetchval("SELECT to_regclass('rss_items') IS NOT NULL")
    news, unscored = [], 0
    if has_news:
        from . import news_intel, news_sightings
        await news_intel.ensure_tables(repo)       # relevance, ...
        await news_sightings.ensure_tables(repo)   # sighting_kind, resolved_link, ...
        async with repo.db.acquire() as c:
            news = [dict(r) for r in await c.fetch(
            "SELECT i.id, i.title, i.link, i.resolved_link, i.published, i.relevance, i.sighting_kind, i.sighting_why, "
            "i.sightings_rows, i.sightings_doc, f.title AS feed FROM rss_items i JOIN rss_feeds f ON f.id = i.feed_id "
            "WHERE i.created_at >= now() - make_interval(days => $1) AND i.relevance >= 2 "
            "ORDER BY (i.sighting_kind IN ('new', 'retelling')) DESC NULLS LAST, i.published DESC NULLS LAST LIMIT 80",
            days)]
            unscored = await c.fetchval("SELECT count(*) FROM rss_items WHERE relevance IS NULL "
                                        "AND created_at >= now() - make_interval(days => $1)", days)
    return {"days": days, "built": built, "docs": [dict(r) for r in docs], "sightings": [dict(r) for r in sights],
            "new": new, "joined": joined, "news": news, "unscored": unscored}


def _q(token: str, **kw) -> str:
    return urlencode({"t": token, **{k: v for k, v in kw.items() if v is not None}})


def page_html(env, token: str, d: dict) -> str:
    days = d["days"]
    n_docs = sum(r["n"] for r in d["docs"])
    n_s = sum(r["n"] for r in d["sightings"])
    ungrouped = sum(r["ungrouped"] for r in d["sightings"])
    out = [f'<h1>What\'s new <small>the last {days} day{"s" if days != 1 else ""}</small></h1>',
           '<div class="days k">' + "".join(f'<a href="/whatsnew?{_q(token, days=n)}">{lab}</a>' for n, lab in
                                            ((1, "1 day"), (7, "7 days"), (30, "30 days"), (90, "90 days"))) + "</div>",
           f'<div class="panel stats"><div><b>{len(d["new"])}</b>new incidents</div>'
           f'<div><b>{len(d["joined"])}</b>older incidents with new accounts</div>'
           f'<div><b>{n_docs:,}</b>documents added</div><div><b>{n_s:,}</b>sightings added</div>'
           f'<div><b>{len(d["news"])}</b>relevant news items</div></div>']
    built = d["built"].strftime("%Y-%m-%d %H:%M") if d["built"] else "never"
    note = (f'Incidents as of the last grouping ({built}).'
            + (f' {ungrouped:,} of the new sightings aren\'t in any incident: catalogue rows (NUFORC, GEIPAN) never are, and others join at the next events run '
               f'(<code>invisible-college events</code>, or after a release import) will place them.' if ungrouped else ""))
    out.append(f'<p class="k" style="margin:0">{note}</p>')

    def inc_row(r, extra=""):
        where = _h((r["place"] or r["country"] or "")[:70])
        link = f'/atlas?{_q(token, s=r["sighting"])}' if r.get("sighting") else "#"
        return (f'<tr><td><a href="{link}">{_h(r["date"] or "undated")} · {where}</a>{extra}</td>'
                f'<td class="n">{r["n_documents"]}</td></tr>')

    if d["new"]:
        out.append('<div class="panel"><h2>New incidents</h2><table><thead><tr><th>Incident</th><th>documents</th></tr>'
                   '</thead><tbody>' + "".join(inc_row(r, f'<div class="k">{_h((r["summary"] or "")[:160])}</div>'
                                                       f'<div class="k">in: {_h("; ".join(t for t in r["titles"] if t)[:200])}</div>')
                                               for r in d["new"]) + '</tbody></table></div>')
    if d["joined"]:
        out.append('<div class="panel"><h2>Older incidents, new accounts</h2><table><thead><tr><th>Incident</th>'
                   '<th>documents</th></tr></thead><tbody>' + "".join(
                       inc_row(r, f'<div class="k">new: {_h("; ".join(t for t in (r["new_titles"] or []) if t)[:200])}</div>'
                                  f'<div class="k">already in: {_h("; ".join(t for t in (r["old_titles"] or []) if t)[:200])}</div>')
                       for r in d["joined"]) + '</tbody></table></div>')
    if d["docs"]:
        rows = []
        for r in d["docs"]:
            items = ", ".join(f'<a href="/doc/{i}?{_q(token)}">{_h((t or "")[:60])}</a>' for i, t in zip(r["ids"], r["titles"]))
            more = f' <span class="k">and {r["n"] - len(r["ids"])} more</span>' if r["n"] > len(r["ids"]) else ""
            rows.append(f'<tr><td><b>{_h(r["coll"])}</b><div class="k">{items}{more}</div></td><td class="n">{r["n"]}</td></tr>')
        out.append('<div class="panel"><h2>Documents added</h2><table><tbody>' + "".join(rows) + '</tbody></table></div>')
    if d["sightings"]:
        out.append('<div class="panel"><h2>Sightings added</h2><table><thead><tr><th>Collection</th><th>extracted by</th>'
                   '<th>rows</th><th>in no incident</th></tr></thead><tbody>' + "".join(
                       f'<tr><td>{_h(r["coll"])}</td><td class="k">{_h(r["model"])}</td><td class="n">{r["n"]:,}</td>'
                       f'<td class="n">{r["ungrouped"]:,}</td></tr>' for r in d["sightings"]) + '</tbody></table></div>')
    if d["news"] or d["unscored"]:
        rows = []
        for r in d["news"]:
            kind = r["sighting_kind"] or "unsorted"
            tag = f'<span class="tag {kind}">{_h(kind)}</span>'
            link = r["resolved_link"] or r["link"]
            got = (f' · <a href="/doc/{r["sightings_doc"]}?{_q(token)}">{r["sightings_rows"]} sighting(s)</a>'
                   if r["sightings_doc"] and r["sightings_rows"] else "")
            rows.append(f'<tr><td>{tag} <a href="{_h(link)}" rel="noreferrer">{_h(r["title"][:120])}</a>{got}'
                        f'<div class="k">{_h(r["feed"])} · {_h(r["sighting_why"] or "")}</div></td>'
                        f'<td class="n">{r["relevance"]}</td></tr>')
        extra = (f'<p class="k">{d["unscored"]} news item(s) in this window not scored yet.</p>' if d["unscored"] else "")
        out.append('<div class="panel"><h2>News</h2>' + extra + ('<table><thead><tr><th>Item</th><th>relevance</th></tr>'
                   '</thead><tbody>' + "".join(rows) + '</tbody></table>' if rows else "") + '</div>')
    if len(out) <= 4:
        out.append('<p class="k">Nothing arrived in this window.</p>')
    page = (f"<title>What's new · {_h(env.title)}</title><style>{STYLE}{CSS}</style><main>"
            f'<div><a href="/?t={_h(token)}">← {_h(env.title)}</a> · <a href="/library?t={_h(token)}">Library</a>'
            f' · <a href="/atlas?t={_h(token)}">Atlas</a></div>{"".join(out)}</main>')
    return env.skeleton(page)


def routes(env) -> list:
    from starlette.responses import HTMLResponse
    from starlette.routing import Route

    async def whatsnew(request):
        if not env.authorized(request):
            return env.denied()
        try:
            days = max(1, min(365, int(request.query_params.get("days", "7"))))
        except ValueError:
            days = 7
        d = await digest(await env.repo(), days)
        return HTMLResponse(page_html(env, request.query_params["t"], d), headers=env.headers)

    return [Route("/whatsnew", whatsnew)]
