"""The atlas: one self-contained HTML page with the sightings on a world map and a year timeline.

`dixie atlas [--out FILE]` writes the page from the current sightings, sky checks and events. Only rows
placed to a town, site, grid reference or coordinates are drawn by default (region-level ones on request;
country-level placements never, since they would pile up on a country's centre). The world outline is
Natural Earth 1:110m via world-atlas (cached in ~/.cache/dixie); d3 and topojson load from cdnjs.
"""
from __future__ import annotations

import json
from datetime import datetime, timezone
from pathlib import Path

import httpx

WORLD_URL = "https://cdn.jsdelivr.net/npm/world-atlas@2.0.2/countries-110m.json"
COLS = ["id", "date", "year", "lat", "lon", "prec", "place", "country", "group", "outcome", "expl", "summary",
        "doc", "doc_id", "page", "coll", "sky", "light", "event", "ev_docs", "ev_colls", "cls", "shape", "sensors",
        "time"]


TOKEN_SLOT = "atlas-token-slot"   # the shared header is built once (the page is cached); the script puts the token in


async def sky_text(repo, sid: int) -> str | None:
    """One sighting's sky-check summary, for the case card of the lean (web UI) atlas."""
    async with repo.db.acquire() as c:
        v = await c.fetchval("SELECT summary FROM sky_checks WHERE sighting_id = $1", sid)
    return (v or "")[:420] or None


def _group(outcome: str | None, cls: str | None) -> str:
    o = (outcome or "").lower()
    if (cls or "").startswith("D") or o.startswith("unresolved"):
        return "unexplained"
    if o.startswith(("resolved", "hoax")):
        return "explained"
    if o.startswith(("insufficient", "under analysis")) or cls == "C":
        return "insufficient"
    return "unstated"


def _world() -> dict:
    f = Path.home() / ".cache" / "dixie" / "countries-110m.json"
    if not f.exists():
        f.parent.mkdir(parents=True, exist_ok=True)
        r = httpx.get(WORLD_URL, timeout=60, follow_redirects=True)
        r.raise_for_status()
        f.write_bytes(r.content)
    return json.loads(f.read_text())


_LAND: dict = {}


def land_svg_path(width: float, height: float) -> str:
    """Country outlines (Natural Earth 1:110m, the atlas's data) as one SVG path in an equirectangular
    projection of width x height, for server-drawn maps. Decodes the TopoJSON arcs; cached per size."""
    key = (width, height)
    if key in _LAND:
        return _LAND[key]
    w = _world()
    (kx, ky), (tx, ty) = w["transform"]["scale"], w["transform"]["translate"]
    arcs = []
    for arc in w["arcs"]:
        x = y = 0
        pts = []
        for dx, dy in arc:
            x += dx
            y += dy
            lon, lat = x * kx + tx, y * ky + ty
            pts.append(((lon + 180) / 360 * width, (90 - lat) / 180 * height))
        arcs.append(pts)

    def ring(idx: list[int]) -> str:
        pts = []
        for i in idx:
            a = arcs[i] if i >= 0 else arcs[~i][::-1]
            pts.extend(a if not pts else a[1:])
        if len(pts) < 3:
            return ""
        # A ring that crosses the 180th meridian jumps across the map; unwrap it so it stays continuous
        # (running off one edge), then draw it again shifted by a map width so the overflow shows on the
        # other side. The svg clips to its viewBox.
        un = [pts[0]]
        for x, y in pts[1:]:
            px = un[-1][0]
            while x - px > width / 2:
                x -= width
            while px - x > width / 2:
                x += width
            un.append((x, y))
        lo, hi = min(x for x, _ in un), max(x for x, _ in un)
        shifts = [0.0] + ([width] if lo < 0 else []) + ([-width] if hi > width else [])
        return "".join("M" + "L".join(f"{x + d:.1f},{y:.1f}" for x, y in un) + "Z" for d in shifts)

    out = []
    for g in w["objects"]["countries"]["geometries"]:
        polys = g.get("arcs") or []
        if g.get("type") == "Polygon":
            polys = [polys]
        for poly in polys:
            out.extend(ring(r) for r in poly)
    _LAND[key] = "".join(out)
    return _LAND[key]


async def build_atlas(repo, out: Path, title: str = "Invisible College Atlas") -> dict:
    page, stats = await atlas_html(repo, title, full=True)      # a file on its own: everything inline
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_text(page, encoding="utf-8")
    return {**stats, "path": str(out), "bytes": out.stat().st_size}


async def atlas_html(repo, title: str = "Invisible College Atlas", full: bool = False) -> tuple[str, dict]:
    """The atlas page (without the html/head/body skeleton) and its counts.

    Served by the web UI (full=False) the page stays lean: each row carries 1 instead of its sky-check text, which
    the case card fetches from /atlas/sky/<id> when the case is opened (the sky text was over a third of the page).
    Document titles and collection names go once into lookup tables either way, not on every row."""
    async with repo.db.acquire() as c:
        rows = await c.fetch(
            "SELECT s.id, s.date, s.year, s.lat, s.lon, s.geo_precision, s.location, s.country, s.outcome, "
            "s.explanation, s.summary, d.title AS doc, s.document_id, s.page_idx, c.name AS coll, k.summary AS sky, "
            "k.data->>'light' AS light, es.event_id, e.n_documents, e.n_collections, s.source_class, s.shape, "
            "s.sensors, s.time_of_day FROM sightings s JOIN documents d ON d.id=s.document_id "
            "LEFT JOIN collections c ON c.id=d.collection_id LEFT JOIN sky_checks k ON k.sighting_id=s.id "
            "LEFT JOIN event_sightings es ON es.sighting_id=s.id LEFT JOIN events e ON e.id=es.event_id "
            "WHERE s.review IS DISTINCT FROM 'dropped' "      # dropped in hand review
            "ORDER BY s.year NULLS LAST, s.date NULLS LAST, s.id")
    colls = sorted({r["coll"] for r in rows if r["coll"]})
    cix = {c: i for i, c in enumerate(colls)}
    docs: dict[int, str] = {}
    data = []
    for r in rows:
        docs.setdefault(r["document_id"], (r["doc"] or "")[:110])
        sky = (r["sky"] or "")[:420] or None
        data.append([r["id"], r["date"], r["year"],
                     round(r["lat"], 4) if r["lat"] is not None else None,
                     round(r["lon"], 4) if r["lon"] is not None else None,
                     r["geo_precision"], (r["location"] or "")[:120], r["country"],
                     _group(r["outcome"], r["source_class"]), r["outcome"], r["explanation"],
                     (r["summary"] or "")[:420], None, r["document_id"],
                     (r["page_idx"] + 1) if r["page_idx"] is not None else None, cix.get(r["coll"]),
                     sky if full or sky is None else 1, r["light"], r["event_id"], r["n_documents"],
                     r["n_collections"], r["source_class"], r["shape"], ", ".join(r["sensors"] or []) or None,
                     r["time_of_day"]])
    payload = {"cols": COLS, "rows": data,
               "built": datetime.now(timezone.utc).strftime("%Y-%m-%d %H:%M UTC"),
               "collections": colls, "docs": docs}
    from .web_nav import TOPBAR_CSS, topbar
    site = title[:-len(" Atlas")] if title.endswith(" Atlas") else title
    page = TEMPLATE.replace("__TITLE__", title).replace(
        "__TOPBAR__", TOPBAR_CSS + topbar(TOKEN_SLOT, "Atlas", active="atlas", site=site)).replace(
    "__SITE__", site.replace("&", "&amp;").replace("<", "&lt;"))
    page = page.replace("__DATA__", json.dumps(payload, ensure_ascii=False, separators=(",", ":")).replace("</", "<\\/"))
    page = page.replace("__WORLD__", json.dumps(_world(), separators=(",", ":")).replace("</", "<\\/"))
    placed = sum(1 for r in data if r[3] is not None and r[5] in ("place", "grid", "coordinates"))
    return page, {"sightings": len(data), "placed": placed}


TEMPLATE = r"""<title>__TITLE__</title>
<meta name="claude:viewport-fit-sides" content="cover">
<link rel="preconnect" href="https://fonts.googleapis.com">
<link rel="preconnect" href="https://fonts.gstatic.com" crossorigin>
<link rel="stylesheet" href="https://fonts.googleapis.com/css2?family=Archivo:wdth,wght@75..100,400..800&family=IBM+Plex+Mono:wght@400;500&display=swap">
<style>
/* Layout: a plotting-room table. Header strip, filters in one row, the map beside a case card and list,
   the year strip underneath. */
:root {
  --paper: #f5f2eb; --surface: #ffffff; --ink: #1b1d24; --ink-2: #4a4f5c; --ink-3: #737887;
  --rule: #e2ddd2; --land: #dfe5e3; --land-edge: #c3ccc9; --ocean: #f6f8f9; --grat: #e4e9eb;
  --accent: #2b59c3; --accent-soft: #e6ecfa; --accent-2: #c8761b; --band: #1c2a3a; --band-ink: #f3efe6;
  --hue-1: #c8761b; --hue-2: #1f8a70; --hue-3: #2b59c3; --hue-4: #7a4cc2; --ok: #2e7d4f; --warn: #b7791f; --bad: #b03a2e;
  --g-unexplained: #2a78d6; --g-explained: #eb6834; --g-insufficient: #1baf7a; --g-unstated: #9aa4ab;
  --ring: #ffffff; --bar: #8f9ba4; --bar-on: #2b59c3;
  --display: "Archivo", "Helvetica Neue", Arial, sans-serif;
  --body: "Archivo", "Helvetica Neue", Arial, sans-serif;
  --mono: "IBM Plex Mono", ui-monospace, "SFMono-Regular", Menlo, monospace;
}
@media (prefers-color-scheme: dark) { :root:not([data-theme="light"]) {
  --paper: #12151c; --surface: #1a1f29; --ink: #ebe7df; --ink-2: #b2b6c2; --ink-3: #8a8f9c;
  --rule: #2a303c; --land: #202b33; --land-edge: #33414b; --ocean: #131b21; --grat: #1b252c;
  --accent: #7ea2ff; --accent-soft: #1f2a44; --accent-2: #f0a54a; --band: #0b0e14; --band-ink: #ebe7df;
  --hue-1: #f0a54a; --hue-2: #4fc3a1; --hue-3: #7ea2ff; --hue-4: #b493f0; --ok: #5cc28a; --warn: #e0b34f; --bad: #ef7a6c;
  --g-unexplained: #3987e5; --g-explained: #d95926; --g-insufficient: #199e70; --g-unstated: #6c7880;
  --ring: #1a1f29; --bar: #56636d; --bar-on: #7ea2ff; color-scheme: dark } }
:root[data-theme="dark"] {
  --paper: #12151c; --surface: #1a1f29; --ink: #ebe7df; --ink-2: #b2b6c2; --ink-3: #8a8f9c;
  --rule: #2a303c; --land: #202b33; --land-edge: #33414b; --ocean: #131b21; --grat: #1b252c;
  --accent: #7ea2ff; --accent-soft: #1f2a44; --accent-2: #f0a54a; --band: #0b0e14; --band-ink: #ebe7df;
  --hue-1: #f0a54a; --hue-2: #4fc3a1; --hue-3: #7ea2ff; --hue-4: #b493f0; --ok: #5cc28a; --warn: #e0b34f; --bad: #ef7a6c;
  --g-unexplained: #3987e5; --g-explained: #d95926; --g-insufficient: #199e70; --g-unstated: #6c7880;
  --ring: #1a1f29; --bar: #56636d; --bar-on: #7ea2ff; color-scheme: dark }
* { box-sizing: border-box }
body { background: var(--paper); color: var(--ink); font-family: var(--body); font-size: 14px; line-height: 1.45; margin: 0 }
.wrap { max-width: 1400px; margin: 0 auto; display: grid; gap: 18px; grid-template-columns: minmax(0, 1fr);
  padding-left: max(24px, env(safe-area-inset-left, 0px)); padding-right: max(24px, env(safe-area-inset-right, 0px));
  padding-block: 24px 40px }
.wrap > * { min-width: 0 }
@media (max-width: 640px) { .wrap { padding-left: max(16px, env(safe-area-inset-left, 0px));
  padding-right: max(16px, env(safe-area-inset-right, 0px)); padding-block: 16px 32px } }
.topbar { font-family: "Helvetica Neue", Arial, sans-serif; line-height: 1.5 }
body.standalone .dx-side, body.standalone .topbar .dx-search, body.standalone #dx-side-toggle { display: none }
html:has(body.standalone) { padding-left: 0 }
/* page header, stat cards, filter bar: the shared ARTEX-style components (webassets/style.css), restated here because
   the atlas is also written as a standalone file with its own tokens */
body.served .phead h1 .site { display: none }
.phead { display: flex; align-items: flex-end; justify-content: space-between; gap: 12px; flex-wrap: wrap }
.phead h1 { margin: 0; font-family: "Helvetica Neue", Arial, sans-serif; font-size: 22px; line-height: 1.25; font-weight: 700 }
.phead p { margin: 4px 0 0; color: var(--ink-2); font-size: 14px }
.built { font-size: 13px; color: var(--ink-2) }
.statgrid { display: grid; gap: 12px; grid-template-columns: repeat(auto-fit, minmax(160px, 1fr)) }
@media (max-width: 640px) { .statgrid { grid-template-columns: repeat(2, minmax(0, 1fr)) } }
.stat { display: grid; gap: 6px; align-content: start; padding: 14px 16px; background: var(--surface);
  border: 1px solid var(--rule); border-radius: 12px; font-family: "Helvetica Neue", Arial, sans-serif }
.stat .lab { font-size: 13px; color: var(--ink-2) }
.stat .val { font-size: 24px; font-weight: 600; line-height: 1.1; font-variant-numeric: tabular-nums; color: var(--hue, var(--ink)) }
.stat:nth-child(1) { --hue: var(--accent-2) } .stat:nth-child(2) { --hue: var(--hue-2) }
.stat:nth-child(3) { --hue: var(--hue-4) } .stat:nth-child(4) { --hue: var(--g-unexplained) }
.seg { display: inline-flex; flex-wrap: wrap; max-width: 100%; padding: 3px; gap: 2px; border: 1px solid var(--rule);
  border-radius: 10px; background: var(--paper) }
.only { display: flex; flex-wrap: wrap; gap: 4px 14px; align-items: baseline; padding: 10px 14px; font-size: 13px;
  background: var(--surface); border: 1px solid var(--rule); border-left: 3px solid var(--accent); border-radius: 12px; color: var(--ink-2) }
.only b { color: var(--ink) } .only a { color: inherit } .only[hidden] { display: none }
.filters { display: flex; flex-wrap: wrap; gap: 8px; align-items: center }
.filters label { display: inline-flex; align-items: center; gap: 6px; font-size: 13px; color: var(--ink-2); cursor: pointer }
.filters label.box { height: 34px; padding: 0 10px; border: 1px solid var(--rule); border-radius: 8px; background: var(--surface) }
.chip { display: inline-flex; align-items: center; gap: 6px; border: 0; border-radius: 7px;
  padding: 4px 10px; font-size: 13px; background: none; color: var(--ink-2); cursor: pointer; font-family: inherit; white-space: nowrap }
.chip[aria-pressed="true"] { background: var(--surface); color: var(--ink); font-weight: 600; box-shadow: 0 1px 2px rgba(0, 0, 0, .08) }
.chip[aria-pressed="false"] { color: var(--ink-3); opacity: .7 }
.chip i { width: 9px; height: 9px; border-radius: 50%; display: inline-block }
.chip:focus-visible, button:focus-visible, input:focus-visible, select:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px }
select, input[type="search"] { font: inherit; font-size: 13px; color: var(--ink); background: var(--surface);
  border: 1px solid var(--rule); border-radius: 6px; padding: 4px 8px; max-width: 100% }
.filters select, .filters input[type="search"] { height: 34px; padding: 0 10px; border-radius: 8px }
input[type="search"] { flex: 1 1 220px; min-width: 0 }
.main { display: grid; grid-template-columns: minmax(0, 1fr) 360px; gap: 14px; align-items: start }
@media (max-width: 980px) { .main { grid-template-columns: minmax(0, 1fr) } }
.panel { background: var(--surface); border: 1px solid var(--rule); border-radius: 12px; min-width: 0 }
.map { border-radius: 12px 12px 0 0 }
.map { position: relative; overflow: hidden }
.map svg { display: block; width: 100%; height: auto; touch-action: none; cursor: grab }
.map svg:active { cursor: grabbing }
.sphere { fill: var(--ocean) } .grat { fill: none; stroke: var(--grat); stroke-width: .6 }
.land { fill: var(--land); stroke: var(--land-edge); stroke-width: .5 }
.pt { stroke: var(--ring); cursor: pointer }
.pt.sel { stroke: var(--ink); }
.maptools { position: absolute; right: 10px; top: 10px; display: flex; gap: 6px }
.yearbig { position: absolute; left: 14px; bottom: 10px; pointer-events: none; font-family: var(--display);
  font-stretch: 78%; font-weight: 800; font-size: clamp(34px, 7vw, 76px); line-height: .9; color: var(--ink);
  opacity: .78; text-shadow: 0 0 6px var(--surface), 0 0 14px var(--surface) }
.yearbig small { display: block; font: 500 12.5px var(--mono); opacity: .9; margin-top: 4px; letter-spacing: 0 }
.tl-tools { align-items: center; flex-wrap: wrap }
.tl-tools label { font: 12px var(--mono); color: var(--ink-2); display: inline-flex; gap: 4px; align-items: center }
.tl-tools select { font: 12px var(--mono) }
.tl-tools button:focus-visible, .tl-tools select:focus-visible { outline: 2px solid var(--accent); outline-offset: 1px }
@media (prefers-reduced-motion: reduce) { .pt { transition: none !important } }
.maptools button, .tl-tools button { font: 12px var(--mono); background: var(--surface); color: var(--ink);
  border: 1px solid var(--rule); border-radius: 4px; padding: 3px 8px; cursor: pointer }
.legend { display: flex; flex-wrap: wrap; gap: 4px 16px; padding: 8px 12px; border-top: 1px solid var(--rule);
  font-size: 12.5px; color: var(--ink-2) }
.legend span { display: inline-flex; align-items: center; gap: 6px }
.legend i { width: 9px; height: 9px; border-radius: 50%; display: inline-block }
.legend .big i { width: 13px; height: 13px; border: 2px solid var(--ring); outline: 1px solid var(--ink-3) }
.tip { position: absolute; pointer-events: none; background: var(--surface); color: var(--ink); border: 1px solid var(--rule);
  border-radius: 4px; padding: 6px 8px; font-size: 12px; max-width: 280px; box-shadow: 0 2px 8px rgb(0 0 0 / .12) }
.side { display: grid; gap: 14px; min-width: 0 }
.card { padding: 14px 16px; display: grid; gap: 8px; border-left: 3px solid var(--card-hue, var(--rule)) }
.card h2 { margin: 0; font-family: var(--display); font-stretch: 85%; font-size: 17px; font-weight: 700; text-wrap: balance }
.eyebrow { font-family: var(--mono); font-size: 11px; letter-spacing: .06em; text-transform: uppercase; color: var(--ink-3) }
.kv { display: grid; grid-template-columns: 92px minmax(0, 1fr); gap: 3px 10px; font-size: 13px }
.kv dt { color: var(--ink-3); font-size: 12px } .kv dd { margin: 0; overflow-wrap: anywhere }
.mono { font-family: var(--mono); font-size: 12px }
.badge { display: inline-flex; align-items: center; gap: 6px; font-size: 12px; font-weight: 600 }
.badge i { width: 9px; height: 9px; border-radius: 50% }
.sky { font-size: 12.5px; color: var(--ink-2); border-left: 2px solid var(--rule); padding-left: 10px }
.empty { color: var(--ink-3); font-size: 13px }
.list { max-height: 420px; overflow: auto }
.list h3 { margin: 0; padding: 12px 16px 8px; font-size: 13px; font-weight: 500; color: var(--ink-2);
  position: sticky; top: 0; background: var(--surface) }
.list button { display: grid; grid-template-columns: 76px minmax(0, 1fr) auto; gap: 8px; width: 100%; text-align: left;
  border: 0; border-top: 1px solid var(--rule); background: transparent; color: var(--ink); padding: 7px 16px;
  font: 12.5px var(--body); cursor: pointer }
.list button:hover, .list button.on { background: var(--paper) }
.list .d { font-family: var(--mono); font-size: 11.5px; color: var(--ink-2); font-variant-numeric: tabular-nums }
.list .p { overflow: hidden; text-overflow: ellipsis; white-space: nowrap }
.list .n { font-family: var(--mono); font-size: 11px; color: var(--ink-3) }
.timeline { padding: 12px 14px 8px }
.tl-head { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: center; gap: 6px 12px }
.tl-head .eyebrow b { color: var(--ink); font-weight: 500 }
.tl-tools { display: flex; gap: 6px }
.timeline svg { display: block; width: 100%; height: auto }
.timeline .bar { fill: var(--bar) } .timeline .bar.on { fill: var(--bar-on) }
.timeline .axis text { fill: var(--ink-3); font: 10px var(--mono) } .timeline .axis line, .timeline .axis path { stroke: var(--rule) }
.timeline .selection { fill: var(--accent); fill-opacity: .08; stroke: var(--accent) }
.note { font-size: 12px; color: var(--ink-3); max-width: 80ch }
@media (prefers-reduced-motion: reduce) { * { transition: none !important } }
</style>

__TOPBAR__
<div class="wrap">
  <header class="phead">
    <div><h1><span class="site">__SITE__ </span>Atlas</h1><p>Sightings on a world map with a year timeline, sky checks
      and case cards. <span class="built" id="built"></span></p></div>
  </header>
  <div class="only" id="only" hidden></div>
  <div class="statgrid" id="stats" aria-live="polite"></div>
  <div class="filters" role="group" aria-label="Filters">
    <input type="search" id="f-text" placeholder="Search place or summary" aria-label="Search place or summary">
    <span class="seg" id="groups" role="group" aria-label="Outcome"></span>
    <select id="f-light" aria-label="Sky"><option value="">Any sky</option><option value="night">Night</option>
      <option value="twilight">Twilight</option><option value="day">Day</option><option value="none">No sky check</option></select>
    <select id="f-coll" aria-label="Collection"><option value="">All collections</option></select>
    <label class="box"><input type="checkbox" id="f-corr"> Corroborated (2+ documents)</label>
    <label class="box"><input type="checkbox" id="f-region"> Region-level places</label>
  </div>
  <div class="main">
    <div class="panel">
      <div class="map" id="map">
        <div class="maptools"><button id="zin" aria-label="Zoom in">+</button><button id="zout" aria-label="Zoom out">−</button><button id="zreset">reset</button></div>
        <div class="tip" id="tip" hidden></div>
        <div class="yearbig" id="yearbig" aria-live="polite" hidden></div>
      </div>
      <div class="legend" id="legend"></div>
    </div>
    <div class="side">
      <div class="panel card" id="card"></div>
      <div class="panel list" id="list"></div>
    </div>
  </div>
  <div class="panel timeline">
    <div class="tl-head">
      <div class="eyebrow">Reports per year · drag to select years, or press play · <b id="range"></b></div>
      <div class="tl-tools" role="group" aria-label="Play the years">
        <button id="back" aria-label="Back one year" title="back one year (←)">◀</button>
        <button id="play" title="play or pause (space)">▶ play</button>
        <button id="fwd" aria-label="Forward one year" title="forward one year (→)">▶</button>
        <label>window <select id="p-win" aria-label="How many years are shown at once">
          <option value="1">1 year</option><option value="5" selected>5 years</option><option value="10">10 years</option>
          <option value="0">all so far</option></select></label>
        <label>speed <select id="p-speed" aria-label="Playback speed">
          <option value="1100">slow</option><option value="550" selected>normal</option><option value="250">fast</option>
          <option value="100">very fast</option></select></label>
        <button id="clear">all years</button></div>
    </div>
    <div id="tl"></div>
  </div>
  <p class="note" id="note"></p>
</div>

<script id="atlas-data" type="application/json">__DATA__</script>
<script id="atlas-only" type="application/json">null</script>
<script id="world-data" type="application/json">__WORLD__</script>
<script src="https://cdnjs.cloudflare.com/ajax/libs/d3/7.8.5/d3.min.js"></script>
<script src="https://cdnjs.cloudflare.com/ajax/libs/topojson/3.0.2/topojson.min.js"></script>
<script>
const TOKEN = location.protocol.startsWith("http") && new URLSearchParams(location.search).get("t");  // served by the web UI: link to the page view
(() => {
  const RAW = JSON.parse(document.getElementById("atlas-data").textContent);
  const WORLD = JSON.parse(document.getElementById("world-data").textContent);
  const C = Object.fromEntries(RAW.cols.map((c, i) => [c, i]));
  // a selection handed over from the Trends page: only these sightings
  const ONLY = JSON.parse(document.getElementById("atlas-only").textContent);
  const keep = ONLY && new Set(ONLY.ids);
  const rows = RAW.rows.filter(r => !keep || keep.has(r[0])).map(r => {
    const o = Object.fromEntries(RAW.cols.map((c, i) => [c, r[i]]));
    if (o.doc == null && RAW.docs) o.doc = RAW.docs[o.doc_id] || "";            // titles and collections are sent once
    if (typeof o.coll === "number") o.coll = RAW.collections[o.coll];
    return o;
  });
  // the shared header: put this page's token into its links (served), or hide the links (a file on its own)
  document.body.classList.add(TOKEN ? "served" : "standalone");
  if (TOKEN) {
    document.querySelectorAll('a[href*="atlas-token-slot"]').forEach(a => a.href = a.getAttribute("href").replace("atlas-token-slot", encodeURIComponent(TOKEN)));
    document.querySelectorAll('input[value="atlas-token-slot"]').forEach(i => i.value = TOKEN);
  }
  const GROUPS = [["unexplained", "Unexplained"], ["explained", "Explained or hoax"],
                  ["insufficient", "Insufficient data"], ["unstated", "No verdict given"]];
  const GLABEL = Object.fromEntries(GROUPS);
  const PRECISE = new Set(["place", "grid", "coordinates"]);
  const css = v => getComputedStyle(document.documentElement).getPropertyValue(v).trim();
  const esc = s => String(s ?? "").replace(/[&<>"']/g, c => ({"&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;"}[c]));
  const fmt = d3.format(",");
  if (ONLY) {
    const box = document.getElementById("only"), t = TOKEN ? {t: TOKEN} : {};
    const placed = rows.filter(r => r.lat != null).length;
    box.innerHTML = `<span>Filtered: <b>${esc(ONLY.label)}</b> · ${fmt(rows.length)} sighting(s), ${fmt(placed)} with a place on the map</span>` +
      `<a href="/atlas?${new URLSearchParams(t)}">clear</a>` +
      `<a href="/trends?${new URLSearchParams({...t, ...ONLY.back})}">back to Trends</a>`;
    box.hidden = false;
  }
  const Y0 = 1890, Y1 = Math.max(2026, d3.max(rows, r => r.year) || 2026);

  const state = { groups: new Set(GROUPS.map(g => g[0])), corr: false, region: false, light: "", coll: "",
                  text: "", years: null, sel: null };
  document.getElementById("built").textContent = `Built ${RAW.built} · ${fmt(rows.length)} sightings in the table`;
  const collSel = document.getElementById("f-coll");
  RAW.collections.forEach(c => collSel.insertAdjacentHTML("beforeend", `<option>${esc(c)}</option>`));

  // group chips (legend and filter in one)
  const gbox = document.getElementById("groups");
  GROUPS.forEach(([k, label]) => {
    const b = document.createElement("button");
    b.className = "chip"; b.type = "button"; b.setAttribute("aria-pressed", "true"); b.dataset.k = k;
    b.innerHTML = `<i style="background:var(--g-${k})"></i>${label}`;
    b.onclick = () => { state.groups.has(k) ? state.groups.delete(k) : state.groups.add(k);
                        b.setAttribute("aria-pressed", state.groups.has(k)); render(); };
    gbox.appendChild(b);
  });
  document.getElementById("legend").innerHTML =
    GROUPS.map(([k, l]) => `<span><i style="background:var(--g-${k})"></i>${l}</span>`).join("") +
    `<span class="big"><i style="background:var(--ink-3)"></i>larger dot: incident reported in 2+ documents</span>`;

  const W = 960, H = 500;
  const proj = d3.geoNaturalEarth1().fitExtent([[6, 6], [W - 6, H - 6]], {type: "Sphere"});
  const path = d3.geoPath(proj);
  const svg = d3.select("#map").insert("svg", ".maptools").attr("viewBox", `0 0 ${W} ${H}`)
    .attr("role", "img").attr("aria-label", "World map of placed sightings");
  const g = svg.append("g");
  g.append("path").attr("class", "sphere").attr("d", path({type: "Sphere"}));
  g.append("path").attr("class", "grat").attr("d", path(d3.geoGraticule10()));
  g.append("path").attr("class", "land").attr("d", path(topojson.feature(WORLD, WORLD.objects.countries)));
  const dots = g.append("g");
  let k = 1;
  const zoom = d3.zoom().scaleExtent([1, 40]).translateExtent([[0, 0], [W, H]]).on("zoom", e => {
    k = e.transform.k; g.attr("transform", e.transform);
    g.select(".land").attr("stroke-width", .5 / k); g.select(".grat").attr("stroke-width", .6 / k);
    dots.selectAll("circle").attr("r", d => radius(d) / k).attr("stroke-width", d => (d === state.sel ? 2 : 1) / k);
  });
  svg.call(zoom);
  document.getElementById("zin").onclick = () => svg.transition().duration(250).call(zoom.scaleBy, 1.8);
  document.getElementById("zout").onclick = () => svg.transition().duration(250).call(zoom.scaleBy, 1 / 1.8);
  document.getElementById("zreset").onclick = () => svg.transition().duration(300).call(zoom.transform, d3.zoomIdentity);
  const radius = d => (d.ev_docs >= 2 ? 6.5 : 4.2);
  const tip = document.getElementById("tip");

  function matches(r, ignoreYears) {
    if (!state.groups.has(r.group)) return false;
    if (state.corr && !(r.ev_docs >= 2)) return false;
    if (state.coll && r.coll !== state.coll) return false;
    if (state.light) {
      const l = r.light || "";
      if (state.light === "none" ? l : state.light === "twilight" ? !l.includes("twilight") : l !== state.light) return false;
    }
    if (state.text) {
      const t = state.text;
      if (!((r.place || "") + " " + (r.summary || "") + " " + (r.doc || "") + " " + (r.country || "")).toLowerCase().includes(t)) return false;
    }
    if (!ignoreYears && state.years) { if (!r.year || r.year < state.years[0] || r.year > state.years[1]) return false; }
    return true;
  }
  const placed = r => r.lat != null && (PRECISE.has(r.prec) || (state.region && r.prec === "region"));

  // timeline
  const TW = 960, TH = 120, M = {l: 34, r: 8, t: 8, b: 20};
  const tsvg = d3.select("#tl").append("svg").attr("viewBox", `0 0 ${TW} ${TH}`).attr("role", "img")
    .attr("aria-label", "Sightings per year");
  const x = d3.scaleLinear().domain([Y0, Y1 + 1]).range([M.l, TW - M.r]);
  const y = d3.scaleLinear().range([TH - M.b, M.t]);
  const bars = tsvg.append("g");
  const yAxis = tsvg.append("g").attr("class", "axis").attr("transform", `translate(${M.l},0)`);
  tsvg.append("g").attr("class", "axis").attr("transform", `translate(0,${TH - M.b})`)
    .call(d3.axisBottom(x).ticks(14).tickFormat(d3.format("d")).tickSizeOuter(0));
  const brush = d3.brushX().extent([[M.l, M.t], [TW - M.r, TH - M.b]]).on("end", e => {
    if (!e.sourceEvent) return;
    if (timer) { clearTimeout(timer); timer = null; playBtn.textContent = "▶ play"; }
    state.play = null; big.hidden = true;
    if (!e.selection) { state.years = null; } else {
      const [a, b] = e.selection.map(x.invert);
      state.years = [Math.max(Y0, Math.round(a)), Math.min(Y1, Math.round(b) - 1)];
      if (state.years[1] < state.years[0]) state.years[1] = state.years[0];
    }
    render();
  });
  const bg = tsvg.append("g").call(brush);
  function setYears(a, b) { state.years = [a, b]; bg.call(brush.move, [x(a), x(b + 1)]); render(); }
  document.getElementById("clear").onclick = () => { if (timer) { clearTimeout(timer); timer = null; }
    playBtn.textContent = "▶ play"; state.play = null; big.hidden = true;
    state.years = null; bg.call(brush.move, null); render(); };
  // ---- play the years: a window of years moves forward; the newest year's dots pop in, older ones fade
  let timer = null;
  const playBtn = document.getElementById("play"), winSel = document.getElementById("p-win"),
        speedSel = document.getElementById("p-speed"), big = document.getElementById("yearbig");
  const reduced = window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)").matches;
  const dated = () => rows.filter(r => matches(r, true) && r.year >= Y0);
  const span = () => { const ys = dated().map(r => r.year); return ys.length ? [d3.min(ys), d3.max(ys)] : [1940, Y1]; };
  // where a fresh play starts: the first year with at least 2% of the busiest year's reports (skips the long
  // trickle of early records; drag a selection on the timeline to start anywhere)
  const playFrom = () => { const c = d3.rollup(dated(), v => v.length, r => r.year), peak = d3.max(c.values()) || 0;
    const ys = [...c.keys()].filter(y => c.get(y) >= peak * .02); return ys.length ? d3.min(ys) : span()[0]; };
  function showYear(end) {
    const [first, last] = span();
    end = Math.max(first, Math.min(last, end));
    const win = +winSel.value, start = win ? Math.max(Y0, end - win + 1) : first;
    state.play = {start, end, win};
    setYears(start, end);
    const inYear = rows.filter(r => r.year === end && matches(r, true)).length;
    const inWin = rows.filter(r => matches(r, false)).length;
    big.innerHTML = `${end}<small>${fmt(inYear)} report${inYear === 1 ? "" : "s"} in ${end}` +
      (win === 1 ? "" : ` · ${fmt(inWin)} shown (${start}–${end})`) + `</small>`;
    big.hidden = false;
    return end < last;
  }
  function stop() {
    if (timer) { clearTimeout(timer); timer = null; }
    playBtn.textContent = "▶ play"; playBtn.setAttribute("aria-pressed", "false");
    render();                                   // the list is skipped while playing; bring it up to date
  }
  function tick() {
    const more = showYear(state.play.end + 1);
    timer = more ? setTimeout(tick, +speedSel.value) : null;
    if (!more) stop();
  }
  playBtn.onclick = () => {
    if (timer) return stop();
    const [first, last] = span();
    // continue from where it stopped, or from the start of a selection, or from the first year with reports
    let from = state.play && state.play.end < last ? state.play.end
             : state.years ? state.years[0] + Math.max(0, (+winSel.value || 1) - 1) : playFrom();
    if (from >= last) from = first;
    playBtn.textContent = "❚❚ pause"; playBtn.setAttribute("aria-pressed", "true");
    showYear(from);
    timer = setTimeout(tick, +speedSel.value);
  };
  const step = n => { if (timer) { clearTimeout(timer); timer = null; playBtn.textContent = "▶ play"; }
    const [first] = span(); showYear(state.play ? state.play.end + n : (state.years ? state.years[1] : first)); render(); };
  document.getElementById("back").onclick = () => step(-1);
  document.getElementById("fwd").onclick = () => step(1);
  winSel.onchange = () => { if (state.play) showYear(state.play.end); };
  document.addEventListener("keydown", e => {
    if (/^(INPUT|SELECT|TEXTAREA|BUTTON)$/.test(e.target.tagName)) return;
    if (e.key === " ") { e.preventDefault(); playBtn.click(); }
    else if (e.key === "ArrowRight") { e.preventDefault(); step(1); }
    else if (e.key === "ArrowLeft") { e.preventDefault(); step(-1); }
  });

  function select(d) {
    state.sel = d;
    dots.selectAll("circle").classed("sel", c => c === d).attr("stroke-width", c => (c === d ? 2 : 1) / k);
    if (d) dots.selectAll("circle").filter(c => c === d).raise();
    card(d);
    document.querySelectorAll("#list button").forEach(b => b.classList.toggle("on", d && +b.dataset.id === d.id));
  }

  function card(d) {
    const el = document.getElementById("card");
    if (!d) {
      el.style.removeProperty("--card-hue");
      el.innerHTML = `<div class="eyebrow">Case card</div><p class="empty">Pick a dot on the map or a row in the list to see the report:
        where and when, what the source says, the outcome, the sky at that hour, and other documents reporting the same incident.</p>`;
      return;
    }
    const kv = (k, v) => v ? `<dt>${k}</dt><dd>${v}</dd>` : "";
    const place = esc(d.place || "") + (d.country && !(d.place || "").includes(d.country) ? `, ${esc(d.country)}` : "");
    el.innerHTML = `
      <div class="eyebrow">sighting ${d.id}${d.cls ? " · GEIPAN class " + esc(d.cls) : ""}</div>
      <h2>${esc(d.date || "undated")}${d.time ? " · " + esc(d.time) : ""}</h2>
      <span class="badge"><i style="background:var(--g-${d.group})"></i>${GLABEL[d.group]}${d.outcome ? " · " + esc(d.outcome) : ""}${d.expl ? " (" + esc(d.expl) + ")" : ""}</span>
      <p style="margin:0">${esc(d.summary)}</p>
      <dl class="kv">
        ${kv("place", place)}
        ${kv("placed to", d.prec ? esc(d.prec) + (d.lat != null ? ` · <span class="mono">${d.lat.toFixed(2)}, ${d.lon.toFixed(2)}</span>` : "") : "")}
        ${kv("shape", esc(d.shape))}${kv("sensors", esc(d.sensors))}
        ${kv("source", esc(d.doc) + (d.page ? `, p.${d.page}` : "") + ` <span class="mono">doc ${d.doc_id}</span>` +
          (TOKEN && d.doc_id ? ` · <a href="/doc/${d.doc_id}?${new URLSearchParams({t: TOKEN, s: d.id, ...(d.page ? {p: d.page - 1} : {})})}">open the page</a>` : ""))}
        ${kv("collection", esc(d.coll))}
        ${d.ev_docs >= 2 ? kv("incident", `<b>${d.ev_docs} documents</b> in ${d.ev_colls} collection(s) · <span class="mono">event=${d.event}</span>`) : ""}
      </dl>
      ${d.sky ? `<div class="sky" id="skybox"><div class="eyebrow">sky</div>${d.sky === 1 ? "looking up the sky check…" : esc(d.sky)}</div>` : ""}
      ${TOKEN ? `<div><a href="/dossier?${new URLSearchParams({t: TOKEN, q: d.event ? "e:" + d.event : "s:" + d.id})}">Dossier on this incident</a></div>` : ""}
      <div class="mono" style="color:var(--ink-3)">In Invisible College: filter <b>event=${d.event ?? "—"}</b> in the Sightings tab, or ask the Curator about sighting ${d.id}.</div>`;
    el.style.setProperty("--card-hue", `var(--g-${d.group})`);
    if (d.sky === 1 && TOKEN) {                      // lean page: the sky text comes when the case is opened
      fetch(`/atlas/sky/${d.id}?${new URLSearchParams({t: TOKEN})}`).then(r => r.ok ? r.json() : null).then(j => {
        d.sky = j && j.sky ? j.sky : null;
        const box = document.getElementById("skybox");
        if (box && el.contains(box)) { if (d.sky) box.innerHTML = `<div class="eyebrow">sky</div>${esc(d.sky)}`; else box.remove(); }
      }).catch(() => {});
    }
  }

  function render() {
    const vis = rows.filter(r => matches(r, false));
    const onMap = vis.filter(placed);
    // stats
    const ev = new Set(vis.filter(r => r.ev_docs >= 2).map(r => r.event));
    document.getElementById("stats").innerHTML =
      [["Reports match", vis.length], ["On the map", onMap.length], ["Incidents in 2+ documents", ev.size],
       ["Unexplained", vis.filter(r => r.group === "unexplained").length]]
        .map(([l, n]) => `<div class="stat"><span class="lab">${l}</span><span class="val">${fmt(n)}</span></div>`).join("");
    document.getElementById("range").textContent = state.years ? `${state.years[0]}–${state.years[1]}` : "all years";
    // dots
    const P = state.play;
    const age = d => P && d.year ? P.end - d.year : 0;
    const opacity = d => !P ? .88 : P.win === 1 ? .9 : P.win ? Math.max(.18, .92 - .7 * age(d) / Math.max(1, P.win - 1))
                                                     : (age(d) === 0 ? .92 : .38);
    const sel = dots.selectAll("circle").data(onMap.sort((a, b) => (a.ev_docs >= 2) - (b.ev_docs >= 2)
                                                         || (P ? age(b) - age(a) : 0)), d => d.id);
    sel.exit().remove();
    const fresh = sel.enter().append("circle").attr("class", "pt");
    fresh

      .on("mouseenter", (e, d) => { tip.hidden = false; tip.innerHTML = `<b>${esc(d.date || "undated")}</b> · ${esc(d.place || d.country || "")}<br>${GLABEL[d.group]}${d.ev_docs >= 2 ? ` · ${d.ev_docs} documents` : ""}`; })
      .on("mousemove", e => { const r = document.getElementById("map").getBoundingClientRect();
        tip.style.left = Math.min(e.clientX - r.left + 12, r.width - 290) + "px"; tip.style.top = (e.clientY - r.top + 12) + "px"; })
      .on("mouseleave", () => { tip.hidden = true; })
      .on("click", (e, d) => select(d));
    fresh.merge(sel)
      .attr("cx", d => proj([d.lon, d.lat])[0]).attr("cy", d => proj([d.lon, d.lat])[1])
      .attr("r", d => radius(d) / k).attr("fill", d => `var(--g-${d.group})`)
      .attr("stroke-width", d => (d === state.sel ? 2 : 1) / k).attr("fill-opacity", opacity)
      .classed("sel", d => d === state.sel);
    if (P && !reduced) {                         // this year's reports arrive with a short pop
      fresh.filter(d => age(d) === 0).attr("r", d => radius(d) * 2.6 / k)
        .transition().duration(Math.min(450, +speedSel.value * .8)).attr("r", d => radius(d) / k);
    }
    dots.selectAll("circle").order();
    // timeline (year filter ignored so the whole distribution stays visible)
    const counts = d3.rollup(rows.filter(r => matches(r, true) && r.year >= Y0), v => v.length, r => r.year);
    const years = d3.range(Y0, Y1 + 1).map(yr => [yr, counts.get(yr) || 0]);
    y.domain([0, d3.max(years, d => d[1]) || 1]).nice();
    yAxis.call(d3.axisLeft(y).ticks(3).tickSizeOuter(0));
    const bw = x(Y0 + 1) - x(Y0);
    bars.selectAll("rect").data(years, d => d[0]).join("rect").attr("class", d => "bar" + (state.years && d[0] >= state.years[0] && d[0] <= state.years[1] ? " on" : ""))
      .attr("x", d => x(d[0]) + .5).attr("width", Math.max(1, bw - 1)).attr("y", d => y(d[1])).attr("height", d => y(0) - y(d[1]))
      .attr("rx", Math.min(2, bw / 3))
      .selectAll("title").data(d => [d]).join("title").text(d => `${d[0]}: ${d[1]} sighting(s)`);
    if (timer) return;                           // while playing, leave the list until it stops
    // list: corroborated first, then by date
    const top = vis.slice().sort((a, b) => (b.ev_docs || 1) - (a.ev_docs || 1) || ((a.year || 9e3) - (b.year || 9e3))).slice(0, 150);
    document.getElementById("list").innerHTML = `<h3>${top.length < vis.length ? "first 150 of " + fmt(vis.length) : fmt(vis.length)} · most-reported first</h3>` +
      top.map(r => `<button data-id="${r.id}" class="${state.sel && state.sel.id === r.id ? "on" : ""}"><span class="d">${esc(r.date || "undated")}</span>` +
        `<span class="p"><i style="display:inline-block;width:8px;height:8px;border-radius:50%;background:var(--g-${r.group});margin-right:6px"></i>${esc(r.place || r.country || r.doc)}</span>` +
        `<span class="n">${r.ev_docs >= 2 ? r.ev_docs + " docs" : ""}</span></button>`).join("");
    if (state.sel && !matches(state.sel, false)) select(null);
  }
  document.getElementById("list").addEventListener("click", e => {
    const b = e.target.closest("button"); if (!b) return;
    const d = rows.find(r => r.id === +b.dataset.id); select(d);
    if (d && d.lat != null && placed(d)) {
      const [px, py] = proj([d.lon, d.lat]); const kk = Math.max(k, 4);
      svg.transition().duration(400).call(zoom.transform, d3.zoomIdentity.translate(W / 2 - px * kk, H / 2 - py * kk).scale(kk));
    }
  });
  document.getElementById("f-corr").onchange = e => { state.corr = e.target.checked; render(); };
  document.getElementById("f-region").onchange = e => { state.region = e.target.checked; render(); };
  document.getElementById("f-light").onchange = e => { state.light = e.target.value; render(); };
  collSel.onchange = e => { state.coll = e.target.value; render(); };
  let tt; document.getElementById("f-text").oninput = e => { clearTimeout(tt); tt = setTimeout(() => { state.text = e.target.value.trim().toLowerCase(); render(); }, 180); };

  const pre = rows.filter(r => r.year && r.year < Y0).length;
  const country = rows.filter(r => r.prec === "country").length, none = rows.filter(r => !r.prec || r.prec === "none").length;
  document.getElementById("note").textContent =
    `Dots are sightings placed to a town, site, grid reference or coordinates (OpenStreetMap geocoding of the place in the source). ` +
    `${fmt(country)} sightings placed only to a country and ${fmt(none)} without a usable place are counted but not drawn. ` +
    `The timeline starts at ${Y0}${pre ? `; ${pre} earlier sighting(s) are in the list` : ""}. Outcomes are as the source states them; ` +
    `GEIPAN classes C and D count as insufficient data and unexplained. Sky lines come from the sky check (Sun, Moon, planets, meteor showers, launches) at the stated or assumed time.`;
  card(null);
  render();
  // ?s=<sighting id> (from Invisible College's Sightings tab) opens that case card and zooms to it
  try {
    const want = +new URLSearchParams(location.search).get("s");
    const d = want && rows.find(r => r.id === want);
    if (d) {
      select(d);
      if (d.lat != null) {
        if (!placed(d) && d.prec === "region") { state.region = true; document.getElementById("f-region").checked = true; render(); }
        const [px, py] = proj([d.lon, d.lat]);
        svg.call(zoom.transform, d3.zoomIdentity.translate(W / 2 - px * 6, H / 2 - py * 6).scale(6));
      }
    }
  } catch (e) {}
})();
</script>
"""
