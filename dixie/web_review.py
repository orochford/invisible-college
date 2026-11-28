"""Web UI: fix things in the browser.

/review                       the doubtful-sightings queue: sightings whose quote wasn't found on their page
                              (PURSUE first), one at a time beside the source page. Keep, fix, drop or skip.
POST /review/s/<id>           {action: ok|fix|drop|reopen|undo, fields: {...}}
POST /doc/<id>/edit/<idx>     {text}: replace a page's text by hand (old text kept in page_history)
POST /doc/<id>/reread/<idx>   transcribe the page again with the vision model
POST /doc/<id>/revert/<idx>   put back the page's previous text

Every route needs the token (`t` in the query string); POSTs must also be JSON, which a plain cross-site form
can't send. Dropped sightings are kept in the table but left out of searches, stats, the atlas and events.
"""
from __future__ import annotations

import json

from . import pageview as pv
from . import sightings as sg

PAGE = ("review", "Review", "Doubtful sightings one at a time beside their page: keep, fix or drop.")


def _jsonable(d):
    return json.loads(json.dumps(d, default=str))


def ints_q(v) -> int:
    try:
        return int(v)
    except (TypeError, ValueError):
        return 0


def routes(env) -> list:
    from starlette.responses import HTMLResponse, JSONResponse, PlainTextResponse
    from starlette.routing import Route

    from .pagefix import PageFixError, replace_page_text, reread_page, revert_page

    def bad(msg: str, code: int = 400):
        return JSONResponse({"error": msg}, status_code=code, headers=env.headers)

    async def body(request) -> dict | None:
        if not request.headers.get("content-type", "").startswith("application/json"):
            return None
        try:
            data = await request.json()
        except ValueError:
            return None
        return data if isinstance(data, dict) else None

    def ints(request, *names) -> list[int] | None:
        try:
            return [int(request.path_params[n]) for n in names]
        except (KeyError, ValueError):
            return None

    async def review_page(request):
        if not env.authorized(request):
            return env.denied()
        scope = request.query_params.get("scope", "unlocated")
        from .web_nav import TOPBAR_CSS, topbar
        html = (REVIEW.replace("__STYLE__", pv.STYLE).replace("__TITLE__", pv._h(env.title))
                .replace("__TOPBAR__", TOPBAR_CSS + topbar(request.query_params["t"], "Review", active="review",
                                                            site=env.title))
                .replace("__T__", pv._h(request.query_params["t"]))
                .replace("__TOKEN__", json.dumps(request.query_params["t"]))
                .replace("__SCOPE__", json.dumps(scope if scope in ("unlocated", "unplaced", "both") else "unlocated"))
                .replace("__START__", str(max(0, ints_q(request.query_params.get("s"))))))
        return HTMLResponse(env.skeleton(html), headers=env.headers)

    async def queue(request):
        if not env.authorized(request):
            return env.denied()
        qp = request.query_params
        scope = qp.get("scope", "unlocated")
        try:
            rows = await sg.review_queue((await env.repo()).db, scope, include_reviewed=qp.get("all") == "1")
            counts = await sg.review_counts((await env.repo()).db, scope)
        except ValueError as exc:
            return bad(str(exc))
        return JSONResponse({"ids": [r["id"] for r in rows], "counts": counts}, headers=env.headers)

    async def one(request):
        if not env.authorized(request):
            return env.denied()
        (sid,) = ints(request, "sid") or [0]
        r = await env.repo()
        s = await sg.get_sighting(r.db, sid)
        if s is None:
            return bad(f"no sighting {sid}", 404)
        info = await pv.doc_info(r, s["document_id"])
        s["view"] = info["view"] if info else "text"
        s["pages"] = info["pages"] if info else []
        s.pop("embedding", None)
        return JSONResponse(_jsonable(s), headers=env.headers)

    async def act(request):
        if not env.authorized(request):
            return env.denied()
        data = await body(request)
        if data is None:
            return bad("send JSON")
        (sid,) = ints(request, "sid") or [0]
        try:
            res = await sg.review_sighting(await env.repo(), sid, str(data.get("action", "")),
                                           data.get("fields") or {})
        except (ValueError, TypeError) as exc:
            return bad(str(exc))
        return JSONResponse(_jsonable(res), headers=env.headers)

    async def page_change(request, what: str):
        if not env.authorized(request):
            return env.denied()
        data = await body(request)
        if data is None:
            return bad("send JSON")
        got = ints(request, "doc_id", "idx")
        if not got:
            return bad("bad page")
        doc_id, idx = got
        r = await env.repo()
        try:
            if what == "edit":
                text = data.get("text")
                if not isinstance(text, str):
                    return bad("text is required")
                res = await replace_page_text(r, doc_id, idx, text, "hand edit (web)")
            elif what == "reread":
                res = await reread_page(r, doc_id, idx)
            else:
                res = await revert_page(r, doc_id, idx)
        except PageFixError as exc:
            return bad(str(exc), 409)
        return JSONResponse(_jsonable(res), headers=env.headers)

    async def edit(request):
        return await page_change(request, "edit")

    async def reread(request):
        return await page_change(request, "reread")

    async def revert(request):
        return await page_change(request, "revert")

    async def nope(request):
        return PlainTextResponse("POST only", 405)

    return [Route("/review", review_page), Route("/review/queue", queue),
            Route("/review/s/{sid:int}", one, methods=["GET"]), Route("/review/s/{sid:int}/act", act, methods=["POST"]),
            Route("/doc/{doc_id:int}/edit/{idx:int}", edit, methods=["POST"]),
            Route("/doc/{doc_id:int}/reread/{idx:int}", reread, methods=["POST"]),
            Route("/doc/{doc_id:int}/revert/{idx:int}", revert, methods=["POST"])]


REVIEW = """<title>Review · __TITLE__</title>
<style>__STYLE__
.wrap { max-width: 1500px; margin: 0 auto; padding: 22px 24px 32px; display: grid; gap: 14px; min-width: 0 }
.wrap > * { min-width: 0 }
.stat { align-content: start }
.stat .val { font-variant-numeric: tabular-nums }
.ctl { justify-content: space-between } .ctl .grp { display: flex; flex-wrap: wrap; gap: 8px; align-items: center }
.ctl label.inc { display: flex; gap: 6px; align-items: center; font-size: 13px; color: var(--ink-2) }
#prog { font-size: 13px; color: var(--ink-2); min-width: 180px; flex: 1 1 220px; max-width: 420px }
#prog b { font-variant-numeric: tabular-nums; color: var(--ink) }
#bar { display: flex; height: 6px; background: var(--rule); border-radius: 3px; margin-top: 4px; overflow: hidden }
#bar i { display: block; height: 100%; width: 0; transition: width .2s }
#bar i.ok { background: var(--ok) } #bar i.fx { background: var(--accent) } #bar i.dr { background: var(--bad) }
.nav button { height: 34px; min-width: 40px; border-radius: 8px }
#split { display: grid; grid-template-columns: 52% minmax(0, 1fr); gap: 14px; align-items: start }
#left { position: sticky; top: calc(var(--bar-h) + 12px); max-height: calc(100vh - var(--bar-h) - 24px); overflow: auto;
  background: color-mix(in srgb, var(--band) 88%, var(--paper)); padding: 12px; border-radius: 12px; border: 1px solid var(--rule) }
#left img { display: block; width: 100%; background: #fff; box-shadow: 0 2px 14px rgba(0,0,0,.35) }
#left .none { color: var(--band-ink); padding: 30px; text-align: center; opacity: .85 }
#right { display: grid; align-content: start; gap: 12px; min-width: 0 }
.eyebrow { font-size: 13px; color: var(--ink-2) }
#head { display: flex; gap: 8px; align-items: center; flex-wrap: wrap }
#doc { color: var(--ink-2); display: flex; flex-wrap: wrap; gap: 4px 8px; align-items: center } #doc b { color: var(--ink); font-family: inherit }
form { display: grid; grid-template-columns: 90px 1fr; gap: 8px 10px; align-items: center }
form label { font-size: 13px; color: var(--ink-2); text-align: right }
form input, form textarea { width: 100%; font: 14px/1.4 "Helvetica Neue", Arial, sans-serif; color: var(--ink);
  background: var(--paper); border: 1px solid var(--rule); border-radius: 8px; padding: 6px 10px }
form textarea { min-height: 64px; resize: vertical; font-family: Georgia, serif }
.pg { display: flex; gap: 6px; align-items: center; flex-wrap: wrap } .pg input { width: 130px }
#pg-note { color: var(--ink-2); flex-basis: 100% } #pg-note:empty { display: none }
form .changed { border-color: var(--accent); box-shadow: 0 0 0 1px var(--accent); background: var(--accent-soft) }
.acts { display: flex; gap: 8px; flex-wrap: wrap; align-items: center } .acts button { height: 34px; border-radius: 8px; padding: 0 12px }
.acts button b { font-family: ui-monospace, monospace; opacity: .7; font-weight: 400; margin-left: 3px }
.acts button.keep, .acts button.fix, .acts button.drop { color: #fff; font-weight: 600; border: 0; padding: 0 14px }
button.keep { background: var(--ok) } button.fix { background: var(--accent) } button.drop { background: var(--bad) }
:root[data-theme="dark"] .acts button.keep, :root[data-theme="dark"] .acts button.fix, :root[data-theme="dark"] .acts button.drop { color: #10131a }
@media (prefers-color-scheme: dark) { :root:not([data-theme="light"]) .acts button.keep,
  :root:not([data-theme="light"]) .acts button.fix, :root:not([data-theme="light"]) .acts button.drop { color: #10131a } }
.acts button.keep:hover, .acts button.fix:hover, .acts button.drop:hover { filter: brightness(1.1) }
#b-open { font-size: 13px }
.card h3 { margin: 0 0 8px; font-size: 13px; font-weight: 500; color: var(--ink-2) }
#pagetext { white-space: pre-wrap; font: 14px/1.55 Georgia, serif; background: var(--paper); border: 1px solid var(--rule);
  border-radius: 8px; padding: 10px 12px; margin: 0; max-height: 46vh; overflow: auto; overflow-wrap: anywhere }
mark { background: var(--mark); color: inherit }
#msg { font-size: 13px } #msg:empty { display: none } #msg.err { color: var(--bad) } #msg.done { color: var(--ok) }
.keys { font-size: 12px; color: var(--ink-2) } .keys kbd { font: 11px ui-monospace, monospace; padding: 0 4px;
  border: 1px solid var(--rule); border-radius: 3px; background: var(--surface); color: var(--ink-2) }
.emptyq { padding: 40px 20px; text-align: center; color: var(--band-ink); display: grid; gap: 8px; justify-items: center }
.emptyq b { font-size: 18px; color: var(--ok) }
@media (max-width: 1000px) { #split { grid-template-columns: 1fr } #left { position: static; max-height: 60vh } }
@media (max-width: 900px) { .wrap { padding: 16px 16px 32px } }
@media (max-width: 560px) { form { grid-template-columns: 1fr; gap: 2px } form label { text-align: left; margin-top: 6px }
  .statgrid { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px } .stat { padding: 10px 12px } .stat .val { font-size: 19px }
  .stat .sub { font-size: 11.5px } .ctl .seg { max-width: 100%; overflow-x: auto } }
</style>
__TOPBAR__
<div class="wrap">
  <div class="phead"><div><h1>Review</h1><p>Doubtful sightings one at a time beside their page: keep, fix or drop</p></div>
    <a class="btn ghost" id="b-open" target="_blank" rel="noreferrer">Open the page view</a></div>
  <div class="statgrid">
    <div class="stat g1"><span class="lab">Open</span><span class="val" id="n-open">–</span><span class="sub" id="n-total">in this queue</span></div>
    <div class="stat g2"><span class="lab">Kept</span><span class="val" id="n-ok">–</span><span class="sub">quote or place confirmed</span></div>
    <div class="stat g3"><span class="lab">Fixed</span><span class="val" id="n-fixed">–</span><span class="sub">corrected by hand</span></div>
    <div class="stat"><span class="lab">Dropped</span><span class="val" id="n-dropped" style="color:var(--bad)">–</span><span class="sub">kept in the table, left out of results</span></div>
  </div>
  <div class="filters ctl">
    <div class="grp">
      <span class="seg" id="scope" role="group" aria-label="Queue">
        <button type="button" data-v="unlocated" aria-pressed="false">Quote not found</button>
        <button type="button" data-v="unplaced" aria-pressed="false">Not on the map</button>
        <button type="button" data-v="both" aria-pressed="false">Either</button></span>
      <label class="inc"><input type="checkbox" id="all"> Include reviewed</label>
    </div>
    <div id="prog"><span id="progt"></span><div id="bar"><i class="ok"></i><i class="fx"></i><i class="dr"></i></div></div>
    <div class="grp nav"><button id="prev" title="previous (←)" aria-label="previous">←</button><button id="next" title="next / skip (→)" aria-label="next">→</button></div>
  </div>
  <div id="split">
    <div id="left"></div>
    <div id="right">
      <div class="card" style="display:grid;gap:10px">
        <div id="head"><span class="eyebrow" id="eyebrow"></span><span id="coll"></span><span id="state"></span></div>
        <div id="doc"></div>
        <form id="f" autocomplete="off">
          <label for="f-date">date</label><input id="f-date" name="date">
          <label for="f-time">time</label><input id="f-time" name="time_of_day">
          <label for="f-location">place</label><input id="f-location" name="location">
          <label for="f-region">region</label><input id="f-region" name="region">
          <label for="f-country">country</label><input id="f-country" name="country">
          <label for="f-page">page</label><span class="pg"><button type="button" id="pg-prev" title="previous page ([)">‹</button>
            <input id="f-page" name="page" placeholder="page label, e.g. 12"><button type="button" id="pg-next" title="next page (])">›</button>
            <span id="pg-note" class="mono"></span></span>
          <label for="f-summary">summary</label><textarea id="f-summary" name="summary"></textarea>
          <label for="f-quote">quote</label><textarea id="f-quote" name="quote"></textarea>
        </form>
        <div class="acts">
          <button class="keep" id="b-ok">Keep <b>k</b></button>
          <button class="fix" id="b-fix">Save fix <b>f</b></button>
          <button class="drop" id="b-drop">Drop <b>d</b></button>
          <button id="b-skip">Skip <b>s</b></button>
          <button id="b-sel" title="put the text selected on the page into the quote field">Selection → quote <b>q</b></button>
          <button id="b-undo" title="put back the values the last fix replaced">Undo fix <b>u</b></button>
        </div>
        <div id="msg" role="status"></div>
      </div>
      <div class="card"><h3>The page as stored</h3><pre id="pagetext"></pre></div>
      <div class="keys"><kbd>k</kbd> keep · <kbd>f</kbd> save fix (<kbd>ctrl</kbd>+<kbd>enter</kbd> in a field) · <kbd>d</kbd> drop ·
        <kbd>s</kbd> or <kbd>→</kbd> skip · <kbd>←</kbd> back · <kbd>q</kbd> selection → quote · <kbd>u</kbd> undo fix ·
        <kbd>[</kbd> <kbd>]</kbd> page. Dropped rows stay in the table but leave searches, the atlas and events.</div>
    </div>
  </div>
</div>
<script>
const T = __TOKEN__;
const $ = s => document.querySelector(s);
const esc = s => String(s ?? "").replace(/[&<>"]/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;"}[c]));
const q = (p, extra = {}) => `${p}?${new URLSearchParams({t: T, ...extra})}`;
const FIELDS = ["date", "time_of_day", "location", "region", "country", "summary", "quote"];
let ids = [], pos = 0, cur = null, counts = {}, done = 0;
let SCOPE = __SCOPE__;
function setScope(v) { SCOPE = v; document.querySelectorAll("#scope button").forEach(b => b.setAttribute("aria-pressed", String(b.dataset.v === v))); }
setScope(SCOPE);
let START = __START__;              // ?s=<id>: open this sighting first (from the page view)

function say(text, err = false) { $("#msg").textContent = text; $("#msg").className = err ? "err" : text ? "done" : ""; }
async function post(url, data) {
  const r = await fetch(q(url), {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(data)});
  const j = await r.json().catch(() => ({error: `HTTP ${r.status}`}));
  if (!r.ok) throw new Error(j.error || `HTTP ${r.status}`);
  return j;
}
async function load() {
  const r = await fetch(q("/review/queue", {scope: SCOPE, all: $("#all").checked ? "1" : "0"}));
  const j = await r.json(); ids = j.ids; counts = j.counts; pos = 0; done = 0;
  if (START) { ids = [START, ...ids.filter(x => x !== START)]; START = 0; }
  if (!ids.length) { cur = null; $("#eyebrow").textContent = "nothing left in this queue"; $("#coll").innerHTML = "";
    $("#state").innerHTML = ""; $("#doc").textContent = "";
    $("#left").innerHTML = `<div class="emptyq"><b>All done here.</b><span>Every sighting in this queue has been reviewed.</span>` +
      `<span>Try another queue above, tick “include reviewed” to look again, or go to the <a style="color:inherit" href="${q("/atlas")}">atlas</a>.</span></div>`;
    $("#pagetext").textContent = ""; progress(); return; }
  show(0);
}
function progress() {
  const open = counts.open || 0, total = Object.values(counts).reduce((a, b) => a + b, 0);
  $("#progt").innerHTML = ids.length ? `<b>${pos + 1}</b> of ${ids.length} in the queue` : `queue empty`;
  $("#n-open").textContent = open.toLocaleString(); $("#n-total").textContent = `of ${total.toLocaleString()} in this queue`;
  for (const k of ["ok", "fixed", "dropped"]) $(`#n-${k}`).textContent = (counts[k] || 0).toLocaleString();
  for (const [cls, k] of [["ok", "ok"], ["fx", "fixed"], ["dr", "dropped"]])
    $(`#bar i.${cls}`).style.width = total ? ((counts[k] || 0) / total * 100) + "%" : "0";
}
function pattern(str) {
  const words = (str || "").toLowerCase().match(/[\\p{L}\\p{N}]+/gu) || [];
  return words.length ? words.slice(0, 12).map(w => w.replace(/[.*+?^${}()|[\\]\\\\]/g, "\\\\$&")).join("[^\\\\p{L}\\\\p{N}]+") : null;
}
function marked(text, quote) {
  const p = pattern(quote); const m = p && new RegExp(p, "iu").exec(text);
  if (!m) return esc(text);
  return esc(text.slice(0, m.index)) + "<mark>" + esc(m[0]) + "</mark>" + esc(text.slice(m.index + m[0].length));
}
function pageIdxFromLabel(v) {
  v = (v || "").trim(); if (!v) return null;
  let i = cur.pages.findIndex(p => p.label === v);
  if (i < 0 && /^\\d+$/.test(v)) i = +v - 1;
  return i >= 0 && i < cur.pages.length ? cur.pages[i].idx : undefined;
}
async function suggestPage() {
  // no page recorded: look for the quote's words in the document and offer the first page that has them
  const words = (cur.quote || cur.location || "").match(/[\\p{L}\\p{N}]{4,}/gu) || [];
  for (const n of [5, 3, 1]) {
    if (words.length < n && n > 1) continue;
    const r = await fetch(q(`/doc/${cur.document_id}/find`, {q: words.slice(0, n).join(" ")}));
    const hits = r.ok ? await r.json() : [];
    if (hits.length) return hits[0].idx;
  }
  return null;
}
function setPageField(idx) {
  const pg = $("#f-page"), page = cur.pages.find(p => p.idx === idx);
  if (!page) return; pg.value = page.label; pg.classList.toggle("changed", pg.value !== pg.dataset.orig); showPage(idx);
}
function stepPage(d) {
  const at = pageIdxFromLabel($("#f-page").value) ?? cur.page_idx ?? shownIdx;
  const i = cur.pages.findIndex(p => p.idx === at); const nxt = cur.pages[Math.max(0, Math.min(cur.pages.length - 1, (i < 0 ? 0 : i + d)))];
  if (nxt) setPageField(nxt.idx);
}
let shownIdx = null;
async function showPage(idx) {
  const L = $("#left");
  $("#pg-note").textContent = "";
  if (idx == null) {
    const guess = cur.pages.length ? await suggestPage() : null;
    if (guess == null) { L.innerHTML = `<div class="none">No page recorded for this sighting, and its words weren't found in the document. Use ‹ › to look for it, then save.</div>`;
      $("#pagetext").textContent = ""; shownIdx = null; return; }
    idx = guess;
    $("#pg-note").textContent = `no page recorded · showing p. ${cur.pages.find(p => p.idx === idx).label}, found by searching; ‹ › to confirm or change`;
  }
  shownIdx = idx;
  if (cur.view === "pdf") L.innerHTML = `<img alt="page" src="${q(`/doc/${cur.document_id}/page/${idx}.jpg`)}">`;
  else if (cur.view === "image") L.innerHTML = `<img alt="image" src="${q(`/doc/${cur.document_id}/file`)}">`;
  else L.innerHTML = `<div class="none">No page image for this document (${esc(cur.view)}); the stored text is on the right.</div>`;
  const r = await fetch(q(`/doc/${cur.document_id}/text/${idx}`));
  const d = r.ok ? await r.json() : {text: ""};
  $("#pagetext").innerHTML = marked(d.text || "(no text)", $("#f-quote").value);
  const m = $("#pagetext mark"); if (m) m.scrollIntoView({block: "center"});
}
async function show(i, keepMsg = false) {
  pos = Math.max(0, Math.min(ids.length - 1, i)); progress(); if (!keepMsg) say("");
  const r = await fetch(q(`/review/s/${ids[pos]}`)); cur = await r.json();
  $("#eyebrow").textContent = `sighting ${cur.id}`;
  $("#coll").innerHTML = cur.collection ? `<span class="pill dot h3">${esc(cur.collection)}</span>` : "";
  $("#state").innerHTML = cur.review ? `<span class="pill ${{ok: "ok", fixed: "info", dropped: "bad"}[cur.review] || "muted"}">${esc(cur.review)}</span>` : "";
  const page = cur.pages.find(p => p.idx === cur.page_idx);
  $("#doc").innerHTML = `<b>${esc(cur.document)}</b> <span class="mono">doc ${cur.document_id}` + (page ? ` · p. ${esc(page.label)}` : " · no page") +
    `</span> ` + (cur.quote_located ? `<span class="pill dot ok">quote found</span>` : `<span class="pill dot bad">quote not found on the page</span>`) +
    (cur.lat != null ? `<span class="pill dot ok">placed: ${esc(cur.geo_precision || "yes")}</span>` : `<span class="pill dot bad">not placed</span>`);
  for (const k of FIELDS) { const el = $(`#f [name=${k}]`); el.value = cur[k] ?? ""; el.dataset.orig = el.value; el.classList.remove("changed"); }
  const pg = $("#f-page"); pg.value = page ? page.label : ""; pg.dataset.orig = pg.value; pg.classList.remove("changed");
  $("#b-undo").disabled = !(cur.review_prev && cur.review_prev.length);
  $("#b-open").href = q(`/doc/${cur.document_id}`, {s: cur.id, ...(cur.page_idx != null ? {p: cur.page_idx} : {})});
  showPage(cur.page_idx);
}
$("#f").addEventListener("input", e => { e.target.classList.toggle("changed", e.target.value !== e.target.dataset.orig);
  if (e.target.name === "page") { const idx = pageIdxFromLabel(e.target.value); if (idx !== undefined) showPage(idx); }
  if (e.target.name === "quote") showPage(pageIdxFromLabel($("#f-page").value) ?? cur.page_idx); });
function fixFields() {
  const out = {};
  for (const k of FIELDS) { const el = $(`#f [name=${k}]`); if (el.value !== el.dataset.orig) out[k] = el.value; }
  const pg = $("#f-page");
  if (pg.value !== pg.dataset.orig) { const idx = pageIdxFromLabel(pg.value);
    if (idx === undefined) throw new Error(`no page '${pg.value}' in this document`); out.page_idx = idx; }
  return out;
}
async function act(action) {
  if (!cur) return;
  try {
    const fields = action === "fix" ? fixFields() : {};
    const res = await post(`/review/s/${cur.id}/act`, {action, fields});
    const was = cur.review || "open"; const now = res.sighting.review || "open";
    counts[was] = (counts[was] || 1) - 1; counts[now] = (counts[now] || 0) + 1;
    let note = {ok: "kept", fix: res.changed.length ? `fixed: ${res.changed.join(", ")}` : "nothing changed: kept",
      drop: "dropped (kept in the table, left out of results)", undo: `undone: ${res.changed.join(", ")}`}[action] || action;
    if (res.rerun.length) note += ` · run ${res.rerun.join(", ")} to update the map, sky check and events`;
    say(note);
    if (action === "undo") return show(pos, true);
    if (!$("#all").checked) { ids.splice(pos, 1); if (!ids.length) return load(); return show(pos, true); }
    show(pos + 1, true);
  } catch (e) { say(e.message, true); }
}
$("#b-ok").onclick = () => act("ok"); $("#b-fix").onclick = () => act("fix"); $("#b-drop").onclick = () => act("drop");
$("#b-undo").onclick = () => act("undo"); $("#b-skip").onclick = () => show(pos + 1);
$("#prev").onclick = () => show(pos - 1); $("#next").onclick = () => show(pos + 1);
$("#b-sel").onclick = () => { const s = String(getSelection()).trim();
  if (!s) return say("select the passage in the page text first", true);
  const el = $("#f-quote"); el.value = s; el.classList.toggle("changed", el.value !== el.dataset.orig);
  showPage(pageIdxFromLabel($("#f-page").value) ?? cur.page_idx); };
document.querySelectorAll("#scope button").forEach(b => b.onclick = () => { if (b.dataset.v !== SCOPE) { setScope(b.dataset.v); load(); } });
$("#all").onchange = load;
$("#pg-prev").onclick = () => stepPage(-1); $("#pg-next").onclick = () => stepPage(1);
addEventListener("keydown", e => {
  if (e.target.matches("input, textarea, select")) {
    if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) { e.preventDefault(); act("fix"); }
    else if (e.key === "Escape") e.target.blur();
    return;
  }
  const k = e.key;
  if (k === "k") act("ok"); else if (k === "f") act("fix"); else if (k === "d") act("drop"); else if (k === "u") act("undo");
  else if (k === "s" || k === "ArrowRight") show(pos + 1); else if (k === "ArrowLeft") show(pos - 1);
  else if (k === "q") $("#b-sel").click(); else if (k === "[") stepPage(-1); else if (k === "]") stepPage(1); else return;
  e.preventDefault();
});
load();
</script>"""
