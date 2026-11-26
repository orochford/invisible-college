"""Web UI: report families (dixie/families.py), rendered on the server; no scripts.

GET /families                     the families: a map, then each with its size, sources, verdicts and terms
GET /families/<id>                one family: what it holds and its reports, most typical first (?o= offset)
GET /families/list/outliers       reports that fit no family well (furthest from their family's centre first)
GET /families/list/resembles      unexplained reports deep inside mostly explained families
The atlas takes ?fam=<id> (and &fl=outliers|resembles) to show a family's reports, or a list's.
"""
from __future__ import annotations

import html
from urllib.parse import urlencode

PAGE = ("families", "Report families", "Reports grouped by what they describe, with the reports that resemble "
        "explained ones and the ones that fit no group")

SOURCES = ["Project Blue Book", "GEIPAN", "Documents and books", "NUFORC (self-reported)"]
SOURCE_COLOR = {"Project Blue Book": "#2a78d6", "GEIPAN": "#6250d6", "Documents and books": "#e87ba4",
                "NUFORC (self-reported)": "#b9b8b1"}
VERDICTS = ["explained", "insufficient data", "unexplained", "not stated"]
VERDICT_COLOR = {"explained": "#1baf7a", "insufficient data": "#eda100", "unexplained": "#eb6834",
                 "not stated": "#d9d8d2"}
PAGE_SIZE = 200


def _h(v) -> str:
    return html.escape("" if v is None else str(v))


CSS = """
main { max-width: 1180px; margin: 0 auto; padding: 22px 16px 48px; display: grid; gap: 16px }
h1 { margin: 0; font-size: 24px } h2 { margin: 6px 0 0; font-size: 17px }
.k { font-size: 12.5px; color: var(--ink-3) } .lead { margin: 0; color: var(--ink-2); max-width: 75ch }
.panel { background: var(--surface); border: 1px solid var(--rule); border-radius: 6px; padding: 12px 14px }
table { border-collapse: collapse; width: 100% }
th, td { text-align: left; padding: 6px 8px; border-bottom: 1px solid var(--rule); vertical-align: top }
th { font-size: 12px; text-transform: uppercase; letter-spacing: .04em; color: var(--ink-2) }
td.n { text-align: right; font-variant-numeric: tabular-nums; white-space: nowrap }
.bar { display: flex; height: 12px; width: 180px; border-radius: 3px; overflow: hidden; background: var(--rule) }
.bar i { display: block; height: 100% }
.legend { display: flex; flex-wrap: wrap; gap: 4px 14px; font-size: 12.5px; color: var(--ink-2) }
.legend span { display: inline-flex; gap: 5px; align-items: center } .legend b { width: 10px; height: 10px; border-radius: 2px; display: inline-block }
.terms { font-size: 12.5px; color: var(--ink-2) } .terms code { font-size: 11.5px; background: var(--paper); padding: 0 3px; border-radius: 3px }
svg.map { width: 100%; height: auto; display: block } svg.map a:focus-visible circle { stroke: var(--accent); stroke-width: 3 }
svg.map text { font: 10.5px "Helvetica Neue", Arial, sans-serif; fill: var(--ink-2); pointer-events: none }
.flag { font-size: 11.5px; border: 1px solid var(--rule); border-radius: 9px; padding: 0 6px; white-space: nowrap }
.summary { max-width: 70ch }
details summary { cursor: pointer; font-weight: 600 }
nav.pager { display: flex; gap: 12px }
a:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px }
tr.kind td { background: var(--paper); font-weight: 600; border-top: 2px solid var(--rule) }
tr.kind td .k { font-weight: 400 }
.stab { font-size: 11px; border-radius: 9px; padding: 0 6px; border: 1px solid var(--rule); white-space: nowrap }
.stab.hi { color: #2e8b57; border-color: #2e8b57 } .stab.lo { color: #b03a2e; border-color: #b03a2e }
svg.tl { width: 100%; height: auto; display: block } svg.tl rect { fill: var(--accent) } svg.tl rect.base { fill: var(--rule) }
svg.tl text { font: 10px "Helvetica Neue", Arial, sans-serif; fill: var(--ink-3) }
.sig { margin: 4px 0 } .sig b { font-weight: 600 } .sig.notable { color: #8a5a00 }
.nb { margin: 4px 0 0 0; padding-left: 16px; font-size: 12.5px } .nb li { margin: 2px 0 }
"""


def _bar(counts: dict, order: list[str], colors: dict, label: str) -> str:
    total = sum(counts.get(k, 0) for k in order) or 0
    if not total:
        return '<span class="k">—</span>'
    segs = "".join(f'<i style="width:{100 * counts.get(k, 0) / total:.2f}%;background:{colors[k]}" '
                   f'title="{_h(k)}: {counts.get(k, 0):,} ({100 * counts.get(k, 0) / total:.0f}%)"></i>'
                   for k in order if counts.get(k, 0))
    text = ", ".join(f"{k} {100 * counts.get(k, 0) / total:.0f}%" for k in order if counts.get(k, 0))
    return f'<div class="bar" role="img" aria-label="{_h(label)}: {_h(text)}">{segs}</div>'


def _legend(order: list[str], colors: dict) -> str:
    return '<div class="legend">' + "".join(f'<span><b style="background:{colors[k]}"></b>{_h(k)}</span>'
                                            for k in order) + "</div>"


def _readable(t: str) -> str:
    for a, b in (("shape_", "shape: "), ("part_", "part of day: "), ("dur_", "duration: "), ("obj_", "objects: "),
                 ("sensor_", "sensor: ")):
        if t.startswith(a):
            return b + t[len(a):].replace("_", " ")
    return t


def _stab(v) -> str:
    if v is None:
        return ""
    cls = "hi" if v >= .6 else "lo" if v < .35 else ""
    word = "robust" if v >= .6 else "unstable" if v < .35 else "fairly stable"
    return (f'<span class="stab {cls}" title="comes back {100 * v:.0f}% the same when refitted with other random '
            f'seeds (best overlap, averaged)">{word} {100 * v:.0f}%</span>')


def _chart(counts: dict, keys: list, label, width: int = 560, height: int = 90, tick=None) -> str:
    """Bars for counts over keys (years, months, hours), server-drawn; tick(k) gives the label shown under a bar."""
    vals = [counts.get(str(k), 0) for k in keys]
    top = max(vals) or 1
    n = len(keys)
    bw = width / max(1, n)
    bars, ticks = [], []
    for i, (k, v) in enumerate(zip(keys, vals)):
        h = (height - 16) * v / top
        bars.append(f'<rect x="{i * bw + .5:.1f}" y="{height - 14 - h:.1f}" width="{max(1, bw - 1):.1f}" '
                    f'height="{h:.1f}"><title>{_h(label(k))}: {v:,}</title></rect>')
        t = tick(k) if tick else None
        if t:
            ticks.append(f'<text x="{i * bw + bw / 2:.1f}" y="{height - 2}" text-anchor="middle">{_h(t)}</text>')
    total = sum(vals)
    return (f'<svg class="tl" viewBox="0 0 {width} {height}" role="img" aria-label="{total:,} dated reports">'
            + "".join(bars) + "".join(ticks) + "</svg>")


def timelines_html(st: dict) -> str:
    years = st.get("years") or {}
    if not years and not st.get("months") and not st.get("hours"):
        return '<p class="k">No dated reports.</p>'
    out = []
    if years:
        y0, y1 = max(1940, min(int(y) for y in years)), max(int(y) for y in years)
        ks = list(range(y0, y1 + 1))
        out.append("<h3 class='k'>By year</h3>" + _chart(years, ks, lambda k: str(k),
                                                         tick=lambda k: str(k) if k % 10 == 0 else None))
    mn = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"]
    if st.get("months"):
        out.append("<h3 class='k'>By month</h3>" + _chart(st["months"], list(range(1, 13)), lambda k: mn[k - 1],
                                                          width=280, tick=lambda k: mn[k - 1][0]))
    if st.get("hours"):
        out.append("<h3 class='k'>By hour (local time as reported)</h3>" + _chart(
            st["hours"], list(range(24)), lambda k: f"{k:02d}:00", width=280, tick=lambda k: str(k) if k % 6 == 0 else None))
    if st.get("top_dates"):
        out.append('<p class="k">Busiest dates: ' + ", ".join(f"{_h(d)} ({n})" for d, n in st["top_dates"]) + "</p>")
    sig = st.get("signatures") or []
    if sig:
        out.append('<div><h3 class="k">Prosaic signatures (signs to check, never verdicts)</h3>' + "".join(
            f'<div class="sig{" notable" if x["notable"] else ""}">{"<b>" if x["notable"] else ""}'
            f'{100 * x["share"]:.0f}% of its dated reports fall {_h(x["label"])}'
            f'{"</b>" if x["notable"] else ""} <span class="k">· all reports: {100 * x["baseline"]:.0f}% · '
            f'×{x["ratio"]:.1f}</span></div>' for x in sig) + "</div>")
    return "".join(out)


class Pages:
    def __init__(self, env, token: str):
        self.env, self.t = env, token

    def q(self, path: str, **kw) -> str:
        return f"{path}?{urlencode({'t': self.t, **{k: v for k, v in kw.items() if v not in (None, '')}})}"

    def shell(self, title: str, body: str) -> str:
        from .pageview import STYLE
        nav = (f'<div class="k"><a href="{self.q("/")}">← {_h(self.env.title)}</a> · '
               f'<a href="{self.q("/families")}">Report families</a> · <a href="{self.q("/trends")}">Trends</a> · '
               f'<a href="{self.q("/atlas")}">Atlas</a></div>')
        return self.env.skeleton(f"<title>{_h(title)} · {_h(self.env.title)}</title><style>{STYLE}{CSS}</style>"
                                 f"<main>{nav}{body}</main>")

    nbs: dict = {}

    def report_rows(self, rows: list[dict], show_family: bool = False) -> str:
        from .web_trends import outcome_norm, verdict
        out = []
        for r in rows:
            v = verdict(outcome_norm(r["outcome"]))
            flags = (('<span class="flag" title="far from every family centre">fits no family</span> '
                      if r["outlier"] else "")
                     + ('<span class="flag" title="unexplained, but sits deep inside a family whose adjudicated '
                        'reports are mostly explained: worth a look, not a verdict">resembles explained</span>'
                        if r["resembles_explained"] else ""))
            page = (f' · <a href="{self.q(f"/doc/{r["document_id"]}", p=r["page_idx"], s=r["id"])}">page</a>'
                    if r["document_id"] else "")
            fam = (f'<td><a href="{self.q(f"/families/{r["family_id"]}")}">{_h(r["family"])}</a></td>'
                   if show_family else "")
            out.append(f'<tr><td class="n">{_h(r["date"] or r["year"] or "undated")}</td>'
                       f'<td>{_h(", ".join(x for x in (r["location"], r["country"]) if x))}<div class="k">{_h(r["coll"])}</div></td>'
                       f'{fam}<td class="summary">{_h((r["summary"] or "")[:320])}<div class="k">'
                       f'<a href="{self.q("/atlas", s=r["id"])}">case card</a>{page} · {_h(v)}'
                       f'{(" (" + _h(r["explanation"]) + ")") if r["explanation"] and v == "explained" else ""}'
                       f'</div>{self.neighbors(r["id"])}</td><td>{flags}</td><td class="n">{r["typicality"]:.2f}</td></tr>')
        return out

    def neighbors(self, sid: int) -> str:
        from .web_trends import explanation_family
        lst = self.nbs.get(sid)
        if not lst:
            return ""
        return ('<div class="k" style="margin-top:4px">Most like these explained reports:</div><ul class="nb">' + "".join(
            f'<li><a href="{self.q("/atlas", s=n["id"])}">{_h(n["date"] or n["year"] or "undated")} · '
            f'{_h(", ".join(x for x in (n["location"], n["country"]) if x)[:50])}</a> '
            f'<span class="k">{100 * n["sim"]:.0f}% alike · explained as <b>{_h(explanation_family(n["explanation"]) or n["explanation"] or n["outcome"])}</b></span>'
            f'<div class="k">{_h((n["summary"] or "")[:160])}</div></li>' for n in lst) + "</ul>")

    def table(self, rows: list[dict], show_family: bool = False) -> str:
        head = ("<tr><th>Date</th><th>Place · source</th>" + ("<th>Family</th>" if show_family else "")
                + "<th>Summary</th><th>Flags</th><th title='1 = nearest the family's centre'>Typical</th></tr>")
        return f"<table>{head}{''.join(self.report_rows(rows, show_family))}</table>"


def _map(p: Pages, fams: list[dict]) -> str:
    if not fams:
        return ""
    W, H, M = 1100, 460, 40
    xs, ys = [f["x"] for f in fams], [f["y"] for f in fams]
    x0, x1, y0, y1 = min(xs), max(xs), min(ys), max(ys)
    sx = lambda v: M + (v - x0) / ((x1 - x0) or 1) * (W - 2 * M)
    sy = lambda v: M + (v - y0) / ((y1 - y0) or 1) * (H - 2 * M)
    big = max(f["size"] for f in fams)
    dots, labels = [], []
    for f in sorted(fams, key=lambda f: -f["size"]):
        r = 5 + 26 * (f["size"] / big) ** .5
        share = f["stats"].get("explained_share", 0)
        adj = f["stats"].get("adjudicated", 0)
        col = VERDICT_COLOR["explained"] if adj >= 30 and share >= .6 else (
            VERDICT_COLOR["unexplained"] if adj >= 30 and share < .2 else "#2a78d6")
        tip = (f"{f['name']}: {f['size']:,} reports; {adj:,} adjudicated, {100 * share:.0f}% of them explained")
        dots.append(f'<a href="{p.q(f"/families/{f["id"]}")}" aria-label="{_h(tip)}"><title>{_h(tip)}</title>'
                    f'<circle cx="{sx(f["x"]):.1f}" cy="{sy(f["y"]):.1f}" r="{r:.1f}" fill="{col}" fill-opacity=".55" '
                    f'stroke="var(--surface)" stroke-width="1.5"/></a>')
        if f["size"] >= big * .25 or len(fams) <= 20:
            labels.append(f'<text x="{sx(f["x"]):.1f}" y="{sy(f["y"]) - r - 3:.1f}" text-anchor="middle">'
                          f'{_h(f["name"][:38])}</text>')
    return (f'<svg class="map" viewBox="0 0 {W} {H}" role="group" aria-label="Map of the report families">'
            + "".join(dots) + "".join(labels) + "</svg>")


def index_html(p: Pages, run: dict | None, fams: list[dict]) -> str:
    if not run:
        return p.shell("Report families", "<h1>Report families</h1><p class='lead'>Not built yet. Run "
                       "<code>invisible-college families --rebuild</code> (a few minutes).</p>")
    params, notes = run["params"], run["notes"]
    sil = notes.get("silhouettes") or {}
    n_out = sum(f["stats"].get("n_outliers", 0) for f in fams)
    n_res = sum(f["stats"].get("n_resembles", 0) for f in fams)
    rows = []
    groups = run.get("groups") or {}
    order = sorted({f.get("group_idx") for f in fams}, key=lambda g: -(groups.get(g) or {}).get("size", 0))
    for g in order:
        members = [f for f in fams if f.get("group_idx") == g]
        gi = groups.get(g)
        if gi and len(groups) > 1:
            rows.append(f'<tr class="kind"><td colspan="6">{_h(gi["name"])} <span class="k">· {len(members)} '
                        f'famil{"y" if len(members) == 1 else "ies"} · {gi["size"]:,} reports'
                        f'{" · " + _h(gi["description"]) if gi.get("description") else ""}</span></td></tr>')
        for f in members:
            st = f["stats"]
            verdicts = {**{k: v for k, v in st.get("verdicts", {}).items()}}
            terms = [t for t in f["top_terms"]][:10]
            notable = [x for x in st.get("signatures") or [] if x.get("notable")]
            rows.append(
                f'<tr><td><a href="{p.q(f"/families/{f["id"]}")}"><b>{_h(f["name"])}</b></a> {_stab(f.get("stability"))}'
                + (f' <span class="flag" title="{_h("; ".join(x["label"] for x in notable))}">dates point to a known cause</span>'
                   if notable else "")
                + f'<div class="terms">{" · ".join(f"<code>{_h(_readable(t))}</code>" for t in terms)}</div></td>'
                f'<td class="n">{f.get("now_size") or f["size"]:,}</td>'
                f'<td>{_bar(st.get("sources", {}), SOURCES, SOURCE_COLOR, "sources")}</td>'
                f'<td>{_bar(verdicts, VERDICTS, VERDICT_COLOR, "verdicts")}<div class="k">{st.get("adjudicated", 0):,} '
                f'adjudicated{" · mostly explained" if st.get("mostly_explained") else ""}</div></td>'
                f'<td class="n">{st.get("n_outliers", 0):,}</td><td class="n">{st.get("n_resembles", 0):,}</td></tr>')
    body = f"""
<h1>Report families</h1>
<p class="lead">Reports grouped by what they describe: the words of each summary, plus its shape, part of day,
duration, number of objects and sensors. Outcomes and explanations are left out of the grouping on purpose, so a
family says what was seen, not how it was judged. {run['n_clustered']:,} of {run['n_rows']:,} reports describe
enough to place ({run['n_rows'] - run['n_clustered']:,} don't, including every Project Blue Book row: its index
holds only case number, place and verdict). Built {run['created_at']:%d %b %Y %H:%M}.</p>
<div class="panel"><h2>Two lists to review</h2>
<p class="k" style="margin:4px 0 8px">Both are prompts for a closer look, never verdicts.</p>
<p style="margin:0"><a href="{p.q('/families/list/resembles')}"><b>{n_res:,} unexplained reports resemble explained
ones</b></a>: they sit nearer the centre of a family than half its members, in a family where at least 60% of 30+
adjudicated reports were explained. · <a href="{p.q('/atlas', fam='', fl='resembles')}">on the atlas</a></p>
<p style="margin:6px 0 0"><a href="{p.q('/families/list/outliers')}"><b>{n_out:,} reports fit no family well</b></a>:
further from their family's centre than its median distance plus three median deviations. These are the unusual
descriptions. · <a href="{p.q('/atlas', fam='', fl='outliers')}">on the atlas</a></p></div>
<div class="panel"><h2>Map of the families</h2>
<p class="k" style="margin:4px 0 6px">Families placed by how similar their centres are (first two principal axes);
circle area is the number of reports. Green: mostly explained (60%+ of 30+ adjudicated); orange: under 20%
explained; blue: neither or too few adjudicated. Select a circle to open the family.</p>{_map(p, fams)}</div>
<div class="panel"><h2>{len(fams)} families in {len(groups) or len(fams)} kinds</h2>
<p class="k" style="margin:4px 0 8px">{run.get("assigned_later", 0):,} reports added since the build were placed into these
families without refitting (the counts include them). Stability: how much of each family comes back when the
clustering is refitted with other random seeds.</p>
{_legend(SOURCES, SOURCE_COLOR)}{_legend(VERDICTS, VERDICT_COLOR)}
<table><tr><th>Family (named by the model from its terms and most typical reports) · top terms</th><th>Reports</th>
<th>Sources</th><th>Verdicts</th><th>Fit no family</th><th>Resemble explained</th></tr>{''.join(rows)}</table></div>
<details class="panel"><summary>Method</summary>
<p>{_h(params.get('method'))}. k = {run['k']} {_h(params.get('k_chosen_by') or '')}
{('(silhouette ' + ', '.join(f'k={k}: {v:.3f}' for k, v in sorted(sil.items(), key=lambda kv: int(kv[0]))) + ')') if sil else ''};
seed {params.get('seed')}. Low silhouettes are normal for short free-text descriptions: families overlap, and
the boundaries are soft.</p>
<p>The centres were fitted on {notes.get('fit_rows', 0):,} reports: every non-NUFORC report plus a random
{notes.get('nuforc_in_fit', 0):,} of NUFORC's self-reports, so the 96,000 NUFORC rows don't set every centre;
then every describable report was assigned to its nearest centre. GEIPAN's French summaries are mapped onto English
terms with a fixed lexicon (words outside it are dropped), and their sentences giving GEIPAN's classification are
removed first. Kept out of the features: {_h(params.get('kept_out'))}. Names are written by the model from each
family's top terms and ten most typical reports and say only what the reports describe; a family the model
couldn't name shows its top terms instead, marked as such.</p>
<p>Reports with fewer than {params.get('min_tokens')} descriptive words aren't placed. Rebuild with
<code>invisible-college families --rebuild</code> (k with <code>--k</code>).</p></details>"""
    return p.shell("Report families", body)


def family_html(p: Pages, f: dict, total: int, rows: list[dict], offset: int, siblings: list | None = None) -> str:
    st = f["stats"]

    def kv(d: dict, n: int = 8) -> str:
        tot = sum(d.values()) or 1
        return ", ".join(f"{_h(k)} {v:,} ({100 * v / tot:.0f}%)" for k, v in list(d.items())[:n]) or "—"
    nav = []
    if offset > 0:
        nav.append(f'<a href="{p.q(f"/families/{f["id"]}", o=max(0, offset - PAGE_SIZE))}">← more typical</a>')
    if offset + PAGE_SIZE < total:
        nav.append(f'<a href="{p.q(f"/families/{f["id"]}", o=offset + PAGE_SIZE)}">less typical →</a>')
    body = f"""
<h1>{_h(f['name'])} {_stab(f.get('stability'))}</h1>
<p class="lead">{_h(f['description'])}</p>
{('<p class="k" style="margin:0">Kind: <b>' + _h(f.get('kind') or '') + '</b>' + (' · related families: ' + ' · '.join(
    f'<a href="{p.q(f"/families/{s_["id"]}")}">{_h(s_["name"])}</a>' for s_ in (siblings or [])) if siblings else '')
  + '</p>') if f.get('kind') else ''}
<p class="k" style="margin:0">{f['size']:,} reports · named by {_h(f['named_by'])} ·
<a href="{p.q('/atlas', fam=f['id'])}">all on the atlas</a> ·
<a href="{p.q('/atlas', fam=f['id'], fl='outliers')}">its {st.get('n_outliers', 0):,} that fit no family</a> ·
<a href="{p.q('/atlas', fam=f['id'], fl='resembles')}">its {st.get('n_resembles', 0):,} that resemble explained reports</a></p>
<div class="panel"><table>
<tr><th>Top terms</th><td class="terms">{" · ".join(f"<code>{_h(_readable(t))}</code>" for t in f['top_terms'])}</td></tr>
<tr><th>Sources</th><td>{_bar(st.get('sources', {}), SOURCES, SOURCE_COLOR, 'sources')}<div class="k">{kv(st.get('sources', {}))}</div></td></tr>
<tr><th>Collections</th><td class="k">{kv(st.get('collections', {}))}</td></tr>
<tr><th>Verdicts</th><td>{_bar(st.get('verdicts', {}), VERDICTS, VERDICT_COLOR, 'verdicts')}<div class="k">{kv(st.get('verdicts', {}))} ·
{st.get('adjudicated', 0):,} adjudicated, {100 * st.get('explained_share', 0):.0f}% explained{' (mostly explained)' if st.get('mostly_explained') else ''}</div></td></tr>
<tr><th>Explanations given</th><td class="k">{kv(st.get('explanations', {}))}</td></tr>
<tr><th>Decades</th><td class="k">{kv(st.get('decades', {}), 20)}</td></tr>
<tr><th>Countries</th><td class="k">{kv(st.get('countries', {}))}</td></tr>
</table></div>
<div class="panel"><h2>When</h2>{timelines_html(st)}</div>
<div class="panel"><h2>Reports, most typical first</h2>
<p class="k">{offset + 1:,}–{min(total, offset + PAGE_SIZE):,} of {total:,}. "Typical" is 1 at the family's centre and 0 at
its edge.</p>{p.table(rows)}<nav class="pager">{' '.join(nav)}</nav></div>"""
    return p.shell(f["name"], body)


def list_html(p: Pages, which: str, total: int, rows: list[dict], offset: int) -> str:
    title = {"outliers": "Reports that fit no family well",
             "resembles": "Unexplained reports that resemble explained ones"}[which]
    lead = {"outliers": "Furthest from their family's centre first. An unusual description is not evidence of "
                        "anything by itself; it is where reading the source is most worthwhile.",
            "resembles": "Each was left unexplained by its source, but sits deep inside a family whose adjudicated "
                         "reports are mostly explained. That makes it worth a second look; it does not explain it."}[which]
    nav = []
    if offset > 0:
        nav.append(f'<a href="{p.q(f"/families/list/{which}", o=max(0, offset - PAGE_SIZE))}">← previous</a>')
    if offset + PAGE_SIZE < total:
        nav.append(f'<a href="{p.q(f"/families/list/{which}", o=offset + PAGE_SIZE)}">next →</a>')
    body = (f"<h1>{_h(title)}</h1><p class='lead'>{_h(lead)}</p><p class='k' style='margin:0'>{total:,} reports · "
            f"<a href='{p.q('/atlas', fam='', fl=which)}'>all on the atlas</a></p>"
            f"<div class='panel'><p class='k'>{offset + 1 if total else 0:,}–{min(total, offset + PAGE_SIZE):,} of "
            f"{total:,}</p>{p.table(rows, show_family=True)}<nav class='pager'>{' '.join(nav)}</nav></div>")
    return p.shell(title, body)


def routes(env) -> list:
    from starlette.responses import HTMLResponse, PlainTextResponse
    from starlette.routing import Route
    from . import families as fm

    def _off(request) -> int:
        try:
            return max(0, int(request.query_params.get("o", 0)))
        except ValueError:
            return 0

    async def index(request):
        if not env.authorized(request):
            return env.denied()
        run, fams = await fm.families(await env.repo())
        return HTMLResponse(index_html(Pages(env, request.query_params["t"]), run, fams), headers=env.headers)

    async def one(request):
        if not env.authorized(request):
            return env.denied()
        try:
            fid = int(request.path_params["fid"])
        except ValueError:
            return PlainTextResponse("no such family", 404)
        repo = await env.repo()
        _, fams = await fm.families(repo)
        f = next((x for x in fams if x["id"] == fid), None)
        if f is None:
            return PlainTextResponse("no such family", 404)
        off = _off(request)
        total, rows = await fm.members(repo, family=fid, limit=PAGE_SIZE, offset=off)
        pg = Pages(env, request.query_params["t"])
        pg.nbs = await fm.neighbors(repo, [r["id"] for r in rows if r["resembles_explained"]])
        sib = [x for x in fams if x["id"] != fid and x.get("group_idx") == f.get("group_idx")]
        return HTMLResponse(family_html(pg, f, total, rows, off, sib), headers=env.headers)

    async def lists(request):
        if not env.authorized(request):
            return env.denied()
        which = request.path_params["which"]
        if which not in ("outliers", "resembles"):
            return PlainTextResponse("no such list", 404)
        off = _off(request)
        repo = await env.repo()
        total, rows = await fm.members(repo, flag=which, limit=PAGE_SIZE, offset=off)
        pg = Pages(env, request.query_params["t"])
        if which == "resembles":
            pg.nbs = await fm.neighbors(repo, [r["id"] for r in rows])
        return HTMLResponse(list_html(pg, which, total, rows, off), headers=env.headers)

    return [Route("/families", index), Route("/families/list/{which}", lists), Route("/families/{fid}", one)]
