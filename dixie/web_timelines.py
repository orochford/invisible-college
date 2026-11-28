"""Web page: timelines of people, organisations and programmes on one time axis (/timelines?e=<id>&e=<id>).

Each entity gets a lane: role spans as bars, other facts as marks coloured by kind (role, case, publication,
statement, place), with the date's provenance in the mark's shape (solid = the link's own date or the case's date,
hollow = a year in the quote or only the source's date). Warnings (out of era, after death, implausible span) sit
under the chart with the facts they point at. Every fact links to its page and to the other entity.
"""
from __future__ import annotations

import json

from .assets import asset
from .pageview import _h

PAGE = ("timelines", "Timelines", "People, organisations and programmes on one time axis, each date sourced.")

CSS = asset("timelines.css")

COLORS = {"role": "#3b6fb6", "case": "#c4572e", "publication": "#4f8a3c", "statement": "#8a5bb0", "place": "#8c7a3a"}

SCRIPT = asset("timelines.js.html")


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
    firm = f["basis"] in ("explicit", "case")
    return (f'<tr><td class="y">{when}</td><td><span class="pill" style="color:{COLORS.get(f["category"], "var(--ink-2)")}">'
            f'{_h(f["category"])}</span><div class="k">{_h(f["basis"])}{"" if firm else " (loose)"}</div></td>'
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
    return ('<div class="panel start"><h2>Start with someone</h2><p class="k" style="margin:0 0 8px;font-size:13px">The most '
            'connected in the graph. Add two or three to see who overlapped with whom.</p>' + "".join(rows) + "</div>")


def page_html(env, token: str, data: list[dict], q: str, matches: list[dict], error: str = "",
              sug: list[dict] | None = None) -> str:
    from .web_graph import _shell
    ids = [t["entity"]["id"] for t in data]
    chips = "".join(
        f'<span class="pill info">{_h(t["entity"]["name"])}<a href="/timelines?{_h(_qs(token, [i for i in ids if i != t["entity"]["id"]]))}" '
        f'aria-label="remove {_h(t["entity"]["name"])}">×</a></span>' for t in data)
    form = (f'<form class="tl-form filters" method="get" action="/timelines"><input type="hidden" name="t" value="{_h(token)}">'
            + "".join(f'<input type="hidden" name="e" value="{i}">' for i in ids)
            + f'<input type="search" name="q" value="{_h(q)}" placeholder="Add a person, organisation or programme" '
              f'aria-label="Add an entity"><button class="btn">Add</button>'
            + (f'<a class="btn ghost" href="/timelines?t={_h(token)}">Clear</a>' if ids else "") + '</form>')
    found = ""
    if matches:
        found = ('<div class="panel"><h2>Pick one</h2><div class="tblwrap"><table><thead><tr><th>Name</th><th>Type</th>'
                 '<th class="n">Links</th></tr></thead><tbody>' + "".join(
            f'<tr><td><a href="/timelines?{_h(_qs(token, ids + [m["id"]]))}">{_h(m["name"])}</a></td>'
            f'<td><span class="type tc-{_h(m["type"])}">{_h(m["type"])}</span></td><td class="n">{m["n"]:,}</td></tr>'
            for m in matches) + "</tbody></table></div></div>")
    legend = '<div class="legend">' + "".join(
        f'<span style="color:{c}"><i style="background:{c}"></i>{k}</span>' for k, c in COLORS.items()) + (
        '<span><i style="background:var(--ink-3)"></i>solid: the link\'s own date or the case\'s date</span>'
        '<span><i class="hollow"></i>hollow: a year in the quote, or only the source\'s date</span></div>')
    parts = ['<div class="phead"><div><h1>Timelines</h1><p>Who was where, and when: people, organisations and programmes '
             'side by side on one time axis, each mark dated and linked to the page it comes from</p></div></div>']
    if data:
        n_f = sum(len(t["facts"]) for t in data)
        n_firm = sum(1 for t in data for f in t["facts"] if f["basis"] in ("explicit", "case"))
        n_w = sum(len(t["warnings"]) for t in data)
        spans = [t["active"] for t in data if t.get("active")]
        span = f"{min(a for a, _ in spans)}–{max(b for _, b in spans)}" if spans else "–"
        parts.append('<div class="statgrid">'
                     f'<div class="stat g3"><span class="lab">On the chart</span><span class="val">{len(data)}</span>'
                     f'<span class="sub">up to 8 at once</span></div>'
                     f'<div class="stat"><span class="lab">Dated facts</span><span class="val">{n_f:,}</span>'
                     f'<span class="sub">roles, cases, publications, statements</span></div>'
                     f'<div class="stat g2"><span class="lab">Firmly dated</span><span class="val">{n_firm:,}</span>'
                     f'<span class="sub">the link\'s or the case\'s own date</span></div>'
                     f'<div class="stat g4"><span class="lab">Active years</span><span class="val">{span}</span>'
                     f'<span class="sub">middle 90% of firm dates</span></div>'
                     f'<{"a href=#w0" if n_w else "div"} class="stat{" g1" if n_w else ""}"><span class="lab">Warnings</span><span class="val">{n_w}</span>'
                     f'<span class="sub">out of era, after death, implausible</span></{"a" if n_w else "div"}></div>')
    parts += [form, f'<div class="chips">{chips}</div>' if chips else "", found,
              f'<p class="k" style="margin:0;font-size:13px">{_h(error)}</p>' if error else ""]
    if not data and not matches:
        parts.append(_suggest(token, ids, sug or []))
    if data:
        parts.append('<div class="panel"><h2>Chart</h2><div class="ctl">'
                     '<label><input type="checkbox" id="firm-only"> firmly dated only</label>'
                     '<label><input type="checkbox" id="full"> whole range (not just the active years)</label></div>'
                     f'{legend}<div id="gantt" style="position:relative"><div id="tl-tip"></div></div>'
                     '<p class="k">Dates come from, in order of trust: the link\'s own date; the date of the case it '
                     'links to; a single year written in the quote; or only the date of the source it was read in '
                     '(for official records, the record\'s own date). A source date dates the telling, not the act. '
                     'An explicit date on a case link is usually the case\'s date. The grey bar under each lane is the '
                     'middle 90% of its firmly dated acts. Click a mark for its page.</p></div>')
        wi = 0
        for t in data:
            e = t["entity"]
            head = (f'<h2><a href="/graph/entity/{e["id"]}?t={_h(token)}" style="text-decoration:none">{_h(e["name"])}</a> '
                    f'<span class="type tc-{_h(e["type"])}">{_h(e["type"])}</span>'
                    f'<span class="pill muted">{len(t["facts"])} dated facts</span>'
                    + (f'<span class="pill h4">active {t["active"][0]}–{t["active"][1]}</span>' if t.get("active") else "")
                    + "</h2><div class=\"k\" style=\"margin:-4px 0 10px\">dates from "
                    + ", ".join(f"{k} {v}" for k, v in t["counts"].items()) + "</div>")
            warn = ""
            for w in t["warnings"]:
                warn += (f'<div class="panel warn" id="w{wi}"><b>{_h(w["kind"])}</b>: {_h(w["detail"])}<div class="facts-wrap">'
                         f'<table class="facts">' + "".join(_fact_row(token, f) for f in w["facts"][:20]) + "</table></div></div>")
                wi += 1
            firm = [f for f in t["facts"] if f["basis"] in ("explicit", "case")]
            rows = "".join(_fact_row(token, f) for f in (firm or t["facts"])[:300])
            parts.append(f'<div class="panel">{head}{warn}<details class="facts-d"><summary>'
                         f'{"Firmly dated facts" if firm else "Facts"} ({len(firm or t["facts"])})</summary>'
                         f'<div class="tblwrap"><table class="tbl facts"><thead><tr><th>When</th><th>Kind</th><th>Fact</th>'
                         f'<th>Source</th></tr></thead><tbody>{rows}</tbody></table></div></details></div>')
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
