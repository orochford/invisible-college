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

PAGE = ("flaps", "Flaps", "Bursts of reports close in place and time, against each place's usual rate")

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
main { max-width: 1180px; margin: 0 auto; padding: 22px 16px 48px; display: grid; gap: 16px }
h1 { margin: 0; font-size: 24px } h2 { margin: 6px 0 0; font-size: 17px }
.k { font-size: 12.5px; color: var(--ink-3) } .lead { margin: 0; color: var(--ink-2); max-width: 78ch }
.panel { background: var(--surface); border: 1px solid var(--rule); border-radius: 6px; padding: 12px 14px }
table { border-collapse: collapse; width: 100% }
th, td { text-align: left; padding: 6px 8px; border-bottom: 1px solid var(--rule); vertical-align: top }
th { font-size: 12px; text-transform: uppercase; letter-spacing: .04em; color: var(--ink-2) }
td.n { text-align: right; font-variant-numeric: tabular-nums; white-space: nowrap }
.kind { font-size: 11.5px; border-radius: 9px; padding: 0 7px; color: #fff; white-space: nowrap }
.legend { display: flex; flex-wrap: wrap; gap: 4px 14px; font-size: 12.5px; color: var(--ink-2) }
.legend span { display: inline-flex; gap: 5px; align-items: center } .legend b { width: 10px; height: 10px; border-radius: 50%; display: inline-block }
svg { width: 100%; height: auto; display: block }
svg a:focus-visible circle, svg a:focus-visible rect { stroke: var(--accent); stroke-width: 3 }
svg text { font: 10.5px "Helvetica Neue", Arial, sans-serif; fill: var(--ink-3) }
.grat { stroke: var(--rule); stroke-width: .6; fill: none }
.land { fill: color-mix(in srgb, var(--ink-2) 14%, var(--surface)); stroke: color-mix(in srgb, var(--ink-2) 32%, var(--surface)); stroke-width: .5 }
.ocean { fill: var(--surface) }
.co li { margin: 2px 0 } .summary { max-width: 70ch }
a:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px }
"""


class Pages:
    def __init__(self, env, token: str):
        self.env, self.t = env, token

    def q(self, path: str, **kw) -> str:
        return f"{path}?{urlencode({'t': self.t, **{k: v for k, v in kw.items() if v not in (None, '')}})}"

    def shell(self, title: str, body: str) -> str:
        from .pageview import STYLE
        nav = (f'<div class="k"><a href="{self.q("/")}">← {_h(self.env.title)}</a> · '
               f'<a href="{self.q("/flaps")}">Flaps</a> · <a href="{self.q("/trends")}">Trends</a> · '
               f'<a href="{self.q("/atlas")}">Atlas</a></div>')
        return self.env.skeleton(f"<title>{_h(title)} · {_h(self.env.title)}</title><style>{STYLE}{CSS}</style>"
                                 f"<main>{nav}{body}</main>")


def _kind(k: str) -> str:
    return f'<span class="kind" style="background:{KIND_COLOR.get(k, "#888")}" title="{_h(KIND_HELP.get(k, ""))}">{_h(k)}</span>'


def _legend() -> str:
    return '<div class="legend">' + "".join(f'<span><b style="background:{c}"></b>{_h(k)}: {_h(KIND_HELP[k])}</span>'
                                            for k, c in KIND_COLOR.items()) + "</div>"


def _map(p: Pages, flaps: list[dict]) -> str:
    """Equirectangular map: country outlines, and a dot per flap whose area is its number of reports."""
    W, H = 1100, 550
    sx = lambda lon: (lon + 180) / 360 * W
    sy = lambda lat: (90 - lat) / 180 * H
    grat = "".join(f'<line class="grat" x1="0" x2="{W}" y1="{sy(la):.0f}" y2="{sy(la):.0f}"/>' for la in range(-60, 90, 30)) + \
        "".join(f'<line class="grat" y1="0" y2="{H}" x1="{sx(lo):.0f}" x2="{sx(lo):.0f}"/>' for lo in range(-150, 180, 30))
    big = max((f["n_reports"] for f in flaps), default=1)
    dots = []
    for f in sorted(flaps, key=lambda f: -f["n_reports"]):
        if f["lat"] is None:
            continue
        r = 2.5 + 14 * (f["n_reports"] / big) ** .5
        tip = f"{f['name']}: {f['n_reports']} reports, {f['start_date']}"
        dots.append(f'<a href="{p.q(f"/flaps/{f["id"]}")}" aria-label="{_h(tip)}"><title>{_h(tip)}</title>'
                    f'<circle cx="{sx(f["lon"]):.1f}" cy="{sy(f["lat"]):.1f}" r="{r:.1f}" '
                    f'fill="{KIND_COLOR.get(f["kind"], "#888")}" fill-opacity=".6" stroke="var(--surface)"/></a>')
    try:
        from .atlas import land_svg_path
        land = f'<path class="land" d="{land_svg_path(W, H)}"/>'
    except Exception:          # outlines are fetched once and cached; without them the dots still place
        land = ""
    return (f'<svg viewBox="0 0 {W} {H}" role="group" aria-label="Where the flaps are">'
            f'<rect class="ocean" width="{W}" height="{H}"/>{grat}{land}' + "".join(dots) + "</svg>")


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


def index_html(p: Pages, run: dict | None, flaps: list[dict]) -> str:
    if not run:
        return p.shell("Flaps", "<h1>Flaps</h1><p class='lead'>Not built yet. Run "
                       "<code>invisible-college flaps --rebuild</code> (a few minutes).</p>")
    params = run["params"] if isinstance(run["params"], dict) else json.loads(run["params"])
    notes = run["notes"] if isinstance(run["notes"], dict) else json.loads(run["notes"] or "{}")
    kinds = Counter(f["kind"] for f in flaps)
    rows = []
    for f in flaps:
        st = _stats(f)
        srcs = ", ".join(f"{_h(c)} {n}" for c, n in st.get("sources", [])[:3])
        wide = (f'<div class="k" title="the source\'s own total, everywhere, over these days, against its usual '
                f'rate">source-wide ×{f["source_wide"]:.1f}</div>' if f["source_wide"] and f["source_wide"] >= 3 else "")
        rows.append(
            f'<tr><td><a href="{p.q(f"/flaps/{f["id"]}")}"><b>{_h(f["name"])}</b></a>'
            f'<div class="k">{_h(f["place"])}{(", " + _h(f["country"])) if f["country"] and f["country"] not in (f["place"] or "") else ""}</div></td>'
            f'<td class="n">{_h(f["start_date"])}<div class="k">{f["days"]} day(s)</div></td>'
            f'<td class="n">{f["n_reports"]}<div class="k">{f["n_incidents"]} incident(s)</div></td>'
            f'<td>{_kind(f["kind"])}<div class="k">{srcs}</div>{wide}</td>'
            f'<td class="n" title="reports against the expected count for this place and these days">×{f["ratio"]:.0f}'
            f'<div class="k">exp. {f["expected"]:.1f}</div></td>'
            f'<td class="k">{_co(st.get("coincidences", []))}</td></tr>')
    sens = notes.get("sensitivity") or {}
    body = f"""
<h1>Flaps</h1>
<p class="lead">Bursts of reports close in place and time, each tested against the same place's usual rate. {len(flaps)}
flaps among {run['n_points']:,} reports that have a full date and a precise place ({kinds.get('multi-source', 0)}
multi-source, {kinds.get('single source', 0)} single-source, {kinds.get('one document', 0)} from one document).
Built {run['created_at']:%d %b %Y %H:%M}.</p>
<p class="k" style="margin:0">Most of these reports are NUFORC self-reports (US, 1974–2023), so most flaps are
American and single-source. A single-source flap may be a real local burst or that source's intake; a high
"source-wide" figure means the source's whole intake jumped those days, which usually points to something seen
from far away (a launch, a fireball) or to how the source took reports in. Coincidences are listed, not claimed as
explanations.</p>
{_legend()}
<div class="panel"><h2>Where</h2>{_map(p, flaps)}</div>
<div class="panel"><h2>When</h2><p class="k" style="margin:2px 0 6px">Flaps per year by kind. The rise after
1995 follows NUFORC's intake, not necessarily the sky.</p>{_timeline(p, flaps)}</div>
<div class="panel"><h2>All flaps, largest first</h2>
<table><tr><th>Flap (named by the model from its places, dates and reports)</th><th>Start</th><th>Reports</th>
<th>Kind · sources</th><th>Excess</th><th>Coincides with</th></tr>{''.join(rows)}</table></div>
<details class="panel"><summary>Method</summary>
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
        rows.append(f'<tr><td class="n">{_h(r["date"])}{"<div class=k>typical</div>" if r["id"] in typical else ""}</td>'
                    f'<td>{_h(", ".join(x for x in (r["location"], r["region"]) if x))}<div class="k">{_h(r["coll"])}</div></td>'
                    f'<td class="summary">{_h((r["summary"] or "")[:320])}<div class="k">'
                    f'<a href="{p.q("/atlas", s=r["id"])}">case card</a> · '
                    f'<a href="{p.q(f"/doc/{r["document_id"]}", p=r["page_idx"], s=r["id"])}">page</a> · {_h(v)}</div></td>'
                    f'<td>{_h(r["shape"] or "")}</td></tr>')
    co = st.get("coincidences", [])
    co_html = ("<ul class='co'>" + "".join(
        f"<li><b>{_h(c['kind'])}</b>: {_h(c['what'])}"
        + (f" · {_h(c['km'])} km away" if c.get("km") is not None else "")
        + (f" · {_h(c['when'])}" if c.get("when") else "") + (f" · {_h(c['note'])}" if c.get("note") else "")
        + "</li>" for c in co) + "</ul>") if co else "<p class='k'>None found among the checks listed in the method.</p>"
    wide = (f"; the source's whole intake over these days was {f['source_wide']:.1f}× its usual rate"
            if f["source_wide"] else "")
    body = f"""
<h1>{_h(f['name'])}</h1>
<p class="lead">{_h(f['description'])}</p>
<p class="k" style="margin:0">{_h(f['start_date'])} to {_h(f['end_date'])} ({f['days']} day(s)) · around
{_h(f['place'])} (90% of reports within {f['radius_km']:.0f} km) · {_kind(f['kind'])} · named by {_h(f['named_by'])}</p>
<p class="k" style="margin:0"><a href="{p.q('/atlas', flap=f['id'])}">show on the atlas</a> (press play there, window
"1 year", to watch it) · <a href="{p.q('/flaps')}">all flaps</a></p>
<div class="panel"><table>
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
<div class="panel"><h2>Coincides with</h2><p class="k" style="margin:2px 0 4px">Listed because they happened near this
place and time. A coincidence is not an explanation; read the reports.</p>{co_html}</div>
<div class="panel"><h2>Reports</h2><p class="k">Ten most typical (nearest the flap's centre in place and time) are marked.</p>
<table><tr><th>Date</th><th>Place · source</th><th>Summary</th><th>Shape</th></tr>{''.join(rows)}</table></div>"""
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
        return HTMLResponse(index_html(Pages(env, request.query_params["t"]), run, rows), headers=env.headers)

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
