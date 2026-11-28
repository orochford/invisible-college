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
main { max-width: 1120px; margin: 0 auto; padding: 18px 16px 60px; display: grid; gap: 18px; min-width: 0 }
.head { display: flex; flex-wrap: wrap; align-items: end; justify-content: space-between; gap: 10px 20px }
h1 { margin: 0; font-size: 24px } h1 small { display: block; font-size: 13px; color: var(--ink-2); font-weight: 400 }
.days { display: inline-flex; border: 1px solid var(--rule); border-radius: 18px; overflow: hidden; background: var(--surface) }
.days a { padding: 4px 12px; font-size: 13.5px; text-decoration: none; color: var(--ink-2); border-left: 1px solid var(--rule) }
.days a:first-child { border-left: 0 } .days a:hover { color: var(--ink); background: var(--accent-soft) }
.days a.on { background: var(--accent-2); color: #1b1d24; font-weight: 600 }
.strip { display: grid; grid-template-columns: repeat(auto-fit, minmax(150px, 1fr)); gap: 8px }
.strip a { display: block; padding: 10px 12px; background: var(--surface); border: 1px solid var(--rule);
  border-left: 4px solid var(--hue); border-radius: 6px; color: var(--ink-2); text-decoration: none; font-size: 13px }
.strip a:hover { border-color: var(--hue) }
.strip b { display: block; font-size: 24px; line-height: 1.15; color: var(--hue); font-variant-numeric: tabular-nums }
.h1 { --hue: var(--hue-1) } .h2 { --hue: var(--hue-2) } .h3 { --hue: var(--hue-3) } .h4 { --hue: var(--hue-4) }
.note { margin: 0; font-size: 13px; color: var(--ink-2); max-width: 90ch }
section.box { background: var(--surface); border: 1px solid var(--rule); border-top: 3px solid var(--hue); border-radius: 6px;
  min-width: 0; scroll-margin-top: 8px }
section.box > h2 { position: sticky; top: 0; z-index: 1; margin: 0; padding: 9px 14px; background: var(--surface);
  border-bottom: 1px solid var(--rule); font-size: 13px; text-transform: uppercase; letter-spacing: .06em; color: var(--hue);
  display: flex; flex-wrap: wrap; align-items: center; gap: 2px 8px; border-radius: 6px 6px 0 0 }
h2 .c { font-size: 12px; letter-spacing: 0; padding: 0 8px; border-radius: 10px; background: var(--hue); color: var(--surface);
  font-variant-numeric: tabular-nums } h2 .sub { text-transform: none; letter-spacing: 0; color: var(--ink-3); font-weight: 400 }
ul.rows { list-style: none; margin: 0; padding: 0 }
ul.rows > li { display: grid; grid-template-columns: minmax(0, 1fr) auto; gap: 2px 12px; padding: 8px 14px;
  border-bottom: 1px solid var(--rule); overflow-wrap: anywhere }
ul.rows > li:last-child { border-bottom: 0 }
.t { font-weight: 600 } .t a { text-decoration: none } .t a:hover { text-decoration: underline }
.k { font-size: 12.5px; color: var(--ink-3) } .k b { color: var(--ink-2); font-weight: 600 }
.d { font-size: 13.5px; color: var(--ink-2) }
.n { grid-column: 2; grid-row: 1 / span 3; align-self: start; text-align: right; font-variant-numeric: tabular-nums;
  font-size: 12px; color: var(--ink-3); white-space: nowrap } .n b { display: block; font-size: 16px; color: var(--hue) }
details.more > summary { cursor: pointer; padding: 8px 14px; color: var(--accent); font-size: 13.5px; font-weight: 600;
  border-top: 1px solid var(--rule); list-style: none } details.more > summary::-webkit-details-marker { display: none }
details.more > summary::before { content: "▸ " } details.more[open] > summary::before { content: "▾ " }
details.more[open] > summary { border-bottom: 1px solid var(--rule) }
.two { display: grid; gap: 18px } @media (min-width: 900px) { .two { grid-template-columns: 1fr 1fr; align-items: start } }
.titles { grid-column: 1 / -1; font-size: 13px; color: var(--ink-3); margin: 2px 0 0; padding: 0; list-style: none; min-width: 0 }
.titles li { white-space: nowrap; overflow: hidden; text-overflow: ellipsis }
.docs .n { grid-row: 1 }
.wrap { overflow-x: auto }
table { border-collapse: collapse; width: 100% }
th, td { text-align: left; padding: 6px 14px; border-bottom: 1px solid var(--rule); vertical-align: top; font-size: 13.5px }
th { font-size: 11.5px; text-transform: uppercase; letter-spacing: .04em; color: var(--ink-3); font-weight: 600 }
td.r, th.r { text-align: right; font-variant-numeric: tabular-nums; white-space: nowrap }
td.warn { color: var(--warn); font-weight: 600 }
.tag { font-size: 11px; font-weight: 600; border: 1px solid currentColor; border-radius: 9px; padding: 0 7px;
  text-transform: uppercase; letter-spacing: .03em; white-space: nowrap; color: var(--ink-3) }
.tag.new { color: var(--ok) } .tag.retelling { color: var(--warn) } .tag.none { color: var(--ink-3) }
.rel { display: inline-block; min-width: 22px; text-align: center; border-radius: 4px; background: var(--accent-soft);
  color: var(--accent); font-weight: 700; font-size: 12px }
.empty { padding: 24px; text-align: center; color: var(--ink-2); background: var(--surface); border: 1px dashed var(--rule);
  border-radius: 6px }
@media (max-width: 600px) { h2 .sub { flex-basis: 100%; font-size: 12px } th, td { padding: 6px 8px } ul.rows > li { padding: 8px 10px } section.box > h2 { padding: 9px 10px } }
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


def _section(anchor: str, hue: str, title: str, count, items: list[str], sub: str = "", before: str = "") -> str:
    """A section card: sticky heading with a count badge, the first SHOW rows, the rest behind "show all"."""
    head = (f'<h2>{_h(title)} <span class="c">{count}</span>'
            + (f' <span class="sub">{sub}</span>' if sub else "") + "</h2>")
    body = f'<ul class="rows">{"".join(items[:SHOW])}</ul>'
    if len(items) > SHOW:
        body += (f'<details class="more"><summary>Show all {len(items):,}</summary>'
                 f'<ul class="rows">{"".join(items[SHOW:])}</ul></details>')
    return f'<section class="box {hue}" id="{anchor}">{head}{before}{body}</section>'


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
    out = [f'<div class="head"><h1>What\'s new <small>Arrived in {period}</small></h1>'
           f'<nav class="days" aria-label="Period">{sel}</nav></div>']

    def stat(anchor, hue, n, label):
        return f'<a class="{hue}" href="#{anchor}"><b>{n}</b>{label}</a>'
    out.append('<div class="strip">' + stat("new", "h1", _count(d["new"]), "new incidents")
               + stat("joined", "h2", _count(d["joined"]), "older incidents with new accounts")
               + stat("docs", "h3", f"{n_docs:,}", "documents added")
               + stat("sightings", "h3", f"{n_s:,}", "sightings extracted")
               + stat("news", "h4", f'{len(d["news"]):,}', f"relevant news items ({n_report} report a sighting)")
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
        return (f'<div class="t"><a href="{link}">{_h(r["date"] or "undated")} · {where}</a></div>'
                f'<div class="n"><b>{r["n_documents"]}</b>doc{"s" if r["n_documents"] != 1 else ""}</div>')

    if d["new"]:
        out.append(_section("new", "h1", "New incidents", _count(d["new"]), [
            f'<li>{inc_head(r)}<div class="d">{_h((r["summary"] or "")[:220])}</div>'
            f'<div class="k"><b>in</b> {_titles(r["titles"])}</div></li>' for r in d["new"]],
            "every report of them arrived in this period"))
    if d["joined"]:
        out.append(_section("joined", "h2", "Older incidents with new accounts", _count(d["joined"]), [
            f'<li>{inc_head(r)}<div class="k"><b>new:</b> {_titles(r["new_titles"])}</div>'
            f'<div class="k"><b>already in:</b> {_titles(r["old_titles"])}</div></li>' for r in d["joined"]],
            "a new document reports an incident we already had"))
    side = []
    if d["docs"]:
        items = []
        for r in d["docs"]:
            titles = "".join(f'<li><a href="/doc/{i}?{_q(token)}" title="{_h(t)}">{_h(t or "untitled")}</a></li>'
                             for i, t in zip(r["ids"], r["titles"]))
            more = (f'<li class="k">and {r["n"] - len(r["ids"]):,} more (newest shown)</li>'
                    if r["n"] > len(r["ids"]) else "")
            items.append(f'<li><div class="t">{_h(r["coll"])}</div><div class="n"><b>{r["n"]:,}</b></div>'
                         f'<ul class="titles">{titles}{more}</ul></li>')
        side.append(_section("docs", "h3 docs", "Documents added", f"{n_docs:,}", items, "by collection"))
    if d["sightings"]:
        rows = "".join(f'<tr><td>{_h(r["coll"])}</td><td class="k">{_h(r["model"])}</td><td class="r">{r["n"]:,}</td>'
                       f'<td class="r{" warn" if r["ungrouped"] else ""}">{r["ungrouped"]:,}</td></tr>' for r in d["sightings"])
        side.append(f'<section class="box h3" id="sightings"><h2>Sightings extracted <span class="c">{n_s:,}</span> '
                    f'<span class="sub">by collection and model</span></h2><div class="wrap"><table><thead><tr>'
                    f'<th>Collection</th><th>Model</th><th class="r">Rows</th><th class="r">In no incident</th></tr>'
                    f'</thead><tbody>{rows}</tbody></table></div></section>')
    if side:
        out.append('<div class="two">' + "".join(side) + "</div>")
    if d["news"] or d["unscored"]:
        items = []
        for r in d["news"]:
            kind = r["sighting_kind"] or "unsorted"
            label = {"new": "new sighting", "retelling": "retelling", "none": "no sighting"}.get(kind, kind)
            link = r["resolved_link"] or r["link"]
            got = (f' · <a href="/doc/{r["sightings_doc"]}?{_q(token)}">{r["sightings_rows"]} sighting'
                   f'{"s" if r["sightings_rows"] != 1 else ""} extracted</a>' if r["sightings_doc"] and r["sightings_rows"] else "")
            items.append(f'<li><div class="t"><span class="tag {_h(kind)}">{_h(label)}</span> '
                         f'<a href="{_h(link)}" rel="noreferrer">{_h((r["title"] or "")[:140])}</a></div>'
                         f'<div class="n" title="relevance (2-3)"><span class="rel">{_h(r["relevance"])}</span></div>'
                         f'<div class="k">{_h(r["feed"])}{got}</div>'
                         + (f'<div class="d">{_h(r["sighting_why"])}</div>' if r["sighting_why"] else "") + "</li>")
        extra = (f'<p class="note" style="padding:8px 14px 0">{d["unscored"]:,} news item(s) in this period aren\'t scored '
                 f'for relevance yet.</p>' if d["unscored"] else "")
        out.append(_section("news", "h4", "News", len(d["news"]), items,
                            "relevant items; those reporting a sighting first", extra))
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
