"""Case dossiers in the web UI: /dossier.

GET  /dossier                 pick an incident, build a dossier, list the ones already made
POST /dossier/resolve         {query} -> the incident it names, or choices
POST /dossier/build           {query} -> a background job (one at a time)
GET  /dossier/status          the jobs
GET  /dossier/view/<slug>     a dossier, with the access token added to its links

Every route needs the token; POSTs must be JSON from this page's own origin.
"""
from __future__ import annotations

import asyncio
import json
import re
import time
from pathlib import Path

PAGE = ("dossier", "Dossiers", "One cited document per incident: reports, verdicts, sky checks and disagreements.")
KEEP_JOBS = 30


def with_token(html: str, token: str) -> str:
    """Add ?t= to the dossier's own links (/doc, /atlas, /graph, /dossier)."""
    from urllib.parse import quote

    def add(m):
        url = m.group(1)
        sep = "&amp;" if "?" in url else "?"
        return f'href="{url}{sep}t={quote(token)}"'
    return re.sub(r'href="(/(?:doc|atlas|graph|dossier)[^"#]*)"', add, html)


def routes(env) -> list:
    from starlette.responses import HTMLResponse, JSONResponse
    from starlette.routing import Route

    from . import dossier, usage
    from .pageview import STYLE, _h
    from .profile import load_profile
    from .rag import RAG
    from .web_chat import same_origin

    state: dict = {"jobs": {}, "order": [], "running": None}

    def bad(msg: str, code: int = 400):
        return JSONResponse({"error": msg}, status_code=code, headers=env.headers)

    def workspace() -> Path:
        return (env.profile or load_profile(None)).workspace_path

    async def ctx():
        repo = await env.repo()
        if "rag" not in state:
            state["rag"] = RAG(repo, workspace())
        return repo, state["rag"]

    async def body(request) -> dict | None:
        if not env.authorized(request) or not same_origin(request):
            return None
        if "application/json" not in request.headers.get("content-type", ""):
            return None
        try:
            data = await request.json()
        except ValueError:
            return None
        return data if isinstance(data, dict) else None

    async def page(request):
        if not env.authorized(request):
            return env.denied()
        t = request.query_params["t"]
        made = dossier.list_dossiers(workspace())
        def check(d) -> str:
            c = d.get("check", {})
            return (f'<span class="pill dot {"ok" if c.get("verified") else "muted"}" title="summary sentences supported by '
                    f'the cited reports">{c.get("verified", 0)} verified</span> '
                    f'<span class="pill {"warn" if c.get("partial") else "muted"}" title="supported in part">'
                    f'{c.get("partial", 0)} partly</span> <span class="pill {"bad" if d.get("dropped") else "muted"}" '
                    f'title="sentences left out because the reports did not support them">{d.get("dropped", 0)} left '
                    f'out</span>')
        rows = "".join(
            f'<tr><td><a class="inc" href="/dossier/view/{_h(d["slug"])}?t={_h(t)}">{_h(d.get("label", d["slug"]))}</a></td>'
            f'<td class="n">{d.get("reports", "")}</td><td class="k">{_h(d.get("made", ""))}</td>'
            f'<td class="cks">{check(d)}</td></tr>' for d in made) or \
            '<tr><td colspan="4" class="k">None yet: find an incident above and build its dossier.</td></tr>'
        num = lambda v: v if isinstance(v, int) else 0
        stats = [("Dossiers", len(made), "one per incident", ""),
                 ("Reports cited", sum(num(d.get("reports")) for d in made), "across all dossiers", "g3"),
                 ("Sentences verified", sum(num(d.get("check", {}).get("verified")) for d in made), "supported by their reports", "g2"),
                 ("Left out", sum(num(d.get("dropped")) for d in made), "unsupported, not shown", "g1")]
        stat_html = "".join(f'<div class="stat {g}"><span class="lab">{lab}</span><span class="val">{v:,}</span>'
                            f'<span class="sub">{sub}</span></div>' for lab, v, sub, g in stats)
        from .web_nav import TOPBAR_CSS, topbar
        html = (DOSSIER.replace("__STYLE__", STYLE).replace("__TITLE__", _h(env.title)).replace("__T__", _h(t))
                .replace("__TOPBAR__", TOPBAR_CSS + topbar(t, "Dossiers", active="dossier", site=env.title))
                .replace("__ROWS__", rows).replace("__STATS__", stat_html).replace("__CFG__", json.dumps({"token": t}).replace("<", "\\u003c"))
                .replace("__Q__", _h(request.query_params.get("q", ""))))
        return HTMLResponse(env.skeleton(html), headers=env.headers)

    async def resolve(request):
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        repo, _ = await ctx()
        r = await dossier.resolve(repo, str(data.get("query") or "")[:300])
        if "subject" in r:
            s = r["subject"]
            return JSONResponse({"subject": {"label": s.label, "kind": s.kind, "reports": len(s.sighting_ids),
                                             "events": s.event_ids[:20], "note": s.note}}, headers=env.headers)
        return JSONResponse(r, headers=env.headers)

    async def run(j: dict):
        repo, rag = await ctx()
        usage.SINK_CTX.set(repo.record_usage)          # the summary's model call is recorded
        j["status"] = "building"

        async def say(m):
            j["message"] = m
        try:
            res = await dossier.build(repo, rag, workspace(), j["query"], created_by="web", progress=say)
            if "choices" in res or "error" in res:
                j.update(status="failed", message=res.get("error") or "the incident is ambiguous; pick one first")
            else:
                j.update(status="done", slug=res["slug"], label=res["label"], check=res["check"],
                         dropped=len(res["dropped"]), message=f"{res['reports']} report(s)")
        except Exception as exc:                         # shown to the user, not swallowed
            j.update(status="failed", message=f"{type(exc).__name__}: {exc}")
        finally:
            state["running"] = None

    async def build(request):
        data = await body(request)
        if data is None:
            return bad("needs the token, JSON and this page's origin", 403)
        q = str(data.get("query") or "").strip()[:300]
        if not q:
            return bad("say which incident")
        if state["running"] is not None:
            return bad("a dossier is being built; try again when it's done", 409)
        j = {"id": len(state["order"]) + 1, "query": q, "status": "queued", "message": "", "at": time.time()}
        state["jobs"][j["id"]] = j
        state["order"] = (state["order"] + [j["id"]])[-KEEP_JOBS:]
        state["running"] = asyncio.get_running_loop().create_task(run(j))
        return JSONResponse({"job": j["id"]}, headers=env.headers)

    async def status(request):
        if not env.authorized(request):
            return env.denied()
        return JSONResponse({"jobs": [state["jobs"][i] for i in state["order"] if i in state["jobs"]]},
                            headers=env.headers)

    async def view(request):
        if not env.authorized(request):
            return env.denied()
        slug = request.path_params["slug"]
        if not re.fullmatch(r"[a-z0-9-]{1,80}", slug):
            return bad("no such dossier", 404)
        path = workspace() / "dossiers" / f"{slug}.md"
        if not path.is_file():
            return bad("no such dossier", 404)
        t = request.query_params["t"]
        inner = with_token(dossier.markdown_to_html(path.read_text()), t)
        from .web_nav import TOPBAR_CSS, topbar
        acts = (f'<div class="acts"><a class="btn ghost" href="/dossier?t={_h(t)}">All dossiers</a>'
                f'<a class="btn ghost" href="/dossier/view/{_h(slug)}?t={_h(t)}&amp;md=1">Markdown</a></div>')
        html = (f"<title>Dossier · {_h(env.title)}</title><style>{STYLE}{VIEW_CSS}</style>{TOPBAR_CSS}"
                f'{topbar(t, "Dossiers", active="dossier", site=env.title)}<main>{acts}<article class="card">{inner}</article></main>')
        if request.query_params.get("md"):
            from starlette.responses import PlainTextResponse
            return PlainTextResponse(path.read_text(), headers=env.headers)
        return HTMLResponse(env.skeleton(html), headers=env.headers)

    return [Route("/dossier", page), Route("/dossier/resolve", resolve, methods=["POST"]),
            Route("/dossier/build", build, methods=["POST"]), Route("/dossier/status", status),
            Route("/dossier/view/{slug}", view)]


VIEW_CSS = """
main { max-width: 1040px; margin: 0 auto; padding: 22px 16px 60px; display: grid; gap: 12px }
.acts { display: flex; gap: 8px; justify-content: flex-end; flex-wrap: wrap }
article.card { padding: 20px 24px; min-width: 0 } @media (max-width: 600px) { article.card { padding: 14px } }
main h1 { font-size: 22px; margin-top: 0 } main h2 { font-size: 16px; margin-top: 26px; border-bottom: 2px solid var(--accent-2);
  padding-bottom: 4px }
main table { border-collapse: collapse; width: 100%; font-size: 13px; display: block; overflow-x: auto }
main th, main td { border-bottom: 1px solid var(--rule); padding: 4px 6px; text-align: left; vertical-align: top }
main del { color: var(--ink-3) } a.cite { font-size: 12px; text-decoration: none }
.k { font-size: 12px; color: var(--ink-3) }
"""

DOSSIER = """<title>Dossiers · __TITLE__</title><style>__STYLE__
main { max-width: 1240px; margin: 0 auto; padding: 22px 24px 60px; display: grid; gap: 16px;
  grid-template-columns: minmax(0, 1fr) } main > * { min-width: 0 }
.stat { align-content: start }
.phead p { max-width: 100ch }
.find { display: grid; gap: 8px }
form#f input { flex: 1 1 260px; min-width: 0 }
.k { font-size: 12px; color: var(--ink-2) } #msg:empty { display: none } #msg { font-size: 13px }
#choices { margin: 0; padding: 0; list-style: none; display: grid; gap: 6px } #choices:empty, #jobs:empty { display: none }
#choices li { display: flex; flex-wrap: wrap; gap: 6px 10px; align-items: center; padding: 8px 12px; background: var(--surface);
  border: 1px solid var(--rule); border-radius: 10px }
#choices li button { margin-left: auto; height: 30px }
#jobs { display: grid; gap: 4px }
.sechead h2 { margin: 0; font-size: 16px }
td.n, th.n { text-align: right; font-variant-numeric: tabular-nums } table.tbl th.n { text-align: right } a.inc { font-weight: 600; text-decoration: none; color: var(--ink) }
a.inc:hover { color: var(--accent); text-decoration: underline } td.cks { white-space: normal } td.cks .pill { margin: 1px 0 }
button:focus-visible, input:focus-visible, a:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px }
@media (max-width: 900px) { main { padding: 16px 16px 40px } }
@media (max-width: 600px) { .statgrid { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px } .stat { padding: 10px 12px }
  .stat .val { font-size: 19px } .stat .sub { font-size: 11.5px }
  table.tbl th:nth-child(3), table.tbl td:nth-child(3) { display: none } table.tbl th, table.tbl td { padding: 8px } }
</style>__TOPBAR__<main>
<div class="phead"><div><h1>Case dossiers</h1><p>One document per incident: every report across books, government files
and case catalogues, the official verdicts side by side, sky and weather checks, the people cited on the same pages, and
where the sources disagree. The model writes only the summary and the open questions; each summary sentence is checked
against the reports it cites, and sentences that fail are left out.</p></div></div>
<div class="statgrid">__STATS__</div>
<div class="find">
  <form id="f" class="filters" role="search">
    <input id="q" name="q" value="__Q__" type="search" placeholder="Incident: Socorro 1964, e:132305, s:4281, entity:35733" autocomplete="off" aria-label="Incident">
    <button type="submit" class="btn">Find</button></form>
  <div id="msg" class="k" aria-live="polite"></div>
  <ul id="choices"></ul>
  <div id="jobs" aria-live="polite"></div>
</div>
<section style="display:grid;gap:10px"><div class="sechead"><h2>Dossiers made</h2></div>
  <div class="tblwrap"><table class="tbl"><thead><tr><th>Incident</th><th class="n">Reports</th><th>Made</th><th>Summary check</th></tr></thead>
  <tbody id="made">__ROWS__</tbody></table></div></section>
</main>
<script>
(() => {
const CFG = __CFG__, T = CFG.token;
const $ = s => document.querySelector(s);
const esc = s => String(s ?? "").replace(/[&<>"]/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;"}[c]));
const q = (p, x = {}) => `${p}?${new URLSearchParams({t: T, ...x})}`;
async function post(path, data) {
  const r = await fetch(q(path), {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(data)});
  const j = await r.json().catch(() => ({error: `HTTP ${r.status}`}));
  if (!r.ok) throw new Error(j.error || `HTTP ${r.status}`);
  return j;
}
function offer(query, label, reports) {
  return `<li>${esc(label)}${reports ? ` · ${reports} report(s)` : ""} <button type="button" class="btn" data-q="${esc(query)}">Build dossier</button></li>`;
}
$("#f").onsubmit = async e => {
  e.preventDefault();
  const query = $("#q").value.trim(); if (!query) return;
  $("#msg").textContent = "looking…"; $("#choices").innerHTML = "";
  try {
    const r = await post("/dossier/resolve", {query});
    if (r.error) { $("#msg").textContent = r.error; return; }
    if (r.subject) {
      $("#msg").textContent = r.subject.note || "";
      $("#choices").innerHTML = offer(query, r.subject.label, r.subject.reports);
    } else {
      $("#msg").textContent = "Several match; pick one:";
      $("#choices").innerHTML = r.choices.map(c => offer(c.query, c.label)).join("");
    }
  } catch (err) { $("#msg").textContent = err.message; }
};
$("#choices").addEventListener("click", async e => {
  const b = e.target.closest("button[data-q]"); if (!b) return;
  try { await post("/dossier/build", {query: b.dataset.q}); $("#msg").textContent = "building…"; poll(); }
  catch (err) { $("#msg").textContent = err.message; }
});
let timer = null;
async function poll() {
  clearTimeout(timer);
  const r = await fetch(q("/dossier/status")); const d = await r.json();
  $("#jobs").innerHTML = d.jobs.slice().reverse().slice(0, 6).map(j => `<div class="k">${esc(j.query)}: <span class="pill dot ${{done: "ok", failed: "bad", building: "info", queued: "info"}[j.status] || "muted"}">${esc(j.status)}</span>` +
    (j.status === "done" ? ` · <a href="${q(`/dossier/view/${j.slug}`)}">open the dossier</a> · summary ${j.check.verified || 0} verified, ${j.dropped} left out`
                         : j.message ? ` · ${esc(j.message)}` : "") + `</div>`).join("");
  if (d.jobs.some(j => j.status === "building" || j.status === "queued")) timer = setTimeout(poll, 2000);
}
poll();
if ($("#q").value) $("#f").requestSubmit();
})();
</script>"""
