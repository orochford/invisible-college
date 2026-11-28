"""Web UI: which unexplained reports resemble explained ones (dixie/resemblance.py); rendered on the server.

GET /resemblance                      method, cross-validation per source, calibration, what drives each family
GET /resemblance/list/resembles       unexplained / insufficient-data reports, most like explained ones first
GET /resemblance/list/mislabel        explained reports that look unlike their stated explanation
Both lists take ?fam=<family> (and ?o= offset). Each report links to its atlas case card, its page and the review
queue (/review?s=).
"""
from __future__ import annotations

import html
from urllib.parse import urlencode

PAGE = ("resemblance", "Resembles explained", "Unexplained reports that look like explained ones, and explained ones that don't.")
PAGE_SIZE = 100


def _h(v) -> str:
    return html.escape("" if v is None else str(v))


def _band(p: float) -> str:
    """Colour of a probability bar: likely (≥ 0.7), possible (≥ 0.5), weak."""
    return "hi" if p >= 0.7 else "mid" if p >= 0.5 else "lo"


def _pct(v) -> str:
    return "—" if v is None else f"{100 * v:.0f}%"


CSS = """
main { max-width: 1180px; margin: 0 auto; padding: 22px 16px 48px; display: grid; gap: 16px;
  grid-template-columns: minmax(0, 1fr) } main > * { min-width: 0 }
.tw { overflow-x: auto } .caveat { background: var(--surface); border: 1px solid var(--rule);
  border-left: 4px solid var(--accent-2); border-radius: 6px; padding: 10px 14px; font-size: 13.5px; color: var(--ink-2) }
.caveat p { margin: 0; max-width: 100ch } .caveat summary { cursor: pointer; color: var(--accent); margin-top: 4px }
.panel.g-list { border-top: 3px solid var(--hue-2) } .panel.g-eval { border-top: 3px solid var(--hue-3) }
.panel.g-why { border-top: 3px solid var(--hue-4) }
.chips a.strong { border-color: var(--ok); color: var(--ok) }
.pbar i.hi { background: var(--ok) } .pbar i.mid { background: var(--warn) } .pbar i.lo { background: var(--ink-3) }
h1 { margin: 0; font-size: 24px } h2 { margin: 6px 0 0; font-size: 17px } h3 { margin: 0; font-size: 14px }
.k { font-size: 12.5px; color: var(--ink-3) } .lead { margin: 0; color: var(--ink-2); max-width: 78ch }
.panel { background: var(--surface); border: 1px solid var(--rule); border-radius: 6px; padding: 12px 14px }
.warn { border-left: 3px solid var(--warn) }
table { border-collapse: collapse; width: 100% }
th, td { text-align: left; padding: 6px 8px; border-bottom: 1px solid var(--rule); vertical-align: top }
th { font-size: 12px; text-transform: uppercase; letter-spacing: .04em; color: var(--ink-2) }
td.n { text-align: right; font-variant-numeric: tabular-nums; white-space: nowrap }
.cols { display: grid; grid-template-columns: repeat(auto-fill, minmax(300px, 1fr)); gap: 14px }
.chips { display: flex; flex-wrap: wrap; gap: 6px } .chips a { font-size: 12.5px; border: 1px solid var(--rule);
  border-radius: 12px; padding: 1px 9px; text-decoration: none } .chips a.on { border-color: var(--accent); font-weight: 600 }
.summary { max-width: 62ch } .nb { font-size: 12.5px; color: var(--ink-2); margin: 4px 0 0 0; padding-left: 16px }
.nb li { margin: 2px 0 }
.feat { font-size: 12px; color: var(--ink-2) }
.pbar { display: inline-block; width: 70px; height: 9px; background: var(--rule); border-radius: 3px; overflow: hidden;
  vertical-align: middle } .pbar i { display: block; height: 100%; background: var(--accent) }
svg.cal { width: 100%; max-width: 360px; height: auto } svg.cal text { font: 10.5px sans-serif; fill: var(--ink-2) }
nav.pager { display: flex; gap: 12px }
a:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px }
"""


class Pages:
    def __init__(self, env, token: str):
        self.env, self.t = env, token

    def q(self, path: str, **kw) -> str:
        """A link, escaped for use inside an HTML attribute."""
        return _h(f"{path}?{urlencode({'t': self.t, **{k: v for k, v in kw.items() if v not in (None, '')}})}")

    def shell(self, title: str, body: str) -> str:
        from .pageview import STYLE
        from .web_nav import TOPBAR_CSS, topbar
        extra = (f'<a href="{self.q("/resemblance")}" style="font-size:13px;opacity:.85;padding:3px 4px;white-space:nowrap">Overview</a>'
                 f'<a href="{self.q("/families")}" style="font-size:13px;opacity:.85;padding:3px 4px;white-space:nowrap">Report families</a>')
        bar = topbar(self.t, "Resembles explained", active="resemblance", extra=extra, site=self.env.title)
        return self.env.skeleton(f"<title>{_h(title)} · {_h(self.env.title)}</title><style>{STYLE}{CSS}</style>"
                                 f"{TOPBAR_CSS}{bar}<main>{body}</main>")

    def links(self, sid: int, doc, page) -> str:
        out = [f'<a href="{self.q("/atlas", s=sid)}">case card</a>']
        if doc:
            out.append(f'<a href="{self.q(f"/doc/{doc}", p=page, s=sid)}">page</a>')
        out.append(f'<a href="{self.q("/review", s=sid)}">review</a>')
        return " · ".join(out)


CAVEAT = ("<div class='caveat'><p><b>This ranks reports for a person to look at; it decides nothing.</b> A high "
          "score means \"looks like explained reports\", nothing more.</p><details><summary>Why, and what the "
          "scores can't tell you</summary><p>The model learns "
          "what reports that a source explained have in common, and how they differ from reports it left unexplained. "
          "Those records carry selection effects: which cases got investigated, by whom, to what standard, and how "
          "much the report says. Sources differ (GEIPAN investigates and grades every case; Blue Book's labels were "
          "shaped by policy; books mostly retell cases that stayed unexplained). Words that describe a cause are part "
          "of the description, so a report that mentions Venus will look like reports explained as Venus.</p>"
          "</details></div>")


def _cal_svg(bins: list[dict]) -> str:
    if not bins:
        return ""
    W, H, M = 320, 220, 34
    x = lambda v: M + v * (W - M - 10)
    y = lambda v: H - M - v * (H - M - 10)
    pts = []
    for b in bins:
        r = 2 + min(8, b["n"] ** 0.5 / 4)
        pts.append(f'<circle cx="{x(b["predicted"]):.1f}" cy="{y(b["observed"]):.1f}" r="{r:.1f}" '
                   f'fill="var(--accent)" fill-opacity=".75"><title>predicted {b["predicted"]:.2f}, observed '
                   f'{b["observed"]:.2f}, {b["n"]} reports</title></circle>')
    return (f'<svg class="cal" viewBox="0 0 {W} {H}" role="img" aria-label="Calibration: predicted against observed '
            f'share explained, out of fold"><line x1="{x(0)}" y1="{y(0)}" x2="{x(1)}" y2="{y(1)}" stroke="var(--rule)" '
            f'stroke-dasharray="4 3"/><line x1="{x(0)}" y1="{y(0)}" x2="{x(1)}" y2="{y(0)}" stroke="var(--ink-3)"/>'
            f'<line x1="{x(0)}" y1="{y(0)}" x2="{x(0)}" y2="{y(1)}" stroke="var(--ink-3)"/>'
            f'<text x="{x(0.5)}" y="{H - 6}" text-anchor="middle">predicted share explained</text>'
            f'<text x="10" y="{y(0.5)}" transform="rotate(-90 10 {y(0.5)})" text-anchor="middle">observed</text>'
            f'<text x="{x(0)}" y="{y(0) + 14}" text-anchor="middle">0</text><text x="{x(1)}" y="{y(0) + 14}" '
            f'text-anchor="middle">1</text>{"".join(pts)}</svg>')


def _metrics_table(m: dict) -> str:
    rows = []
    for label, block in [("all sources (grouped CV)", (m.get("grouped_cv") or {}).get("all") or {})] + \
            [(f"{s} (grouped CV)", b) for s, b in ((m.get("grouped_cv") or {}).get("by_source") or {}).items()] + \
            [(f"{s} (trained on the other sources)", b) for s, b in (m.get("leave_one_source_out") or {}).items()]:
        if not block or not block.get("n"):
            continue
        rows.append(f"<tr><td>{_h(label)}</td><td class='n'>{block['n']:,}</td><td class='n'>{_pct(block.get('accuracy'))}"
                    f"</td><td class='n'>{block.get('macro_f1', '—')}</td><td class='n'>"
                    f"{block.get('auc_explained_vs_unexplained', '—')}</td><td class='n'>{block.get('brier_explained', '—')}"
                    f"</td></tr>")
    return ("<table><tr><th>Tested on</th><th>Reports</th><th title='share whose class (family or unexplained) the "
            "model got right'>Accuracy</th><th title='mean F1 over classes: rewards getting rare families right'>"
            "Macro F1</th><th title='how well p(explained) separates explained from unexplained; 0.5 = chance'>AUC "
            "explained/unexplained</th><th title='mean squared error of p(explained); lower is better'>Brier</th></tr>"
            + "".join(rows) + "</table>")


def index_html(p: Pages, run: dict | None, counts: list[dict], mis_counts: list[dict]) -> str:
    head = ("<h1>Resembles explained</h1><p class='lead'>Unexplained reports that look like reports a source did "
            "explain (a balloon, a planet, a satellite…), and explained reports that don't look like their stated "
            "explanation: candidates for a second look.</p>" + CAVEAT)
    if not run:
        return p.shell("Resembles explained", head + "<div class='panel'>Not built yet: run <code>invisible-college "
                       "resemblance --train</code>.</div>")
    pr, m = run["params"], run["metrics"]
    sizes = pr.get("sizes") or {}
    fams = sorted({f for s in sizes.values() for f in s})
    size_rows = "".join(f"<tr><td>{_h(f)}</td>" + "".join(f"<td class='n'>{sizes[s].get(f, 0):,}</td>" for s in sizes)
                        + "</tr>" for f in fams)
    size_tab = ("<table><tr><th>Class</th>" + "".join(f"<th>{_h(s)}</th>" for s in sizes) + "</tr>" + size_rows
                + "</table>")
    imp = run.get("importances") or {}
    imp_html = "".join(f"<div class='panel'><h3>{_h(c)}</h3><ol class='feat'>" + "".join(
        f"<li>{_h(x['label'])} <span class='k'>{x['weight']:+.2f}</span></li>" for x in v[:10]) + "</ol></div>"
        for c, v in sorted(imp.items()))
    chips = lambda which, cs: "<div class='chips'>" + "".join(
        f"<a class='{'strong' if c['strong'] else ''}' href='{p.q(f'/resemblance/list/{which}', fam=c['family'])}'>{_h(c['family'])} · {c['strong']:,} "
        f"of {c['n']:,}</a>" for c in cs) + "</div>"
    weak = [(s_, b.get("auc_explained_vs_unexplained")) for s_, b in (m.get("leave_one_source_out") or {}).items()
            if b.get("auc_explained_vs_unexplained") is not None and b["auc_explained_vs_unexplained"] < 0.75]
    warn = ("<div class='panel warn'><b>What is learned from one source barely carries over to another</b> "
            "(trained on the other sources: " + "; ".join(f"{_h(s_)} AUC {a:.2f}" for s_, a in weak) +
            ", where 0.5 is chance). The scores reflect how each source words and explains its own reports; read "
            "them within a source, not across sources.</div>") if weak else ""
    body = head + warn + f"""
<div class="panel g-list"><h2>Lists</h2>
<p><a href="{p.q('/resemblance/list/resembles')}"><b>Unexplained and insufficient-data reports that resemble explained
ones</b></a>: {sum(c['n'] for c in counts):,} scored. By the family they most resemble (count with p ≥ 0.5 of all):</p>
{chips('resembles', counts)}
<p><a href="{p.q('/resemblance/list/mislabel')}"><b>Explained reports that look unlike their stated explanation</b></a>:
{sum(c['n'] for c in mis_counts):,} (out-of-fold p of the stated family under {_h(pr.get('mislabel_rule', ''))}).</p>
{chips('mislabel', mis_counts)}</div>
<div class="panel g-eval"><h2>How well it works</h2>
<p class="lead">Out-of-fold: every report is predicted by a model that never saw it, and folds are grouped by incident
so retellings of one incident don't sit on both sides. "Trained on the other sources" tests whether what was
learned carries over to a source the model never saw.</p><div class="tw">{_metrics_table(m)}</div>
<div class="cols"><div><h3>Calibration (out of fold)</h3>{_cal_svg(m.get('calibration') or [])}
<p class="k">Dots on the dashed line: when the model says 70% explained, about 70% were. Dot size: reports.</p></div>
<div><h3>Training reports by source and class</h3><div class="tw">{size_tab}</div><p class="k">Families with fewer than
{pr.get('min_class')} reports joined "other": {_h(', '.join(pr.get('merged_into_other') or []) or 'none')}.</p></div></div></div>
<div class="panel g-why"><h2>What pushes a report toward each class</h2><p class="lead">The largest weights of the model,
per class. Words are from the description; fields are shape, time, duration, sensors, sky and context checks,
country, decade and source.</p><div class="cols">{imp_html}</div></div>
<details class="panel"><summary>Method</summary><p>{_h(pr.get('model'))}. Features: {_h(pr.get('features'))}.
Evaluation: {_h(pr.get('cv'))}. Unexplained reports that were in the training set are scored out of fold. Neighbours
are the three most similar explained reports of the same family (cosine similarity on the same features). Run
{run['id']}, {run['created_at']:%Y-%m-%d %H:%M}, model {_h(run['model_version'])}, trained on {run['n_train']:,}
reports in {run['seconds']:.0f} s.</p></details>"""
    return p.shell("Resembles explained", body)


def list_html(p: Pages, which: str, fam: str, total: int, rows: list[dict], offset: int, counts: list[dict]) -> str:
    title = ("Unexplained reports that resemble explained ones" if which == "resembles"
             else "Explained reports that look unlike their stated explanation")
    chips = "<div class='chips'>" + f"<a class='{'on' if not fam else ''}' href='{p.q(f'/resemblance/list/{which}')}'>all</a>" + \
        "".join(f"<a class='{'on' if fam == c['family'] else ''}' href='{p.q(f'/resemblance/list/{which}', fam=c['family'])}'>"
                f"{_h(c['family'])} ({c['n']:,})</a>" for c in counts) + "</div>"
    out = []
    for r in rows:
        feats = ", ".join(_h(f["label"]) for f in r["top_features"][:5]) or "—"
        nbs = "".join(
            f"<li><a href='{p.q('/atlas', s=nb['id'])}'>{_h(nb.get('date') or 'undated')}</a> · {_h(nb.get('place') or '')}"
            f" · <i>{_h(nb.get('explanation') or nb['family'])}</i> · {_h((nb.get('summary') or '')[:140])} "
            f"<span class='k'>({_h(nb.get('coll'))}, similarity {nb['similarity']:.2f})</span></li>"
            for nb in r["neighbours"])
        stated = (f"stated: <b>{_h(r['stated'])}</b>" + (f" ({_h(r['explanation'])})" if r.get("explanation") else ""))
        out.append(
            f"<tr><td class='n'>{_h(r['date'] or r['year'] or 'undated')}</td>"
            f"<td>{_h(', '.join(x for x in (r['location'], r['country']) if x))}<div class='k'>{_h(r['coll'])}</div></td>"
            f"<td class='summary'>{_h((r['summary'] or '')[:360])}<div class='k'>{stated} · "
            f"{p.links(r['id'], r['document_id'], r['page_idx'])}</div>"
            f"<div class='feat'>pushed by: {feats}</div>"
            + (f"<details><summary class='k'>most similar explained reports</summary><ul class='nb'>{nbs}</ul></details>"
               if nbs else "") +
            f"</td><td>{_h(r['family'])}</td><td class='n'><span class='pbar'><i class='{_band(r['p'])}' "
            f"style='width:{100 * r['p']:.0f}%'></i>"
            f"</span> {r['p']:.2f}</td></tr>")
    pager = []
    if offset > 0:
        pager.append(f"<a href='{p.q(f'/resemblance/list/{which}', fam=fam, o=max(0, offset - PAGE_SIZE))}'>← previous</a>")
    if offset + PAGE_SIZE < total:
        pager.append(f"<a href='{p.q(f'/resemblance/list/{which}', fam=fam, o=offset + PAGE_SIZE)}'>next →</a>")
    head = ("<th>Resembles</th><th title='model probability of that family'>p</th>" if which == "resembles"
            else "<th>Looks like</th><th title='out-of-fold probability of that class'>p</th>")
    body = (f"<h1>{_h(title)}</h1>{CAVEAT}{chips}<p class='k'>{total:,} report(s){' in ' + _h(fam) if fam else ''}; "
            f"showing {offset + 1 if rows else 0}–{offset + len(rows)}, highest first.</p>"
            f"<div class='tw'><table><tr><th>Date</th><th>Place · source</th><th>Report</th>{head}</tr>{''.join(out)}"
            f"</table></div>"
            f"<nav class='pager'>{''.join(pager)}</nav>")
    return p.shell(title, body)


def routes(env) -> list:
    from starlette.responses import HTMLResponse, PlainTextResponse
    from starlette.routing import Route
    from . import resemblance as rs

    async def index(request):
        if not env.authorized(request):
            return env.denied()
        repo = await env.repo()
        run = await rs.latest_run(repo)
        counts = await rs.family_counts(repo, "resembles") if run else []
        mis = await rs.family_counts(repo, "mislabel") if run else []
        return HTMLResponse(index_html(Pages(env, request.query_params["t"]), run, counts, mis), headers=env.headers)

    async def lists(request):
        if not env.authorized(request):
            return env.denied()
        which = request.path_params["which"]
        if which not in ("resembles", "mislabel"):
            return PlainTextResponse("no such list", 404)
        qp = request.query_params
        try:
            off = max(0, int(qp.get("o", 0)))
        except ValueError:
            off = 0
        fam = (qp.get("fam") or "")[:80]
        repo = await env.repo()
        total, rows = await rs.ranked(repo, which, fam, "", PAGE_SIZE, off)
        counts = await rs.family_counts(repo, which)
        return HTMLResponse(list_html(Pages(env, qp["t"]), which, fam, total, rows, off, counts), headers=env.headers)

    return [Route("/resemblance", index), Route("/resemblance/list/{which}", lists)]
