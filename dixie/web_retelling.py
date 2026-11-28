"""Retelling pages: /retellings (incidents ranked by how many of their documents repeat one another) and
/retellings/<event> (who shares wording with whom, the shared passages side by side, and the independent accounts
that are left)."""
from __future__ import annotations

from urllib.parse import urlencode

from .pageview import STYLE, _h

PAGE = ("retellings", "Retellings", "Incidents told in several documents, and how many accounts are independent.")

CSS = """
main { max-width: 1280px; margin: 0 auto; padding: 24px 24px 60px; display: grid; gap: 18px;
  grid-template-columns: minmax(0, 1fr) } main > * { min-width: 0 }
@media (max-width: 640px) { main { padding: 16px 16px 48px } }
.stat { align-content: start }
.card h2 { margin: 0 0 10px; font-size: 15px; font-weight: 600 } .card h2 .k { font-weight: 400 }
.k { font-size: 12px; color: var(--ink-2) }
details.how { font-size: 13.5px; color: var(--ink-2) } details.how summary { cursor: pointer; color: var(--ink); font-weight: 600 }
details.how p { margin: 8px 0 0; max-width: 92ch; font-size: 13.5px }
.legend { display: flex; flex-wrap: wrap; gap: 4px 16px; font-size: 12.5px; color: var(--ink-2) }
.legend i { display: inline-block; width: 18px; height: 8px; border-radius: 4px; margin-right: 6px; vertical-align: 0 }
.empty p { margin: 4px 0 }
table.tbl td.n { text-align: right; font-variant-numeric: tabular-nums; white-space: nowrap; color: var(--ink-2) }
table.tbl th.n { text-align: right } table.tbl td a { text-decoration: none } table.tbl td a:hover { text-decoration: underline }
table.tbl .sub { display: block; font-size: 12px; color: var(--ink-2); margin-top: 2px }
table.tbl td.n.ind { color: var(--hue-2); font-weight: 600 }
@media (max-width: 760px) { table.tbl .sm-hide { display: none } table.tbl th, table.tbl td { padding: 9px 8px } }
.bar { display: block; height: 8px; border-radius: 4px; background: var(--hue-1); margin: 3px 0 } .bar.ind { background: var(--hue-2) }
.pair { display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 1fr); gap: 12px; margin-top: 8px }
@media (max-width: 760px) { .pair { grid-template-columns: minmax(0, 1fr) } }
.pair blockquote { margin: 0; padding: 8px 10px; border-left: 3px solid var(--rule); font-family: Georgia, serif; font-size: 14px;
  overflow-wrap: anywhere }
.edge { border-top: 1px solid var(--rule); padding: 12px 0; overflow-wrap: anywhere } .edge:first-of-type { border-top: 0 }
.edge > blockquote { margin: 8px 0 0; padding: 4px 10px; border-left: 3px solid var(--rule) }
.grps { display: grid; gap: 12px; grid-template-columns: repeat(auto-fill, minmax(min(100%, 340px), 1fr)) }
.grp { margin: 0; padding: 2px 0 2px 12px; border-left: 4px solid var(--rule); overflow-wrap: anywhere }
.grp ul { margin: 6px 0 0; padding-left: 18px } .grp li { margin: 2px 0 }
#dag svg { width: 100%; display: block } #dag text { font: 11px "Helvetica Neue", Arial, sans-serif; fill: var(--ink-2) }
#dag .n { stroke: var(--ink-2); stroke-width: 1 } #dag .e { fill: none; stroke-width: 1.4 }
#dag .e.shared { stroke: var(--hue-1) } #dag .e.cites { stroke: var(--hue-3); stroke-dasharray: 4 3 }
a:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px }
"""
GROUP_COLOURS = ["#3a6ea5", "#c0603a", "#4f8a4a", "#8a5aa8", "#b08d1a", "#3a8f8f", "#a5475e", "#6b6b6b"]


def _q(token: str, **kw) -> str:
    return urlencode({"t": token, **{k: v for k, v in kw.items() if v is not None}})


def _shell(env, title: str, body: str, token: str) -> str:
    from .web_nav import TOPBAR_CSS, topbar
    page = (f"<title>{_h(title)} · {_h(env.title)}</title><style>{STYLE}{CSS}</style>{TOPBAR_CSS}"
            f'{topbar(token, "Retellings", active="retellings", site=env.title)}<main>{body}</main>')
    return env.skeleton(page)


def _views(token: str) -> str:
    return ('<nav class="seg" aria-label="Claim views">'
            f'<a href="/claims?{_q(token)}">Claims</a><a href="/disputes?{_q(token)}">Disputes</a>'
            f'<a class="on" aria-current="page" href="/retellings?{_q(token)}">Retellings</a></nav>')


def _stat(label: str, val, hue: str = "", sub: str = "") -> str:
    return (f'<div class="stat{" " + hue if hue else ""}"><span class="lab">{_h(label)}</span><span class="val">{val}</span>'
            + (f'<span class="sub">{sub}</span>' if sub else "") + "</div>")


METHOD = ("<details class=\"how card\"><summary>How this works</summary><p>For every incident told in two or more "
          "documents, the page text around each report's quote is compared between documents. Two documents "
          "<b>share wording</b> when they have a run of at least 12 consecutive words in common (after removing "
          "case, accents, punctuation and common OCR noise), or 9–11 words when at least 4% of their 5-word "
          "sequences match (scanned copies of the same file break into shorter runs). On a hand-checked sample of "
          "20 such pairs from this library, all 20 were real copies or quotations of a common text; shorter runs "
          "were often stock phrases and are not counted. Shared wording means one copied, quoted or retold the "
          "other, <i>or both quote a common source</i>; the arrow only follows the dates. <b>Cites</b> means the "
          "later text names the earlier one (a reference such as “(Keyhoe, 1953)”, its title, or a citation link "
          "in the graph). Documents joined by either kind of link count as one account; the rest are "
          "<b>independent accounts</b> — meaning no shared wording or citation was found, not proven "
          "independence. Records are dated by their own date, books by publication year.</p></details>")


def index_html(env, token: str, rows: list[dict], total: dict) -> str:
    body = ['<div class="phead"><div><h1>Retellings</h1><p>Books and files often retell the same incident from one '
            'another, so five documents can be one account told five times. How many accounts are really one.</p></div>'
            f'{_views(token)}</div>']
    if not rows:
        body.append('<div class="card empty"><p><b>Not worked out yet.</b> Run <code>invisible-college '
                    'retellings</code> to compare the documents of every incident told in two or more of them; '
                    'the incidents with the most repeated accounts will be listed here.</p></div>' + METHOD)
        return _shell(env, "Retellings", "".join(body), token)
    body.append('<div class="statgrid">'
                + _stat("Incidents in 2+ documents", f'{total["incidents"]:,}', "", "compared for shared wording")
                + _stat("With retellings", f'{total["echo"]:,}', "g3", "some documents repeat or cite each other")
                + _stat("Documents telling them", f'{total["docs"]:,}', "g1", "in those incidents")
                + _stat("Independent accounts", f'{total["independent"]:,}', "g2", "what is left once retellings are joined")
                + "</div>")
    mx = max(r["n_documents"] for r in rows)
    trs = []
    for r in rows:
        w = lambda n: f'{max(3, round(100 * n / mx))}%'
        trs.append(
            f'<tr><td><a href="/retellings/{r["event_id"]}?{_q(token)}">{_h(r["date"] or "undated")} · '
            f'{_h((r["place"] or r["country"] or "")[:60])}</a><span class="sub">{_h((r["summary"] or "")[:140])}</span></td>'
            f'<td class="n">{r["n_documents"]}</td><td class="n ind">{r["n_independent"]}</td>'
            f'<td class="sm-hide" style="width:120px"><span class="bar" style="width:{w(r["n_documents"])}" '
            f'title="{r["n_documents"]} documents"></span>'
            f'<span class="bar ind" style="width:{w(r["n_independent"])}" title="{r["n_independent"]} independent"></span></td>'
            f'<td class="sm-hide">{f"""<span class="pill h1">{r["n_shared"]} shared</span>""" if r["n_shared"] else ""} '
            f'{f"""<span class="pill h3">{r["n_cites"]} cites</span>""" if r["n_cites"] else ""}</td>'
            f'<td class="n sm-hide">{r["earliest_year"] or "?"}</td></tr>')
    body.append('<div class="filters legend"><span><i style="background:var(--hue-1)"></i>documents telling it</span>'
                '<span><i style="background:var(--hue-2)"></i>independent accounts left</span>'
                '<span><span class="pill h1">shared</span> <span class="pill h3">cites</span> links found between '
                'its documents</span></div>'
                '<div class="tblwrap"><table class="tbl"><thead><tr><th>Incident, most repeated first</th>'
                '<th class="n">Docs</th><th class="n">Indep.</th><th class="sm-hide"></th><th class="sm-hide">Links</th>'
                f'<th class="n sm-hide">Earliest</th></tr></thead><tbody>{"".join(trs)}</tbody></table></div>' + METHOD)
    return _shell(env, "Retellings", "".join(body), token)


def _dag(token: str, data: dict) -> str:
    """Documents placed by year (x) in their account's row band; links drawn between them."""
    docs, groups, edges = data["docs"], data["independence"]["groups"], data["edges"]
    order = [d for g in groups for d in g["docs"] if d in docs]
    if not order:
        return ""
    years = [docs[d]["year"] for d in order if docs[d]["year"]]
    y0, y1 = (min(years), max(years)) if years else (0, 1)
    W, rowh, left, right = 900, 26, 40, 300
    H = 30 + rowh * len(order)
    x = lambda yr: left + ((yr - y0) / max(1, y1 - y0)) * (W - left - right) if yr else left
    colour = {d: GROUP_COLOURS[i % len(GROUP_COLOURS)] for i, g in enumerate(groups) for d in g["docs"]}
    pos = {d: (x(docs[d]["year"]), 20 + i * rowh) for i, d in enumerate(order)}
    out = [f'<svg viewBox="0 0 {W} {H}" role="img" aria-label="documents by year, linked where they share wording or '
           f'cite each other"><defs><marker id="ar" viewBox="0 0 10 10" refX="10" refY="5" markerWidth="6" '
           f'markerHeight="6" orient="auto"><path d="M0,0 L10,5 L0,10 z" fill="currentColor"/></marker></defs>']
    for e in edges:
        if e["from_doc"] in pos and e["to_doc"] in pos:
            (ax, ay), (bx, by) = pos[e["from_doc"]], pos[e["to_doc"]]
            cls = "cites" if e["kind"] == "cites" else "shared"
            mid = max(ax, bx) + 30 + abs(ay - by) * .4
            out.append(f'<path class="e {cls}" d="M{ax:.0f},{ay} C{mid:.0f},{ay} {mid:.0f},{by} {bx:.0f},{by}"'
                       + (' marker-end="url(#ar)"' if e["directed"] else "")
                       + f'><title>{_h(e["kind"])}: {_h(e["how"])}</title></path>')
    for d in order:
        px, py = pos[d]
        doc = docs[d]
        out.append(f'<a href="/doc/{d}?{_q(token, p=doc.get("page"))}"><circle class="n" cx="{px:.0f}" cy="{py}" r="6" '
                   f'fill="{colour.get(d, "#888")}"><title>{_h(doc["title"])}</title></circle>'
                   f'<text x="{W - right + 12}" y="{py + 4}">{doc["year"] or "?"} · {_h(doc["title"][:44])}</text></a>')
    for yr in sorted({y0, y1}):
        out.append(f'<text x="{x(yr):.0f}" y="{H - 2}" text-anchor="middle">{yr}</text>')
    out.append("</svg>")
    return "".join(out)


def incident_html(env, token: str, data: dict) -> str:
    ev, ind, docs, edges = data["event"], data["independence"], data["docs"], data["edges"]
    title = f'{ev.get("date") or "undated"} · {ev.get("place") or ev.get("country") or ""}'
    n_shared = sum(1 for e in edges if e["kind"] != "cites")
    body = [f'<div class="phead"><div><h1>{_h(title)}</h1><p>Incident {ev["id"]} · how many of its documents '
            f'retell one another</p></div><span class="filters">'
            f'<a class="btn ghost" href="/atlas?{_q(token, e=ev["id"])}">Reports on the atlas</a>'
            f'<a class="btn ghost" href="/dossier?{_q(token, q="e:" + str(ev["id"]))}">Dossier</a>'
            f'<a class="btn ghost" href="/retellings?{_q(token)}">All incidents</a></span></div>',
            '<div class="statgrid">' + _stat("Documents", ind["n_documents"], "g1", "tell this incident")
            + _stat("Independent accounts", ind["n_independent"], "g2", "once retellings are joined")
            + _stat("Shared wording", n_shared, "", "pairs of documents") + _stat("Citations", len(edges) - n_shared, "g3",
                                                                               "later text names the earlier")
            + "</div>"]
    if ev.get("summary"):
        body.append(f'<p style="margin:0;max-width:92ch">{_h(ev["summary"][:400])}</p>')
    grp_html = []
    for i, g in enumerate(ind["groups"], 1):
        col = GROUP_COLOURS[(i - 1) % len(GROUP_COLOURS)]
        items = "".join(
            f'<li><a href="/doc/{d}?{_q(token, p=docs[d].get("page"))}">{_h(docs[d]["title"])}</a> '
            f'<span class="k">{docs[d]["year"] or "undated"} ({_h(docs[d]["dated_by"])}) · '
            f'{_h(docs[d].get("collection") or "")}</span></li>' for d in g["docs"] if d in docs)
        grp_html.append(f'<div class="grp" style="border-left-color:{col}"><span class="pill" style="color:{col}">Account {i}</span>'
                        + (f' <span class="k">earliest {g["earliest_year"]}</span>' if g["earliest_year"] else "")
                        + f"<ul>{items}</ul></div>")
    body.append('<div class="card"><h2>Independent accounts</h2><div class="grps">' + "".join(grp_html) + "</div>"
                + '<p class="k">Documents in one account share wording or cite each other. Separate accounts mean no '
                  'such link was found, not proven independence.</p></div>')
    body.append(f'<div class="card" id="dag"><h2>Who repeats whom</h2>{_dag(token, data)}<p class="k">Dots are '
                'documents by year, coloured by account; amber lines are shared wording, blue dashed lines are '
                'citations; arrows follow the dates.</p></div>')
    if edges:
        rows = []
        for e in edges:
            a, b = docs.get(e["from_doc"], {}), docs.get(e["to_doc"], {})
            head = (f'<span class="pill {"h3" if e["kind"] == "cites" else "h1"}">{_h(e["kind"])}</span> '
                    f'<b>{_h(a.get("title", "?")[:70])}</b> ({a.get("year") or "?"}) '
                    f'{"→" if e["directed"] else "↔"} <b>{_h(b.get("title", "?")[:70])}</b> ({b.get("year") or "?"}) '
                    f'<span class="k">{_h(e["how"])}</span>')
            if e["kind"] == "cites":
                rows.append(f'<div class="edge">{head}<blockquote class="k">{_h(e["passage_to"] or "")}</blockquote></div>')
            else:
                rows.append(
                    f'<div class="edge">{head}<div class="pair">'
                    f'<blockquote>{_h(e["passage_from"] or "")}<div class="k"><a href="/doc/{e["from_doc"]}?'
                    f'{_q(token, p=e["from_page"])}">open the page</a></div></blockquote>'
                    f'<blockquote>{_h(e["passage_to"] or "")}<div class="k"><a href="/doc/{e["to_doc"]}?'
                    f'{_q(token, p=e["to_page"])}">open the page</a></div></blockquote></div></div>')
        body.append(f'<div class="card"><h2>The links, with the shared passages <span class="k">{len(edges)}</span></h2>'
                    + "".join(rows) + "</div>")
    else:
        body.append('<p class="k">No shared wording or citations found between these documents.</p>')
    body.append(METHOD)
    return _shell(env, title, "".join(body), token)


def routes(env) -> list:
    from starlette.responses import HTMLResponse, PlainTextResponse
    from starlette.routing import Route
    from . import retelling as rt

    async def index(request):
        if not env.authorized(request):
            return env.denied()
        repo = await env.repo()
        rows = await rt.top(repo, 150)
        total = {"incidents": 0, "echo": 0, "docs": 0, "independent": 0}
        async with repo.db.acquire() as c:
            if await c.fetchval("SELECT to_regclass('incident_independence') IS NOT NULL"):
                r = await c.fetchrow(
                    "SELECT count(*) n, count(*) FILTER (WHERE n_independent < n_documents) e, "
                    "coalesce(sum(n_documents) FILTER (WHERE n_independent < n_documents), 0) d, "
                    "coalesce(sum(n_independent) FILTER (WHERE n_independent < n_documents), 0) i "
                    "FROM incident_independence")
                total = {"incidents": r["n"], "echo": r["e"], "docs": r["d"], "independent": r["i"]}
        return HTMLResponse(index_html(env, request.query_params["t"], rows, total), headers=env.headers)

    async def one(request):
        if not env.authorized(request):
            return env.denied()
        try:
            eid = int(request.path_params["eid"])
        except (TypeError, ValueError):
            return PlainTextResponse("bad incident", 400)
        data = await rt.incident(await env.repo(), eid)
        if data is None:
            return PlainTextResponse(f"incident {eid} isn't told in two or more documents, or retellings haven't "
                                     "been built", 404)
        return HTMLResponse(incident_html(env, request.query_params["t"], data), headers=env.headers)

    return [Route("/retellings", index), Route("/retellings/{eid:int}", one)]
