"""Web UI: flaps (dixie/flaps.py), rendered on the server; no scripts.

GET /flaps            every flap of the latest scan: a small map, a timeline by year, the table
GET /flaps/<id>       one flap: where and when, against what baseline, its sources, what it coincides with, its
                      most typical reports and all of them
The atlas takes ?flap=<id> to show a flap's reports (then press play to watch it unfold).
"""
from __future__ import annotations

import html
import json
from collections import Counter
from urllib.parse import urlencode

PAGE = ("flaps", "Flaps", "Bursts of reports close in place and time, against each place's usual rate.")

KIND_COLOR = {"multi-source": "#1baf7a", "single source": "#2a78d6", "one document": "#b9b8b1"}
KIND_HELP = {"multi-source": "reports from two or more collections",
             "single source": "one collection of separate reports (e.g. NUFORC, GEIPAN)",
             "one document": "one book's or file's account or list"}


def _h(v) -> str:
    return html.escape("" if v is None else str(v))


def _stats(f: dict) -> dict:
    st = f.get("stats") or {}
    return json.loads(st) if isinstance(st, str) else st


CSS = """
main { max-width: 1280px; margin: 0 auto; padding: 24px 24px 60px; display: grid; gap: 18px;
  grid-template-columns: minmax(0, 1fr) } main > * { min-width: 0 }
@media (max-width: 640px) { main { padding: 16px 16px 48px } }
.stat { align-content: start }
.card h2 { margin: 0 0 4px; font-size: 15px; font-weight: 600 }
.k { font-size: 12.5px; color: var(--ink-2) } .lead { margin: 0; color: var(--ink-2); max-width: 92ch }
.note { margin: 0; font-size: 13px; color: var(--ink-2); border-left: 3px solid var(--accent-2) }
details.how { font-size: 13.5px; color: var(--ink-2) } details.how summary { cursor: pointer; color: var(--ink); font-weight: 600 }
details.how p { margin: 8px 0 0; max-width: 92ch }
.filters input[type=search] { flex: 1 1 220px; min-width: 0 } .filters .btn { margin-left: auto }
.cols2 { display: grid; gap: 18px; grid-template-columns: minmax(0, 1fr) }
table.tbl td.n { text-align: right; font-variant-numeric: tabular-nums; white-space: nowrap; color: var(--ink-2) }
table.tbl th.n { text-align: right } table.tbl td a { text-decoration: none } table.tbl td a:hover { text-decoration: underline }
table.tbl .sub { display: block; font-size: 12px; color: var(--ink-2); margin-top: 2px }
table.tbl td.n.x { font-weight: 600; color: var(--hue-1) } table.tbl td.n.x .sub { font-weight: 400 }
table.tbl .sm-only { display: none }
@media (max-width: 760px) { table.tbl .sm-hide { display: none } table.tbl .sm-only { display: block }
  table.tbl th, table.tbl td { padding: 9px 8px } }
.fact { width: 100%; border-collapse: collapse } .fact th, .fact td { text-align: left; padding: 8px 4px; border-bottom: 1px solid var(--rule);
  vertical-align: top } .fact tr:last-child th, .fact tr:last-child td { border-bottom: 0 }
.fact th { width: 170px; font-weight: 500; color: var(--ink-2); font-size: 13px }
@media (max-width: 640px) { .fact th, .fact td { display: block; width: auto; border: 0; padding: 2px 0 }
  .fact tr { display: block; border-bottom: 1px solid var(--rule); padding: 6px 0 } }
.kind { white-space: nowrap }
.legend { display: flex; flex-wrap: wrap; gap: 4px 14px; font-size: 12.5px; color: var(--ink-2); margin: 4px 0 8px }
.legend span { display: inline-flex; gap: 5px; align-items: center } .legend b { width: 10px; height: 10px; border-radius: 50%; display: inline-block }
svg { width: 100%; height: auto; display: block }
svg a:focus-visible circle, svg a:focus-visible rect { stroke: var(--accent); stroke-width: 3 }
svg text { font: 10.5px "Helvetica Neue", Arial, sans-serif; fill: var(--ink-3) }
.grat { stroke: var(--rule); stroke-width: .6; fill: none }
.grat, .land, svg circle { vector-effect: non-scaling-stroke }
.land { fill: color-mix(in srgb, var(--ink-2) 14%, var(--surface)); stroke: color-mix(in srgb, var(--ink-2) 32%, var(--surface)); stroke-width: .5 }
.ocean { fill: var(--surface) }
.co { margin: 8px 0 0; padding-left: 18px } .co li { margin: 3px 0 } .summary { max-width: 70ch; overflow-wrap: anywhere }
@media (min-width: 761px) { table.tbl td.summary { min-width: 360px } }
a:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px }
"""


def _stat(label: str, val, colour: str = "", sub: str = "", href: str = "", on: bool = False) -> str:
    tag, attr = ("a", f' href="{_h(href)}"') if href else ("div", "")
    style = (f"--hue:{colour};" if colour else "") + ("border-color:var(--hue,var(--accent));" if on else "")
    return (f'<{tag} class="stat"{attr}{f" style={chr(34)}{style}{chr(34)}" if style else ""}'
            f'{" aria-current=true" if on else ""}><span class="lab">{_h(label)}</span>'
            f'<span class="val">{val}</span>' + (f'<span class="sub">{sub}</span>' if sub else "") + f"</{tag}>")


class Pages:
    def __init__(self, env, token: str):
        self.env, self.t = env, token

    def q(self, path: str, **kw) -> str:
        return f"{path}?{urlencode({'t': self.t, **{k: v for k, v in kw.items() if v not in (None, '')}})}"

    def shell(self, title: str, body: str) -> str:
        from .pageview import STYLE
        from .web_nav import TOPBAR_CSS, topbar
        return self.env.skeleton(f"<title>{_h(title)} · {_h(self.env.title)}</title><style>{STYLE}{CSS}</style>"
                                 f"{TOPBAR_CSS}{topbar(self.t, 'Flaps', active='flaps', site=self.env.title)}"
                                 f"<main>{body}</main>")


def _kind(k: str) -> str:
    return (f'<span class="pill dot kind" style="color:{KIND_COLOR.get(k, "#888")}" title="{_h(KIND_HELP.get(k, ""))}">'
            f'<span style="color:var(--ink)">{_h(k)}</span></span>')


def _legend() -> str:
    return '<div class="legend">' + "".join(f'<span><b style="background:{c}"></b>{_h(k)}: {_h(KIND_HELP[k])}</span>'
                                            for k, c in KIND_COLOR.items()) + "</div>"


def _view(flaps: list[dict], W: float, H: float, pad: float = 12.0) -> tuple[float, float, float, float]:
    """The part of the world the flaps are in (padded, at least a quarter of the width, the map's aspect), so a
    map of flaps that are all in North America doesn't spend most of its area on empty oceans."""
    pts = [(f["lon"], f["lat"]) for f in flaps if f.get("lat") is not None and f.get("lon") is not None]
    if not pts:
        return 0.0, 0.0, W, H
    lo0, lo1 = min(p[0] for p in pts) - pad, max(p[0] for p in pts) + pad
    la0, la1 = max(-90.0, min(p[1] for p in pts) - pad), min(90.0, max(p[1] for p in pts) + pad)
    x0, x1 = (lo0 + 180) / 360 * W, (lo1 + 180) / 360 * W
    y0, y1 = (90 - la1) / 180 * H, (90 - la0) / 180 * H
    w, h = max(x1 - x0, W / 4), max(y1 - y0, 1.0)
    if w / h > W / H:                         # keep the map's aspect: grow the shorter side around the centre
        h = w * H / W
    else:
        w = h * W / H
    w, h = min(w, W), min(h, H)
    cx, cy = (x0 + x1) / 2, (y0 + y1) / 2
    vx, vy = min(max(0.0, cx - w / 2), W - w), min(max(0.0, cy - h / 2), H - h)
    return vx, vy, w, h


def _map(p: Pages, flaps: list[dict]) -> str:
    """Equirectangular map: country outlines, and a dot per flap whose area is its number of reports, framed on
    the region the flaps are in."""
    W, H = 1100, 550
    sx = lambda lon: (lon + 180) / 360 * W
    sy = lambda lat: (90 - lat) / 180 * H
    vx, vy, vw, vh = _view(flaps, W, H)
    k = vw / W                                # dots keep their on-screen size when zoomed in (lines: CSS)
    grat = "".join(f'<line class="grat" x1="0" x2="{W}" y1="{sy(la):.0f}" y2="{sy(la):.0f}"/>' for la in range(-60, 90, 30)) + \
        "".join(f'<line class="grat" y1="0" y2="{H}" x1="{sx(lo):.0f}" x2="{sx(lo):.0f}"/>' for lo in range(-150, 180, 30))
    big = max((f["n_reports"] for f in flaps), default=1)
    dots = []
    for f in sorted(flaps, key=lambda f: -f["n_reports"]):
        if f["lat"] is None:
            continue
        r = (2.5 + 14 * (f["n_reports"] / big) ** .5) * k
        tip = f"{f['name']}: {f['n_reports']} reports, {f['start_date']}"
        dots.append(f'<a href="{p.q(f"/flaps/{f["id"]}")}" aria-label="{_h(tip)}"><title>{_h(tip)}</title>'
                    f'<circle cx="{sx(f["lon"]):.1f}" cy="{sy(f["lat"]):.1f}" r="{r:.1f}" '
                    f'fill="{KIND_COLOR.get(f["kind"], "#888")}" fill-opacity=".6" stroke="var(--surface)"/></a>')
    try:
        from .atlas import land_svg_path
        land = f'<path class="land" d="{land_svg_path(W, H)}"/>'
    except Exception:          # outlines are fetched once and cached; without them the dots still place
        land = ""
    return (f'<svg viewBox="{vx:.0f} {vy:.0f} {vw:.0f} {vh:.0f}" role="group" aria-label="Where the flaps are">'
            f'<rect class="ocean" width="{W}" height="{H}"/>{grat}{land}'
            + "".join(dots) + "</svg>")


def _timeline(p: Pages, flaps: list[dict]) -> str:
    years = Counter()
    for f in flaps:
        years[(int(f["start_date"][:4]), f["kind"])] += 1
    if not years:
        return ""
    y0, y1 = min(y for y, _ in years), max(y for y, _ in years)
    W, H, M = 1100, 170, 26
    n = y1 - y0 + 1
    bw = (W - 2 * M) / n
    top = max(sum(v for (y, _), v in years.items() if y == yr) for yr in range(y0, y1 + 1))
    bars = []
    for i, yr in enumerate(range(y0, y1 + 1)):
        y_acc = H - M
        for k in KIND_COLOR:
            v = years.get((yr, k), 0)
            if not v:
                continue
            h = (H - 2 * M) * v / top
            y_acc -= h
            bars.append(f'<rect x="{M + i * bw:.1f}" y="{y_acc:.1f}" width="{max(1, bw - 1):.1f}" height="{h:.1f}" '
                        f'fill="{KIND_COLOR[k]}"><title>{yr}: {v} {_h(k)} flap(s)</title></rect>')
    ticks = "".join(f'<text x="{M + (yr - y0) * bw:.0f}" y="{H - 8}">{yr}</text>'
                    for yr in range(y0, y1 + 1) if yr % 10 == 0)
    return (f'<svg viewBox="0 0 {W} {H}" role="img" aria-label="Flaps per year, {y0}–{y1}">'
            + "".join(bars) + ticks + "</svg>")


def _co(items: list[dict], limit: int = 4) -> str:
    real = [c for c in items if c.get("kind") != "not checked"]
    if not real:
        return '<span class="k">none found</span>'
    out = "; ".join(f"{_h(c['kind'])}: {_h(c['what'])}" for c in real[:limit])
    return out + (f" (+{len(real) - limit})" if len(real) > limit else "")


ORDERS = {"size": "Largest first", "excess": "Highest excess", "newest": "Newest first", "oldest": "Oldest first"}


def index_html(p: Pages, run: dict | None, flaps: list[dict], kind: str = "", q: str = "", order: str = "size") -> str:
    head = ("<div class='phead'><div><h1>Flaps</h1><p>Bursts of reports close in place and time, each tested against "
            "the same place's usual rate.</p></div>{views}</div>")
    if not run:
        return p.shell("Flaps", head.format(views="") + "<div class='card'><b>Not built yet.</b> "
                       "Run <code>invisible-college flaps --rebuild</code> (a few minutes); the flaps will then be "
                       "mapped and listed here.</div>")
    params = run["params"] if isinstance(run["params"], dict) else json.loads(run["params"])
    notes = run["notes"] if isinstance(run["notes"], dict) else json.loads(run["notes"] or "{}")
    kinds = Counter(f["kind"] for f in flaps)
    keep = {"q": q or None, "order": None if order == "size" else order}
    views = ('<nav class="seg" aria-label="Kind of flap">' + "".join(
        f'<a href="{_h(p.q("/flaps", **keep, kind=k or None))}"{" class=on aria-current=page" if kind == k else ""}>{lab}</a>'
        for k, lab in (("", "All"), ("multi-source", "Multi-source"), ("single source", "Single source"),
                       ("one document", "One document"))) + "</nav>")
    shown = [f for f in flaps if (not kind or f["kind"] == kind)
             and (not q or q.lower() in f"{f['name']} {f['place'] or ''} {f['country'] or ''}".lower())]
    if order != "size":           # stored order is largest first
        shown.sort(key={"excess": lambda f: -f["ratio"], "newest": lambda f: f["start_date"],
                        "oldest": lambda f: f["start_date"]}[order], reverse=order == "newest")
    rows = []
    for f in shown:
        st = _stats(f)
        srcs = ", ".join(f"{_h(c)} {n}" for c, n in st.get("sources", [])[:3])
        wide = (f'<span class="sub" title="the source\'s own total, everywhere, over these days, against its usual '
                f'rate">source-wide ×{f["source_wide"]:.1f}</span>' if f["source_wide"] and f["source_wide"] >= 3 else "")
        place = (_h(f["place"]) + ((", " + _h(f["country"])) if f["country"] and f["country"] not in (f["place"] or "") else ""))
        rows.append(
            f'<tr><td><a href="{_h(p.q(f"/flaps/{f["id"]}"))}"><b>{_h(f["name"])}</b></a>'
            f'<span class="sub">{place}</span>'
            f'<span class="sub sm-only">{_h(f["start_date"])} · {f["days"]} day(s) · {f["n_reports"]} reports · '
            f'×{f["ratio"]:.0f}</span></td>'
            f'<td class="n sm-hide">{_h(f["start_date"])}<span class="sub">{f["days"]} day(s)</span></td>'
            f'<td class="n sm-hide">{f["n_reports"]}<span class="sub">{f["n_incidents"]} incident(s)</span></td>'
            f'<td>{_kind(f["kind"])}<span class="sub sm-hide">{srcs}</span>{wide}</td>'
            f'<td class="n x sm-hide" title="reports against the expected count for this place and these days">×{f["ratio"]:.0f}'
            f'<span class="sub">exp. {f["expected"]:.1f}</span></td>'
            f'<td class="k sm-hide">{_co(st.get("coincidences", []))}</td></tr>')
    sens = notes.get("sensitivity") or {}
    opts = "".join(f'<option value="{k}"{" selected" if order == k else ""}>{v}</option>' for k, v in ORDERS.items())
    stats = ('<div class="statgrid">'
             + _stat("Flaps", len(flaps), "", f"built {run['created_at']:%d %b %Y}", p.q("/flaps", **keep), on=not kind)
             + _stat("Multi-source", kinds.get("multi-source", 0), KIND_COLOR["multi-source"], KIND_HELP["multi-source"],
                     p.q("/flaps", **keep, kind="multi-source"), on=kind == "multi-source")
             + _stat("Single source", kinds.get("single source", 0), KIND_COLOR["single source"], "one collection of separate reports",
                     p.q("/flaps", **keep, kind="single source"), on=kind == "single source")
             + _stat("One document", kinds.get("one document", 0), "var(--ink-3)", KIND_HELP["one document"],
                     p.q("/flaps", **keep, kind="one document"), on=kind == "one document")
             + _stat("Reports scanned", f"{run['n_points']:,}", "", "with a full date and a precise place")
             + "</div>")
    body = f"""
{head.format(views=views)}
{stats}
<p class="note card">Most of these reports are NUFORC self-reports (US, 1974–2023), so most flaps are
American and single-source. A single-source flap may be a real local burst or that source's intake; a high
"source-wide" figure means the source's whole intake jumped those days, which usually points to something seen
from far away (a launch, a fireball) or to how the source took reports in. Coincidences are listed, not claimed as
explanations.</p>
<div class="cols2"><div class="card"><h2>Where</h2><p class="k" style="margin:0">Dot area: reports in the flap. Click a
dot for the flap.</p>{_legend()}{_map(p, shown)}</div>
<div class="card"><h2>When</h2><p class="k" style="margin:0 0 8px">Flaps per year by kind. The rise after
1995 follows NUFORC's intake, not necessarily the sky.</p>{_timeline(p, shown)}</div></div>
<form class="filters" method="get" action="/flaps"><input type="hidden" name="t" value="{_h(p.t)}">
{f'<input type="hidden" name="kind" value="{_h(kind)}">' if kind else ''}
<input type="search" name="q" value="{_h(q)}" placeholder="Search flaps by name or place" aria-label="Search flaps">
<select name="order" aria-label="Order">{opts}</select><button class="btn">Show</button></form>
<div class="tblwrap"><table class="tbl"><thead><tr><th>Flap</th><th class="n sm-hide">Start</th><th class="n sm-hide">Reports</th>
<th>Kind · sources</th><th class="n sm-hide" title="reports against the expected count for this place and these days">Excess</th>
<th class="sm-hide">Coincides with</th></tr></thead><tbody>{''.join(rows) or '<tr><td colspan="6" class="k">No flaps match.</td></tr>'}</tbody></table></div>
<p class="k" style="margin:-8px 0 0">{len(shown)} of {len(flaps)} flaps. Names are written by the model from each flap's places, dates and
reports. <b>Excess</b>: how many times the usual number of reports for that place and those days.</p>
<details class="how card"><summary>How this works</summary>
<p>Reports with a full date and a place precise to a town, site, grid square or coordinates are binned in grid cells
about {params['eps_km']:g} km across and by day. For each occupied cell-day, the local count is the reports in the
3×3 block of cells around it within ±{params['eps_days']} day(s). The expected count comes from the same block over
±{params['base_years']} years, leaving out ±{params['gap_days']} days around the date, counting only the sources
present and only the days those sources cover; this compares each place with itself, which accounts for population
and each source's intake there. A cell-day is significant with at least {params['min_reports']} reports, at least
{params['ratio']:g}× the expected count, and a Poisson tail probability below {params['alpha']:g}; significant
cell-days that touch form a flap, whose reports are those counted in its windows.
{notes.get('significant_cell_days', '?')} of {notes.get('cell_days', '?')} occupied cell-days were significant.</p>
<p>Sensitivity (number of flaps): {_h(', '.join(f'{k}: {v}' for k, v in sens.items())) or 'not run'}.</p>
<p>"Incidents" counts a flap's reports grouped by the incident table (several reports of one incident count once).
Kind: {_h('; '.join(f'{k} = {v}' for k, v in KIND_HELP.items()))}. Coincidences: orbital launches within 1,500 km
from the day before; Starlink launches up to three days before (their trains are seen widely); CNEOS fireballs
within 1,000 km (from April 1988); meteor-shower peaks within two days (ZHR 20+); 4 July and New Year in the US.
Names are written by the model from each flap's places, dates, shapes and most typical reports.</p>
<p>Rebuild with <code>invisible-college flaps --rebuild [--eps-km 50 --eps-days 3]</code>.</p></details>"""
    return p.shell("Flaps", body)


def flap_html(p: Pages, f: dict, reports: list[dict]) -> str:
    from .web_trends import outcome_norm, verdict
    st = _stats(f)

    def kv(pairs, n=8) -> str:
        tot = sum(v for _, v in pairs) or 1
        return ", ".join(f"{_h(k)} {v:,} ({100 * v / tot:.0f}%)" for k, v in list(pairs)[:n]) or "—"
    typical = set(st.get("typical", []))
    rows = []
    for r in reports:
        v = verdict(outcome_norm(r["outcome"]))
        place = _h(", ".join(x for x in (r["location"], r["region"]) if x))
        rows.append(f'<tr><td class="n sm-hide">{_h(r["date"])}{"<span class=sub><span class=\'pill info\'>typical</span></span>" if r["id"] in typical else ""}</td>'
                    f'<td class="sm-hide">{place}<span class="sub">{_h(r["coll"])}</span></td>'
                    f'<td class="summary"><span class="sub sm-only" style="margin:0 0 3px">{_h(r["date"])} · {place} · '
                    f'{_h(r["coll"])}{" · typical" if r["id"] in typical else ""}</span>{_h((r["summary"] or "")[:320])}<span class="sub">'
                    f'<a href="{_h(p.q("/atlas", s=r["id"]))}">case card</a> · '
                    f'<a href="{_h(p.q(f"/doc/{r["document_id"]}", p=r["page_idx"], s=r["id"]))}">page</a> · {_h(v)}</span></td>'
                    f'<td class="sm-hide">{_h(r["shape"] or "")}</td></tr>')
    co = st.get("coincidences", [])
    co_html = ("<ul class='co'>" + "".join(
        f"<li><span class='pill h4'>{_h(c['kind'])}</span> {_h(c['what'])}"
        + (f" · {_h(c['km'])} km away" if c.get("km") is not None else "")
        + (f" · {_h(c['when'])}" if c.get("when") else "") + (f" · {_h(c['note'])}" if c.get("note") else "")
        + "</li>" for c in co) + "</ul>") if co else "<p class='k'>None found among the checks listed in the method.</p>"
    wide = (f"; the source's whole intake over these days was {f['source_wide']:.1f}× its usual rate"
            if f["source_wide"] else "")
    body = f"""
<div class="phead"><div><h1>{_h(f['name'])}</h1><p>{_h(f['description'])}</p></div>
<span class="filters"><a class="btn" href="{_h(p.q('/atlas', flap=f['id']))}">Show on the atlas</a>
<a class="btn ghost" href="{_h(p.q('/flaps'))}">All flaps</a></span></div>
<div class="statgrid">
{_stat("Reports", f['n_reports'], "var(--hue-1)", f"from {f['n_documents']} document(s)")}
{_stat("Distinct incidents", f['n_incidents'], "", "retellings counted once")}
{_stat("Excess", f"×{f['ratio']:.0f}", "var(--hue-3)", f"{f['expected']:.1f} would be usual")}
{_stat("Days", f['days'], "", f"{_h(f['start_date'])} to {_h(f['end_date'])}")}
{_stat("Radius", f"{f['radius_km']:.0f} km", "", f"90% of reports, around {_h(f['place'])}")}
</div>
<p class="k" style="margin:0">{_kind(f['kind'])} · named by {_h(f['named_by'])} · on the atlas, press play with window
"1 year" to watch it unfold.</p>
<div class="card"><table class="fact">
<tr><th>Reports</th><td>{f['n_reports']} reports from {f['n_documents']} document(s); {f['n_incidents']} distinct
incident(s) once retellings of the same incident are counted once</td></tr>
<tr><th>Against the baseline</th><td>{f['n_reports']} reports where {f['expected']:.1f} would be usual for this place
and these days (×{f['ratio']:.0f}; Poisson p {f['p']:.1e}){wide}</td></tr>
<tr><th>Sources</th><td class="k">{kv(st.get('sources', []))}</td></tr>
<tr><th>Places</th><td class="k">{kv(st.get('places', []))}</td></tr>
<tr><th>Shapes</th><td class="k">{kv(st.get('shapes', []))}</td></tr>
<tr><th>Outcomes</th><td class="k">{kv(st.get('outcomes', []))}</td></tr>
<tr><th>Explanations given</th><td class="k">{kv(st.get('explanations', []))}</td></tr>
</table></div>
<div class="card"><h2>Coincides with</h2><p class="k" style="margin:0">Listed because they happened near this
place and time. A coincidence is not an explanation; read the reports.</p>{co_html}</div>
<p class="k" style="margin:0 0 -8px">{len(reports)} report(s); the ten most typical (nearest the flap's centre in place and time) are marked.</p>
<div class="tblwrap"><table class="tbl"><thead><tr><th class="n sm-hide">Date</th><th class="sm-hide">Place · source</th>
<th>Report</th>
<th class="sm-hide">Shape</th></tr></thead><tbody>{''.join(rows)}</tbody></table></div>"""
    return p.shell(f["name"], body)


REPORTS_SQL = """
SELECT s.id, s.date, s.location, s.region, s.shape, s.outcome, s.summary, s.document_id, s.page_idx,
       coalesce(c.name, '') AS coll, fr.typicality
FROM flap_reports fr JOIN sightings s ON s.id = fr.sighting_id JOIN documents d ON d.id = s.document_id
LEFT JOIN collections c ON c.id = d.collection_id WHERE fr.flap_id = $1 ORDER BY s.date, s.id LIMIT 2000"""


def routes(env) -> list:
    from starlette.responses import HTMLResponse, PlainTextResponse
    from starlette.routing import Route
    from . import flaps as fp

    async def index(request):
        if not env.authorized(request):
            return env.denied()
        run, rows = await fp.latest(await env.repo())
        qp = request.query_params
        kind = qp.get("kind") if qp.get("kind") in KIND_COLOR else ""
        order = qp.get("order") if qp.get("order") in ORDERS else "size"
        return HTMLResponse(index_html(Pages(env, qp["t"]), run, rows, kind, qp.get("q", "").strip()[:100], order),
                            headers=env.headers)

    async def one(request):
        if not env.authorized(request):
            return env.denied()
        try:
            fid = int(request.path_params["fid"])
        except ValueError:
            return PlainTextResponse("no such flap", 404)
        repo = await env.repo()
        await fp.ensure_tables(repo)
        async with repo.db.acquire() as c:
            f = await c.fetchrow("SELECT * FROM flaps WHERE id=$1", fid)
            if f is None:
                return PlainTextResponse("no such flap", 404)
            reports = [dict(r) for r in await c.fetch(REPORTS_SQL, fid)]
        return HTMLResponse(flap_html(Pages(env, request.query_params["t"]), dict(f), reports), headers=env.headers)

    return [Route("/flaps", index), Route("/flaps/{fid}", one)]
