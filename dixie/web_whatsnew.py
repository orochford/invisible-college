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

PAGE = ("whatsnew", "What's new", "What arrived lately: new incidents, new accounts of old ones, documents and news.")

CSS = """
html { overflow-y: scroll }
main { max-width: 1240px; margin: 0 auto; padding: 22px 24px 60px; display: grid; gap: 18px; min-width: 0 }
.stat { align-content: start }
.note { margin: 0; font-size: 13px; color: var(--ink-2); max-width: 100ch }
section.sec { display: grid; gap: 10px; min-width: 0; scroll-margin-top: calc(var(--bar-h) + 10px) }
.sechead { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 10px }
.sechead h2 { margin: 0; font-size: 16px } .sechead .sub { font-size: 13px; color: var(--ink-2) }
table.tbl td { overflow-wrap: anywhere }
.t { font-weight: 600 } .t a { text-decoration: none; color: var(--ink) } .t a:hover { color: var(--accent); text-decoration: underline }
.k { font-size: 12.5px; color: var(--ink-2); margin-top: 2px } .k b { color: var(--ink); font-weight: 600 }
.d { font-size: 13.5px; color: var(--ink-2); margin-top: 2px }
td.r, th.r { text-align: right; font-variant-numeric: tabular-nums; white-space: nowrap; width: 1% }
table.tbl th.r { text-align: right }
td.r b { font-size: 15px } td.warn { color: var(--warn); font-weight: 600 }
tr.more { display: none } section.sec:has(details.more[open]) tr.more { display: table-row }
details.more > summary { cursor: pointer; color: var(--accent); font-size: 13.5px; font-weight: 600; list-style: none; width: fit-content }
details.more > summary::-webkit-details-marker { display: none }
details.more[open] > summary .o { display: none } details.more:not([open]) > summary .c { display: none }
.two { display: grid; gap: 18px; min-width: 0 } @media (min-width: 1000px) { .two { grid-template-columns: 1fr 1fr; align-items: start } }
.titles { font-size: 13px; color: var(--ink-2); margin: 4px 0 0; padding: 0; list-style: none; min-width: 0 }
.titles li { white-space: nowrap; overflow: hidden; text-overflow: ellipsis } .titles a { color: var(--ink-2) }
.titles a:hover { color: var(--accent) }
.rel { display: inline-block; min-width: 22px; text-align: center; border-radius: 6px; background: var(--accent-soft);
  color: var(--accent); font-weight: 700; font-size: 12px }
td.kind { width: 1%; white-space: nowrap }
.empty { padding: 24px; text-align: center; color: var(--ink-2); background: var(--surface); border: 1px dashed var(--rule);
  border-radius: 12px }
@media (max-width: 900px) { main { padding: 16px 16px 40px } }
@media (max-width: 600px) { table.tbl th, table.tbl td { padding: 8px } .phead .seg { max-width: 100%; overflow-x: auto }
  .statgrid { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px } .stat { padding: 10px 12px } .stat .val { font-size: 19px }
  .stat .sub { font-size: 11.5px }
  table.news td.kind, table.news th:first-child { display: none } .mobk { display: block; margin-bottom: 4px } }
.mobk { display: none }
"""

NEW_INCIDENTS = """
SELECT ev.id, ev.date, ev.place, ev.country, ev.summary, ev.n_documents, ev.n_reports,
       min(s.id) AS sighting, array_agg(DISTINCT d.title) AS titles
  FROM events ev JOIN event_sightings es ON es.event_id = ev.id JOIN sightings s ON s.id = es.sighting_id
  JOIN documents d ON d.id = s.document_id
 GROUP BY ev.id
HAVING min(s.created_at) >= now() - make_interval(days => $1)
 ORDER BY ev.n_documents DESC, ev.date DESC NULLS LAST LIMIT 500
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
 ORDER BY ev.n_documents DESC LIMIT 500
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


SHOW = 8          # rows shown per section before "show all"
CAP = 500         # the incident queries' LIMIT


def _count(rows: list) -> str:
    return f"{len(rows):,}+" if len(rows) >= CAP else f"{len(rows):,}"


def _titles(ts, n=200) -> str:
    return _h("; ".join(t for t in (ts or []) if t)[:n])


def _section(anchor: str, hue: str, title: str, count, head: str, rows: list[str], sub: str = "", before: str = "",
             cls: str = "") -> str:
    """A section: heading with a count pill, a table with the first SHOW rows, the rest behind "show all"."""
    top = (f'<div class="sechead"><h2>{_h(title)}</h2><span class="pill {hue}">{count}</span>'
           + (f'<span class="sub">{sub}</span>' if sub else "") + "</div>")
    body = "".join(r if i < SHOW else r.replace("<tr>", '<tr class="more">', 1) for i, r in enumerate(rows))
    more = (f'<details class="more"><summary><span class="o">Show all {len(rows):,}</span><span class="c">Show fewer</span>'
            f'</summary></details>' if len(rows) > SHOW else "")
    return (f'<section class="sec" id="{anchor}">{top}{before}<div class="tblwrap"><table class="tbl {cls}"><thead><tr>{head}'
            f'</tr></thead><tbody>{body}</tbody></table></div>{more}</section>')


def page_html(env, token: str, d: dict) -> str:
    from .web_nav import TOPBAR_CSS, topbar
    days = d["days"]
    n_docs = sum(r["n"] for r in d["docs"])
    n_s = sum(r["n"] for r in d["sightings"])
    ungrouped = sum(r["ungrouped"] for r in d["sightings"])
    n_report = sum(1 for r in d["news"] if r["sighting_kind"] in ("new", "retelling"))
    period = f'the last {days} day{"s" if days != 1 else ""}' if days != 1 else "the last 24 hours"
    sel = "".join(f'<a href="/whatsnew?{_q(token, days=n)}"{" class=on" if n == days else ""}>{lab}</a>'
                  for n, lab in ((1, "24 h"), (7, "7 days"), (30, "30 days"), (90, "90 days"), (365, "year")))
    out = [f'<div class="phead"><div><h1>What\'s new</h1><p>Arrived in {period}: new incidents, new accounts of old ones, '
           f'documents and news</p></div><nav class="seg" aria-label="Period">{sel}</nav></div>']

    def stat(anchor, hue, n, label, sub):
        return (f'<a class="stat {hue}" href="#{anchor}"><span class="lab">{label}</span><span class="val">{n}</span>'
                f'<span class="sub">{sub}</span></a>')
    out.append('<div class="statgrid">' + stat("new", "g1", _count(d["new"]), "New incidents", "every report is new")
               + stat("joined", "g2", _count(d["joined"]), "New accounts", "of older incidents")
               + stat("docs", "g3", f"{n_docs:,}", "Documents added", f'in {len(d["docs"])} collection{"s" if len(d["docs"]) != 1 else ""}')
               + stat("sightings", "g3", f"{n_s:,}", "Sightings extracted", f"{ungrouped:,} in no incident yet")
               + stat("news", "g4", f'{len(d["news"]):,}', "Relevant news", f"{n_report} report a sighting")
               + "</div>")
    built = d["built"].strftime("%d %b %Y %H:%M") if d["built"] else "never"
    note = f"Incidents are as of the last grouping run ({built})."
    if ungrouped:
        note += (f" {ungrouped:,} of the new sightings aren\'t in any incident yet: catalogue rows (NUFORC, GEIPAN) never "
                 f"are, and the rest join at the next events run (<code>invisible-college events</code>, also run after a "
                 f"release import).")
    out.append(f'<p class="note">{note}</p>')

    def inc_head(r):
        where = _h((r["place"] or r["country"] or "place unknown")[:70])
        link = f'/atlas?{_q(token, s=r["sighting"])}' if r.get("sighting") else "#"
        return f'<div class="t"><a href="{link}">{_h(r["date"] or "undated")} · {where}</a></div>'

    def docs_cell(r):
        return f'<td class="r"><b>{r["n_documents"]}</b></td>'

    if d["new"]:
        out.append(_section("new", "h1", "New incidents", _count(d["new"]), '<th>Incident</th><th class="r">Docs</th>', [
            f'<tr><td>{inc_head(r)}<div class="d">{_h((r["summary"] or "")[:220])}</div>'
            f'<div class="k"><b>in</b> {_titles(r["titles"])}</div></td>{docs_cell(r)}</tr>' for r in d["new"]],
            "every report of them arrived in this period"))
    if d["joined"]:
        out.append(_section("joined", "h2", "Older incidents with new accounts", _count(d["joined"]),
                            '<th>Incident</th><th class="r">Docs</th>', [
            f'<tr><td>{inc_head(r)}<div class="k"><b>new:</b> {_titles(r["new_titles"])}</div>'
            f'<div class="k"><b>already in:</b> {_titles(r["old_titles"])}</div></td>{docs_cell(r)}</tr>' for r in d["joined"]],
            "a new document reports an incident we already had"))
    side = []
    if d["docs"]:
        from .web_library import _hue
        items = []
        for r in d["docs"]:
            titles = "".join(f'<li><a href="/doc/{i}?{_q(token)}" title="{_h(t)}">{_h(t or "untitled")}</a></li>'
                             for i, t in zip(r["ids"], r["titles"]))
            more = (f'<li class="k">and {r["n"] - len(r["ids"]):,} more (newest shown)</li>'
                    if r["n"] > len(r["ids"]) else "")
            items.append(f'<tr><td><span class="pill dot h{_hue(r["coll"])}">{_h(r["coll"])}</span>'
                         f'<ul class="titles">{titles}{more}</ul></td><td class="r"><b>{r["n"]:,}</b></td></tr>')
        side.append(_section("docs", "h3", "Documents added", f"{n_docs:,}", '<th>Collection</th><th class="r">Added</th>',
                             items, "by collection"))
    if d["sightings"]:
        rows = [f'<tr><td>{_h(r["coll"])}</td><td class="k">{_h(r["model"])}</td><td class="r">{r["n"]:,}</td>'
                f'<td class="r{" warn" if r["ungrouped"] else ""}">{r["ungrouped"]:,}</td></tr>' for r in d["sightings"]]
        side.append(_section("sightings", "h3", "Sightings extracted", f"{n_s:,}",
                             '<th>Collection</th><th>Model</th><th class="r">Rows</th><th class="r">In no incident</th>',
                             rows, "by collection and model"))
    if side:
        out.append('<div class="two">' + "".join(side) + "</div>")
    if d["news"] or d["unscored"]:
        items = []
        pill = {"new": "ok", "retelling": "warn", "none": "muted"}
        for r in d["news"]:
            kind = r["sighting_kind"] or "unsorted"
            label = {"new": "new sighting", "retelling": "retelling", "none": "no sighting"}.get(kind, kind)
            link = r["resolved_link"] or r["link"]
            got = (f' · <a href="/doc/{r["sightings_doc"]}?{_q(token)}">{r["sightings_rows"]} sighting'
                   f'{"s" if r["sightings_rows"] != 1 else ""} extracted</a>' if r["sightings_doc"] and r["sightings_rows"] else "")
            pl = f'<span class="pill dot {pill.get(kind, "muted")}">{_h(label)}</span>'
            items.append(f'<tr><td class="kind">{pl}</td>'
                         f'<td><div class="mobk">{pl}</div><div class="t"><a href="{_h(link)}" rel="noreferrer">{_h((r["title"] or "")[:140])}</a></div>'
                         f'<div class="k">{_h(r["feed"])}{got}</div>'
                         + (f'<div class="d">{_h(r["sighting_why"])}</div>' if r["sighting_why"] else "")
                         + f'</td><td class="r" title="relevance (2-3)"><span class="rel">{_h(r["relevance"])}</span></td></tr>')
        extra = (f'<p class="note">{d["unscored"]:,} news item(s) in this period aren\'t scored '
                 f'for relevance yet.</p>' if d["unscored"] else "")
        out.append(_section("news", "h4", "News", len(d["news"]), '<th>Kind</th><th>Item</th><th class="r">Rel.</th>', items,
                            "relevant items; those reporting a sighting first", extra, cls="news"))
    if not (d["new"] or d["joined"] or side or d["news"] or d["unscored"]):
        out.append(f'<p class="empty">Nothing arrived in {period}. Try a longer period.</p>')
    page = (f"<title>What's new · {_h(env.title)}</title><style>{STYLE}{CSS}</style>{TOPBAR_CSS}"
            f'{topbar(token, PAGE[1], active="whatsnew", site=env.title)}<main>{"".join(out)}</main>')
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
