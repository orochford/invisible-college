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
body { height: 100vh; display: grid; grid-template-rows: auto auto 1fr; overflow: hidden }
header.ctl { display: flex; gap: 10px 12px; align-items: center; flex-wrap: wrap; padding: 8px 14px; background: var(--surface);
  border-bottom: 1px solid var(--rule) }
#prog { flex: 1; min-width: 200px; font-size: 13px; color: var(--ink-2) }
#prog b { font-variant-numeric: tabular-nums } #prog .ok { color: var(--ok) } #prog .fx { color: var(--accent) }
#prog .dr { color: var(--bad) } #prog .op { color: var(--accent-2) }
#bar { display: flex; height: 6px; background: var(--rule); border-radius: 3px; margin-top: 4px; overflow: hidden }
#bar i { display: block; height: 100%; width: 0; transition: width .2s }
#bar i.ok { background: var(--ok) } #bar i.fx { background: var(--accent) } #bar i.dr { background: var(--bad) }
#split { display: grid; grid-template-columns: 52% 1fr; min-height: 0 }
#left { overflow: auto; background: color-mix(in srgb, var(--band) 88%, var(--paper)); padding: 12px }
#left img { display: block; width: 100%; background: #fff; box-shadow: 0 2px 14px rgba(0,0,0,.35) }
#left .none { color: var(--band-ink); padding: 30px; text-align: center; opacity: .85 }
#right { overflow: auto; padding: 12px 16px; display: grid; align-content: start; gap: 10px }
.eyebrow { font-size: 11px; text-transform: uppercase; letter-spacing: .06em; color: var(--ink-2) }
#head { display: flex; gap: 8px; align-items: center; flex-wrap: wrap }
.coll { font-size: 11px; padding: 1px 8px; border-radius: 9px; color: var(--hue-3);
  background: color-mix(in srgb, var(--hue-3) 12%, var(--surface)); border: 1px solid color-mix(in srgb, var(--hue-3) 35%, transparent) }
#doc { color: var(--ink-2) } #doc b { color: var(--ink); font-family: inherit }
.flag { display: inline-block; font-size: 11px; padding: 0 6px; border-radius: 9px; margin-left: 4px; border: 1px solid }
.flag.bad { color: var(--bad); border-color: color-mix(in srgb, var(--bad) 45%, transparent) }
.flag.good { color: var(--ok); border-color: color-mix(in srgb, var(--ok) 45%, transparent) }
.badge { display: inline-block; font-size: 11px; padding: 1px 7px; border-radius: 9px; border: 1px solid var(--rule) }
.badge.ok { border-color: var(--ok); color: var(--ok) } .badge.fixed { border-color: var(--accent); color: var(--accent) }
.badge.dropped { border-color: var(--bad); color: var(--bad) }
form { display: grid; grid-template-columns: 90px 1fr; gap: 6px 10px; align-items: center; background: var(--surface);
  border: 1px solid var(--rule); border-top: 3px solid var(--hue-4); border-radius: 6px; padding: 12px 14px 12px 8px }
form label { font-size: 12px; color: var(--ink-2); text-align: right }
form input, form textarea { width: 100%; font: 14px/1.4 "Helvetica Neue", Arial, sans-serif; color: var(--ink);
  background: var(--paper); border: 1px solid var(--rule); border-radius: 4px; padding: 5px 8px }
form textarea { min-height: 64px; resize: vertical; font-family: Georgia, serif }
.pg { display: flex; gap: 6px; align-items: center; flex-wrap: wrap } .pg input { width: 110px }
#pg-note { color: var(--ink-2); flex-basis: 100% } #pg-note:empty { display: none }
form .changed { border-color: var(--accent); box-shadow: 0 0 0 1px var(--accent); background: var(--accent-soft) }
.acts { display: flex; gap: 8px; flex-wrap: wrap; align-items: center } .acts button b { font-family: ui-monospace, monospace; opacity: .7;
  font-weight: 400; margin-left: 3px }
.acts button.keep, .acts button.fix, .acts button.drop { color: #fff; font-weight: 600; border: 0; padding: 6px 14px }
button.keep { background: var(--ok) } button.fix { background: var(--accent) } button.drop { background: var(--bad) }
:root[data-theme="dark"] .acts button.keep, :root[data-theme="dark"] .acts button.fix, :root[data-theme="dark"] .acts button.drop { color: #10131a }
@media (prefers-color-scheme: dark) { :root:not([data-theme="light"]) .acts button.keep,
  :root:not([data-theme="light"]) .acts button.fix, :root:not([data-theme="light"]) .acts button.drop { color: #10131a } }
.acts button.keep:hover, .acts button.fix:hover, .acts button.drop:hover { filter: brightness(1.1) }
#pagetext { white-space: pre-wrap; font: 14px/1.55 Georgia, serif; background: var(--surface); border: 1px solid var(--rule);
  border-radius: 4px; padding: 10px 12px; margin: 0; max-height: 46vh; overflow: auto }
mark { background: var(--mark); color: inherit }
#msg { font-size: 13px; min-height: 1.4em } #msg.err { color: var(--bad) } #msg.done { color: var(--ok) }
.keys { font-size: 12px; color: var(--ink-3) } .keys kbd { font: 11px ui-monospace, monospace; padding: 0 4px;
  border: 1px solid var(--rule); border-radius: 3px; background: var(--surface); color: var(--ink-2) }
.emptyq { padding: 40px 20px; text-align: center; color: var(--ink-2); display: grid; gap: 8px; justify-items: center }
.emptyq b { font-size: 18px; color: var(--ok) }
@media (max-width: 900px) { body { height: auto; overflow: auto } #split { grid-template-columns: 1fr } #left { max-height: 60vh } }
@media (max-width: 560px) { form { grid-template-columns: 1fr; gap: 2px; padding: 10px 12px } form label { text-align: left; margin-top: 6px } }
</style>
__TOPBAR__
<header class="ctl">
  <select id="scope" aria-label="queue">
    <option value="unlocated">quote not found on its page</option>
    <option value="unplaced">not placed on the map</option>
    <option value="both">either</option></select>
  <label class="mono"><input type="checkbox" id="all"> include reviewed</label>
  <div id="prog"><span id="progt"></span><div id="bar"><i class="ok"></i><i class="fx"></i><i class="dr"></i></div></div>
  <button id="prev" title="previous (←)">←</button><button id="next" title="next / skip (→)">→</button>
</header>
<div id="split">
  <div id="left"></div>
  <div id="right">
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
      <a id="b-open" target="_blank" rel="noreferrer">open the page view</a>
    </div>
    <div id="msg" role="status"></div>
    <div class="eyebrow">the page as stored</div>
    <pre id="pagetext"></pre>
    <div class="keys"><kbd>k</kbd> keep · <kbd>f</kbd> save fix (<kbd>ctrl</kbd>+<kbd>enter</kbd> in a field) · <kbd>d</kbd> drop ·
      <kbd>s</kbd> or <kbd>→</kbd> skip · <kbd>←</kbd> back · <kbd>q</kbd> selection → quote · <kbd>u</kbd> undo fix ·
      <kbd>[</kbd> <kbd>]</kbd> page. Dropped rows stay in the table but leave searches, the atlas and events.</div>
  </div>
</div>
<script>
const T = __TOKEN__;
const $ = s => document.querySelector(s);
const esc = s => String(s ?? "").replace(/[&<>"]/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;"}[c]));
const q = (p, extra = {}) => `${p}?${new URLSearchParams({t: T, ...extra})}`;
const FIELDS = ["date", "time_of_day", "location", "region", "country", "summary", "quote"];
let ids = [], pos = 0, cur = null, counts = {}, done = 0;
$("#scope").value = __SCOPE__;
let START = __START__;              // ?s=<id>: open this sighting first (from the page view)

function say(text, err = false) { $("#msg").textContent = text; $("#msg").className = err ? "err" : text ? "done" : ""; }
async function post(url, data) {
  const r = await fetch(q(url), {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(data)});
  const j = await r.json().catch(() => ({error: `HTTP ${r.status}`}));
  if (!r.ok) throw new Error(j.error || `HTTP ${r.status}`);
  return j;
}
async function load() {
  const r = await fetch(q("/review/queue", {scope: $("#scope").value, all: $("#all").checked ? "1" : "0"}));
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
  $("#progt").innerHTML = (ids.length ? `<b>${pos + 1}</b> of ${ids.length} in the queue · ` : `queue empty · `) +
    `<b class="op">${open}</b> open of ${total} · <b class="ok">${counts.ok || 0}</b> kept, ` +
    `<b class="fx">${counts.fixed || 0}</b> fixed, <b class="dr">${counts.dropped || 0}</b> dropped`;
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
  $("#coll").innerHTML = cur.collection ? `<span class="coll">${esc(cur.collection)}</span>` : "";
  $("#state").innerHTML = cur.review ? `<span class="badge ${esc(cur.review)}">${esc(cur.review)}</span>` : "";
  const page = cur.pages.find(p => p.idx === cur.page_idx);
  $("#doc").innerHTML = `<b>${esc(cur.document)}</b> <span class="mono">doc ${cur.document_id}` + (page ? ` · p. ${esc(page.label)}` : " · no page") +
    `</span> ` + (cur.quote_located ? `<span class="flag good">quote found</span>` : `<span class="flag bad">quote not found on the page</span>`) +
    (cur.lat != null ? `<span class="flag good">placed: ${esc(cur.geo_precision || "yes")}</span>` : `<span class="flag bad">not placed</span>`);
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
$("#scope").onchange = load; $("#all").onchange = load;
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
