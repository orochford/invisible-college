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

from .assets import asset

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


TEMPLATE = asset("atlas.html")
