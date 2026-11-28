"""Claim lineage pages: /claims (search and lists) and /claims/<thread> or /claims/e/<entity> (one claim's sources
in time, who asserted or disputed it, citation links between the sources, the earliest one, cycles)."""
from __future__ import annotations

import json
from urllib.parse import urlencode

from .pageview import STYLE, _h

PAGE = ("claims", "Claims", "Where a claim comes from: who asserts or disputes it, and who cites whom.")

CSS = """
main { max-width: 1180px; margin: 0 auto; padding: 22px 16px 60px; display: grid; gap: 16px;
  grid-template-columns: minmax(0, 1fr) } main > * { min-width: 0 }
h1 { margin: 0; font-size: 22px } h1 small { font-size: 13px; color: var(--ink-2); font-weight: 400 }
h2 { margin: 0 0 8px; font-size: 13px; text-transform: uppercase; letter-spacing: .05em; color: var(--hue, var(--ink-2)) }
.lead { margin: 0; color: var(--ink-2); max-width: 82ch } .how { font-size: 13px; color: var(--ink-2); max-width: 90ch }
.how summary { cursor: pointer; color: var(--accent) } .how p { margin: 6px 0 0 }
.panel { background: var(--surface); border: 1px solid var(--rule); border-top: 3px solid var(--hue, var(--rule));
  border-radius: 6px; padding: 12px 14px }
.g-att { --hue: var(--hue-2) } .g-dis { --hue: var(--bad) } .g-src { --hue: var(--hue-3) } .g-cite { --hue: var(--hue-4) }
@media (max-width: 640px) { th, td { padding: 5px 4px } th { font-size: 10.5px; letter-spacing: 0 } }
.tw { overflow-x: auto } td.n.hot { color: var(--bad); font-weight: 600 }
form.s { display: flex; gap: 8px; flex-wrap: wrap } form.s input[type=search] { flex: 1; min-width: 200px }
table { border-collapse: collapse; width: 100% }
th, td { text-align: left; padding: 5px 8px; border-bottom: 1px solid var(--rule); vertical-align: top }
th { font-size: 12px; text-transform: uppercase; letter-spacing: .04em; color: var(--ink-2); font-weight: 600 }
td.n { text-align: right; font-variant-numeric: tabular-nums; color: var(--ink-2); white-space: nowrap }
.k { font-size: 12px; color: var(--ink-3) } .cols { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(100%, 420px), 1fr)); gap: 14px }
.tl { list-style: none; margin: 0; padding: 0; display: grid; gap: 10px }
.tl li { border-left: 3px solid var(--rule); padding: 4px 0 4px 12px }
.tl li.first { border-left-color: var(--accent) } .tl .yr { font-weight: 700; font-variant-numeric: tabular-nums }
.tl q { font-family: Georgia, "Times New Roman", serif } .st { font-size: 11px; border: 1px solid var(--rule);
  border-radius: 9px; padding: 0 6px; margin-right: 4px } .st.asserts { color: var(--ok); border-color: var(--ok) }
.st.disputes { color: var(--bad); border-color: var(--bad) } .warn { --hue: var(--warn); border-left: 3px solid var(--warn) }
#dag svg { width: 100%; display: block } #dag text { font: 11px "Helvetica Neue", Arial, sans-serif; fill: var(--ink-2) }
#dag .n { fill: var(--surface); stroke: var(--ink-2) } #dag .n.first { stroke: var(--accent); stroke-width: 2 }
#dag .e { stroke: var(--ink-3); fill: none } #dag .e.cyc { stroke: var(--bad) }
a:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px }
"""


def _q(token: str, **kw) -> str:
    return urlencode({"t": token, **{k: v for k, v in kw.items() if v is not None}})


def _shell(env, title: str, body: str, token: str) -> str:
    from .web_nav import TOPBAR_CSS, topbar
    extra = (f'<a href="/disputes?t={_h(token)}" style="font-size:13px;opacity:.85;padding:3px 4px;white-space:nowrap">Disputes</a>')
    page = (f"<title>{_h(title)} · {_h(env.title)}</title><style>{STYLE}{CSS}</style>{TOPBAR_CSS}"
            f'{topbar(token, "Claims", active="claims", extra=extra, site=env.title)}<main>{body}</main>')
    return env.skeleton(page)


def _rows(token: str, threads: list[dict]) -> str:
    if not threads:
        return '<p class="k">No claim threads yet. Run <code>invisible-college claims --threads</code>.</p>'
    return ('<div class="tw"><table><thead><tr><th>Claim</th><th title="documents that assert, dispute or mention it">'
            'sources</th><th title="sources that dispute it">disputes</th><th>earliest</th></tr></thead><tbody>'
            + "".join(f'<tr><td><a href="/claims/{t["id"]}?{_q(token)}">{_h(t["title"])}</a> '
                      f'<span class="k">{t["n_claims"]} wordings</span></td><td class="n">{t["n_sources"]}</td>'
                      f'<td class="n{" hot" if t["n_disputes"] else ""}">{t["n_disputes"]}</td>'
                      f'<td class="n">{t["earliest_year"] or "?"}</td></tr>'
                      for t in threads) + "</tbody></table></div>")


def index_html(env, token: str, q: str, found: list[dict], single: list[dict], top: list[dict],
               disputed: list[dict]) -> str:
    body = ['<h1>Claims <small>where a claim comes from, and who repeats it</small></h1>',
            '<p class="lead">Pick a claim to see every source that asserts, disputes or mentions it, oldest first, '
            'and which sources cite which.</p>'
            '<details class="how"><summary>How claims are grouped, linked and dated</summary><p>Reworded versions of '
            'the same claim are grouped into threads (checked by the model). A source counts as citing another only '
            'where the evidence shows it (a citation link, a reference such as "Keyhoe, 1953" on the page, or the '
            'title named); similar wording alone is never taken as copying. Dates are approximate: publication '
            'years, and for official records the record\'s own date where its first pages give one.</p></details>',
            f'<form class="s" method="get" action="/claims"><input type="hidden" name="t" value="{_h(token)}">'
            f'<input type="search" name="q" value="{_h(q)}" placeholder="words of a claim, e.g. swamp gas" '
            f'aria-label="Search claims"><button>Search</button></form>']
    if q:
        body.append(f'<div class="panel g-src"><h2>Threads matching “{_h(q)}”</h2>{_rows(token, found)}</div>')
        body.append('<div class="panel g-src"><h2>Single claims matching</h2><ul>' + "".join(
            f'<li><a href="' + (f'/claims/{c["thread_id"]}' if c["thread_id"] else f'/claims/e/{c["id"]}')
            + f'?{_q(token)}">{_h(c["name"])}</a> <span class="k">{c["n"]} links</span></li>' for c in single)
            + ("" if single else '<li class="k">none</li>') + "</ul></div>")
    else:
        body.append(f'<div class="cols"><div class="panel g-att"><h2>Most attested</h2>{_rows(token, top)}</div>'
                    f'<div class="panel g-dis"><h2>Most disputed</h2>{_rows(token, disputed)}</div></div>')
    return _shell(env, "Claims", "".join(body), token)


def lineage_html(env, token: str, lin: dict) -> str:
    js = lambda v: json.dumps(v, ensure_ascii=False, default=str).replace("</", "<\\/")
    titles = {s["doc"]: s["title"] for s in lin["sources"]}
    cyc_docs = {d for c in lin["cycles"] for d in c}
    head = (f'<h1>{_h(lin["title"])} <small>{"thread " + str(lin["thread_id"]) + " · " if lin["thread_id"] else ""}'
            f'{len(lin["claims"])} wording(s) · {len(lin["sources"])} source(s)</small></h1>')
    summary = [f'<span class="st asserts">asserted {lin["counts"]["asserts"]}</span>'
               f'<span class="st disputes">disputed {lin["counts"]["disputes"]}</span>'
               f'<span class="st">mentioned {lin["counts"]["mentions"]}</span>']
    if lin["earliest_year"]:
        summary.append(f'earliest: <b>{lin["earliest_year"]}</b> (' + "; ".join(
            f'<a href="/doc/{d}?{_q(token)}">{_h(titles[d])}</a>' for d in lin["earliest"][:3]) + ")")
    if lin["independent"] is not None:
        summary.append(f'independent attestations: <b>{lin["independent"]}</b> of {len(lin["sources"])} '
                       '<span class="k">(sources that cite no other source of this claim, as far as the evidence '
                       'shows)</span>')
    parts = [head, '<div class="panel">' + " · ".join(summary) + "</div>"]
    if lin["cycles"] or lin["anachronisms"]:
        items = [("Circular: " + " → ".join(_h(titles.get(d, str(d))) for d in c + c[:1])) for c in lin["cycles"]]
        items += [f'{_h(titles.get(e["from"]))} cites {_h(titles.get(e["to"]))}, which is dated later '
                  '(probably an edition or release date)' for e in lin["anachronisms"]]
        parts.append('<div class="panel warn"><h2>Check the sourcing</h2><ul>' + "".join(f"<li>{i}</li>" for i in items)
                     + "</ul></div>")
    if lin["claims"]:
        parts.append('<div class="panel g-att"><h2>Wordings in this thread</h2><ul>' + "".join(
            f'<li><a href="/graph/entity/{c["id"]}?{_q(token)}">{_h(c["name"])}</a></li>' for c in lin["claims"])
            + "</ul></div>")
    if lin["edges"]:
        parts.append('<div class="panel g-cite"><h2>Who cites whom</h2><div class="k">Arrows point from the citing source '
                     'to the cited one; sources placed by year. Red: part of a cycle.</div><div id="dag"></div>'
                     '<details><summary>As a list</summary><ul>' + "".join(
                         f'<li>{_h(titles.get(e["from"]))} → {_h(titles.get(e["to"]))} · {_h(e["how"])} '
                         f'({_h(e["confidence"])}){": “" + _h(e["detail"][:140]) + "”" if e["detail"] else ""}</li>'
                         for e in lin["edges"]) + "</ul></details></div>")
    tl = []
    for s in lin["sources"]:
        first = s["doc"] in lin["earliest"]
        actors = " ".join(f'<span class="st {_h(a["stance"])}">{_h(a["stance"])}</span>'
                          f'<a href="/graph/entity/{a["id"]}?{_q(token)}">{_h(a["name"])}</a>' for a in s["actors"][:6])
        quotes = "".join(
            f'<div><q>{_h((i["quote"] or "")[:260])}</q> <a class="k" href="/doc/{s["doc"]}?'
            f'{_q(token, p=i["page"], q=(i["quote"] or "")[:80] or None)}">page {(i["page"] or 0) + 1}</a></div>'
            for i in s["items"][:3] if i["quote"])
        cites = (f'<div class="k">cites: ' + "; ".join(_h(titles.get(d, str(d))) for d in s.get("cites", [])) + "</div>"
                 if s.get("cites") else "")
        tl.append(f'<li class="{"first" if first else ""}{" cyc" if s["doc"] in cyc_docs else ""}">'
                  f'<span class="yr">{s["year"] or "????"}</span> · <a href="/doc/{s["doc"]}?{_q(token)}">'
                  f'{_h(s["title"])}</a> <span class="k">{_h(s["author"] or "")} · {_h(s["collection"] or "")} · '
                  f'date: {_h(s["date_basis"] or "unknown")}</span><div>{actors}</div>{quotes}{cites}</li>')
    parts.append('<div class="panel g-src"><h2>Sources, oldest first</h2><ol class="tl">' + "".join(tl) + "</ol></div>")
    nodes = [{"id": s["doc"], "title": s["title"], "year": s["year"], "first": s["doc"] in lin["earliest"],
              "cyc": s["doc"] in cyc_docs} for s in lin["sources"] if s["doc"] in
             {e["from"] for e in lin["edges"]} | {e["to"] for e in lin["edges"]}]
    script = ""
    if lin["edges"]:
        script = (DAG.replace("__NODES__", js(nodes)).replace("__EDGES__", js(lin["edges"]))
                  .replace("__TOKEN__", js(token)))
    return _shell(env, lin["title"][:80], "".join(parts) + script, token)


DAG = """<script src="https://cdnjs.cloudflare.com/ajax/libs/d3/7.8.5/d3.min.js"></script>
<script>
(() => {
const N = __NODES__, E = __EDGES__, T = __TOKEN__;
const W = 900, rowH = 34, H = Math.max(120, N.length * rowH + 40), M = {l: 60, r: 240, t: 20, b: 24};
const years = N.map(n => n.year).filter(Boolean);
const x = d3.scaleLinear().domain(years.length ? [d3.min(years) - 1, d3.max(years) + 1] : [0, 1]).range([M.l, W - M.r]);
const order = N.slice().sort((a, b) => (a.year || 9999) - (b.year || 9999));
const pos = new Map(order.map((n, i) => [n.id, {x: n.year ? x(n.year) : W - M.r, y: M.t + i * rowH + 10}]));
const svg = d3.select("#dag").append("svg").attr("viewBox", `0 0 ${W} ${H}`).attr("role", "img")
  .attr("aria-label", "citation links between the sources of this claim");
svg.append("defs").append("marker").attr("id", "arr").attr("viewBox", "0 0 10 10").attr("refX", 10).attr("refY", 5)
  .attr("markerWidth", 7).attr("markerHeight", 7).attr("orient", "auto-start-reverse")
  .append("path").attr("d", "M0,0L10,5L0,10z").attr("fill", "currentColor");
svg.append("g").attr("transform", `translate(0,${H - M.b})`).call(d3.axisBottom(x).ticks(8).tickFormat(d3.format("d")));
const cyc = new Set(N.filter(n => n.cyc).map(n => n.id));
svg.append("g").selectAll("path").data(E).join("path")
  .attr("class", e => "e" + (cyc.has(e.from) && cyc.has(e.to) ? " cyc" : ""))
  .attr("d", e => { const a = pos.get(e.from), b = pos.get(e.to); if (!a || !b) return "";
    const mx = (a.x + b.x) / 2 - 30; return `M${a.x},${a.y} C${mx},${a.y} ${mx},${b.y} ${b.x + 6},${b.y}`; })
  .attr("marker-end", "url(#arr)").append("title").text(e => `${e.how} (${e.confidence})`);
const g = svg.append("g").selectAll("g").data(N).join("a")
  .attr("href", n => `/doc/${n.id}?t=${encodeURIComponent(T)}`)
  .attr("aria-label", n => `${n.year || "undated"}: ${n.title}`);
g.append("circle").attr("class", n => "n" + (n.first ? " first" : "")).attr("r", 6)
  .attr("cx", n => pos.get(n.id).x).attr("cy", n => pos.get(n.id).y);
g.append("text").attr("x", n => pos.get(n.id).x + 10).attr("y", n => pos.get(n.id).y + 4)
  .text(n => `${n.year || "?"} · ${n.title.length > 46 ? n.title.slice(0, 44) + "…" : n.title}`);
})();
</script>"""


def routes(env) -> list:
    from starlette.responses import HTMLResponse, PlainTextResponse
    from starlette.routing import Route
    from . import claims as cl

    async def index(request):
        if not env.authorized(request):
            return env.denied()
        q = request.query_params.get("q", "").strip()[:200]
        repo = await env.repo()
        found = await cl.list_threads(repo, q=q, limit=60) if q else []
        single = await cl.search_claims(repo, q, limit=40) if q else []
        top = [] if q else await cl.list_threads(repo, order="sources", limit=25)
        disputed = [] if q else [t for t in await cl.list_threads(repo, order="disputed", limit=25) if t["n_disputes"]]
        return HTMLResponse(index_html(env, request.query_params["t"], q, found, single, top, disputed),
                            headers=env.headers)

    async def show(request, ref):
        if not env.authorized(request):
            return env.denied()
        try:
            lin = await cl.lineage(await env.repo(), ref)
        except ValueError:
            return PlainTextResponse("no such claim", 404)
        return HTMLResponse(lineage_html(env, request.query_params["t"], lin), headers=env.headers)

    async def thread(request):
        return await show(request, int(request.path_params["tid"]))

    async def entity(request):
        if not env.authorized(request):
            return env.denied()
        eid = int(request.path_params["eid"])
        repo = await env.repo()
        async with repo.db.acquire() as c:
            if not await c.fetchval("SELECT 1 FROM entities WHERE id=$1 AND type='claim'", eid):
                return PlainTextResponse("no such claim", 404)
        return await show(request, eid)

    return [Route("/claims", index), Route("/claims/{tid:int}", thread), Route("/claims/e/{eid:int}", entity)]
