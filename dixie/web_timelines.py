"""Web page: timelines of people, organisations and programmes on one time axis (/timelines?e=<id>&e=<id>).

Each entity gets a lane: role spans as bars, other facts as marks coloured by kind (role, case, publication,
statement, place), with the date's provenance in the mark's shape (solid = the link's own date or the case's date,
hollow = a year in the quote or only the source's date). Warnings (out of era, after death, implausible span) sit
under the chart with the facts they point at. Every fact links to its page and to the other entity.
"""
from __future__ import annotations

import json

from .pageview import _h

PAGE = ("timelines", "Timelines", "People, organisations and programmes on one time axis, each date sourced.")

CSS = """
.tl-form { display: flex; gap: 8px; flex-wrap: wrap; align-items: center }
.lead { margin: 0; color: var(--ink-2); max-width: 82ch }
.start { border-top: 3px solid var(--accent-2) } .sg { display: flex; flex-wrap: wrap; gap: 6px; align-items: center; margin: 6px 0 }
.sg .k { width: 100px; flex: none } a.pick { font-size: 13px; border: 1px solid var(--rule); border-left: 3px solid var(--pc);
  border-radius: 4px; padding: 2px 8px; text-decoration: none; color: var(--ink); background: var(--paper) }
a.pick:hover { border-color: var(--pc) } .t-person { --pc: #3b6fb6 } .t-org { --pc: #c4572e } .t-program { --pc: #8a5bb0 }
.facts-wrap { overflow-x: auto }
@media (max-width: 700px) { #gantt { overflow-x: auto } #gantt svg { min-width: 760px } }
.tl-form input[type=search] { flex: 1; min-width: 240px }
.chips { display: flex; flex-wrap: wrap; gap: 6px } .chips span { border: 1px solid var(--rule); border-radius: 999px;
  padding: 1px 8px; font-size: 13px } .chips a { margin-left: 6px; text-decoration: none }
#gantt svg { width: 100%; display: block } .lane-label { font: 600 12px "Helvetica Neue", Arial, sans-serif; fill: var(--ink) }
.axis text { fill: var(--ink-2); font: 11px ui-monospace, Menlo, monospace } .axis line, .axis path { stroke: var(--rule) }
.mk { cursor: pointer } .mk:focus { outline: 2px solid var(--accent); outline-offset: 2px }
#tl-tip { position: absolute; pointer-events: none; background: var(--surface); border: 1px solid var(--rule); border-radius: 4px;
  padding: 6px 8px; font-size: 12px; max-width: 360px; box-shadow: 0 2px 10px rgba(0,0,0,.18); display: none }
.legend { display: flex; flex-wrap: wrap; gap: 4px 14px; font-size: 12.5px; color: var(--ink-2) }
.legend i { display: inline-block; width: 10px; height: 10px; border-radius: 50%; margin-right: 5px; vertical-align: -1px }
.legend i.hollow { background: transparent !important; border: 2px solid currentColor; width: 8px; height: 8px }
.warn { border-left: 3px solid #c98500 } .facts { width: 100%; border-collapse: collapse; font-size: 13px }
.facts td, .facts th { border-bottom: 1px solid var(--rule); padding: 4px 6px; text-align: left; vertical-align: top }
.facts td.y { white-space: nowrap; font-variant-numeric: tabular-nums } .k { color: var(--ink-3); font-size: 12px }
"""

COLORS = {"role": "#3b6fb6", "case": "#c4572e", "publication": "#4f8a3c", "statement": "#8a5bb0", "place": "#8c7a3a"}

SCRIPT = """<script src="https://cdnjs.cloudflare.com/ajax/libs/d3/7.8.5/d3.min.js"></script>
<script>
(() => {
const T = __TOKEN__, DATA = __DATA__, COLORS = __COLORS__;
const esc = s => String(s ?? "").replace(/[&<>"]/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;"}[c]));
const q = (p, x = {}) => `${p}?${new URLSearchParams({t: T, ...x})}`;
const firm = b => b === "explicit" || b === "case";
const box = document.getElementById("gantt"); if (!DATA.length || !box) return;
const facts = DATA.flatMap((t, i) => t.facts.map(f => ({...f, lane: i})));
if (!facts.length) { box.innerHTML = '<p class="k">No dated facts.</p>'; return; }
const only = document.getElementById("firm-only");
const W = 1100, laneH = 58, M = {l: 170, r: 16, t: 26, b: 28}, H = M.t + M.b + laneH * DATA.length;
const svg = d3.select(box).append("svg").attr("viewBox", `0 0 ${W} ${H}`).attr("role", "img")
  .attr("aria-label", "Timeline of " + DATA.map(t => t.entity.name).join(", "));
const tip = document.getElementById("tl-tip");
function draw() {
  svg.selectAll("*").remove();
  const shown = facts.filter(f => !only.checked || firm(f.basis));
  const act = DATA.map(t => t.active).filter(Boolean);
  let lo = d3.min(act, a => a[0]) ?? d3.min(shown, f => f.start), hi = d3.max(act, a => a[1]) ?? d3.max(shown, f => f.end);
  if (document.getElementById("full").checked) { lo = d3.min(shown, f => f.start); hi = d3.max(shown, f => f.end); }
  lo -= 2; hi += 2;
  const x = d3.scaleLinear().domain([lo, hi]).range([M.l, W - M.r]);
  svg.append("g").attr("class", "axis").attr("transform", `translate(0,${H - M.b})`)
    .call(d3.axisBottom(x).ticks(Math.min(14, hi - lo)).tickFormat(d3.format("d")));
  svg.append("g").attr("class", "axis").attr("transform", `translate(0,${M.t - 6})`)
    .call(d3.axisTop(x).ticks(Math.min(14, hi - lo)).tickFormat(d3.format("d")));
  DATA.forEach((t, i) => {
    const y0 = M.t + i * laneH;
    svg.append("rect").attr("x", M.l).attr("y", y0 + 2).attr("width", W - M.l - M.r).attr("height", laneH - 4)
      .attr("fill", i % 2 ? "transparent" : "var(--paper)");
    svg.append("text").attr("class", "lane-label").attr("x", 6).attr("y", y0 + laneH / 2 + 4)
      .text(t.entity.name.length > 24 ? t.entity.name.slice(0, 23) + "…" : t.entity.name);
    if (t.active) svg.append("rect").attr("x", x(t.active[0])).attr("y", y0 + laneH - 9)
      .attr("width", Math.max(2, x(t.active[1] + 1) - x(t.active[0]))).attr("height", 4).attr("fill", "var(--ink-3)")
      .attr("opacity", .45).append("title").text(`active ${t.active[0]}–${t.active[1]} (middle 90% of firmly dated acts)`);
  });
  const inRange = shown.filter(f => f.end >= lo && f.start <= hi);
  const cats = ["role", "case", "publication", "statement", "place"];
  const marks = svg.append("g").selectAll("g").data(inRange).join("g").attr("class", "mk").attr("tabindex", 0)
    .attr("role", "link")
    .attr("aria-label", f => `${f.start}${f.end !== f.start ? "–" + f.end : ""}: ${f.text} (${f.category}; date from ${f.basis})`);
  marks.each(function (f) {
    const g = d3.select(this), y = M.t + f.lane * laneH + 8 + cats.indexOf(f.category) * 8, c = COLORS[f.category];
    if (f.end > f.start) g.append("rect").attr("x", x(f.start)).attr("y", y - 3).attr("width", Math.max(3, x(f.end + 1) - x(f.start)))
      .attr("height", 6).attr("rx", 2).attr("fill", c).attr("opacity", firm(f.basis) ? .85 : .35);
    else g.append("circle").attr("cx", x(f.start + .5)).attr("cy", y).attr("r", 3.6)
      .attr("fill", firm(f.basis) ? c : "transparent").attr("stroke", c).attr("stroke-width", 1.6);
  });
  const open = f => { if (f.document_id != null) location.href = q(`/doc/${f.document_id}`,
      {...(f.page_idx != null ? {p: f.page_idx} : {}), ...(f.quote ? {q: f.quote.split(/\\s+/).slice(0, 12).join(" ")} : {})});
    else location.href = q(`/graph/entity/${f.other_id}`); };
  marks.on("click", (e, f) => open(f)).on("keydown", (e, f) => { if (e.key === "Enter") open(f); })
    .on("pointerenter focus", function (e, f) {
      tip.innerHTML = `<b>${f.start}${f.end !== f.start ? "–" + f.end : ""}</b> · ${esc(f.category)}<br>${esc(f.text)}` +
        `<br><span class="k">date from ${esc(f.basis)} (${esc(f.confidence)} confidence)${f.doc_title ? " · " + esc(f.doc_title) : ""}</span>` +
        (f.quote ? `<br>“${esc(f.quote.slice(0, 220))}”` : "");
      tip.style.display = "block";
      const r = box.getBoundingClientRect(), b = this.getBoundingClientRect();
      tip.style.left = Math.min(b.left - r.left + 12, r.width - 370) + "px"; tip.style.top = (b.top - r.top + 16) + "px";
    }).on("pointerleave blur", () => { tip.style.display = "none"; });
}
only.onchange = draw; document.getElementById("full").onchange = draw; draw();
})();
</script>"""


def _fact_row(token: str, f: dict) -> str:
    from urllib.parse import urlencode
    when = f"{f['start']}" + (f"–{f['end']}" if f["end"] != f["start"] else "")
    src = ""
    if f.get("document_id") is not None:
        params = {"t": token, **({"p": f["page_idx"]} if f.get("page_idx") is not None else {}),
                  **({"q": " ".join(f["quote"].split()[:12])} if f.get("quote") else {})}
        where = f.get("page_label") or (f"page {f['page_idx'] + 1}" if f.get("page_idx") is not None else "")
        src = (f'<a href="/doc/{f["document_id"]}?{_h(urlencode(params))}">{_h((f.get("doc_title") or "")[:70])}'
               f'{", p. " + _h(where) if where else ""}</a>')
    other = f'<a href="/graph/entity/{f["other_id"]}?t={_h(token)}">{_h(f["other"])}</a>'
    return (f'<tr><td class="y">{when}</td><td>{_h(f["category"])}<div class="k">{_h(f["basis"])}</div></td>'
            f'<td>{_h(f["rel"])} {other}' + (f'<div class="k">“{_h(f["quote"][:240])}”</div>' if f.get("quote") else "")
            + f'</td><td>{src}</td></tr>')


def _suggest(token: str, ids: list[int], sug: list[dict]) -> str:
    """Starting points for an empty page: the most connected people, organisations and programmes."""
    if not sug:
        return ""
    groups = [("person", "People"), ("org", "Organisations"), ("program", "Programmes")]
    rows = []
    for typ, label in groups:
        got = [m for m in sug if m["type"] == typ][:8]
        if got:
            rows.append(f'<div class="sg"><span class="k">{label}</span> ' + "".join(
                f'<a class="pick t-{typ}" href="/timelines?{_h(_qs(token, ids + [m["id"]]))}">{_h(m["name"])}</a>'
                for m in got) + "</div>")
    return ('<div class="panel start"><h2>Start with someone</h2><p class="k" style="margin:0 0 8px">The most '
            'connected in the graph. Add two or three to see who overlapped with whom.</p>' + "".join(rows) + "</div>")


def page_html(env, token: str, data: list[dict], q: str, matches: list[dict], error: str = "",
              sug: list[dict] | None = None) -> str:
    from .web_graph import _shell
    ids = [t["entity"]["id"] for t in data]
    chips = "".join(
        f'<span>{_h(t["entity"]["name"])}<a href="/timelines?{_h(_qs(token, [i for i in ids if i != t["entity"]["id"]]))}" '
        f'aria-label="remove {_h(t["entity"]["name"])}">×</a></span>' for t in data)
    form = (f'<form class="tl-form" method="get" action="/timelines"><input type="hidden" name="t" value="{_h(token)}">'
            + "".join(f'<input type="hidden" name="e" value="{i}">' for i in ids)
            + f'<input type="search" name="q" value="{_h(q)}" placeholder="add a person, organisation or programme" '
              f'aria-label="Add an entity"><button>Add</button></form>')
    found = ""
    if matches:
        found = '<div class="panel"><h2>Pick one</h2><ul>' + "".join(
            f'<li><a href="/timelines?{_h(_qs(token, ids + [m["id"]]))}">{_h(m["name"])}</a> '
            f'<span class="k">{_h(m["type"])} · {m["n"]} links</span></li>' for m in matches) + "</ul></div>"
    legend = '<div class="legend">' + "".join(
        f'<span style="color:{c}"><i style="background:{c}"></i>{k}</span>' for k, c in COLORS.items()) + (
        '<span><i style="background:var(--ink-3)"></i>solid: the link\'s own date or the case\'s date</span>'
        '<span><i class="hollow"></i>hollow: a year in the quote, or only the source\'s date</span></div>')
    parts = ['<h1>Timelines <small>who was where, and when</small></h1>',
             '<p class="lead">Put people, organisations and programmes side by side on one time axis: their roles, '
             'cases, publications and statements, each mark dated and linked to the page it comes from.</p>', form,
             f'<div class="chips">{chips}</div>' if chips else "", found,
             f'<p class="k">{_h(error)}</p>' if error else ""]
    if not data and not matches:
        parts.append(_suggest(token, ids, sug or []))
    if data:
        parts.append('<div class="panel"><div class="legend" style="margin-bottom:6px">'
                     '<label><input type="checkbox" id="firm-only"> firmly dated only</label>'
                     '<label><input type="checkbox" id="full"> whole range (not just the active years)</label></div>'
                     f'{legend}<div id="gantt" style="position:relative"><div id="tl-tip"></div></div>'
                     '<p class="k">Dates come from, in order of trust: the link\'s own date; the date of the case it '
                     'links to; a single year written in the quote; or only the date of the source it was read in '
                     '(for official records, the record\'s own date). A source date dates the telling, not the act. '
                     'An explicit date on a case link is usually the case\'s date. The grey bar under each lane is the '
                     'middle 90% of its firmly dated acts. Click a mark for its page.</p></div>')
        for t in data:
            e = t["entity"]
            head = (f'<h2><a href="/graph/entity/{e["id"]}?t={_h(token)}">{_h(e["name"])}</a> '
                    f'<span class="k">{_h(e["type"])} · {len(t["facts"])} dated facts'
                    + (f' · active {t["active"][0]}–{t["active"][1]}' if t.get("active") else "")
                    + " · dates from " + ", ".join(f"{k} {v}" for k, v in t["counts"].items()) + "</span></h2>")
            warn = "".join(
                f'<div class="panel warn"><b>{_h(w["kind"])}</b>: {_h(w["detail"])}<div class="facts-wrap"><table class="facts">'
                + "".join(_fact_row(token, f) for f in w["facts"][:20]) + "</table></div></div>" for w in t["warnings"])
            firm = [f for f in t["facts"] if f["basis"] in ("explicit", "case")]
            rows = "".join(_fact_row(token, f) for f in (firm or t["facts"])[:300])
            parts.append(f'<div class="panel">{head}{warn}<details><summary>'
                         f'{"firmly dated facts" if firm else "facts"} ({len(firm or t["facts"])})</summary>'
                         f'<div class="facts-wrap"><table class="facts"><tr><th>When</th><th>Kind</th><th>Fact</th>'
                         f'<th>Source</th></tr>{rows}</table></div></details></div>')
    js = lambda v: json.dumps(v, ensure_ascii=False, default=str).replace("</", "<\\/")
    script = SCRIPT.replace("__TOKEN__", js(token)).replace("__DATA__", js(data)).replace("__COLORS__", js(COLORS))
    return _shell(env, "Timelines", f"<style>{CSS}</style>" + "".join(parts) + script, token, here="Timelines")


def _qs(token: str, ids: list[int]) -> str:
    from urllib.parse import urlencode
    return urlencode([("t", token)] + [("e", str(i)) for i in ids])


def routes(env) -> list:
    from starlette.responses import HTMLResponse
    from starlette.routing import Route

    from . import timelines as tl

    cache: dict = {"at": 0.0, "sug": []}

    async def suggestions(repo) -> list[dict]:
        import time
        if time.monotonic() - cache["at"] > 600:
            async with repo.db.acquire() as c:
                cache["sug"] = [dict(r) for r in await c.fetch(
                    "SELECT e.id, e.name, e.type FROM (SELECT id, sum(n) AS n FROM (SELECT src_id AS id, count(*) AS n "
                    "FROM relations GROUP BY 1 UNION ALL SELECT dst_id, count(*) FROM relations GROUP BY 1) u "
                    "GROUP BY id) x JOIN entities e ON e.id = x.id WHERE e.type IN ('person','org','program') "
                    "ORDER BY x.n DESC LIMIT 60")]
            cache["at"] = time.monotonic()
        return cache["sug"]

    async def page(request):
        if not env.authorized(request):
            return env.denied()
        qp = request.query_params
        token = qp["t"]
        ids = []
        for v in qp.getlist("e")[:8]:
            if v.strip().isdigit() and int(v) not in ids:
                ids.append(int(v))
        q = qp.get("q", "").strip()[:200]
        repo = await env.repo()
        matches, error = [], ""
        if q:
            async with repo.db.acquire() as c:
                matches = [dict(r) for r in await c.fetch(
                    "SELECT e.id, e.name, e.type, (SELECT count(*) FROM relations r WHERE r.src_id=e.id OR "
                    "r.dst_id=e.id) AS n FROM entities e WHERE e.type IN ('person','org','program') AND "
                    "(e.name ILIKE '%' || $1 || '%' OR EXISTS (SELECT 1 FROM unnest(e.aliases) a WHERE a ILIKE "
                    "'%' || $1 || '%')) ORDER BY n DESC LIMIT 12", q)]
            if len(matches) == 1 or (matches and matches[0]["n"] >= 5 * max(1, matches[1]["n"] if len(matches) > 1 else 0)):
                ids.append(matches[0]["id"])
                matches = []
            elif not matches:
                error = f"nothing matches “{q}”"
        sug = await suggestions(repo) if not ids and not matches else []
        data = []
        for i in ids:
            try:
                data.append(await tl.timeline(repo, i))
            except ValueError as exc:
                error = str(exc)
        return HTMLResponse(page_html(env, token, data, q, matches, error, sug), headers=env.headers)

    return [Route("/timelines", page)]
