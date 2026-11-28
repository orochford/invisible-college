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

PAGE = ("families", "Report families", "Reports grouped by what they describe, and the reports that fit no group.")

SOURCES = ["Project Blue Book", "GEIPAN", "Documents and books", "NUFORC (self-reported)"]
SOURCE_COLOR = {"Project Blue Book": "#2a78d6", "GEIPAN": "#6250d6", "Documents and books": "#e87ba4",
                "NUFORC (self-reported)": "#b9b8b1"}
VERDICTS = ["explained", "insufficient data", "unexplained", "not stated"]
VERDICT_COLOR = {"explained": "#1baf7a", "insufficient data": "#eda100", "unexplained": "#eb6834",
                 "not stated": "#d9d8d2"}
PAGE_SIZE = 200


def _h(v) -> str:
    return html.escape("" if v is None else str(v))


KINDS_JS = """<script>
(function () {
  function set(tb, open) { tb.classList.toggle("shut", !open);
    var b = tb.querySelector(".tog"); if (b) b.setAttribute("aria-expanded", open ? "true" : "false") }
  function fromHash() { var tb = location.hash && document.getElementById(location.hash.slice(1));
    if (tb && tb.classList.contains("kgrp")) { set(tb, true); tb.scrollIntoView() } }
  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest(".tog");
    if (b) { var tb = b.closest(".kgrp"); set(tb, tb.classList.contains("shut")); return }
    if (e.target.id === "k-open" || e.target.id === "k-shut")
      document.querySelectorAll(".kgrp").forEach(function (tb) { set(tb, e.target.id === "k-open") });
  });
  window.addEventListener("hashchange", fromHash); fromHash();
})();
</script>"""

CSS = """
main { max-width: 1280px; margin: 0 auto; padding: 24px 24px 60px; display: grid; gap: 18px;
  grid-template-columns: minmax(0, 1fr) } main > * { min-width: 0 }
@media (max-width: 640px) { main { padding: 16px 16px 48px } }
.stat { align-content: start } .stat .lab .pill { margin-left: 4px }
.card h2 { margin: 0 0 4px; font-size: 15px; font-weight: 600 } .card h2 .k { font-weight: 400 }
.h1 { --hue: var(--hue-1) } .h2 { --hue: var(--hue-2) } .h3 { --hue: var(--hue-3) } .h4 { --hue: var(--hue-4) }
.k { font-size: 12.5px; color: var(--ink-2) } .lead { margin: 0; color: var(--ink-2); max-width: 92ch }
details.how { font-size: 13.5px; color: var(--ink-2) } details.how summary { cursor: pointer; color: var(--ink); font-weight: 600 }
details.how p { margin: 8px 0 0; max-width: 92ch }
.kinds { display: flex; flex-wrap: wrap; gap: 6px; margin: 0; padding: 0; list-style: none }
.kinds a { display: inline-flex; flex-wrap: wrap; gap: 0 6px; align-items: baseline; padding: 2px 10px;
  font-size: 13px; text-decoration: none; color: var(--ink); background: var(--surface); border: 1px solid var(--rule); border-radius: 12px;
  border-left: 4px solid var(--hue) }
.kinds a:hover { border-color: var(--hue) } .kinds a span { color: var(--ink-2); font-size: 12px }
.filters .seg button { font: inherit; font-size: 13px }
.filters .push { margin-left: auto }
table.tbl td.n { text-align: right; font-variant-numeric: tabular-nums; white-space: nowrap; color: var(--ink-2) }
table.tbl th.n { text-align: right } table.tbl td a { text-decoration: none } table.tbl td a:hover { text-decoration: underline }
table.tbl .sub { display: block; font-size: 12px; color: var(--ink-2); margin-top: 2px }
table.tbl .sm-only { display: none }
@media (max-width: 760px) { table.tbl .sm-hide { display: none } table.tbl .sm-only { display: block }
  table.tbl th, table.tbl td { padding: 9px 8px } }
.fact { width: 100%; border-collapse: collapse } .fact th, .fact td { text-align: left; padding: 8px 4px;
  border-bottom: 1px solid var(--rule); vertical-align: top } .fact tr:last-child th, .fact tr:last-child td { border-bottom: 0 }
.fact th { width: 170px; font-weight: 500; color: var(--ink-2); font-size: 13px }
@media (max-width: 640px) { .fact th, .fact td { display: block; width: auto; border: 0; padding: 2px 0 }
  .fact tr { display: block; border-bottom: 1px solid var(--rule); padding: 6px 0 } }
.bar { display: flex; height: 8px; width: 160px; max-width: 100%; border-radius: 4px; overflow: hidden; background: var(--rule); margin-top: 5px }
.bar i { display: block; height: 100% }
.legend { display: flex; flex-wrap: wrap; gap: 4px 14px; font-size: 12.5px; color: var(--ink-2) }
.legend span { display: inline-flex; gap: 5px; align-items: center } .legend b { width: 10px; height: 10px; border-radius: 2px; display: inline-block }
.terms { font-size: 12.5px; color: var(--ink-2) } .terms code { font-size: 11.5px; background: var(--paper); padding: 0 3px; border-radius: 3px }
svg.map { width: 100%; height: auto; display: block } svg.map a:focus-visible circle { stroke: var(--accent); stroke-width: 3 }
svg.map text { font: 10.5px "Helvetica Neue", Arial, sans-serif; fill: var(--ink-2); pointer-events: none }
.summary { max-width: 70ch; overflow-wrap: anywhere } @media (min-width: 761px) { table.tbl td.summary { min-width: 360px } }
nav.pager { display: flex; gap: 10px; flex-wrap: wrap }
a:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px }
table.fams tr.kind td { background: var(--paper); font-weight: 600; border-left: 4px solid var(--hue); padding-top: 12px }
table.fams tr.kind td .nm { color: var(--hue); font-size: 15px } table.fams tr.kind td .k { font-weight: 400 }
table.fams tbody.kgrp:first-of-type tr.kind td { border-top: 0 }
.kgrp.shut tr:not(.kind) { display: none }
tr.kind .tog { all: unset; cursor: pointer; display: inline-flex; gap: 6px; align-items: baseline; flex-wrap: wrap }
tr.kind .tog::before { content: "▸"; color: var(--hue); font-size: 13px; transition: transform .15s; display: inline-block }
tr.kind .tog[aria-expanded="true"]::before { transform: rotate(90deg) }
tr.kind .tog:focus-visible { outline: 2px solid var(--accent-2); outline-offset: 2px }
tbody.kgrp { scroll-margin-top: 60px } tr.kind td .ds { display: block; font-weight: 400; font-size: 13px; color: var(--ink-2) }
tr[id] { scroll-margin-top: 60px }
@media (max-width: 760px) {
  table.fams, table.fams tbody { display: block } table.fams thead { display: none }
  table.fams tr { display: grid; grid-template-columns: 1fr 1fr; gap: 4px 10px; padding: 10px 12px; border-bottom: 1px solid var(--rule) }
  table.fams td { border: 0; padding: 0 } table.fams td:first-child { grid-column: 1 / -1 }
  table.fams tr.kind { padding: 0 } table.fams tr.kind td { padding: 10px 12px } table.fams td.n { text-align: left }
  table.fams td[data-l]::before { content: attr(data-l); display: block; font-size: 11px; color: var(--ink-2) } }
svg.tl { width: 100%; height: auto; display: block } svg.tl rect { fill: var(--accent) } svg.tl rect.base { fill: var(--rule) }
svg.tl text { font: 10px "Helvetica Neue", Arial, sans-serif; fill: var(--ink-3) }
.tls { display: grid; gap: 4px 24px; grid-template-columns: minmax(0, 1fr) minmax(0, 1fr) }
.tls svg.tl { max-height: 130px; max-width: 100% }
.tls > .wide { grid-column: 1 / -1 } @media (max-width: 760px) { .tls { grid-template-columns: minmax(0, 1fr) } }
.tls h3 { margin: 8px 0 4px; font-weight: 500 }
.sig { margin: 4px 0 } .sig b { font-weight: 600 } .sig.notable { color: var(--warn) }
.nb { margin: 4px 0 0 0; padding-left: 16px; font-size: 12.5px } .nb li { margin: 2px 0 }
"""


def _stat(label: str, val, hue: str = "", sub: str = "", href: str = "") -> str:
    tag, attr = ("a", f' href="{_h(href)}"') if href else ("div", "")
    return (f'<{tag} class="stat{" " + hue if hue else ""}"{attr}><span class="lab">{label}</span>'
            f'<span class="val">{val}</span>' + (f'<span class="sub">{sub}</span>' if sub else "") + f"</{tag}>")


def _bar(counts: dict, order: list[str], colors: dict, label: str) -> str:
    total = sum(counts.get(k, 0) for k in order) or 0
    if not total:
        return '<span class="k">—</span>'
    segs = "".join(f'<i style="width:{100 * counts.get(k, 0) / total:.2f}%;background:{colors[k]}" '
                   f'title="{_h(k)}: {counts.get(k, 0):,} ({100 * counts.get(k, 0) / total:.0f}%)"></i>'
                   for k in order if counts.get(k, 0))
    text = ", ".join(f"{k} {100 * counts.get(k, 0) / total:.0f}%" for k in order if counts.get(k, 0))
    return f'<div class="bar" role="img" aria-label="{_h(label)}: {_h(text)}">{segs}</div>'


def _n(n: int, word: str) -> str:
    return f"{n:,} {word}{'' if n == 1 else 's'}"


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
    cls = "ok" if v >= .6 else "bad" if v < .35 else "muted"
    word = "robust" if v >= .6 else "unstable" if v < .35 else "fairly stable"
    return (f'<span class="pill stab {cls}" title="comes back {100 * v:.0f}% the same when refitted with other random '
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
        out.append("<div class='wide'><h3 class='k'>By year</h3>" + _chart(years, ks, lambda k: str(k),
                                                         tick=lambda k: str(k) if k % 10 == 0 else None) + "</div>")
    mn = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"]
    if st.get("months"):
        out.append("<div><h3 class='k'>By month</h3>" + _chart(st["months"], list(range(1, 13)), lambda k: mn[k - 1],
                                                               width=280, tick=lambda k: mn[k - 1][0]) + "</div>")
    if st.get("hours"):
        out.append("<div><h3 class='k'>By hour (local time as reported)</h3>" + _chart(
            st["hours"], list(range(24)), lambda k: f"{k:02d}:00", width=280, tick=lambda k: str(k) if k % 6 == 0 else None)
            + "</div>")
    if st.get("top_dates"):
        out.append('<p class="k wide">Busiest dates: ' + ", ".join(f"{_h(d)} ({n})" for d, n in st["top_dates"]) + "</p>")
    sig = st.get("signatures") or []
    if sig:
        out.append('<div class="wide"><h3 class="k">Prosaic signatures (signs to check, never verdicts)</h3>' + "".join(
            f'<div class="sig{" notable" if x["notable"] else ""}">{"<b>" if x["notable"] else ""}'
            f'{100 * x["share"]:.0f}% of its dated reports fall {_h(x["label"])}'
            f'{"</b>" if x["notable"] else ""} <span class="k">· all reports: {100 * x["baseline"]:.0f}% · '
            f'×{x["ratio"]:.1f}</span></div>' for x in sig) + "</div>")
    return '<div class="tls">' + "".join(out) + "</div>"


class Pages:
    def __init__(self, env, token: str):
        self.env, self.t = env, token

    def q(self, path: str, **kw) -> str:
        return f"{path}?{urlencode({'t': self.t, **{k: v for k, v in kw.items() if v not in (None, '')}})}"

    def shell(self, title: str, body: str) -> str:
        from .pageview import STYLE
        from .web_nav import TOPBAR_CSS, topbar
        return self.env.skeleton(f"<title>{_h(title)} · {_h(self.env.title)}</title><style>{STYLE}{CSS}</style>"
                                 f"{TOPBAR_CSS}{topbar(self.t, 'Report families', active='families', site=self.env.title)}"
                                 f"<main>{body}</main>")

    def views(self, on: str) -> str:
        """The view switch at the right of the page header: the families and the two review lists."""
        return ('<nav class="seg" aria-label="Views">' + "".join(
            f'<a href="{_h(self.q(path))}"{" class=on aria-current=page" if on == key else ""}>{lab}</a>' for key, path, lab in (
                ("families", "/families", "Families"), ("outliers", "/families/list/outliers", "Fit no family"),
                ("resembles", "/families/list/resembles", "Resemble explained"))) + "</nav>")

    nbs: dict = {}

    def report_rows(self, rows: list[dict], show_family: bool = False) -> str:
        from .web_trends import outcome_norm, verdict
        out = []
        for r in rows:
            v = verdict(outcome_norm(r["outcome"]))
            flags = (('<span class="pill warn" title="far from every family centre">fits no family</span> '
                      if r["outlier"] else "")
                     + ('<span class="pill info" title="unexplained, but sits deep inside a family whose adjudicated '
                        'reports are mostly explained: worth a look, not a verdict">resembles explained</span>'
                        if r["resembles_explained"] else ""))
            page = (f' · <a href="{_h(self.q(f"/doc/{r["document_id"]}", p=r["page_idx"], s=r["id"]))}">page</a>'
                    if r["document_id"] else "")
            fam = (f'<td class="sm-hide"><a href="{_h(self.q(f"/families/{r["family_id"]}"))}">{_h(r["family"])}</a></td>'
                   if show_family else "")
            place = _h(", ".join(x for x in (r["location"], r["country"]) if x))
            when = _h(r["date"] or r["year"] or "undated")
            out.append(f'<tr><td class="n sm-hide">{when}</td>'
                       f'<td class="sm-hide">{place}<span class="sub">{_h(r["coll"])}</span></td>'
                       f'{fam}<td class="summary"><span class="sub sm-only" style="margin:0 0 3px">{when} · {place} · '
                       f'{_h(r["coll"])} · typical {r["typicality"]:.2f}</span>{_h((r["summary"] or "")[:320])}<span class="sub">'
                       f'<a href="{_h(self.q("/atlas", s=r["id"]))}">case card</a>{page} · {_h(v)}'
                       f'{(" (" + _h(r["explanation"]) + ")") if r["explanation"] and v == "explained" else ""}'
                       f'</span>{f"<span class=sm-only>{flags}</span>" if flags else ""}{self.neighbors(r["id"])}</td>'
                       f'<td class="sm-hide">{flags}</td><td class="n sm-hide">{r["typicality"]:.2f}</td></tr>')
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
        head = ("<thead><tr><th class='n sm-hide'>Date</th><th class='sm-hide'>Place · source</th>"
                + ("<th class='sm-hide'>Family</th>" if show_family else "")
                + "<th>Summary</th><th class='sm-hide'>Flags</th><th class='n sm-hide' title='1 = nearest the family's "
                  "centre'>Typical</th></tr></thead>")
        return (f"<div class='tblwrap'><table class='tbl'>{head}<tbody>{''.join(self.report_rows(rows, show_family))}"
                "</tbody></table></div>")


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
        tip = (f"{f['name']}: {f['size']:,} reports; {adj:,} with a verdict, {100 * share:.0f}% of those explained")
        dots.append(f'<a href="{_h(p.q(f"/families/{f["id"]}"))}" aria-label="{_h(tip)}"><title>{_h(tip)}</title>'
                    f'<circle cx="{sx(f["x"]):.1f}" cy="{sy(f["y"]):.1f}" r="{r:.1f}" fill="{col}" fill-opacity=".55" '
                    f'stroke="var(--surface)" stroke-width="1.5"/></a>')
        if f["size"] >= big * .25 or len(fams) <= 20:
            labels.append(f'<text x="{sx(f["x"]):.1f}" y="{sy(f["y"]) - r - 3:.1f}" text-anchor="middle">'
                          f'{_h(f["name"][:38])}</text>')
    return (f'<svg class="map" viewBox="0 0 {W} {H}" role="group" aria-label="Map of the report families">'
            + "".join(dots) + "".join(labels) + "</svg>")


def index_html(p: Pages, run: dict | None, fams: list[dict]) -> str:
    head = ("<div class='phead'><div><h1>Report families</h1><p>Reports grouped by what they describe, and the "
            f"reports that fit no group.</p></div>{p.views('families')}</div>")
    if not run:
        return p.shell("Report families", head + "<div class='card'>Not built yet. Run "
                       "<code>invisible-college families --rebuild</code> (a few minutes).</div>")
    params, notes = run["params"], run["notes"]
    sil = notes.get("silhouettes") or {}
    n_out = sum(f["stats"].get("n_outliers", 0) for f in fams)
    n_res = sum(f["stats"].get("n_resembles", 0) for f in fams)
    rows, chips = [], []
    groups = run.get("groups") or {}
    order = sorted({f.get("group_idx") for f in fams}, key=lambda g: -(groups.get(g) or {}).get("size", 0))
    n_kinds = len(groups) if len(groups) > 1 else 0
    seen: dict = {}
    kname = {}                         # display names: capitalised, and told apart when the model gave two the same name
    for g in order:
        nm = ((groups.get(g) or {}).get("name") or f"kind {g + 1}").strip()
        nm = nm[:1].upper() + nm[1:]
        seen[nm.lower()] = seen.get(nm.lower(), 0) + 1
        kname[g] = nm + (f" ({seen[nm.lower()]})" if seen[nm.lower()] > 1 else "")
    for i, g in enumerate(order):
        members = [f for f in fams if f.get("group_idx") == g]
        gi = groups.get(g)
        hue = f"h{i % 4 + 1}"
        if gi and n_kinds:
            nf = f'{len(members)} famil{"y" if len(members) == 1 else "ies"}'
            chips.append(f'<li><a class="{hue}" href="#kind-{g}">{_h(kname[g])} <span>{nf} · {gi["size"]:,} reports'
                         f'</span></a></li>')
            rows.append(f'<tbody class="kgrp shut" id="kind-{g}"><tr class="kind {hue}"><td colspan="6">'
                        f'<button type="button" class="tog" aria-expanded="false" aria-controls="kind-{g}">'
                        f'<span class="nm">{_h(kname[g])}</span>'
                        f' <span class="k">· {nf} · {gi["size"]:,} reports</span></button>'
                        f'{"<span class=ds>" + _h(gi["description"]) + "</span>" if gi.get("description") else ""}</td></tr>')
        for f in members:
            st = f["stats"]
            verdicts = {**{k: v for k, v in st.get("verdicts", {}).items()}}
            terms = [t for t in f["top_terms"]][:8]
            notable = [x for x in st.get("signatures") or [] if x.get("notable")]
            rows.append(
                f'<tr><td><a href="{_h(p.q(f"/families/{f["id"]}"))}"><b>{_h(f["name"])}</b></a> {_stab(f.get("stability"))}'
                + (f' <span class="pill warn" title="{_h("; ".join(x["label"] for x in notable))}">dates point to a known cause</span>'
                   if notable else "")
                + f'<div class="terms">{" · ".join(f"<code>{_h(_readable(t))}</code>" for t in terms)}</div></td>'
                f'<td class="n" data-l="Reports">{f.get("now_size") or f["size"]:,}</td>'
                f'<td data-l="Sources">{_bar(st.get("sources", {}), SOURCES, SOURCE_COLOR, "sources")}</td>'
                f'<td data-l="Verdicts">{_bar(verdicts, VERDICTS, VERDICT_COLOR, "verdicts")}<div class="k">{st.get("adjudicated", 0):,} '
                f'with a verdict{" · mostly explained" if st.get("mostly_explained") else ""}</div></td>'
                f'<td class="n" data-l="Fit no family">{st.get("n_outliers", 0):,}</td>'
                f'<td class="n" data-l="Resemble explained">{st.get("n_resembles", 0):,}</td></tr>')
        if gi and n_kinds:
            rows.append("</tbody>")
    nfam = f'{len(fams)} report famil{"y" if len(fams) == 1 else "ies"}'
    heading = (f"{nfam}, grouped under {n_kinds} broad kinds of report" if n_kinds else nfam)
    kinds_html = (f'<p class="k" style="margin:4px 0 0">Similar families are gathered into broad kinds of report (named '
                  f'by the model from their families\' names). Jump to a kind:</p><ul class="kinds">{"".join(chips)}</ul>'
                  if chips else "")
    atlas_res, atlas_out = _h(p.q('/atlas', fam='', fl='resembles')), _h(p.q('/atlas', fam='', fl='outliers'))
    stats = ('<div class="statgrid">'
             + _stat("Report families", f"{len(fams):,}", "g3", f"built {run['created_at']:%d %b %Y}", "#families")
             + (_stat("Broad kinds of report", f"{n_kinds}", "g2", "similar families gathered", "#families") if n_kinds else "")
             + _stat("Reports placed", f"{run['n_clustered']:,}", "g1", f"of {run['n_rows']:,}")
             + _stat("Resemble explained ones", f"{n_res:,}", "g4", "unexplained, deep in explained families",
                     p.q('/families/list/resembles'))
             + _stat("Fit no family well", f"{n_out:,}", "g4", "the unusual descriptions", p.q('/families/list/outliers'))
             + "</div>")
    body = f"""
{head}
{stats}
<div class="card"><h2>Two lists to review</h2>
<p class="k" style="margin:0 0 8px">Both are prompts for a closer look, never verdicts.
{run['n_rows'] - run['n_clustered']:,} reports describe too little to place, including every Project Blue Book row: its
index holds only case number, place and verdict.</p>
<div class="tblwrap"><table class="tbl"><tbody>
<tr><td><a href="{_h(p.q('/families/list/resembles'))}"><b>{n_res:,} unexplained reports resemble explained
ones</b></a><span class="sub">they sit nearer the centre of a family than half its members, in a family where at least 60%
of 30+ reports with a verdict were explained</span></td><td class="n"><a class="btn ghost" href="{atlas_res}">On the atlas</a></td></tr>
<tr><td><a href="{_h(p.q('/families/list/outliers'))}"><b>{n_out:,} reports fit no family well</b></a><span class="sub">further
from their family's centre than its median distance plus three median deviations: the unusual descriptions</span></td>
<td class="n"><a class="btn ghost" href="{atlas_out}">On the atlas</a></td></tr></tbody></table></div></div>
<div class="card"><h2>Map of the families</h2>
<p class="k" style="margin:0 0 6px">Families placed by how similar their centres are (first two principal axes);
circle area is the number of reports. <b style="color:{VERDICT_COLOR['explained']}">Green</b>: mostly explained (60%+ of
30+ reports with a verdict); <b style="color:{VERDICT_COLOR['unexplained']}">orange</b>: under 20% explained;
<b style="color:#2a78d6">blue</b>: neither, or too few verdicts. Select a circle to open the family.</p>{_map(p, fams)}</div>
<div class="phead" id="families" style="margin-top:6px"><div><h1 style="font-size:18px">{_h(heading)}</h1>
<p>Each family is named by the model from its top terms and most typical reports.</p></div></div>
{('<div class="filters"><ul class="kinds" aria-label="Jump to a kind">' + "".join(chips) + '</ul></div>') if chips else ''}
<div class="filters">{_legend(SOURCES, SOURCE_COLOR)}{_legend(VERDICTS, VERDICT_COLOR)}
{'<span class="seg push" role="group" aria-label="Kinds"><button type="button" id="k-open">Open all kinds</button><button type="button" id="k-shut">Close all</button></span>' if n_kinds else ''}</div>
<div class="tblwrap"><table class="tbl fams"><thead><tr class="hd"><th>Family · top terms</th><th class="n">Reports</th>
<th>Sources</th><th>Verdicts</th><th class="n">Fit no family</th><th class="n">Resemble explained</th></tr></thead>{''.join(rows)}</table></div>
{KINDS_JS}
<details class="how card"><summary>How this works</summary>
<p>Reports are grouped by what they describe: the words of each summary, plus its shape, part of day,
duration, number of objects and sensors. Outcomes and explanations are left out of the grouping on purpose, so a
family says what was seen, not how it was judged. Similar families are gathered into broad kinds of report (named
by the model from their families' names). Reports added since the build are placed into these families without
refitting ({run.get("assigned_later", 0):,} so far; the counts include them). Stability: how much of a family comes
back when the clustering is refitted with other random seeds.</p>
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
        nav.append(f'<a class="btn ghost" href="{_h(p.q(f"/families/{f["id"]}", o=max(0, offset - PAGE_SIZE)))}">← More typical</a>')
    if offset + PAGE_SIZE < total:
        nav.append(f'<a class="btn ghost" href="{_h(p.q(f"/families/{f["id"]}", o=offset + PAGE_SIZE))}">Less typical →</a>')
    kind = ""
    if f.get("kind"):
        kind = ('<p class="k" style="margin:0">One of the families of the broad kind <b>' + _h(f["kind"]) + "</b>"
                + (" · other families of this kind: " + " · ".join(
                    f'<a href="{_h(p.q(f"/families/{s_["id"]}"))}">{_h(s_["name"])}</a>' for s_ in siblings) if siblings else "")
                + "</p>")
    body = f"""
<div class="phead"><div><h1>{_h(f['name'])} {_stab(f.get('stability'))}</h1><p>{_h(f['description'])}</p></div>
<span class="filters"><a class="btn" href="{_h(p.q('/atlas', fam=f['id']))}">All on the atlas</a>
<a class="btn ghost" href="{_h(p.q('/families'))}">All families</a></span></div>
<div class="statgrid">
{_stat("Reports", f"{f['size']:,}", "g3", f"named by {_h(f['named_by'])}")}
{_stat("With a verdict", f"{st.get('adjudicated', 0):,}", "g2", f"{100 * st.get('explained_share', 0):.0f}% of those explained"
       + (" (mostly explained)" if st.get('mostly_explained') else ""))}
{_stat("Fit no family", f"{st.get('n_outliers', 0):,}", "g4", "show them on the atlas", p.q('/atlas', fam=f['id'], fl='outliers'))}
{_stat("Resemble explained reports", f"{st.get('n_resembles', 0):,}", "g4", "show them on the atlas",
       p.q('/atlas', fam=f['id'], fl='resembles'))}
</div>
{kind}
<div class="card"><table class="fact">
<tr><th>Top terms</th><td class="terms">{" · ".join(f"<code>{_h(_readable(t))}</code>" for t in f['top_terms'])}</td></tr>
<tr><th>Sources</th><td>{_bar(st.get('sources', {}), SOURCES, SOURCE_COLOR, 'sources')}<div class="k">{kv(st.get('sources', {}))}</div></td></tr>
<tr><th>Collections</th><td class="k">{kv(st.get('collections', {}))}</td></tr>
<tr><th>Verdicts</th><td>{_bar(st.get('verdicts', {}), VERDICTS, VERDICT_COLOR, 'verdicts')}<div class="k">{kv(st.get('verdicts', {}))} ·
{st.get('adjudicated', 0):,} with a verdict, {100 * st.get('explained_share', 0):.0f}% of those explained{' (mostly explained)' if st.get('mostly_explained') else ''}</div></td></tr>
<tr><th>Explanations given</th><td class="k">{kv(st.get('explanations', {}))}</td></tr>
<tr><th>Decades</th><td class="k">{kv(st.get('decades', {}), 20)}</td></tr>
<tr><th>Countries</th><td class="k">{kv(st.get('countries', {}))}</td></tr>
</table></div>
<div class="card"><h2>When</h2>{timelines_html(st)}</div>
<div class="filters"><b>Reports, most typical first</b><span class="k">{offset + 1:,}–{min(total, offset + PAGE_SIZE):,} of
{total:,}. "Typical" is 1 at the family's centre and 0 at its edge.</span></div>
{p.table(rows)}<nav class="pager">{' '.join(nav)}</nav>"""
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
        nav.append(f'<a class="btn ghost" href="{_h(p.q(f"/families/list/{which}", o=max(0, offset - PAGE_SIZE)))}">← Previous</a>')
    if offset + PAGE_SIZE < total:
        nav.append(f'<a class="btn ghost" href="{_h(p.q(f"/families/list/{which}", o=offset + PAGE_SIZE))}">Next →</a>')
    body = (f"<div class='phead'><div><h1>{_h(title)}</h1><p>{_h(lead)}</p></div>{p.views(which)}</div>"
            f"<div class='filters'><span class='pill {'warn' if which == 'outliers' else 'info'} dot'>{total:,} reports</span>"
            f"<span class='k'>showing {offset + 1 if total else 0:,}–{min(total, offset + PAGE_SIZE):,}</span>"
            f"<a class='btn push' href='{_h(p.q('/atlas', fam='', fl=which))}'>All on the atlas</a></div>"
            f"{p.table(rows, show_family=True)}<nav class='pager'>{' '.join(nav)}</nav>")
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
