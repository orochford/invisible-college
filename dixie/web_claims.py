"""Claim lineage pages: /claims (search and lists) and /claims/<thread> or /claims/e/<entity> (one claim's sources
in time, who asserted or disputed it, citation links between the sources, the earliest one, cycles)."""
from __future__ import annotations

import json
from urllib.parse import urlencode

from .pageview import STYLE, _h

PAGE = ("claims", "Claims", "Where a claim comes from: who asserts or disputes it, and who cites whom.")

CSS = """
main { max-width: 1280px; margin: 0 auto; padding: 24px 24px 60px; display: grid; gap: 18px;
  grid-template-columns: minmax(0, 1fr) } main > * { min-width: 0 }
@media (max-width: 640px) { main { padding: 16px 16px 48px } }
.card h2 { margin: 0 0 10px; font-size: 15px; font-weight: 600 } .card h2 .k { font-weight: 400 }
.k { font-size: 12px; color: var(--ink-2) } .stat .sub a { color: inherit }
details.how { font-size: 13.5px; color: var(--ink-2) } details.how summary { cursor: pointer; color: var(--ink); font-weight: 600 }
details.how p { margin: 8px 0 0; max-width: 92ch }
.filters input[type=search] { flex: 1 1 240px; min-width: 0 } .filters .btn { margin-left: auto }
table.tbl td.n { text-align: right; font-variant-numeric: tabular-nums; white-space: nowrap; color: var(--ink-2) }
table.tbl th.n { text-align: right } table.tbl td a { text-decoration: none } table.tbl td a:hover { text-decoration: underline }
table.tbl .sub { display: block; font-size: 12px; color: var(--ink-2); margin-top: 2px }
@media (max-width: 640px) { table.tbl .sm-hide { display: none } table.tbl th, table.tbl td { padding: 9px 8px } }
.bul { margin: 0; padding-left: 18px } .bul li { margin: 3px 0 }
.tl { list-style: none; margin: 0; padding: 0; display: grid; gap: 12px }
.tl li { border-left: 3px solid var(--rule); padding: 2px 0 2px 12px; overflow-wrap: anywhere }
.tl li.first { border-left-color: var(--accent) } .tl .yr { font-weight: 700; font-variant-numeric: tabular-nums }
.tl q { font-family: Georgia, "Times New Roman", serif } .tl .who { display: flex; flex-wrap: wrap; gap: 4px 8px; margin: 4px 0 }
.card.chk { border-left: 3px solid var(--warn) }
#dag svg { width: 100%; display: block } #dag text { font: 11px "Helvetica Neue", Arial, sans-serif; fill: var(--ink-2) }
#dag .n { fill: var(--surface); stroke: var(--ink-2) } #dag .n.first { stroke: var(--accent); stroke-width: 2 }
#dag .e { stroke: var(--ink-3); fill: none } #dag .e.cyc { stroke: var(--bad) }
a:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px }
"""

STANCE_PILL = {"asserts": "ok", "disputes": "bad", "mentions": "muted"}


def _q(token: str, **kw) -> str:
    return urlencode({"t": token, **{k: v for k, v in kw.items() if v is not None}})


def _shell(env, title: str, body: str, token: str) -> str:
    from .web_nav import TOPBAR_CSS, topbar
    page = (f"<title>{_h(title)} · {_h(env.title)}</title><style>{STYLE}{CSS}</style>{TOPBAR_CSS}"
            f'{topbar(token, "Claims", active="claims", site=env.title)}<main>{body}</main>')
    return env.skeleton(page)


def _views(token: str) -> str:
    """The view switch at the right of the page header: claims and the two pages built on them."""
    return ('<nav class="seg" aria-label="Claim views">'
            f'<a class="on" aria-current="page" href="/claims?{_q(token)}">Claims</a>'
            f'<a href="/disputes?{_q(token)}">Disputes</a><a href="/retellings?{_q(token)}">Retellings</a></nav>')


def _stat(label: str, val, hue: str = "", sub: str = "", href: str = "") -> str:
    """A stat card; hue is g1..g4 or a status colour (ok, bad, warn)."""
    tag, attr = ("a", f' href="{href}"') if href else ("div", "")
    if hue in ("ok", "bad", "warn"):
        hue, attr = "", attr + f' style="--hue:var(--{hue})"'
    return (f'<{tag} class="stat{" " + hue if hue else ""}"{attr}><span class="lab">{_h(label)}</span><span class="val">{val}</span>'
            + (f'<span class="sub">{sub}</span>' if sub else "") + f"</{tag}>")


def _rows(token: str, threads: list[dict]) -> str:
    if not threads:
        return '<div class="card"><p class="k" style="margin:0">No claim threads yet. Run <code>invisible-college claims --threads</code>.</p></div>'
    return ('<div class="tblwrap"><table class="tbl"><thead><tr><th>Claim</th>'
            '<th class="n" title="documents that assert, dispute or mention it">Sources</th>'
            '<th title="sources that dispute it">Disputes</th><th class="n sm-hide">Earliest</th></tr></thead><tbody>'
            + "".join(f'<tr><td><a href="/claims/{t["id"]}?{_q(token)}">{_h(t["title"])}</a>'
                      f'<span class="sub">{t["n_claims"]} wordings · earliest {t["earliest_year"] or "?"}</span></td>'
                      f'<td class="n">{t["n_sources"]}</td>'
                      f'<td>{f"""<span class="pill bad dot">{t["n_disputes"]}</span>""" if t["n_disputes"] else """<span class="pill muted">0</span>"""}</td>'
                      f'<td class="n sm-hide">{t["earliest_year"] or "?"}</td></tr>'
                      for t in threads) + "</tbody></table></div>")


HOW = ('<details class="how card"><summary>How this works</summary><p>Pick a claim to see every source that asserts, '
       'disputes or mentions it, oldest first, and which sources cite which. Reworded versions of '
       'the same claim are grouped into threads (checked by the model). A source counts as citing another only '
       'where the evidence shows it (a citation link, a reference such as "Keyhoe, 1953" on the page, or the '
       'title named); similar wording alone is never taken as copying. Dates are approximate: publication '
       'years, and for official records the record\'s own date where its first pages give one.</p></details>')


def index_html(env, token: str, q: str, found: list[dict], single: list[dict], top: list[dict],
               disputed: list[dict], stats: dict | None = None, view: str = "attested") -> str:
    st = stats or {}
    head = ('<div class="phead"><div><h1>Claims</h1><p>Where a claim comes from: who asserts or disputes it, and who '
            f'cites whom.</p></div>{_views(token)}</div>')
    cards = ""
    if st:
        cards = ('<div class="statgrid">'
                 + _stat("Claim threads", f'{st.get("threads") or 0:,}', "g3", "reworded claims grouped")
                 + _stat("Claims", f'{st.get("claims") or 0:,}', "", "single wordings in the graph")
                 + _stat("Disputed threads", f'{st.get("disputed") or 0:,}', "bad", "some source contradicts them",
                         f"/disputes?{_q(token)}")
                 + _stat("Earliest attestation", st.get("earliest") or "?", "g1", "oldest dated source")
                 + "</div>")
    seg = ""
    if not q:
        seg = ('<span class="seg" role="group" aria-label="Order">'
               + "".join(f'<a href="/claims?{_q(token, view=None if v == "attested" else v)}"'
                         f'{" class=on aria-current=true" if view == v else ""}>{lab}</a>'
                         for v, lab in (("attested", "Most attested"), ("disputed", "Most disputed"))) + "</span>")
    form = (f'<form class="filters" method="get" action="/claims"><input type="hidden" name="t" value="{_h(token)}">'
            f'<input type="search" name="q" value="{_h(q)}" placeholder="Search claims, e.g. swamp gas" '
            f'aria-label="Search claims">{seg}<button class="btn">Search</button></form>')
    body = [head, cards, form]
    if q:
        body.append(f'<div><h2 class="k" style="margin:0 0 8px;font-size:13px">Threads matching “{_h(q)}”</h2>'
                    f'{_rows(token, found)}</div>')
        body.append('<div class="tblwrap"><table class="tbl"><thead><tr><th>Single claims matching</th>'
                    '<th class="n">Links</th></tr></thead><tbody>' + "".join(
                        f'<tr><td><a href="' + (f'/claims/{c["thread_id"]}' if c["thread_id"] else f'/claims/e/{c["id"]}')
                        + f'?{_q(token)}">{_h(c["name"])}</a></td><td class="n">{c["n"]}</td></tr>' for c in single)
                    + ("" if single else '<tr><td class="k" colspan="2">none</td></tr>') + "</tbody></table></div>")
    else:
        body.append(_rows(token, disputed if view == "disputed" else top))
    body.append(HOW)
    return _shell(env, "Claims", "".join(body), token)


def lineage_html(env, token: str, lin: dict) -> str:
    js = lambda v: json.dumps(v, ensure_ascii=False, default=str).replace("</", "<\\/")
    titles = {s["doc"]: s["title"] for s in lin["sources"]}
    cyc_docs = {d for c in lin["cycles"] for d in c}
    head = (f'<div class="phead"><div><h1>{_h(lin["title"])}</h1><p>'
            f'{"Claim thread " + str(lin["thread_id"]) + " · " if lin["thread_id"] else "Claim · "}'
            f'{len(lin["claims"])} wording(s) · {len(lin["sources"])} source(s)</p></div>'
            f'<a class="btn ghost" href="/claims?{_q(token)}">All claims</a></div>')
    earliest = ""
    if lin["earliest_year"]:
        earliest = "; ".join(f'<a href="/doc/{d}?{_q(token)}">{_h(titles[d][:60])}</a>' for d in lin["earliest"][:2])
    cards = ('<div class="statgrid">'
             + _stat("Asserted", lin["counts"]["asserts"], "ok", "sources that assert it")
             + _stat("Disputed", lin["counts"]["disputes"], "bad", "sources that contradict it")
             + _stat("Mentioned", lin["counts"]["mentions"], "", "without taking a side")
             + _stat("Earliest", lin["earliest_year"] or "?", "g1", earliest or "no dated source")
             + (_stat("Independent attestations", f'{lin["independent"]} <small class="k">of {len(lin["sources"])}</small>',
                      "g3", "cite no other source of this claim, as far as the evidence shows")
                if lin["independent"] is not None else "")
             + "</div>")
    parts = [head, cards]
    if lin["cycles"] or lin["anachronisms"]:
        items = [("Circular: " + " → ".join(_h(titles.get(d, str(d))) for d in c + c[:1])) for c in lin["cycles"]]
        items += [f'{_h(titles.get(e["from"]))} cites {_h(titles.get(e["to"]))}, which is dated later '
                  '(probably an edition or release date)' for e in lin["anachronisms"]]
        parts.append('<div class="card chk"><h2><span class="pill warn dot">Check the sourcing</span></h2><ul class="bul">'
                     + "".join(f"<li>{i}</li>" for i in items) + "</ul></div>")
    if lin["claims"]:
        parts.append(f'<div class="card"><h2>Wordings in this thread <span class="k">{len(lin["claims"])}</span></h2>'
                     '<ul class="bul">' + "".join(
                         f'<li><a href="/graph/entity/{c["id"]}?{_q(token)}">{_h(c["name"])}</a></li>' for c in lin["claims"])
                     + "</ul></div>")
    if lin["edges"]:
        parts.append('<div class="card"><h2>Who cites whom</h2><div class="k">Arrows point from the citing source '
                     'to the cited one; sources placed by year. Red: part of a cycle.</div><div id="dag"></div>'
                     '<details><summary class="k" style="cursor:pointer">As a list</summary><ul class="bul">' + "".join(
                         f'<li>{_h(titles.get(e["from"]))} → {_h(titles.get(e["to"]))} · {_h(e["how"])} '
                         f'({_h(e["confidence"])}){": “" + _h(e["detail"][:140]) + "”" if e["detail"] else ""}</li>'
                         for e in lin["edges"]) + "</ul></details></div>")
    tl = []
    for s in lin["sources"]:
        first = s["doc"] in lin["earliest"]
        actors = " ".join(f'<span><span class="pill {STANCE_PILL.get(a["stance"], "muted")}">{_h(a["stance"])}</span> '
                          f'<a href="/graph/entity/{a["id"]}?{_q(token)}">{_h(a["name"])}</a></span>' for a in s["actors"][:6])
        quotes = "".join(
            f'<div><q>{_h((i["quote"] or "")[:260])}</q> <a class="k" href="/doc/{s["doc"]}?'
            f'{_q(token, p=i["page"], q=(i["quote"] or "")[:80] or None)}">page {(i["page"] or 0) + 1}</a></div>'
            for i in s["items"][:3] if i["quote"])
        cites = (f'<div class="k">cites: ' + "; ".join(_h(titles.get(d, str(d))) for d in s.get("cites", [])) + "</div>"
                 if s.get("cites") else "")
        tl.append(f'<li class="{"first" if first else ""}{" cyc" if s["doc"] in cyc_docs else ""}">'
                  f'<span class="yr">{s["year"] or "????"}</span> · <a href="/doc/{s["doc"]}?{_q(token)}">'
                  f'{_h(s["title"])}</a>{" <span class=\"pill info\">earliest</span>" if first else ""} '
                  f'<span class="k">{_h(s["author"] or "")} · {_h(s["collection"] or "")} · '
                  f'date: {_h(s["date_basis"] or "unknown")}</span>'
                  f'{f"<div class=who>{actors}</div>" if actors else ""}{quotes}{cites}</li>')
    parts.append(f'<div class="card"><h2>Sources, oldest first <span class="k">{len(lin["sources"])}</span></h2>'
                 '<ol class="tl">' + "".join(tl) + "</ol></div>")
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
        view = "disputed" if request.query_params.get("view") == "disputed" else "attested"
        async with repo.db.acquire() as c:
            row = await c.fetchrow("SELECT count(*) AS threads, count(*) FILTER (WHERE n_disputes > 0) AS disputed, "
                                   "min(earliest_year) AS earliest FROM claim_threads")
            n_claims = await c.fetchval("SELECT count(*) FROM entities WHERE type='claim'")
        stats = {**dict(row), "claims": n_claims}
        return HTMLResponse(index_html(env, request.query_params["t"], q, found, single, top, disputed, stats, view),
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
