"""Disputes pages: /disputes (ranked list, filters by kind, topic community, still live, words) and /disputes/<id>
(the positions side by side: neutral summary checked against the quotes, who takes each side and when, how many
sources are independent, the quotes linked to their pages, and a combined timeline)."""
from __future__ import annotations

from urllib.parse import urlencode

from .pageview import STYLE, _h

PAGE = ("disputes", "Disputes", "Claims the sources contradict, and incidents whose verdicts disagree.")

# theme tokens (pageview.STYLE), so the sides read in light and dark: teal, red, violet, amber, cobalt
SIDE_COLOURS = ["var(--hue-2)", "var(--bad)", "var(--hue-4)", "var(--hue-1)", "var(--hue-3)"]

CSS = """
main { max-width: 1280px; margin: 0 auto; padding: 24px 24px 60px; display: grid; gap: 18px;
  grid-template-columns: minmax(0, 1fr) } main > * { min-width: 0 }
@media (max-width: 640px) { main { padding: 16px 16px 48px } }
.stat { align-content: start }
.card h2 { margin: 0 0 10px; font-size: 15px; font-weight: 600 } .card h2 .k { font-weight: 400 }
.k { font-size: 12px; color: var(--ink-2) }
details.how { font-size: 13.5px; color: var(--ink-2) } details.how summary { cursor: pointer; color: var(--ink); font-weight: 600 }
details.how p { margin: 8px 0 0; max-width: 92ch }
.kinds { display: grid; gap: 6px; margin-top: 10px }
.filters input[type=search] { flex: 1 1 240px; min-width: 0 } .filters .btn { margin-left: auto }
.filters select { min-width: 0; max-width: min(100%, 280px) } .filters label.chk { display: inline-flex; gap: 6px; align-items: center;
  height: 34px; padding: 0 10px; border: 1px solid var(--rule); border-radius: 8px; background: var(--surface); font-size: 13px }
.seg { flex-wrap: wrap; max-width: 100% }
table.tbl td.n { text-align: right; font-variant-numeric: tabular-nums; white-space: nowrap; color: var(--ink-2) }
table.tbl th.n { text-align: right } table.tbl td a { text-decoration: none } table.tbl td a:hover { text-decoration: underline }
table.tbl .sub { display: block; font-size: 12px; color: var(--ink-2); margin-top: 2px }
@media (max-width: 760px) { table.tbl .sm-hide { display: none } table.tbl th, table.tbl td { padding: 9px 8px } }
.bal { display: flex; height: 8px; width: 120px; max-width: 100%; border-radius: 4px; overflow: hidden; background: var(--rule); margin: 6px 0 3px }
.bal span { display: block; height: 100% }
.cols { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(100%, 320px), 1fr)); gap: 14px; align-items: start }
.pos { border-top: 4px solid var(--rule) } .pos h3 { margin: 0 0 6px; font-size: 16px }
.pos .eyebrow { font-size: 12px; color: var(--ink-2); margin-bottom: 4px }
.pos .stats { font-size: 12.5px; color: var(--ink-2); margin-bottom: 8px }
.sum { margin: 0 0 10px; padding-left: 18px } .sum li { margin: 3px 0 } .sum .pv { font-size: 11px; color: var(--ink-3) }
.ass { list-style: none; margin: 8px 0 0; padding: 0; display: grid; gap: 9px }
.ass li { border-left: 2px solid var(--rule); padding: 2px 0 2px 10px; font-size: 13.5px; overflow-wrap: anywhere }
.ass q { font-family: Georgia, "Times New Roman", serif }
.tl { list-style: none; margin: 0; padding: 0; display: grid; gap: 6px }
.tl li { display: grid; grid-template-columns: 48px 12px minmax(0, 1fr); gap: 8px; align-items: baseline; font-size: 13.5px;
  overflow-wrap: anywhere }
.tl .yr { font-variant-numeric: tabular-nums; font-weight: 700 } .tl i { width: 10px; height: 10px; border-radius: 50%; display: inline-block }
details summary { cursor: pointer; color: var(--ink-2); font-size: 13px }
a:focus-visible, button:focus-visible, select:focus-visible, input:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px }
"""

KIND_LABEL = {"contested": "contested claim", "rival": "rival claims", "verdicts": "verdicts disagree"}
KIND_PILL = {"contested": "bad", "rival": "h4", "verdicts": "h1"}


def _q(token: str, **kw) -> str:
    return urlencode({"t": token, **{k: v for k, v in kw.items() if v not in (None, "")}})


def _shell(env, title: str, body: str, token: str) -> str:
    from .web_nav import TOPBAR_CSS, topbar
    page = (f"<title>{_h(title)} · {_h(env.title)}</title><style>{STYLE}{CSS}</style>{TOPBAR_CSS}"
            f'{topbar(token, "Disputes", active="disputes", site=env.title)}<main>{body}</main>')
    return env.skeleton(page)


def _views(token: str) -> str:
    return ('<nav class="seg" aria-label="Claim views">'
            f'<a href="/claims?{_q(token)}">Claims</a>'
            f'<a class="on" aria-current="page" href="/disputes?{_q(token)}">Disputes</a>'
            f'<a href="/retellings?{_q(token)}">Retellings</a></nav>')


def _stat(label: str, val, hue: str = "", sub: str = "", href: str = "") -> str:
    """A stat card; hue is g1..g4 or a status colour (ok, bad, warn)."""
    tag, attr = ("a", f' href="{href}"') if href else ("div", "")
    if hue in ("ok", "bad", "warn"):
        hue, attr = "", attr + f' style="--hue:var(--{hue})"'
    return (f'<{tag} class="stat{" " + hue if hue else ""}"{attr}><span class="lab">{_h(label)}</span>'
            f'<span class="val">{val}</span>' + (f'<span class="sub">{sub}</span>' if sub else "") + f"</{tag}>")


def _kind(kind: str) -> str:
    return f'<span class="pill {KIND_PILL.get(kind, "muted")}">{_h(KIND_LABEL.get(kind, kind))}</span>'


def _live() -> str:
    return '<span class="pill ok dot" title="a side was asserted in the last ten years">live</span>'


def _balance(positions: list[dict]) -> str:
    total = sum(p["n_sources"] for p in positions) or 1
    parts = "".join(f'<span style="width:{100 * p["n_sources"] / total:.1f}%;background:{SIDE_COLOURS[i % 5]}" '
                    f'title="{_h(p["label"][:80])}: {p["n_sources"]} source(s)"></span>'
                    for i, p in enumerate(positions))
    words = " vs ".join(str(p["n_sources"]) for p in positions)
    return f'<div class="bal" role="img" aria-label="sources per side: {words}">{parts}</div><span class="k">{words}</span>'


def index_html(env, token: str, rows: list[dict], comms: list[dict], f: dict, total: int | None,
               counts: dict | None = None) -> str:
    counts = counts or {}
    keep = {"q": f["q"], "c": f["community"], "live": "1" if f["live"] else None,
            "order": None if f["order"] == "activity" else f["order"]}
    opts_comm = "".join(f'<option value="{c["cid"]}"{" selected" if str(f["community"]) == str(c["cid"]) else ""}>'
                        f'{_h((c["name"] or "community " + str(c["cid"]))[:60])} ({c["n"]})</option>' for c in comms)
    opts_order = "".join(f'<option value="{k}"{" selected" if f["order"] == k else ""}>{v}</option>' for k, v in (
        ("activity", "Most active"), ("sources", "Most sources"), ("recent", "Most recent"), ("oldest", "Oldest")))
    seg = ('<span class="seg" role="group" aria-label="Kind">' + "".join(
        f'<a href="/disputes?{_h(_q(token, **keep, kind=k or None))}"{" class=on aria-current=true" if f["kind"] == k else ""}>'
        f'{_h(lab)}</a>' for k, lab in (("", "All"), ("contested", "Contested"), ("rival", "Rival"), ("verdicts", "Verdicts")))
        + "</span>")
    body = ['<div class="phead"><div><h1>Disputes</h1><p>Where the sources disagree, each side with its sources and '
            f'quotes. Nothing here says which side is right.</p></div>{_views(token)}</div>']
    if counts:
        body.append('<div class="statgrid">'
                    + _stat("All disputes", f'{counts.get("all", 0):,}', "", "built from claims and verdicts",
                            f"/disputes?{_h(_q(token))}")
                    + _stat("Contested claims", f'{counts.get("contested", 0):,}', "bad", "asserted and contradicted",
                            f"/disputes?{_h(_q(token, kind='contested'))}")
                    + _stat("Rival claims", f'{counts.get("rival", 0):,}', "g4", "two claims that clash",
                            f"/disputes?{_h(_q(token, kind='rival'))}")
                    + _stat("Verdicts disagree", f'{counts.get("verdicts", 0):,}', "g1", "collections differ on an incident",
                            f"/disputes?{_h(_q(token, kind='verdicts'))}")
                    + _stat("Still live", f'{counts.get("live", 0):,}', "ok", "a side asserted in the last ten years",
                            f"/disputes?{_h(_q(token, live='1'))}")
                    + "</div>")
    body.append(f'<form class="filters" method="get" action="/disputes"><input type="hidden" name="t" value="{_h(token)}">'
                + (f'<input type="hidden" name="kind" value="{_h(f["kind"])}">' if f["kind"] else "")
                + f'<input type="search" name="q" value="{_h(f["q"] or "")}" placeholder="Search disputes" '
                f'aria-label="Words in the dispute">{seg}'
                + (f'<select name="c" aria-label="Topic"><option value="">All topics</option>{opts_comm}</select>' if comms else "")
                + f'<label class="chk"><input type="checkbox" name="live" value="1"{" checked" if f["live"] else ""}> Still live</label>'
                f'<select name="order" aria-label="Order">{opts_order}</select><button class="btn">Show</button></form>')
    if not rows:
        body.append('<div class="card"><p class="k" style="margin:0">No disputes match. If none were built yet, run '
                    '<code>invisible-college disputes --rebuild</code>.</p></div>')
    else:
        trs = []
        for d in rows:
            yrs = f'{d["first_year"] or "?"}–{d["last_year"] or "?"}'
            trs.append(f'<tr><td><a href="/disputes/{d["id"]}?{_q(token)}">{_h(d["title"])}</a>'
                       f'<span class="sub">{" · ".join(_h(p["label"][:70]) for p in d["positions"][:3])}</span></td>'
                       f'<td>{_kind(d["kind"])}{"<br>" + _live() if d["live"] else ""}</td>'
                       f'<td class="sm-hide">{_balance(d["positions"])}</td><td class="n sm-hide">{yrs}</td>'
                       f'<td class="k sm-hide">{_h((d.get("community") or "")[:50])}</td></tr>')
        body.append('<div class="tblwrap"><table class="tbl"><thead><tr><th>Dispute</th><th>Kind</th>'
                    '<th class="sm-hide">Sources per side</th><th class="n sm-hide">Years</th><th class="sm-hide">Topic</th>'
                    '</tr></thead><tbody>' + "".join(trs) + '</tbody></table></div>'
                    f'<p class="k" style="margin:-8px 0 0">{len(rows)} shown{f" of {total}" if total else ""}.</p>')
    body.append('<details class="how card"><summary>How this works</summary><div class="kinds">' + "".join(
        f'<span>{_kind(k)} {_h(v)}</span>' for k, v in (
            ("contested", "a claim some sources assert and others contradict"),
            ("rival", "two claims that contradict each other"),
            ("verdicts", "an incident whose official verdicts differ between collections")))
        + '</div><p>The bar shows how many '
        'sources take each side. "Independent" counts the sources that cite no other source of the same side '
        '(only citations the evidence shows are counted, so it is an upper bound). <b>Live</b> means some side was '
        'asserted in the last ten years. Summaries are written by the model from the quotes '
        'only, and each sentence is checked against them.</p></details>')
    return _shell(env, "Disputes", "".join(body), token)


def _doc_link(token: str, a: dict) -> str:
    if a.get("document_id") is None:
        return ""
    words = " ".join((a.get("quote") or "").split()[:12])
    params = {"t": token, **({"p": a["page_idx"]} if a.get("page_idx") is not None else {}), **({"q": words} if words else {})}
    where = f", page {a['page_idx'] + 1}" if a.get("page_idx") is not None else ""
    return (f'<a href="/doc/{a["document_id"]}?{_h(urlencode(params))}">{_h(a.get("title") or "doc " + str(a["document_id"]))}'
            f'{_h(where)}</a>')


def _actor(token: str, a: dict) -> str:
    if a.get("actor_id"):
        return f'<a href="/graph/entity/{a["actor_id"]}?{_q(token)}">{_h(a["actor"])}</a>'
    return _h(a.get("actor") or a.get("author") or "")


def dispute_html(env, token: str, d: dict) -> str:
    sub = (f'{d["n_sources"]} source(s) · {d["first_year"] or "?"}–{d["last_year"] or "?"}'
           + (f' · topic: {_h(d["community"])}' if d.get("community") else ""))
    head = (f'<div class="phead"><div><h1>{_h(d["title"])}</h1><p>{_kind(d["kind"])} '
            f'{_live() if d["live"] else "<span class=\'pill muted\'>quiet since " + str(d["last_year"] or "?") + "</span>"} '
            f'{sub}</p></div><span class="filters">'
            + (f'<a class="btn ghost" href="/atlas?{_q(token, e=d["event_id"])}">Incident on the atlas</a>' if d.get("event_id") else "")
            + f'<a class="btn ghost" href="/disputes?{_q(token)}">All disputes</a></span></div>')
    head += ('<div class="statgrid">' + "".join(
        _stat(f'Position {i + 1}', p["n_sources"], "", f'source(s) · {_h(p["label"][:60])}').replace(
            'class="stat"', f'class="stat" style="--hue:{SIDE_COLOURS[i % 5]}"', 1)
        for i, p in enumerate(d["positions"])) + "</div>")
    cols = []
    for i, p in enumerate(d["positions"]):
        colour = SIDE_COLOURS[i % 5]
        lineage = ""
        if p.get("thread_id"):
            lineage = f' · <a href="/claims/{p["thread_id"]}?{_q(token)}">claim lineage</a>'
        elif p.get("claim_ids"):
            lineage = f' · <a href="/claims/e/{p["claim_ids"][0]}?{_q(token)}">claim lineage</a>'
        stance = {"for": "asserts the claim", "against": "contradicts it", "rival": "a rival claim",
                  "outcome": "official outcome"}.get(p["stance"], p["stance"])
        summ = "".join(f'<li>{_h(s["text"])}' + (' <span class="pv">(partly verified: on the cited pages)</span>'
                                                 if s.get("verdict") == "partial" else "") + "</li>"
                       for s in p.get("summary") or [])
        dropped = ""
        if p.get("dropped"):
            dropped = ('<details><summary>' + f'{len(p["dropped"])} sentence(s) left out: not supported by the quotes'
                       + '</summary><ul class="sum">' + "".join(f'<li><s>{_h(s["text"])}</s> <span class="pv">'
                                                               f'{_h(s.get("why") or "")}</span></li>' for s in p["dropped"])
                       + "</ul></details>")
        items = []
        for a in p["assertions"]:
            q = " ".join((a.get("quote") or "").split())
            items.append(f'<li><b>[{a["n"]}]</b> {a["year"] or "?"} · {_actor(token, a)}'
                         f'{" · " if a.get("actor") or a.get("author") else ""}<span class="pill muted">{_h(a["stance"])}</span> '
                         f'{_doc_link(token, a)}' + (f'<br><q>{_h(q[:420])}{"…" if len(q) > 420 else ""}</q>' if q else "")
                         + "</li>")
        cols.append(f'<section class="card pos" style="border-top-color:{colour}" aria-label="Position {i + 1}">'
                    f'<div class="eyebrow">Position {i + 1} · {_h(stance)}</div><h3>{_h(p["label"])}</h3>'
                    f'<div class="stats">{p["n_sources"]} source(s), '
                    f'{p["independent"] if p["independent"] is not None else "?"} '
                    f'{"collection(s)" if p["stance"] == "outcome" else "independent"} · '
                    f'{p["first_year"] or "?"}–{p["last_year"] or "?"}{lineage}</div>'
                    + (f'<ul class="sum">{summ}</ul>' if summ else '<p class="k">No checked summary for this side; read '
                                                                 'the quotes.</p>')
                    + dropped + f'<details{" open" if len(p["assertions"]) <= 6 else ""}><summary>'
                    f'{len(p["assertions"])} quote(s)</summary><ul class="ass">{"".join(items)}</ul></details></section>')
    timeline = sorted(((a["year"], i, a) for i, p in enumerate(d["positions"]) for a in p["assertions"]),
                      key=lambda t: (t[0] is None, t[0] or 0, t[1]))
    tl = "".join(f'<li><span class="yr">{y or "?"}</span><i style="background:{SIDE_COLOURS[i % 5]}" '
                 f'title="position {i + 1}"></i><span>{_actor(token, a) or _h(a.get("title") or "")} '
                 f'<span class="k">position {i + 1} · {_h(a["stance"])} · {_doc_link(token, a)}</span></span></li>'
                 for y, i, a in timeline[:200])
    body = (head + f'<div class="cols">{"".join(cols)}</div>'
            f'<div class="card"><h2>Timeline</h2><p class="k" style="margin-top:0">Every attestation in date order '
            f'(publication or record year; approximate). The dot is the position it belongs to.</p>'
            f'<ul class="tl">{tl}</ul></div>')
    return _shell(env, d["title"][:80], body, token)


def routes(env) -> list:
    from starlette.responses import HTMLResponse, PlainTextResponse
    from starlette.routing import Route
    from . import disputes as dp

    async def index(request):
        if not env.authorized(request):
            return env.denied()
        qp = request.query_params
        f = {"q": qp.get("q", "").strip()[:200] or None, "kind": qp.get("kind") if qp.get("kind") in dp_kinds else "",
             "community": int(qp["c"]) if qp.get("c", "").isdigit() else None, "live": qp.get("live") == "1",
             "order": qp.get("order") if qp.get("order") in ("activity", "sources", "recent", "oldest") else "activity"}
        repo = await env.repo()
        rows = await dp.list_disputes(repo, q=f["q"], kind=f["kind"] or None, community=f["community"],
                                      live=True if f["live"] else None, order=f["order"], limit=150)
        comms = await dp.communities(repo)
        async with repo.db.acquire() as c:
            krows = await c.fetch("SELECT kind, count(*) AS n, count(*) FILTER (WHERE live) AS live FROM disputes GROUP BY kind")
        counts = {r["kind"]: r["n"] for r in krows}
        counts["all"] = total = sum(r["n"] for r in krows)
        counts["live"] = sum(r["live"] for r in krows)
        return HTMLResponse(index_html(env, qp["t"], rows, comms, f, total, counts), headers=env.headers)

    async def one(request):
        if not env.authorized(request):
            return env.denied()
        d = await dp.get(await env.repo(), int(request.path_params["did"]))
        if d is None:
            return PlainTextResponse("no such dispute", 404)
        return HTMLResponse(dispute_html(env, request.query_params["t"], d), headers=env.headers)

    dp_kinds = set(KIND_LABEL)
    return [Route("/disputes", index), Route("/disputes/{did:int}", one)]
