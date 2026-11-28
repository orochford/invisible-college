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
main { max-width: 1240px; margin: 0 auto; padding: 22px 16px 60px; display: grid; gap: 16px;
  grid-template-columns: minmax(0, 1fr) } main > * { min-width: 0 }
.lead { margin: 0; color: var(--ink-2); max-width: 82ch } .how { font-size: 13px; color: var(--ink-2); max-width: 90ch }
.how summary { cursor: pointer; color: var(--accent) } .how p { margin: 6px 0 0 }
.tw { overflow-x: auto } form.s label { display: inline-flex; gap: 5px; align-items: center; max-width: 100%; min-width: 0 }
form.s select { min-width: 0; max-width: 100%; flex: 1 1 auto }
.kinds { display: flex; flex-wrap: wrap; gap: 6px 14px; font-size: 12.5px; color: var(--ink-2) }
h1 { margin: 0; font-size: 22px } h1 small { font-size: 13px; color: var(--ink-2); font-weight: 400 }
h2 { margin: 0 0 8px; font-size: 13px; text-transform: uppercase; letter-spacing: .05em; color: var(--ink-2) }
h3 { margin: 0 0 6px; font-size: 16px }
.panel { background: var(--surface); border: 1px solid var(--rule); border-radius: 6px; padding: 12px 14px }
form.s { display: flex; gap: 8px 12px; flex-wrap: wrap; align-items: center }
form.s input[type=search] { flex: 1; min-width: 220px } form.s label { font-size: 13px; color: var(--ink-2) }
table { border-collapse: collapse; width: 100% }
th, td { text-align: left; padding: 6px 8px; border-bottom: 1px solid var(--rule); vertical-align: top }
th { font-size: 12px; text-transform: uppercase; letter-spacing: .04em; color: var(--ink-2); font-weight: 600 }
td.n { text-align: right; font-variant-numeric: tabular-nums; color: var(--ink-2); white-space: nowrap }
.k { font-size: 12px; color: var(--ink-3) }
.kind { font-size: 11.5px; border: 1px solid var(--kc, var(--rule)); color: var(--kc, var(--ink-2)); border-radius: 9px;
  padding: 0 7px; white-space: nowrap; background: color-mix(in srgb, var(--kc, var(--rule)) 10%, transparent) }
.kind.contested { --kc: var(--bad) } .kind.rival { --kc: var(--hue-4) } .kind.verdicts { --kc: var(--hue-1) }
.live { color: var(--ok); font-weight: 600; font-size: 12px; white-space: nowrap }
.live::before { content: "●"; margin-right: 3px; font-size: 9px; vertical-align: 1px }
form.s.panel { border-top: 3px solid var(--accent-2) } .list.panel { border-top: 3px solid var(--hue-4) }
.bal { display: flex; height: 10px; width: 140px; border-radius: 3px; overflow: hidden; background: var(--rule) }
.bal span { display: block; height: 100% }
.cols { display: grid; grid-template-columns: repeat(auto-fit, minmax(300px, 1fr)); gap: 14px; align-items: start }
.pos { border-top: 4px solid var(--rule) }
.pos .stats { font-size: 12.5px; color: var(--ink-2); margin-bottom: 8px }
.sum { margin: 0 0 10px; padding-left: 18px } .sum li { margin: 3px 0 } .sum .pv { font-size: 11px; color: var(--ink-3) }
.ass { list-style: none; margin: 0; padding: 0; display: grid; gap: 9px }
.ass li { border-left: 2px solid var(--rule); padding: 2px 0 2px 10px; font-size: 13.5px }
.ass q { font-family: Georgia, "Times New Roman", serif }
.st { font-size: 11px; border: 1px solid var(--rule); border-radius: 9px; padding: 0 6px; margin-right: 4px }
.tl { list-style: none; margin: 0; padding: 0; display: grid; gap: 6px }
.tl li { display: grid; grid-template-columns: 54px 14px 1fr; gap: 8px; align-items: baseline; font-size: 13.5px }
.tl .yr { font-variant-numeric: tabular-nums; font-weight: 700 } .tl i { width: 10px; height: 10px; border-radius: 50%; display: inline-block }
details summary { cursor: pointer; color: var(--ink-2); font-size: 13px }
a:focus-visible, button:focus-visible, select:focus-visible, input:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px }
"""

KIND_LABEL = {"contested": "contested claim", "rival": "rival claims", "verdicts": "verdicts disagree"}


def _q(token: str, **kw) -> str:
    return urlencode({"t": token, **{k: v for k, v in kw.items() if v not in (None, "")}})


def _shell(env, title: str, body: str, token: str) -> str:
    from .web_nav import TOPBAR_CSS, topbar
    extra = (f'<a href="/disputes?t={_h(token)}" style="font-size:13px;opacity:.85;padding:3px 4px;white-space:nowrap">All disputes</a>'
             f'<a href="/claims?t={_h(token)}" style="font-size:13px;opacity:.85;padding:3px 4px;white-space:nowrap">Claims</a>')
    page = (f"<title>{_h(title)} · {_h(env.title)}</title><style>{STYLE}{CSS}</style>{TOPBAR_CSS}"
            f'{topbar(token, "Disputes", active="disputes", extra=extra, site=env.title)}<main>{body}</main>')
    return env.skeleton(page)


def _kind(kind: str) -> str:
    return f'<span class="kind {_h(kind)}">{_h(KIND_LABEL.get(kind, kind))}</span>'


def _balance(positions: list[dict]) -> str:
    total = sum(p["n_sources"] for p in positions) or 1
    parts = "".join(f'<span style="width:{100 * p["n_sources"] / total:.1f}%;background:{SIDE_COLOURS[i % 5]}" '
                    f'title="{_h(p["label"][:80])}: {p["n_sources"]} source(s)"></span>'
                    for i, p in enumerate(positions))
    words = " vs ".join(str(p["n_sources"]) for p in positions)
    return f'<div class="bal" role="img" aria-label="sources per side: {words}">{parts}</div><span class="k">{words}</span>'


def index_html(env, token: str, rows: list[dict], comms: list[dict], f: dict, total: int | None) -> str:
    opts_kind = "".join(f'<option value="{k}"{" selected" if f["kind"] == k else ""}>{_h(v)}</option>'
                        for k, v in KIND_LABEL.items())
    opts_comm = "".join(f'<option value="{c["cid"]}"{" selected" if str(f["community"]) == str(c["cid"]) else ""}>'
                        f'{_h((c["name"] or "community " + str(c["cid"]))[:60])} ({c["n"]})</option>' for c in comms)
    opts_order = "".join(f'<option value="{k}"{" selected" if f["order"] == k else ""}>{v}</option>' for k, v in (
        ("activity", "most active"), ("sources", "most sources"), ("recent", "most recent"), ("oldest", "oldest")))
    body = [f'<h1>Disputes <small>where sources disagree</small></h1>',
            '<p class="lead">Where the sources disagree, each side with its sources and quotes. Nothing here says '
            'which side is right.</p>'
            '<div class="kinds">' + "".join(f'<span>{_kind(k)} {_h(v)}</span>' for k, v in (
                ("contested", "a claim some sources assert and others contradict"),
                ("rival", "two claims that contradict each other"),
                ("verdicts", "an incident whose official verdicts differ between collections"))) + '</div>'
            '<details class="how"><summary>How sides are counted and summarised</summary><p>The bar shows how many '
            'sources take each side. "Independent" counts the sources that cite no other source of the same side '
            '(only citations the evidence shows are counted, so it is an upper bound). <b>Live</b> means some side was '
            'asserted in the last ten years. Summaries are written by the model from the quotes '
            'only, and each sentence is checked against them.</p></details>',
            f'<form class="s panel" method="get" action="/disputes"><input type="hidden" name="t" value="{_h(token)}">'
            f'<input type="search" name="q" value="{_h(f["q"] or "")}" placeholder="words in the dispute" '
            f'aria-label="Words in the dispute">'
            f'<label>kind <select name="kind"><option value="">any</option>{opts_kind}</select></label>'
            + (f'<label>topic <select name="c"><option value="">any</option>{opts_comm}</select></label>' if comms else "")
            + f'<label><input type="checkbox" name="live" value="1"{" checked" if f["live"] else ""}> still live</label>'
            f'<label>order <select name="order">{opts_order}</select></label><button>Show</button></form>']
    if not rows:
        body.append('<div class="panel"><p class="k">No disputes match. If none were built yet, run '
                    '<code>invisible-college disputes --rebuild</code>.</p></div>')
    else:
        trs = []
        for d in rows:
            yrs = f'{d["first_year"] or "?"}–{d["last_year"] or "?"}'
            trs.append(f'<tr><td><a href="/disputes/{d["id"]}?{_q(token)}">{_h(d["title"])}</a>'
                       f'<div class="k">{" · ".join(_h(p["label"][:70]) for p in d["positions"][:3])}</div></td>'
                       f'<td>{_kind(d["kind"])}</td>'
                       f'<td>{_balance(d["positions"])}</td><td class="n">{yrs}</td>'
                       f'<td>{"<span class=live title=\"a side was asserted in the last ten years\">live</span>" if d["live"] else ""}</td>'
                       f'<td class="k">{_h((d.get("community") or "")[:50])}</td></tr>')
        body.append('<div class="panel list"><div class="tw"><table><thead><tr><th>Dispute</th><th>kind</th>'
                    '<th>sources per side</th><th>years</th><th></th><th>topic</th></tr></thead><tbody>'
                    + "".join(trs) + '</tbody></table></div>'
                    + (f'<p class="k">{len(rows)} shown{f" of {total}" if total else ""}.</p>' if rows else "")
                    + '</div>')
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
    head = (f'<h1>{_h(d["title"])}</h1><div class="k">{_kind(d["kind"])} · '
            f'{d["n_sources"]} source(s) · {d["first_year"] or "?"}–{d["last_year"] or "?"} · '
            f'{"<span class=live>still live</span>" if d["live"] else "quiet since " + str(d["last_year"] or "?")}'
            + (f' · topic: {_h(d["community"])}' if d.get("community") else "")
            + (f' · <a href="/atlas?{_q(token, e=d["event_id"])}">incident on the atlas</a>' if d.get("event_id") else "")
            + '</div>')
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
                         f'{" · " if a.get("actor") or a.get("author") else ""}<span class="st">{_h(a["stance"])}</span>'
                         f'{_doc_link(token, a)}' + (f'<br><q>{_h(q[:420])}{"…" if len(q) > 420 else ""}</q>' if q else "")
                         + "</li>")
        cols.append(f'<section class="panel pos" style="border-top-color:{colour}" aria-label="Position {i + 1}">'
                    f'<h2>Position {i + 1} · {_h(stance)}</h2><h3>{_h(p["label"])}</h3>'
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
            f'<div class="panel"><h2>Timeline</h2><p class="k" style="margin-top:0">Every attestation in date order '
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
            total = await c.fetchval("SELECT count(*) FROM disputes")
        return HTMLResponse(index_html(env, qp["t"], rows, comms, f, total), headers=env.headers)

    async def one(request):
        if not env.authorized(request):
            return env.denied()
        d = await dp.get(await env.repo(), int(request.path_params["did"]))
        if d is None:
            return PlainTextResponse("no such dispute", 404)
        return HTMLResponse(dispute_html(env, request.query_params["t"], d), headers=env.headers)

    dp_kinds = set(KIND_LABEL)
    return [Route("/disputes", index), Route("/disputes/{did:int}", one)]
