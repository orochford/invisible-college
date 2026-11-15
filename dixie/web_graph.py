"""Graph explorer for the web UI: search the research graph, open an entity with its relations, the quotes
behind them (each linked into the page view) and its neighbourhood, and see audit warnings for bad merges.

  /graph?q=&type=                 search by name or alias; with no query, the most connected entities per type
  /graph/entity/<id>              one entity: names, warnings, relations by type, evidence, neighbourhood, news
  /graph/entity/<id>/rel.json     more of one relation group (?rel=&dir=out|in&offset=)
  /graph/entity/<id>/evidence.json   more evidence quotes (?offset=, or ?relation=<id> for one relation)

Read-only. Large entities (thousands of links) show counts and the first rows of each group, with "more".
"""
from __future__ import annotations

import json
import time

from .pageview import STYLE, _h

PAGE = ("graph", "Graph", "The research graph: search people, organisations, places, programmes and cases; each "
                          "entity shows its relations, the quotes behind them linked to their pages, its "
                          "neighbourhood, and warnings where names that don't belong together were merged.")

GROUP_ROWS = 12          # rows per relation group before "more"
EVIDENCE_ROWS = 25
NEIGHBOURS = 40
_cache: dict[str, tuple[float, object]] = {}


# ------------------------------------------------------------------ data
async def _types(c) -> list[tuple[str, int]]:
    hit = _cache.get("types")
    if hit and time.monotonic() - hit[0] < 300:
        return hit[1]  # type: ignore[return-value]
    rows = [(r["type"], r["n"]) for r in await c.fetch("SELECT type, count(*) n FROM entities GROUP BY 1 ORDER BY 2 DESC")]
    _cache["types"] = (time.monotonic(), rows)
    return rows


async def top_per_type(c, per_type: int = 10, type_: str | None = None) -> list[dict]:
    """The most connected entities of each type (cached for five minutes; the global count takes a moment)."""
    key = f"top:{per_type}:{type_}"
    hit = _cache.get(key)
    if hit and time.monotonic() - hit[0] < 300:
        return hit[1]  # type: ignore[return-value]
    rows = await c.fetch(
        "WITH d AS (SELECT id, count(*) n FROM (SELECT src_id id FROM relations UNION ALL "
        "           SELECT dst_id FROM relations) x GROUP BY id), "
        "r AS (SELECT e.id, e.name, e.type, coalesce(array_length(e.aliases, 1), 0) aliases, d.n degree, "
        "      row_number() OVER (PARTITION BY e.type ORDER BY d.n DESC, e.name) k "
        "      FROM entities e JOIN d ON d.id=e.id WHERE ($2::text IS NULL OR e.type=$2)) "
        "SELECT id, name, type, aliases, degree FROM r WHERE k <= $1 ORDER BY type, degree DESC",
        per_type, type_)
    out = [dict(r) for r in rows]
    _cache[key] = (time.monotonic(), out)
    return out


async def search(c, q: str, type_: str | None = None, limit: int = 100) -> list[dict]:
    """Entities whose name or an alias contains the words, most connected first."""
    q = " ".join(q.split())
    ids = [r["id"] for r in await c.fetch(
        "SELECT e.id FROM entities e WHERE ($2::text IS NULL OR e.type=$2) AND (e.name ILIKE '%'||$1||'%' OR "
        "EXISTS (SELECT 1 FROM unnest(e.aliases) a WHERE a ILIKE '%'||$1||'%')) "
        "ORDER BY (lower(e.name)=lower($1)) DESC, length(e.name) LIMIT 600", q, type_)]
    if not ids:
        return []
    rows = await c.fetch(
        "SELECT e.id, e.name, e.type, coalesce(array_length(e.aliases, 1), 0) aliases, "
        "(SELECT count(*) FROM relations r WHERE r.src_id=e.id) + (SELECT count(*) FROM relations r WHERE r.dst_id=e.id) degree, "
        "(lower(e.name)=lower($2)) exact, "
        "(SELECT a FROM unnest(e.aliases) a WHERE a ILIKE '%'||$2||'%' AND e.name NOT ILIKE '%'||$2||'%' LIMIT 1) via "
        "FROM entities e WHERE e.id = ANY($1::int[])", ids, q)
    out = sorted((dict(r) for r in rows), key=lambda r: (not r["exact"], -r["degree"], r["name"]))
    return out[:limit]


async def entity(c, entity_id: int) -> dict | None:
    r = await c.fetchrow("SELECT id, name, type, aliases, description, attrs, wikidata_id, created_by, created_at "
                         "FROM entities WHERE id=$1", entity_id)
    if r is None:
        return None
    e = dict(r)
    e["aliases"] = list(e["aliases"] or [])
    e["attrs"] = json.loads(e["attrs"]) if isinstance(e["attrs"], str) else (e["attrs"] or {})
    return e


async def relation_groups(c, entity_id: int, per_group: int = GROUP_ROWS) -> list[dict]:
    """Relations by (rel, direction): the count and the first rows, best-evidenced first."""
    counts = await c.fetch(
        "SELECT rel, CASE WHEN src_id=$1 THEN 'out' ELSE 'in' END dir, count(*) n FROM relations "
        "WHERE (src_id=$1 OR dst_id=$1) AND src_id <> dst_id GROUP BY 1, 2 ORDER BY 3 DESC, 1", entity_id)
    rows = await _rel_rows(c, entity_id, None, None, 0, per_group, per_group_window=True)
    by: dict[tuple, list] = {}
    for r in rows:
        by.setdefault((r["rel"], r["dir"]), []).append(r)
    return [{"rel": g["rel"], "dir": g["dir"], "n": g["n"], "rows": by.get((g["rel"], g["dir"]), [])} for g in counts]


async def _rel_rows(c, entity_id: int, rel: str | None, dir_: str | None, offset: int, limit: int,
                    per_group_window: bool = False) -> list[dict]:
    base = ("SELECT r.id, r.rel, CASE WHEN r.src_id=$1 THEN 'out' ELSE 'in' END dir, o.id other_id, o.name other_name, "
            "o.type other_type, r.note, r.date_from, r.date_to, "
            "(SELECT count(*) FROM evidence v WHERE v.relation_id=r.id) sources "
            "FROM relations r JOIN entities o ON o.id = CASE WHEN r.src_id=$1 THEN r.dst_id ELSE r.src_id END "
            "WHERE (r.src_id=$1 OR r.dst_id=$1) AND r.src_id <> r.dst_id")
    if per_group_window:
        rows = await c.fetch(f"SELECT * FROM (SELECT x.*, row_number() OVER (PARTITION BY rel, dir ORDER BY sources DESC, "
                             f"other_name) k FROM ({base}) x) y WHERE k <= $2", entity_id, limit)
    else:
        rows = await c.fetch(f"SELECT * FROM ({base}) x WHERE rel=$2 AND dir=$3 ORDER BY sources DESC, other_name "
                             f"OFFSET $4 LIMIT $5", entity_id, rel, dir_, offset, limit)
    return [{k: r[k] for k in ("id", "rel", "dir", "other_id", "other_name", "other_type", "note", "date_from",
                               "date_to", "sources")} for r in rows]


async def evidence(c, entity_id: int, offset: int = 0, limit: int = EVIDENCE_ROWS,
                   relation_id: int | None = None) -> tuple[int, list[dict]]:
    """Quotes behind the entity and its relations (or one relation), with document title and page label."""
    if relation_id is not None:
        cond, args = "v.relation_id=$1 AND EXISTS (SELECT 1 FROM relations r WHERE r.id=$1 AND (r.src_id=$2 OR r.dst_id=$2))", \
            [relation_id, entity_id]
    else:
        cond, args = ("(v.entity_id=$1 OR v.relation_id IN (SELECT id FROM relations WHERE src_id=$1 OR dst_id=$1))",
                      [entity_id])
    n = await c.fetchval(f"SELECT count(*) FROM evidence v WHERE {cond}", *args)
    rows = await c.fetch(
        f"SELECT v.id, v.quote, v.url, v.document_id, v.page_idx, v.relation_id, d.title doc_title, p.label page_label, "
        f"r.rel, s.name src_name, t.name dst_name "
        f"FROM evidence v LEFT JOIN documents d ON d.id=v.document_id "
        f"LEFT JOIN doc_pages p ON p.document_id=v.document_id AND p.idx=v.page_idx "
        f"LEFT JOIN relations r ON r.id=v.relation_id LEFT JOIN entities s ON s.id=r.src_id "
        f"LEFT JOIN entities t ON t.id=r.dst_id WHERE {cond} "
        f"ORDER BY (v.entity_id IS NOT NULL) DESC, v.document_id NULLS LAST, v.page_idx NULLS LAST, v.id "
        f"OFFSET {int(offset)} LIMIT {int(limit)}", *args)
    out = []
    for r in rows:
        d = {k: r[k] for k in ("id", "quote", "url", "document_id", "page_idx", "relation_id", "doc_title",
                               "page_label", "rel", "src_name", "dst_name")}
        out.append(d)
    return n, out


async def neighbourhood(c, entity_id: int, limit: int = NEIGHBOURS) -> dict:
    """The entity, its most strongly tied neighbours, and the links among them, for the force layout."""
    nb = await c.fetch(
        "SELECT o.id, o.name, o.type, count(*) n, array_agg(DISTINCT r.rel) rels "
        "FROM relations r JOIN entities o ON o.id = CASE WHEN r.src_id=$1 THEN r.dst_id ELSE r.src_id END "
        "WHERE (r.src_id=$1 OR r.dst_id=$1) AND r.src_id <> r.dst_id GROUP BY o.id, o.name, o.type "
        "ORDER BY count(*) DESC, o.name LIMIT $2", entity_id, limit)
    ids = [r["id"] for r in nb]
    degree = {r["id"]: r["d"] for r in await c.fetch(
        "SELECT id, (SELECT count(*) FROM relations r WHERE r.src_id=x.id) + "
        "(SELECT count(*) FROM relations r WHERE r.dst_id=x.id) d FROM unnest($1::int[]) AS x(id)", ids + [entity_id])}
    among = await c.fetch(
        "SELECT src_id, dst_id, min(rel) rel, count(*) n FROM relations WHERE src_id = ANY($1::int[]) AND "
        "dst_id = ANY($1::int[]) AND src_id <> dst_id GROUP BY src_id, dst_id", ids)
    me = await c.fetchrow("SELECT id, name, type FROM entities WHERE id=$1", entity_id)
    nodes = [{"id": me["id"], "name": me["name"], "type": me["type"], "degree": degree.get(entity_id, 0), "center": True}]
    nodes += [{"id": r["id"], "name": r["name"], "type": r["type"], "degree": degree.get(r["id"], 0)} for r in nb]
    links = [{"source": entity_id, "target": r["id"], "n": r["n"], "rel": ", ".join(sorted(r["rels"])[:4])} for r in nb]
    links += [{"source": r["src_id"], "target": r["dst_id"], "n": r["n"], "rel": r["rel"], "among": True} for r in among]
    return {"nodes": nodes, "links": links}


async def news(c, entity_id: int, limit: int = 12) -> list[dict]:
    if not await c.fetchval("SELECT to_regclass('public.rss_item_entities') IS NOT NULL"):
        return []
    rows = await c.fetch(
        "SELECT i.id, i.title, i.link, coalesce(i.published, i.created_at) at, f.title feed "
        "FROM rss_item_entities x JOIN rss_items i ON i.id=x.item_id JOIN rss_feeds f ON f.id=i.feed_id "
        "WHERE x.entity_id=$1 ORDER BY coalesce(i.published, i.created_at) DESC LIMIT $2", entity_id, limit)
    return [dict(r) for r in rows]


def warnings(e: dict) -> list[dict]:
    from .graph_audit import check_entity
    try:
        return check_entity({"name": e["name"], "type": e["type"], "aliases": e["aliases"]})
    except Exception:
        return []


# ------------------------------------------------------------------ HTML
CSS = """
main { max-width: 1180px; margin: 0 auto; padding: 22px 16px 60px; display: grid; gap: 16px }
h1 { margin: 0; font-size: 22px; letter-spacing: .02em } h1 small { font-size: 13px; color: var(--ink-2); font-weight: 400 }
h2 { margin: 0 0 8px; font-size: 13px; text-transform: uppercase; letter-spacing: .05em; color: var(--ink-2) }
form.s { display: flex; gap: 8px; flex-wrap: wrap } form.s input[type=search] { flex: 1; min-width: 240px }
.panel { background: var(--surface); border: 1px solid var(--rule); border-radius: 6px; padding: 12px 14px }
table { border-collapse: collapse; width: 100% }
th, td { text-align: left; padding: 5px 8px; border-bottom: 1px solid var(--rule); vertical-align: top }
th { font-size: 12px; text-transform: uppercase; letter-spacing: .04em; color: var(--ink-2); font-weight: 600 }
td.n { text-align: right; font-variant-numeric: tabular-nums; color: var(--ink-2); white-space: nowrap }
.k { font-size: 12px; color: var(--ink-3) } .type { font: 11px ui-monospace, Menlo, monospace; color: var(--ink-2);
  border: 1px solid var(--rule); border-radius: 3px; padding: 0 4px; white-space: nowrap }
.cols { display: grid; grid-template-columns: repeat(auto-fill, minmax(340px, 1fr)); gap: 14px }
.warn { border-left: 3px solid #c98500; background: color-mix(in srgb, #eda100 10%, var(--surface)) }
.warn li { margin: 4px 0 } .warn b { color: var(--ink) }
.aliases { display: flex; flex-wrap: wrap; gap: 4px 6px; max-height: 9.5em; overflow: auto }
.aliases span { font-size: 13px; background: var(--paper); border: 1px solid var(--rule); border-radius: 3px; padding: 0 6px }
.grp { margin-bottom: 12px } .grp h3 { margin: 0 0 4px; font-size: 14px } .grp h3 .k { font-weight: 400 }
.grp ul { margin: 0; padding-left: 18px } .grp li { margin: 2px 0 }
button.more { font-size: 12px; padding: 2px 8px; margin-top: 4px }
.ev { margin: 0; padding: 0; list-style: none; display: grid; gap: 8px }
.ev li { border-left: 2px solid var(--rule); padding: 2px 0 2px 10px }
.ev q { font-family: Georgia, "Times New Roman", serif } .ev .k a { color: var(--accent) }
#hood { position: relative } #hood svg { width: 100%; height: 520px; display: block; touch-action: none }
#tip { position: absolute; pointer-events: none; background: var(--surface); border: 1px solid var(--rule);
  border-radius: 4px; padding: 6px 8px; font-size: 12px; box-shadow: 0 2px 10px rgba(0,0,0,.18); display: none; max-width: 280px }
.node-label { font: 11px "Helvetica Neue", Arial, sans-serif; fill: var(--ink-2); pointer-events: none }
.node-label.c { font-weight: 700; fill: var(--ink); font-size: 12px }
.topgrid { display: grid; grid-template-columns: repeat(auto-fill, minmax(300px, 1fr)); gap: 14px }
.topgrid ol { margin: 0; padding-left: 20px } .topgrid li { margin: 2px 0 }
details.panel > summary { cursor: pointer } .sp-bar { margin: 10px 0; display: flex; gap: 8px; flex-wrap: wrap; align-items: center }
.sp-g { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; margin: 6px 0 }
.sp-g .sp-name { flex: 1; min-width: 220px }
.sp-tab { max-width: 760px } .sp-tab td { padding: 3px 8px } .sp-tab select { max-width: 100% }
.sp-tab tr.sp-moved td:first-child { font-weight: 600 }
#sp-out h3 { margin: 10px 0 4px; font-size: 15px }
"""


def _shell(env, title: str, body: str, token: str) -> str:
    page = (f"<title>{_h(title)} · {_h(env.title)}</title><style>{STYLE}{CSS}</style><main>"
            f'<div><a href="/?t={_h(token)}">← {_h(env.title)}</a> · <a href="/graph?t={_h(token)}">Graph</a> · '
            f'<a href="/library?t={_h(token)}">Library</a></div>{body}</main>')
    return env.skeleton(page)


def _elink(token: str, eid: int, name: str) -> str:
    return f'<a href="/graph/entity/{eid}?t={_h(token)}">{_h(name)}</a>'


def search_html(env, token: str, q: str, type_: str, types: list[tuple[str, int]], rows: list[dict] | None,
                top: list[dict] | None) -> str:
    opts = "".join(f'<option value="{_h(t)}"{" selected" if t == type_ else ""}>{_h(t)} ({n:,})</option>'
                   for t, n in types)
    body = [f"<h1>Graph <small>{sum(n for _, n in types):,} entities · "
            f'<a href="/graph/communities?t={_h(token)}">communities and brokers</a></small></h1>',
            f'<form class="s" method="get" action="/graph"><input type="hidden" name="t" value="{_h(token)}">'
            f'<input type="search" name="q" value="{_h(q)}" placeholder="name or alias: Hynek, Nimitz, Project Blue Book" '
            f'autofocus><select name="type"><option value="">all types</option>{opts}</select><button>Search</button></form>']
    if rows is not None:
        trs = "".join(
            f'<tr><td>{_elink(token, r["id"], r["name"])}'
            + (f' <span class="k">as “{_h(r["via"])}”</span>' if r.get("via") else "")
            + f'</td><td><span class="type">{_h(r["type"])}</span></td><td class="n">{r["degree"]:,}</td>'
            f'<td class="n">{r["aliases"]:,}</td></tr>' for r in rows)
        body.append(f'<div class="k">{len(rows)} match(es){" (the first 100)" if len(rows) >= 100 else ""}</div>'
                    f'<div class="panel"><table><thead><tr><th>entity</th><th>type</th><th>links</th><th>aliases</th>'
                    f'</tr></thead><tbody>{trs or "<tr><td colspan=4>nothing matches</td></tr>"}</tbody></table></div>')
    else:
        by: dict[str, list] = {}
        for r in top or []:
            by.setdefault(r["type"], []).append(r)
        cards = "".join(
            f'<div class="panel"><h2>{_h(t)}</h2><ol>' + "".join(
                f'<li>{_elink(token, r["id"], r["name"])} <span class="k">{r["degree"]:,} links</span></li>' for r in rs)
            + "</ol></div>" for t, rs in by.items())
        body.append(f'<p class="k" style="margin:0">Most connected entities of each type.</p><div class="topgrid">{cards}</div>')
    return _shell(env, "Graph", "".join(body), token)


def _quote_link(token: str, ev: dict) -> str:
    from urllib.parse import urlencode
    if ev.get("document_id") is None:
        return (f'<a href="{_h(ev["url"])}" rel="noreferrer" target="_blank">{_h(ev["url"][:80])}</a>'
                if ev.get("url") else "no source recorded")
    words = " ".join((ev.get("quote") or "").split()[:12])
    params = {"t": token, **({"p": ev["page_idx"]} if ev.get("page_idx") is not None else {}), **({"q": words} if words else {})}
    label = ev.get("page_label")
    where = (f"p. {label}" if label and label.isdigit() else label) if label else (
        f"page {ev['page_idx'] + 1}" if ev.get("page_idx") is not None else "")
    return (f'<a href="/doc/{ev["document_id"]}?{_h(urlencode(params))}">{_h(ev.get("doc_title") or "doc " + str(ev["document_id"]))}'
            f'{", " + _h(where) if where else ""}</a>')


def evidence_items(token: str, evs: list[dict]) -> str:
    out = []
    for ev in evs:
        about = (f'{_h(ev["src_name"])} <b>{_h(ev["rel"])}</b> {_h(ev["dst_name"])} · ' if ev.get("rel") else "")
        q = " ".join((ev.get("quote") or "").split())
        out.append(f'<li>{f"<q>{_h(q[:600])}</q>" if q else "<span class=k>(no quote)</span>"}'
                   f'<div class="k">{about}{_quote_link(token, ev)}</div></li>')
    return "".join(out)


def _rel_li(token: str, r: dict) -> str:
    when = " – ".join(x for x in (r.get("date_from"), r.get("date_to")) if x)
    return (f'<li data-rid="{r["id"]}">{_elink(token, r["other_id"], r["other_name"])} <span class="type">{_h(r["other_type"])}</span>'
            + (f' <span class="k">{_h(when)}</span>' if when else "")
            + (f' <span class="k">· {_h(r["note"][:120])}</span>' if r.get("note") else "")
            + (f' <a class="k evq" href="#" data-rid="{r["id"]}">{r["sources"]} quote(s)</a>' if r["sources"] else "")
            + "</li>")


ROLE_TEXT = {"core": "one of its most connected members", "bridge": "a bridge to other communities",
             "member": "a member"}


def _bridge_quote(token: str, ev: dict | None) -> str:
    if not ev:
        return ""
    q = " ".join((ev.get("quote") or "").split())
    link = _quote_link(token, {"document_id": ev.get("document_id"), "page_idx": ev.get("page_idx"),
                               "quote": q, "doc_title": ev.get("title")}) if ev.get("document_id") else ""
    return (f' <span class="k">({_h(ev.get("src", ""))} <b>{_h(ev.get("rel", ""))}</b> {_h(ev.get("dst", ""))}'
            + (f": “{_h(q[:140])}”" if q else "") + (f" — {link}" if link else "") + ")</span>")


def community_panel(token: str, comm: dict | None) -> str:
    if not comm:
        return ""
    name = comm.get("cname") or f"community {comm['cid']}"
    out = (f'<div class="panel"><h2>Community</h2><p style="margin:0"><a href="/graph/communities?t={_h(token)}'
           f'#c{comm["cid"]}">{_h(name)}</a> <span class="k">({comm["size"]:,} members)</span> · '
           f'{_h(ROLE_TEXT.get(comm["role"], comm["role"]))}</p><div class="k">participation across communities '
           f'{comm["participation"]:.2f} · betweenness {comm["betweenness"]:.4f}</div>')
    if comm.get("bridges"):
        out += "<ul>" + "".join(
            f'<li>to <a href="/graph/communities?t={_h(token)}#c{b["to_cid"]}">{_h(b.get("to_name") or "community " + str(b["to_cid"]))}</a>'
            f' via {_elink(token, b["via"], b["via_name"])}{_bridge_quote(token, b.get("evidence"))}</li>'
            for b in comm["bridges"]) + "</ul>"
    return out + "</div>"


def entity_html(env, token: str, e: dict, groups: list[dict], warns: list[dict], ev_n: int, evs: list[dict],
                hood: dict, items: list[dict], comm: dict | None = None) -> str:
    js = lambda v: json.dumps(v, ensure_ascii=False, default=str).replace("</", "<\\/")
    total = sum(g["n"] for g in groups)
    head = (f'<h1>{_h(e["name"])} <span class="type">{_h(e["type"])}</span> <small>entity {e["id"]} · <a href="/timelines?t={_h(token)}&amp;e={e["id"]}">Timeline</a> · {total:,} links · '
            f'{ev_n:,} quotes · {len(e["aliases"])} aliases</small></h1>')
    if e.get("description"):
        head += f'<p style="margin:0">{_h(e["description"])}</p>'
    extra = {k: v for k, v in (e.get("attrs") or {}).items() if v not in (None, "", [], {})}
    if extra or e.get("wikidata_id"):
        head += '<div class="k">' + " · ".join(
            [f'{_h(k)}: {_h(v if isinstance(v, str) else json.dumps(v, ensure_ascii=False))[:160]}' for k, v in list(extra.items())[:12]]
            + ([f'<a href="https://www.wikidata.org/wiki/{_h(e["wikidata_id"])}" rel="noreferrer" target="_blank">'
                f'wikidata {_h(e["wikidata_id"])}</a>'] if e.get("wikidata_id") else [])) + "</div>"
    parts = [head]
    if comm:
        parts.append(community_panel(token, comm))
    if warns:
        parts.append('<div class="panel warn"><h2>Possible bad merge</h2><ul>' + "".join(
            f'<li><b>{_h(w["kind"])}</b>: {_h(w["detail"])}</li>' for w in warns)
            + '</ul><div class="k">From the graph audit. Use <a href="#split">Split this entity</a> below to sort '
              'its names.</div></div>')
    if e["aliases"]:
        parts.append(f'<div class="panel"><h2>Also known as ({len(e["aliases"])})</h2><div class="aliases">'
                     + "".join(f"<span>{_h(a)}</span>" for a in e["aliases"]) + "</div></div>")
        parts.append(split_panel(e, bool(warns)))
    if len(hood["nodes"]) > 1:
        parts.append('<div class="panel"><h2>Neighbourhood</h2><div class="k">The '
                     f'{len(hood["nodes"]) - 1} most strongly tied entities (more links, thicker line; larger circle, more '
                     'links overall). Lines between neighbours are links among them. Click a circle to open it; drag to '
                     'move; scroll to zoom.</div><div id="hood"><svg role="img" aria-label="network of '
                     f'{_h(e["name"])} and its neighbours"></svg><div id="tip"></div></div></div>')
    grp_html = []
    for g in groups:
        arrow = "→" if g["dir"] == "out" else "←"
        lab = f'{_h(e["name"])} <b>{_h(g["rel"])}</b> {arrow}' if g["dir"] == "out" else f'{arrow} <b>{_h(g["rel"])}</b> {_h(e["name"])}'
        more = (f'<button class="more" data-rel="{_h(g["rel"])}" data-dir="{g["dir"]}" data-off="{len(g["rows"])}" '
                f'data-n="{g["n"]}">show more ({g["n"] - len(g["rows"]):,})</button>' if g["n"] > len(g["rows"]) else "")
        grp_html.append(f'<div class="grp"><h3>{lab} <span class="k">{g["n"]:,}</span></h3><ul>'
                        + "".join(_rel_li(token, r) for r in g["rows"]) + f"</ul>{more}</div>")
    parts.append('<div class="cols"><div class="panel"><h2>Relations</h2>'
                 + ("".join(grp_html) or '<span class="k">no relations</span>') + '</div>'
                 f'<div class="panel"><h2>Evidence ({ev_n:,})</h2><ul class="ev" id="ev">{evidence_items(token, evs)}</ul>'
                 + (f'<button class="more" id="evmore" data-off="{len(evs)}">show more ({ev_n - len(evs):,})</button>'
                    if ev_n > len(evs) else "")
                 + ("".join(['<h2 style="margin-top:16px">In the news</h2><ul>'] + [
                     f'<li><a href="{_h(i["link"])}" rel="noreferrer" target="_blank">{_h(i["title"])}</a> '
                     f'<span class="k">{_h(i["feed"])} · {str(i["at"])[:10]}</span></li>' for i in items] + ["</ul>"])
                    if items else "") + "</div></div>")
    script = SCRIPT.replace("__TOKEN__", js(token)).replace("__EID__", str(e["id"])).replace("__HOOD__", js(hood))
    if e["aliases"]:
        script += (SPLIT_SCRIPT.replace("__TOKEN__", js(token)).replace("__EID__", str(e["id"]))
                   .replace("__ALIASES__", js(e["aliases"])).replace("__TYPE__", js(e["type"]))
                   .replace("__TYPES__", js(SPLIT_TYPES)))
    return _shell(env, e["name"], "".join(parts) + script, token)


SPLIT_TYPES = ["person", "org", "program", "place", "event", "artifact", "document", "concept", "claim"]


def split_panel(e: dict, open_: bool) -> str:
    return (f'<details class="panel" id="split"{" open" if open_ else ""}><summary><h2 style="display:inline">'
            'Split this entity</h2></summary>'
            '<p class="k">For each name, choose whether it stays, goes to another person or thing (a group), or is '
            'dropped as a description that names nobody ("the pilot", "he"). Each group becomes its own entity, or '
            'joins an existing one of that name and type. Links and quotes move with a group only when their quote '
            'names it and none of the names that stay. Preview first; the graph is backed up before anything '
            'changes.</p>'
            '<div class="sp-bar"><button type="button" id="sp-ask">Ask the model</button> '
            '<button type="button" id="sp-add">Add a group</button> <span class="k" id="sp-msg"></span></div>'
            '<div id="sp-groups"></div><table class="sp-tab"><thead><tr><th>Name</th><th>Goes to</th></tr></thead>'
            '<tbody id="sp-rows"></tbody></table>'
            '<div class="sp-bar"><button type="button" id="sp-preview">Preview</button> '
            '<button type="button" id="sp-apply" disabled>Split</button></div>'
            '<div id="sp-out" aria-live="polite"></div></details>')


SPLIT_SCRIPT = """<script>
(() => {
const T = __TOKEN__, EID = __EID__, ALIASES = __ALIASES__, ETYPE = __TYPE__, TYPES = __TYPES__;
const esc = s => String(s ?? "").replace(/[&<>"]/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;"}[c]));
const $ = id => document.getElementById(id);
let groups = [];                       // [{name, type}]
const where = new Map(ALIASES.map(a => [a, "stay"]));   // alias -> "stay" | "drop" | group index
let previewed = null;

function stale() { previewed = null; $("sp-apply").disabled = true; }
function drawGroups() {
  $("sp-groups").innerHTML = groups.map((g, i) => `<div class="sp-g" data-i="${i}">
    <b>Group ${i + 1}</b> <input class="sp-name" value="${esc(g.name)}" placeholder="full name of this person or thing" aria-label="group ${i + 1} name">
    <select class="sp-type" aria-label="group ${i + 1} type">${TYPES.map(t => `<option${t === g.type ? " selected" : ""}>${t}</option>`).join("")}</select>
    <button type="button" class="sp-del">remove</button></div>`).join("");
  drawRows();
}
function drawRows() {
  const opts = v => [`<option value="stay"${v === "stay" ? " selected" : ""}>stays</option>`,
    `<option value="drop"${v === "drop" ? " selected" : ""}>drop (a description)</option>`,
    ...groups.map((g, i) => `<option value="${i}"${String(v) === String(i) ? " selected" : ""}>→ ${esc(g.name || "group " + (i + 1))}</option>`)].join("");
  $("sp-rows").innerHTML = ALIASES.map((a, k) => `<tr class="${where.get(a) === "stay" ? "" : "sp-moved"}"><td>${esc(a)}</td>
    <td><select data-k="${k}" aria-label="where ${esc(a)} goes">${opts(where.get(a))}</select></td></tr>`).join("");
}
$("sp-groups").addEventListener("input", ev => {
  const box = ev.target.closest(".sp-g"); if (!box) return;
  const g = groups[+box.dataset.i];
  if (ev.target.classList.contains("sp-name")) g.name = ev.target.value;
  if (ev.target.classList.contains("sp-type")) g.type = ev.target.value;
  stale(); drawRows();
});
$("sp-groups").addEventListener("click", ev => {
  if (!ev.target.classList.contains("sp-del")) return;
  const i = +ev.target.closest(".sp-g").dataset.i;
  for (const [a, v] of where) { if (v === i) where.set(a, "stay"); else if (typeof v === "number" && v > i) where.set(a, v - 1); }
  groups.splice(i, 1); stale(); drawGroups();
});
$("sp-rows").addEventListener("change", ev => {
  const a = ALIASES[+ev.target.dataset.k], v = ev.target.value;
  where.set(a, v === "stay" || v === "drop" ? v : +v);
  ev.target.closest("tr").className = v === "stay" ? "" : "sp-moved"; stale();
});
$("sp-add").onclick = () => { groups.push({name: "", type: ETYPE}); stale(); drawGroups();
  $("sp-groups").querySelector(".sp-g:last-child .sp-name").focus(); };

function plan() {
  return {groups: groups.map((g, i) => ({name: g.name.trim(), type: g.type,
            aliases: ALIASES.filter(a => where.get(a) === i)})).filter(g => g.aliases.length),
          drop: ALIASES.filter(a => where.get(a) === "drop")};
}
async function post(path, body) {
  const r = await fetch(`/graph/entity/${EID}/split/${path}?t=${encodeURIComponent(T)}`,
    {method: "POST", headers: {"content-type": "application/json"}, body: JSON.stringify(body)});
  const d = await r.json().catch(() => ({error: `HTTP ${r.status}`}));
  if (!r.ok || d.error) throw new Error(d.error || `HTTP ${r.status}`);
  return d;
}
const busy = (on, msg = "") => { for (const b of ["sp-ask", "sp-preview", "sp-add"]) $(b).disabled = on; $("sp-msg").textContent = msg; };

$("sp-ask").onclick = async () => {
  busy(true, "asking the model to sort the names (this can take a minute)…");
  try {
    const p = await post("suggest", {});
    groups = p.groups.map(g => ({name: g.name, type: g.type}));
    for (const a of ALIASES) where.set(a, "stay");
    p.groups.forEach((g, i) => g.aliases.forEach(a => where.set(a, i)));
    p.drop.forEach(a => where.set(a, "drop"));
    stale(); drawGroups();
    busy(false, `the model suggests ${p.groups.length} group(s) and ${p.drop.length} to drop. Check them, then Preview.`);
  } catch (e) { busy(false, "the model could not sort them: " + e.message); }
};
$("sp-preview").onclick = async () => {
  const p = plan();
  if (!p.groups.length && !p.drop.length) { $("sp-out").innerHTML = '<p class="k">Nothing to change: every name stays.</p>'; return; }
  busy(true, "working out what would move…");
  try {
    const r = await post("preview", p);
    previewed = p;
    $("sp-out").innerHTML = '<h3>Preview — nothing has changed yet</h3><ul>' + r.groups.map(g =>
      `<li><b>${esc(g.name)}</b> <span class="type">${esc(g.type)}</span>: ` +
      (g.joins ? `joins existing <a href="/graph/entity/${g.joins.id}?t=${encodeURIComponent(T)}">${esc(g.joins.name)}</a>` : "new entity") +
      ` · takes ${g.aliases.length} name(s), ${g.relations} link(s), ${g.evidence} quote(s)</li>`).join("") +
      (r.drop.length ? `<li>${r.drop.length} name(s) dropped as descriptions (kept in the entity's attributes)</li>` : "") +
      `</ul><p class="k">Stays here: ${r.keep.length} name(s), ${r.relations_staying} of ${r.relations_total} link(s), ` +
      `${r.evidence_staying} of ${r.evidence_total} quote(s).</p>`;
    $("sp-apply").disabled = false;
    busy(false, "");
  } catch (e) { busy(false, "preview failed: " + e.message); }
};
$("sp-apply").onclick = async () => {
  if (!previewed) return;
  if (!confirm("Split now? The graph is backed up first.")) return;
  busy(true, "backing up the graph and splitting…"); $("sp-apply").disabled = true;
  try {
    const r = await post("apply", {...previewed, confirm: true});
    $("sp-out").innerHTML = `<h3>Done</h3><p>${r.result.split} group(s) split off, ${r.result.relations_moved} link(s) and ` +
      `${r.result.evidence_moved} quote(s) moved, ${r.result.dropped} name(s) dropped.` +
      (r.result.errors.length ? ` Problems: ${esc(r.result.errors.join("; "))}` : "") + `</p><ul>` +
      r.targets.map(t => `<li><a href="/graph/entity/${t.id}?t=${encodeURIComponent(T)}">${esc(t.name)}</a></li>`).join("") +
      `</ul><p class="k">Backup: ${esc(r.backup)}. <a href="">Reload this entity</a></p>`;
    busy(false, "");
  } catch (e) { busy(false, "split failed: " + e.message); $("sp-apply").disabled = false; }
};
drawGroups();
})();
</script>"""


SCRIPT = """<script src="https://cdnjs.cloudflare.com/ajax/libs/d3/7.8.5/d3.min.js"></script>
<script>
(() => {
const T = __TOKEN__, EID = __EID__, HOOD = __HOOD__;
const esc = s => String(s ?? "").replace(/[&<>"]/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;"}[c]));
const q = (p, x = {}) => `${p}?${new URLSearchParams({t: T, ...x})}`;
const elink = (id, name) => `<a href="${q(`/graph/entity/${id}`)}">${esc(name)}</a>`;
function relLi(r) {
  const when = [r.date_from, r.date_to].filter(Boolean).join(" – ");
  return `<li data-rid="${r.id}">${elink(r.other_id, r.other_name)} <span class="type">${esc(r.other_type)}</span>` +
    (when ? ` <span class="k">${esc(when)}</span>` : "") + (r.note ? ` <span class="k">· ${esc(r.note.slice(0, 120))}</span>` : "") +
    (r.sources ? ` <a class="k evq" href="#" data-rid="${r.id}">${r.sources} quote(s)</a>` : "") + `</li>`;
}
document.querySelectorAll("button.more[data-rel]").forEach(b => b.onclick = async () => {
  b.disabled = true;
  const r = await fetch(q(`/graph/entity/${EID}/rel.json`, {rel: b.dataset.rel, dir: b.dataset.dir, offset: b.dataset.off}));
  const rows = await r.json();
  b.previousElementSibling.insertAdjacentHTML("beforeend", rows.map(relLi).join(""));
  const off = +b.dataset.off + rows.length; b.dataset.off = off;
  if (off >= +b.dataset.n || !rows.length) b.remove(); else { b.disabled = false; b.textContent = `show more (${(+b.dataset.n - off).toLocaleString()})`; }
  wireQuotes();
});
const evmore = document.getElementById("evmore");
if (evmore) evmore.onclick = async () => {
  evmore.disabled = true;
  const r = await fetch(q(`/graph/entity/${EID}/evidence.json`, {offset: evmore.dataset.off}));
  const d = await r.json();
  document.getElementById("ev").insertAdjacentHTML("beforeend", d.html);
  const off = +evmore.dataset.off + d.count; evmore.dataset.off = off;
  if (off >= d.total || !d.count) evmore.remove(); else { evmore.disabled = false; evmore.textContent = `show more (${(d.total - off).toLocaleString()})`; }
};
function wireQuotes() {
  document.querySelectorAll("a.evq").forEach(a => a.onclick = async e => {
    e.preventDefault();
    const li = a.closest("li"); const open = li.querySelector("ul.ev");
    if (open) { open.remove(); return; }
    const r = await fetch(q(`/graph/entity/${EID}/evidence.json`, {relation: a.dataset.rid}));
    const d = await r.json();
    li.insertAdjacentHTML("beforeend", `<ul class="ev" style="margin:6px 0 8px">${d.html}</ul>`);
  });
}
wireQuotes();

// neighbourhood: force layout, one neutral colour for neighbours and the accent for this entity; names are labels
const svgEl = document.querySelector("#hood svg");
if (svgEl && typeof d3 !== "undefined" && HOOD.nodes.length > 1) {
  const css = getComputedStyle(document.documentElement);
  const accent = css.getPropertyValue("--accent").trim() || "#1f5f8f";
  const ink2 = css.getPropertyValue("--ink-2").trim() || "#4b5965";
  const rule = css.getPropertyValue("--rule").trim() || "#d5dcdf";
  const surface = css.getPropertyValue("--surface").trim() || "#fff";
  const W = svgEl.clientWidth || 900, H = 520;
  const svg = d3.select(svgEl).attr("viewBox", [0, 0, W, H]);
  const g = svg.append("g");
  svg.call(d3.zoom().scaleExtent([0.4, 4]).on("zoom", ev => g.attr("transform", ev.transform)));
  const nodes = HOOD.nodes.map(d => ({...d})), links = HOOD.links.map(d => ({...d}));
  const maxDeg = d3.max(nodes, d => d.degree) || 1;
  const r = d3.scaleSqrt().domain([0, maxDeg]).range([5, 22]);
  const w = d3.scaleLinear().domain([1, d3.max(links, l => l.n) || 1]).range([1, 4]).clamp(true);
  const sim = d3.forceSimulation(nodes)
    .force("link", d3.forceLink(links).id(d => d.id).distance(l => l.among ? 120 : 150).strength(l => l.among ? 0.05 : 0.5))
    .force("charge", d3.forceManyBody().strength(-260))
    .force("center", d3.forceCenter(W / 2, H / 2))
    .force("collide", d3.forceCollide(d => r(d.degree) + 14));
  const link = g.append("g").selectAll("line").data(links).join("line")
    .attr("stroke", l => l.among ? rule : ink2).attr("stroke-opacity", l => l.among ? 0.9 : 0.45)
    .attr("stroke-width", l => w(l.n));
  const node = g.append("g").selectAll("circle").data(nodes).join("circle")
    .attr("r", d => r(d.degree)).attr("fill", d => d.center ? accent : ink2).attr("fill-opacity", d => d.center ? 1 : 0.7)
    .attr("stroke", surface).attr("stroke-width", 2).style("cursor", d => d.center ? "default" : "pointer")
    .on("click", (ev, d) => { if (!d.center) location.href = q(`/graph/entity/${d.id}`); })
    .call(d3.drag().on("start", (ev, d) => { if (!ev.active) sim.alphaTarget(0.3).restart(); d.fx = d.x; d.fy = d.y; })
      .on("drag", (ev, d) => { d.fx = ev.x; d.fy = ev.y; })
      .on("end", (ev, d) => { if (!ev.active) sim.alphaTarget(0); d.fx = null; d.fy = null; }));
  const label = g.append("g").selectAll("text").data(nodes).join("text")
    .attr("class", d => "node-label" + (d.center ? " c" : "")).attr("dy", d => -r(d.degree) - 4).attr("text-anchor", "middle")
    .text(d => d.name.length > 34 ? d.name.slice(0, 32) + "…" : d.name);
  const tip = document.getElementById("tip");
  const rels = new Map(links.filter(l => !l.among).map(l => [l.target.id ?? l.target, l]));
  node.on("pointerenter", (ev, d) => {
    const l = rels.get(d.id);
    tip.innerHTML = `<b>${esc(d.name)}</b> <span class="type">${esc(d.type)}</span><br>${d.degree.toLocaleString()} links overall` +
      (l ? `<br>${l.n} link(s) with this entity: ${esc(l.rel)}` : "");
    tip.style.display = "block";
    link.attr("stroke-opacity", x => (x.source.id === d.id || x.target.id === d.id) ? 0.95 : 0.12);
  }).on("pointermove", ev => {
    const box = document.getElementById("hood").getBoundingClientRect();
    tip.style.left = Math.min(ev.clientX - box.left + 14, box.width - 290) + "px"; tip.style.top = (ev.clientY - box.top + 14) + "px";
  }).on("pointerleave", () => { tip.style.display = "none"; link.attr("stroke-opacity", l => l.among ? 0.9 : 0.45); });
  sim.on("tick", () => {
    link.attr("x1", d => d.source.x).attr("y1", d => d.source.y).attr("x2", d => d.target.x).attr("y2", d => d.target.y);
    node.attr("cx", d => d.x).attr("cy", d => d.y);
    label.attr("x", d => d.x).attr("y", d => d.y);
  });
}
})();
</script>"""


# ---------------------------------------------------------------- communities
def communities_html(env, token: str, o: dict | None) -> str:
    from .graph_analysis import label
    js = lambda v: json.dumps(v, ensure_ascii=False, default=str).replace("</", "<\\/")
    if not o:
        return _shell(env, "Communities", "<h1>Communities</h1><p>Not computed yet. Run <code>invisible-college "
                                          "graph-communities</code>.</p>", token)
    run, comms = o["run"], o["communities"]
    pr = run["params"]
    head = (f'<h1>Communities <small>{len(o["names"]):,} communities over {run["n_nodes"]:,} entities and '
            f'{run["n_edges"]:,} ties · run {run["id"]}, {str(run["created_at"])[:16]}</small></h1>'
            f'<p class="k" style="margin:0">People, organisations and programmes ({_h(", ".join(pr.get("types", [])))}) '
            f'linked by relations quoted from documents; ties weighted by the number of relations plus the number of '
            f'documents behind them. Louvain communities (seed {pr.get("louvain_seed")}), modularity '
            f'{run["modularity"]:.3f}; membership stability {run["stability"]:.2f} (best-match overlap with '
            f'{len(pr.get("stability_seeds", []))} other seeds, 1 = identical). Names were written by the model from '
            f'each community\'s top members and documents; check them against the members. Brokers: betweenness '
            f'sampled from {pr.get("betweenness_k")} sources, and how evenly a member\'s ties spread across '
            f'communities (participation, 0–1).</p>')
    nodes = [{"id": c["cid"], "name": label(c), "size": c["size"]} for c in comms]
    shown = {c["cid"] for c in comms}
    links, seen = [], set()
    for c in comms:
        for l in c["links"]:
            k = tuple(sorted((c["cid"], l["cid"])))
            if l["cid"] in shown and k not in seen:
                seen.add(k)
                links.append({"source": k[0], "target": k[1], "weight": l["weight"]})
    mapp = ('<div class="panel"><h2>Community map</h2><div class="k">The largest communities: circle size is '
            'members, line width the ties between them. Click a circle to jump to its list.</div><div id="hood">'
            '<svg role="img" aria-label="map of communities and the ties between them"></svg><div id="tip"></div>'
            '</div></div>')
    rows = []
    for c in comms:
        members = ", ".join(_elink(token, m["id"], m["name"]) for m in c["top_members"][:12])
        docs = "; ".join(f'<a href="/doc/{d["id"]}?t={_h(token)}">{_h(d["title"][:70])}</a> '
                         f'<span class="k">({d["links"]})</span>' for d in c["key_docs"][:5])
        tied = ", ".join(f'<a href="#c{l["cid"]}">{_h(o["names"].get(l["cid"]) or "community " + str(l["cid"]))}</a>'
                         for l in c["links"][:4])
        stab = c.get("stability")
        rows.append(f'<div class="grp" id="c{c["cid"]}"><h3>{_h(label(c))} <span class="k">{c["size"]:,} members'
                    + (f' · stability {stab:.2f}' + (' (unstable)' if stab < 0.5 else '') if stab is not None else '')
                    + '</span></h3>' + (f'<div>{_h(c["summary"])}</div>' if c.get("summary") else "")
                    + f'<div class="k">top members:</div><div>{members}</div>'
                    + (f'<div class="k">documents that tie them:</div><div>{docs}</div>' if docs else "")
                    + (f'<div class="k">most tied to: {tied}</div>' if tied else "") + "</div>")
    brk = []
    for b in o["brokers"]:
        via = "; ".join(f'<a href="#c{x["to_cid"]}">{_h(x.get("to_name") or "community " + str(x["to_cid"]))}</a> via '
                        f'{_elink(token, x["via"], x["via_name"])}{_bridge_quote(token, x.get("evidence"))}'
                        for x in b["bridges"])
        brk.append(f'<tr data-type="{_h(b["type"])}"><td>{_elink(token, b["entity_id"], b["name"])} '
                   f'<span class="type">{_h(b["type"])}</span></td><td><a href="#c{b["cid"]}">'
                   f'{_h(b.get("cname") or "community " + str(b["cid"]))}</a></td>'
                   f'<td class="n">{b["betweenness"]:.4f}</td><td class="n">{b["participation"]:.2f}</td><td>{via}</td></tr>')
    brokers = ('<div class="panel"><h2>Brokers</h2><div class="k">Entities that sit between communities: high '
               'betweenness (many shortest paths run through them) and ties spread across communities. Each bridge '
               'shows the strongest tie to the other community and a quote behind it.</div>'
               '<p><label><input type="radio" name="bt" value="" checked> all</label> '
               '<label><input type="radio" name="bt" value="person"> people</label> '
               '<label><input type="radio" name="bt" value="org"> organisations</label> '
               '<label><input type="radio" name="bt" value="program"> programmes</label></p>'
               '<table id="brk"><thead><tr><th>entity</th><th>own community</th><th>betweenness</th>'
               '<th>participation</th><th>bridges to</th></tr></thead><tbody>' + "".join(brk) + '</tbody></table></div>')
    excl = run.get("excluded") or []
    exc_html = ('<details class="panel"><summary><h2 style="display:inline">Left out of the analysis '
                f'({len(excl):,} shown)</h2></summary><div class="k">Catch-alls, descriptions ("the committee", '
                '"Subject (interrogated pilot)") and single short names ("Al", "Jose") would join unrelated '
                'communities, so they are not in the analysis graph. Their links are still in the graph.</div><table>'
                '<thead><tr><th>entity</th><th>links</th><th>why</th></tr></thead><tbody>'
                + "".join(f'<tr><td>{_elink(token, x["id"], x["name"])}</td><td class="n">{x["degree"]:,}</td>'
                          f'<td>{_h(x["why"])}</td></tr>' for x in excl[:200]) + '</tbody></table></details>')
    body = (head + mapp + brokers + '<div class="panel"><h2>Communities, largest first</h2>' + "".join(rows)
            + "</div>" + exc_html)
    script = COMM_SCRIPT.replace("__TOKEN__", js(token)).replace("__DATA__", js({"nodes": nodes, "links": links}))
    return _shell(env, "Communities", body + script, token)


COMM_SCRIPT = """<script src="https://cdnjs.cloudflare.com/ajax/libs/d3/7.8.5/d3.min.js"></script>
<script>
(() => {
const T = __TOKEN__, D = __DATA__;
const esc = s => String(s ?? "").replace(/[&<>"]/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;"}[c]));
document.querySelectorAll('input[name="bt"]').forEach(r => r.onchange = () => {
  document.querySelectorAll("#brk tbody tr").forEach(tr => { tr.hidden = r.value && tr.dataset.type !== r.value; });
});
if (!window.d3 || !D.nodes.length) return;
const css = getComputedStyle(document.documentElement), col = v => css.getPropertyValue(v).trim();
const ink2 = col("--ink-2") || "#666", accent = col("--accent") || "#36c", surface = col("--surface") || "#fff";
const W = 1100, H = 560;
const svg = d3.select("#hood svg").attr("viewBox", `0 0 ${W} ${H}`);
const g = svg.append("g");
svg.call(d3.zoom().scaleExtent([0.4, 6]).on("zoom", e => g.attr("transform", e.transform)));
const nodes = D.nodes.map(d => ({...d})), links = D.links.map(d => ({...d}));
const r = d3.scaleSqrt().domain([1, d3.max(nodes, d => d.size)]).range([5, 42]);
const w = d3.scaleSqrt().domain([1, d3.max(links, d => d.weight) || 1]).range([0.5, 9]);
const sim = d3.forceSimulation(nodes)
  .force("link", d3.forceLink(links).id(d => d.id).distance(140).strength(l => Math.min(0.6, l.weight / 400)))
  .force("charge", d3.forceManyBody().strength(-320))
  .force("center", d3.forceCenter(W / 2, H / 2))
  .force("collide", d3.forceCollide(d => r(d.size) + 10));
const link = g.append("g").selectAll("line").data(links).join("line")
  .attr("stroke", ink2).attr("stroke-opacity", .35).attr("stroke-width", d => w(d.weight));
const node = g.append("g").selectAll("circle").data(nodes).join("circle")
  .attr("r", d => r(d.size)).attr("fill", accent).attr("fill-opacity", .75).attr("stroke", surface).attr("stroke-width", 2)
  .attr("tabindex", 0).attr("role", "link").attr("aria-label", d => `${d.name}: ${d.size} members`)
  .style("cursor", "pointer")
  .on("click", (e, d) => { location.hash = "c" + d.id; })
  .on("keydown", (e, d) => { if (e.key === "Enter") location.hash = "c" + d.id; })
  .call(d3.drag().on("start", (e, d) => { if (!e.active) sim.alphaTarget(.3).restart(); d.fx = d.x; d.fy = d.y; })
    .on("drag", (e, d) => { d.fx = e.x; d.fy = e.y; }).on("end", (e, d) => { if (!e.active) sim.alphaTarget(0); d.fx = d.fy = null; }));
const label = g.append("g").selectAll("text").data(nodes.filter(d => d.size >= 40)).join("text")
  .attr("class", "node-label").attr("text-anchor", "middle").attr("dy", d => -r(d.size) - 4)
  .text(d => d.name.length > 38 ? d.name.slice(0, 36) + "…" : d.name);
const tip = document.getElementById("tip");
node.on("pointerenter", (e, d) => { tip.innerHTML = `<b>${esc(d.name)}</b><br>${d.size.toLocaleString()} members`; tip.style.display = "block"; })
  .on("pointermove", e => { const b = document.getElementById("hood").getBoundingClientRect();
    tip.style.left = Math.min(e.clientX - b.left + 14, b.width - 290) + "px"; tip.style.top = (e.clientY - b.top + 14) + "px"; })
  .on("pointerleave", () => { tip.style.display = "none"; });
sim.on("tick", () => {
  link.attr("x1", d => d.source.x).attr("y1", d => d.source.y).attr("x2", d => d.target.x).attr("y2", d => d.target.y);
  node.attr("cx", d => d.x).attr("cy", d => d.y); label.attr("x", d => d.x).attr("y", d => d.y);
});
})();
</script>"""


# ---------------------------------------------------------------- routes
def routes(env) -> list:
    from starlette.responses import HTMLResponse, JSONResponse, PlainTextResponse
    from starlette.routing import Route

    def _int(v, default: int = 0) -> int:
        try:
            return int(v)
        except (TypeError, ValueError):
            return default

    async def graph_index(request):
        if not env.authorized(request):
            return env.denied()
        qp = request.query_params
        q, type_ = qp.get("q", "").strip()[:200], qp.get("type", "").strip() or None
        r = await env.repo()
        async with r.db.acquire() as c:
            types = await _types(c)
            rows = await search(c, q, type_) if q else None
            top = None if q else await top_per_type(c, 30 if type_ else 10, type_)
        return HTMLResponse(search_html(env, qp["t"], q, type_ or "", types, rows, top), headers=env.headers)

    async def graph_entity(request):
        if not env.authorized(request):
            return env.denied()
        eid = _int(request.path_params["eid"])
        r = await env.repo()
        async with r.db.acquire() as c:
            e = await entity(c, eid)
            if e is None:
                return PlainTextResponse(f"no entity {eid}", 404)
            groups = await relation_groups(c, eid)
            ev_n, evs = await evidence(c, eid)
            hood = await neighbourhood(c, eid)
            items = await news(c, eid)
            try:
                from .graph_analysis import entity_info
                comm = await entity_info(c, eid)
            except Exception:
                comm = None
        html = entity_html(env, request.query_params["t"], e, groups, warnings(e), ev_n, evs, hood, items, comm)
        return HTMLResponse(html, headers=env.headers)

    async def graph_communities(request):
        if not env.authorized(request):
            return env.denied()
        from .graph_analysis import overview
        r = await env.repo()
        async with r.db.acquire() as c:
            o = await overview(c)
        return HTMLResponse(communities_html(env, request.query_params["t"], o), headers=env.headers)

    async def rel_json(request):
        if not env.authorized(request):
            return env.denied()
        qp = request.query_params
        r = await env.repo()
        async with r.db.acquire() as c:
            rows = await _rel_rows(c, _int(request.path_params["eid"]), qp.get("rel", ""),
                                   "in" if qp.get("dir") == "in" else "out", max(0, _int(qp.get("offset"))), 100)
        return JSONResponse(rows, headers=env.headers)

    async def evidence_json(request):
        if not env.authorized(request):
            return env.denied()
        qp = request.query_params
        rel = _int(qp.get("relation"), -1)
        r = await env.repo()
        async with r.db.acquire() as c:
            n, evs = await evidence(c, _int(request.path_params["eid"]), max(0, _int(qp.get("offset"))),
                                    50, rel if rel >= 0 else None)
        return JSONResponse({"total": n, "count": len(evs), "html": evidence_items(qp["t"], evs)}, headers=env.headers)

    import asyncio
    lock = asyncio.Lock()

    async def split_body(request):
        """The entity and the JSON body of a split POST, or an error response."""
        from .web_chat import same_origin
        if not env.authorized(request) or not same_origin(request):
            return None, None, JSONResponse({"error": "needs the token and this page's origin"}, 403)
        if "application/json" not in request.headers.get("content-type", ""):
            return None, None, JSONResponse({"error": "send JSON"}, 415)
        try:
            data = await request.json()
        except ValueError:
            return None, None, JSONResponse({"error": "bad JSON"}, 400)
        if not isinstance(data, dict):
            return None, None, JSONResponse({"error": "bad JSON"}, 400)
        r = await env.repo()
        async with r.db.acquire() as c:
            e = await entity(c, _int(request.path_params["eid"]))
        if e is None:
            return None, None, JSONResponse({"error": "no such entity"}, 404)
        return e, data, None

    async def split_suggest(request):
        from .graph_audit import plan_fix
        e, data, err = await split_body(request)
        if err:
            return err
        try:
            p = await plan_fix(await env.repo(), e["id"])
        except Exception as exc:
            return JSONResponse({"error": f"{type(exc).__name__}: {exc}"}, 502)
        return JSONResponse(p, headers=env.headers)

    async def split_preview(request):
        from .graph_audit import clean_plan, preview_plan
        e, data, err = await split_body(request)
        if err:
            return err
        try:
            p = clean_plan(e, data)
            return JSONResponse(await preview_plan(await env.repo(), p), headers=env.headers)
        except ValueError as exc:
            return JSONResponse({"error": str(exc)}, 400)

    async def split_apply(request):
        from datetime import datetime
        from .graph import GraphStore
        from .graph_audit import apply_plan, clean_plan
        from .graph_clean import backup_graph
        from .profile import load_profile
        e, data, err = await split_body(request)
        if err:
            return err
        if data.get("confirm") is not True:
            return JSONResponse({"error": "not confirmed"}, 400)
        try:
            p = clean_plan(e, data)
        except ValueError as exc:
            return JSONResponse({"error": str(exc)}, 400)
        if not p["groups"] and not p["drop"]:
            return JSONResponse({"error": "nothing to change"}, 400)
        if lock.locked():
            return JSONResponse({"error": "another split is running"}, 409)
        async with lock:
            repo = await env.repo()
            ws = (env.profile or load_profile(None)).workspace_path
            bk = ws / "graph" / f"backup-before-websplit-{datetime.now():%Y%m%d-%H%M%S}.json.gz"
            await backup_graph(repo.db, bk)
            res = await apply_plan(repo, p)
            g = GraphStore(repo.db)
            targets = []
            for grp in p["groups"]:
                t = await g.find(grp["name"], grp["type"])
                if t:
                    targets.append({"id": t.id, "name": t.name})
        return JSONResponse({"result": res, "targets": targets, "backup": str(bk)}, headers=env.headers)

    return [Route("/graph/entity/{eid:int}/split/suggest", split_suggest, methods=["POST"]),
            Route("/graph/entity/{eid:int}/split/preview", split_preview, methods=["POST"]),
            Route("/graph/entity/{eid:int}/split/apply", split_apply, methods=["POST"]),
            Route("/graph/communities", graph_communities),
            Route("/graph", graph_index), Route("/graph/entity/{eid:int}", graph_entity),
            Route("/graph/entity/{eid:int}/rel.json", rel_json),
            Route("/graph/entity/{eid:int}/evidence.json", evidence_json)]
