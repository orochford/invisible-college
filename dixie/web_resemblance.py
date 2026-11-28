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
main { max-width: 1280px; margin: 0 auto; padding: 24px 24px 60px; display: grid; gap: 18px;
  grid-template-columns: minmax(0, 1fr) } main > * { min-width: 0 }
@media (max-width: 640px) { main { padding: 16px 16px 48px } }
.stat { align-content: start }
.card h2 { margin: 0 0 10px; font-size: 15px; font-weight: 600 } .card h3 { margin: 0 0 6px; font-size: 14px }
.k { font-size: 12.5px; color: var(--ink-2) } .lead { margin: 0 0 10px; color: var(--ink-2); max-width: 92ch; font-size: 13.5px }
.caveat { border-left: 3px solid var(--accent-2); font-size: 13.5px; color: var(--ink-2) }
.caveat p { margin: 0; max-width: 100ch } .caveat summary { cursor: pointer; color: var(--accent); margin-top: 4px }
.card.warn { border-left: 3px solid var(--warn) }
details.how { font-size: 13.5px; color: var(--ink-2) } details.how summary { cursor: pointer; color: var(--ink); font-weight: 600 }
details.how p { margin: 8px 0 0; max-width: 92ch }
.filters .btn { margin-left: auto } .filters select { max-width: min(100%, 320px) }
table.tbl td.n { text-align: right; font-variant-numeric: tabular-nums; white-space: nowrap; color: var(--ink-2) }
table.tbl th.n { text-align: right } table.tbl td a { text-decoration: none } table.tbl td a:hover { text-decoration: underline }
table.tbl .sub { display: block; font-size: 12px; color: var(--ink-2); margin-top: 2px }
table.tbl .sm-only { display: none }
@media (max-width: 760px) { table.tbl .sm-hide { display: none } table.tbl .sm-only { display: block }
  table.tbl th, table.tbl td { padding: 9px 8px } }
.cols { display: grid; grid-template-columns: repeat(auto-fill, minmax(min(100%, 300px), 1fr)); gap: 14px }
.cols > .card { padding: 12px 14px }
.summary { max-width: 62ch; overflow-wrap: anywhere } .nb { font-size: 12.5px; color: var(--ink-2); margin: 4px 0 0 0; padding-left: 16px } @media (min-width: 761px) { table.tbl td.summary { min-width: 360px } }
.nb li { margin: 2px 0 }
.feat { font-size: 12px; color: var(--ink-2); margin: 4px 0 0; padding-left: 20px } div.feat { padding-left: 0 }
.pbar { display: inline-block; width: 64px; height: 8px; background: var(--rule); border-radius: 4px; overflow: hidden;
  vertical-align: middle } .pbar i { display: block; height: 100%; background: var(--accent) }
.pbar i.hi { background: var(--ok) } .pbar i.mid { background: var(--warn) } .pbar i.lo { background: var(--ink-3) }
svg.cal { width: 100%; max-width: 360px; height: auto } svg.cal text { font: 10.5px sans-serif; fill: var(--ink-2) }
nav.pager { display: flex; gap: 10px; flex-wrap: wrap }
a:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px }
"""


def _stat(label: str, val, hue: str = "", sub: str = "", href: str = "") -> str:
    """A stat card; hue is g1..g4 or a status colour (ok, bad, warn)."""
    tag, attr = ("a", f' href="{href}"') if href else ("div", "")
    if hue in ("ok", "bad", "warn"):
        hue, attr = "", attr + f' style="--hue:var(--{hue})"'
    return (f'<{tag} class="stat{" " + hue if hue else ""}"{attr}><span class="lab">{_h(label)}</span>'
            f'<span class="val">{val}</span>' + (f'<span class="sub">{sub}</span>' if sub else "") + f"</{tag}>")


class Pages:
    def __init__(self, env, token: str):
        self.env, self.t = env, token

    def q(self, path: str, **kw) -> str:
        """A link, escaped for use inside an HTML attribute."""
        return _h(f"{path}?{urlencode({'t': self.t, **{k: v for k, v in kw.items() if v not in (None, '')}})}")

    def shell(self, title: str, body: str) -> str:
        from .pageview import STYLE
        from .web_nav import TOPBAR_CSS, topbar
        bar = topbar(self.t, "Resembles explained", active="resemblance", site=self.env.title)
        return self.env.skeleton(f"<title>{_h(title)} · {_h(self.env.title)}</title><style>{STYLE}{CSS}</style>"
                                 f"{TOPBAR_CSS}{bar}<main>{body}</main>")

    def views(self, on: str) -> str:
        """The view switch at the right of the page header."""
        return ('<nav class="seg" aria-label="Views">' + "".join(
            f'<a href="{self.q(path)}"{" class=on aria-current=page" if on == key else ""}>{lab}</a>' for key, path, lab in (
                ("overview", "/resemblance", "Overview"), ("resembles", "/resemblance/list/resembles", "Resemble explained"),
                ("mislabel", "/resemblance/list/mislabel", "Unlike their label"))) + "</nav>")

    def links(self, sid: int, doc, page) -> str:
        out = [f'<a href="{self.q("/atlas", s=sid)}">case card</a>']
        if doc:
            out.append(f'<a href="{self.q(f"/doc/{doc}", p=page, s=sid)}">page</a>')
        out.append(f'<a href="{self.q("/review", s=sid)}">review</a>')
        return " · ".join(out)


CAVEAT = ("<div class='card caveat'><p><b>This ranks reports for a person to look at; it decides nothing.</b> A high "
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
                    f"</td><td class='n sm-hide'>{block.get('macro_f1', '—')}</td><td class='n'>"
                    f"{block.get('auc_explained_vs_unexplained', '—')}</td><td class='n sm-hide'>{block.get('brier_explained', '—')}"
                    f"</td></tr>")
    return ("<table class='tbl'><tr><th>Tested on</th><th class='n'>Reports</th><th class='n' title='share whose class (family or unexplained) the "
            "model got right'>Accuracy</th><th class='n sm-hide' title='mean F1 over classes: rewards getting rare families right'>"
            "Macro F1</th><th class='n' title='how well p(explained) separates explained from unexplained; 0.5 = chance'>AUC "
            "explained/unexplained</th><th class='n sm-hide' title='mean squared error of p(explained); lower is better'>Brier</th></tr>"
            + "".join(rows) + "</table>")


def index_html(p: Pages, run: dict | None, counts: list[dict], mis_counts: list[dict]) -> str:
    head = ("<div class='phead'><div><h1>Resembles explained</h1><p>Unexplained reports that look like reports a source "
            "did explain (a balloon, a planet, a satellite…), and explained reports that don't look like their stated "
            f"explanation: candidates for a second look.</p></div>{p.views('overview')}</div>")
    if not run:
        return p.shell("Resembles explained", head + CAVEAT + "<div class='card'>Not built yet: run <code>invisible-college "
                       "resemblance --train</code>.</div>")
    pr, m = run["params"], run["metrics"]
    allm = (m.get("grouped_cv") or {}).get("all") or {}
    n_res, n_strong = sum(c["n"] for c in counts), sum(c["strong"] for c in counts)
    n_mis = sum(c["n"] for c in mis_counts)
    stats = ("<div class='statgrid'>"
             + _stat("Unexplained reports scored", f"{n_res:,}", "", "unexplained or insufficient data",
                     p.q("/resemblance/list/resembles"))
             + _stat("Resemble an explained family", f"{n_strong:,}", "g2", "p ≥ 0.5 for one family",
                     p.q("/resemblance/list/resembles"))
             + _stat("Unlike their stated explanation", f"{n_mis:,}", "g1", "explained reports flagged",
                     p.q("/resemblance/list/mislabel"))
             + _stat("AUC explained/unexplained", allm.get("auc_explained_vs_unexplained", "—"), "g3",
                     "out of fold, all sources; 0.5 is chance")
             + _stat("Training reports", f"{run['n_train']:,}", "", f"run {run['id']}, {run['created_at']:%d %b %Y}")
             + "</div>")
    sizes = pr.get("sizes") or {}
    fams = sorted({f for s in sizes.values() for f in s})
    size_rows = "".join(f"<tr><td>{_h(f)}</td>" + "".join(f"<td class='n'>{sizes[s].get(f, 0):,}</td>" for s in sizes)
                        + "</tr>" for f in fams)
    size_tab = ("<table class='tbl'><tr><th>Class</th>" + "".join(f"<th class='n'>{_h(s)}</th>" for s in sizes) + "</tr>"
                + size_rows + "</table>")
    imp = run.get("importances") or {}
    imp_html = "".join(f"<div class='card'><h3>{_h(c)}</h3><ol class='feat'>" + "".join(
        f"<li>{_h(x['label'])} <span class='k'>{x['weight']:+.2f}</span></li>" for x in v[:10]) + "</ol></div>"
        for c, v in sorted(imp.items()))
    by_fam: dict[str, dict] = {}
    for c in counts:
        by_fam.setdefault(c["family"], {})["res"] = c
    for c in mis_counts:
        by_fam.setdefault(c["family"], {})["mis"] = c
    fam_rows = "".join(
        f"<tr><td>{_h(f)}</td><td class='n'>"
        + (f"<a href='{p.q('/resemblance/list/resembles', fam=f)}'>{v['res']['n']:,}</a>" if v.get("res") else "—")
        + "</td><td>" + (f"<span class='pill {'ok dot' if v['res']['strong'] else 'muted'}'>{v['res']['strong']:,}</span>"
                         if v.get("res") else "")
        + "</td><td class='n'>" + (f"<a href='{p.q('/resemblance/list/mislabel', fam=f)}'>{v['mis']['n']:,}</a>"
                                   if v.get("mis") else "—") + "</td></tr>"
        for f, v in sorted(by_fam.items(), key=lambda kv: -((kv[1].get("res") or {}).get("strong") or 0)))
    weak = [(s_, b.get("auc_explained_vs_unexplained")) for s_, b in (m.get("leave_one_source_out") or {}).items()
            if b.get("auc_explained_vs_unexplained") is not None and b["auc_explained_vs_unexplained"] < 0.75]
    warn = ("<div class='card warn'><span class='pill warn dot'>Caution</span> <b>What is learned from one source barely "
            "carries over to another</b> (trained on the other sources: " + "; ".join(f"{_h(s_)} AUC {a:.2f}" for s_, a in weak) +
            ", where 0.5 is chance). The scores reflect how each source words and explains its own reports; read "
            "them within a source, not across sources.</div>") if weak else ""
    body = head + stats + CAVEAT + warn + f"""
<div class="tblwrap"><table class="tbl"><thead><tr><th>Family the reports resemble</th>
<th class="n" title="unexplained or insufficient-data reports whose closest family is this one">Unexplained scored</th>
<th title="of those, how many with p ≥ 0.5">p ≥ 0.5</th>
<th class="n" title="explained reports of this family that look unlike it (out-of-fold p of the stated family under {_h(pr.get('mislabel_rule', ''))})">Unlike their label</th></tr></thead>
<tbody>{fam_rows}</tbody></table></div>
<div class="card"><h2>How well it works</h2>
<p class="lead">Out-of-fold: every report is predicted by a model that never saw it, and folds are grouped by incident
so retellings of one incident don't sit on both sides. "Trained on the other sources" tests whether what was
learned carries over to a source the model never saw.</p><div class="tblwrap">{_metrics_table(m)}</div>
<div class="cols" style="margin-top:14px"><div><h3>Calibration (out of fold)</h3>{_cal_svg(m.get('calibration') or [])}
<p class="k">Dots on the dashed line: when the model says 70% explained, about 70% were. Dot size: reports.</p></div>
<div><h3>Training reports by source and class</h3><div class="tblwrap">{size_tab}</div><p class="k">Families with fewer than
{pr.get('min_class')} reports joined "other": {_h(', '.join(pr.get('merged_into_other') or []) or 'none')}.</p></div></div></div>
<div class="card"><h2>What pushes a report toward each class</h2><p class="lead">The largest weights of the model,
per class. Words are from the description; fields are shape, time, duration, sensors, sky and context checks,
country, decade and source.</p><div class="cols">{imp_html}</div></div>
<details class="how card"><summary>How this works</summary><p>{_h(pr.get('model'))}. Features: {_h(pr.get('features'))}.
Evaluation: {_h(pr.get('cv'))}. Unexplained reports that were in the training set are scored out of fold. Neighbours
are the three most similar explained reports of the same family (cosine similarity on the same features). Run
{run['id']}, {run['created_at']:%Y-%m-%d %H:%M}, model {_h(run['model_version'])}, trained on {run['n_train']:,}
reports in {run['seconds']:.0f} s.</p></details>"""
    return p.shell("Resembles explained", body)


def list_html(p: Pages, which: str, fam: str, total: int, rows: list[dict], offset: int, counts: list[dict]) -> str:
    title = ("Unexplained reports that resemble explained ones" if which == "resembles"
             else "Explained reports that look unlike their stated explanation")
    opts = "".join(f"<option value='{_h(c['family'])}'{' selected' if fam == c['family'] else ''}>"
                   f"{_h(c['family'])} ({c['n']:,})</option>" for c in counts)
    form = (f"<form class='filters' method='get' action='/resemblance/list/{which}'>"
            f"<input type='hidden' name='t' value='{_h(p.t)}'>"
            f"<select name='fam' aria-label='Family'><option value=''>All families</option>{opts}</select>"
            f"<button class='btn ghost'>Show</button>"
            f"<span class='k'>{total:,} report(s){' in ' + _h(fam) if fam else ''}; "
            f"showing {offset + 1 if rows else 0}–{offset + len(rows)}, highest first</span></form>")
    out = []
    for r in rows:
        feats = ", ".join(_h(f["label"]) for f in r["top_features"][:5]) or "—"
        nbs = "".join(
            f"<li><a href='{p.q('/atlas', s=nb['id'])}'>{_h(nb.get('date') or 'undated')}</a> · {_h(nb.get('place') or '')}"
            f" · <i>{_h(nb.get('explanation') or nb['family'])}</i> · {_h((nb.get('summary') or '')[:140])} "
            f"<span class='k'>({_h(nb.get('coll'))}, similarity {nb['similarity']:.2f})</span></li>"
            for nb in r["neighbours"])
        stated = (f"stated: <b>{_h(r['stated'])}</b>" + (f" ({_h(r['explanation'])})" if r.get("explanation") else ""))
        place = _h(', '.join(x for x in (r['location'], r['country']) if x))
        bar = f"<span class='pbar'><i class='{_band(r['p'])}' style='width:{100 * r['p']:.0f}%'></i></span> {r['p']:.2f}"
        out.append(
            f"<tr><td class='n sm-hide'>{_h(r['date'] or r['year'] or 'undated')}</td>"
            f"<td class='sm-hide'>{place}<span class='sub'>{_h(r['coll'])}</span></td>"
            f"<td class='summary'><span class='sub sm-only' style='margin:0 0 3px'>{_h(r['date'] or r['year'] or 'undated')} · "
            f"{place} · {_h(r['coll'])}<br><span class='pill h3'>{_h(r['family'])}</span> {bar}</span>{_h((r['summary'] or '')[:360])}<span class='sub'>{stated} · "
            f"{p.links(r['id'], r['document_id'], r['page_idx'])}</span>"
            f"<div class='feat'>pushed by: {feats}</div>"
            + (f"<details><summary class='k'>most similar explained reports</summary><ul class='nb'>{nbs}</ul></details>"
               if nbs else "") +
            f"</td><td class='sm-hide'><span class='pill h3'>{_h(r['family'])}</span></td><td class='n sm-hide'>{bar}</td></tr>")
    pager = []
    if offset > 0:
        pager.append(f"<a class='btn ghost' href='{p.q(f'/resemblance/list/{which}', fam=fam, o=max(0, offset - PAGE_SIZE))}'>← Previous</a>")
    if offset + PAGE_SIZE < total:
        pager.append(f"<a class='btn ghost' href='{p.q(f'/resemblance/list/{which}', fam=fam, o=offset + PAGE_SIZE)}'>Next →</a>")
    head = ("<th class='sm-hide'>Resembles</th><th class='n sm-hide' title='model probability of that family'>p</th>"
            if which == "resembles" else
            "<th class='sm-hide'>Looks like</th><th class='n sm-hide' title='out-of-fold probability of that class'>p</th>")
    body = (f"<div class='phead'><div><h1>{_h(title)}</h1><p>Ranked for a person to look at, highest first.</p></div>"
            f"{p.views(which)}</div>{CAVEAT}{form}"
            f"<div class='tblwrap'><table class='tbl'><thead><tr><th class='n sm-hide'>Date</th><th class='sm-hide'>Place · source</th>"
            f"<th>Report</th>{head}</tr></thead><tbody>{''.join(out)}</tbody></table></div>"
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
