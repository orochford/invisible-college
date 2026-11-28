"""Web UI: the library (/library). Server-rendered, works without scripts.

Left: search (titles and authors, or the full text of every page) and filters with counts: collection, type,
format, sightings, year, tags. Each filter's counts take the other active filters into account, so a number
always says how many documents you'd get by adding that filter. Right: the true total, active filters as
removable chips, sorting, and 50 documents per page.
"""
from __future__ import annotations

import html

from .assets import asset
import re
from urllib.parse import urlencode

PER_PAGE = 50
SORTS = {"title": ("Title A–Z", "lower(x.title), x.id"),
         "added": ("Recently added", "x.created_at DESC, x.id DESC"),
         "year_new": ("Year, newest", "x.yr DESC NULLS LAST, lower(x.title)"),
         "year_old": ("Year, oldest", "x.yr ASC NULLS LAST, lower(x.title)"),
         "pages": ("Most pages", "x.pages DESC, lower(x.title)"),
         "sightings": ("Most sightings", "x.sightings DESC, lower(x.title)")}
FORMATS = {"pdf": "Page images (PDF)", "image": "Image", "video": "Video / audio", "text": "Text only"}
FORMAT_SQL = ("CASE WHEN lower(d.meta->>'original_path') ~ '\\.pdf$' THEN 'pdf' "
              "WHEN lower(d.meta->>'original_path') ~ '\\.(png|jpe?g|gif|webp|tiff?|bmp)$' THEN 'image' "
              "WHEN lower(d.meta->>'original_path') ~ '\\.(mp4|m4v|mov|webm|mkv|avi|mp3|m4a|wav|ogg|flac)$' "
              "THEN 'video' ELSE 'text' END")
YEAR_SQL = "NULLIF(substring(coalesce(d.published, '') from '(1[5-9][0-9][0-9]|20[0-9][0-9])'), '')::int"
BASE = (f"SELECT d.id, d.title, d.kind, d.author, d.published, d.created_at, d.tags, "
        f"coalesce(c.name, '(no collection)') AS collection, {FORMAT_SQL} AS fmt, {YEAR_SQL} AS yr, "
        "coalesce(pg.n, 0) AS pages, coalesce(si.n, 0) AS sightings "
        "FROM documents d LEFT JOIN collections c ON c.id = d.collection_id "
        "LEFT JOIN (SELECT document_id, count(*) n FROM doc_pages GROUP BY 1) pg ON pg.document_id = d.id "
        "LEFT JOIN (SELECT document_id, count(*) n FROM sightings GROUP BY 1) si ON si.document_id = d.id")


def _h(v) -> str:
    return html.escape("" if v is None else str(v))


def _hue(name: str) -> int:
    """A stable colour (1..4, the --hue-N tokens) for a collection name, so it reads the same on every row."""
    import zlib
    return zlib.crc32((name or "").encode()) % 4 + 1


def parse(qp) -> dict:
    """Filters from the query string (repeatable keys for multi-select)."""
    def many(k):
        return [v for v in qp.getlist(k) if v] if hasattr(qp, "getlist") else ([qp[k]] if qp.get(k) else [])

    def year(k):
        v = (qp.get(k) or "").strip()
        return int(v) if re.fullmatch(r"\d{4}", v) else None
    try:
        page = max(1, int(qp.get("page") or 1))
    except ValueError:
        page = 1
    return {"q": (qp.get("q") or "").strip()[:200], "in": "text" if qp.get("in") == "text" else "title",
            "c": many("c"), "k": many("k"), "f": [f for f in many("f") if f in FORMATS],
            "tag": many("tag"), "s": qp.get("s") if qp.get("s") in ("yes", "no") else "",
            "y0": year("y0"), "y1": year("y1"),
            "sort": qp.get("sort") if qp.get("sort") in SORTS else "title", "page": page}


def _where(f: dict, skip: str = "") -> tuple[str, list]:
    """WHERE over the BASE columns (wrapped as x) for all filters except `skip` (for that facet's counts)."""
    cl, args = [], []

    def arg(v):
        args.append(v)
        return f"${len(args)}"
    if f["q"]:
        if f["in"] == "text":
            cl.append(f"x.id IN (SELECT document_id FROM chunks WHERE tsv @@ websearch_to_tsquery('english', {arg(f['q'])}))")
        else:
            for w in f["q"].split()[:8]:
                p = arg(f"%{w}%")
                cl.append(f"(x.title ILIKE {p} OR coalesce(x.author, '') ILIKE {p})")
    if f["c"] and skip != "c":
        cl.append(f"x.collection = ANY({arg(f['c'])}::text[])")
    if f["k"] and skip != "k":
        cl.append(f"x.kind = ANY({arg(f['k'])}::text[])")
    if f["f"] and skip != "f":
        cl.append(f"x.fmt = ANY({arg(f['f'])}::text[])")
    if f["tag"] and skip != "tag":
        cl.append(f"x.tags @> {arg(f['tag'])}::text[]")
    if f["s"] and skip != "s":
        cl.append("x.sightings > 0" if f["s"] == "yes" else "x.sightings = 0")
    if f["y0"] and skip != "y":
        cl.append(f"x.yr >= {arg(f['y0'])}")
    if f["y1"] and skip != "y":
        cl.append(f"x.yr <= {arg(f['y1'])}")
    return (" WHERE " + " AND ".join(cl)) if cl else "", args


async def query(repo, f: dict) -> dict:
    """Total, the page of documents, and every facet's counts."""
    src = f"({BASE}) x"
    out: dict = {}
    async with repo.db.acquire() as c:
        w, a = _where(f)
        out["total"] = await c.fetchval(f"SELECT count(*) FROM {src}{w}", *a)
        order = SORTS[f["sort"]][1]
        pages = max(1, -(-out["total"] // PER_PAGE))
        f["page"] = min(f["page"], pages)
        out["pages"] = pages
        out["rows"] = [dict(r) for r in await c.fetch(
            f"SELECT x.* FROM {src}{w} ORDER BY {order} LIMIT {PER_PAGE} OFFSET {(f['page'] - 1) * PER_PAGE}", *a)]
        for key, col in (("c", "x.collection"), ("k", "x.kind"), ("f", "x.fmt")):
            w, a = _where(f, key)
            out[key] = [(r["v"], r["n"]) for r in await c.fetch(
                f"SELECT {col} AS v, count(*) AS n FROM {src}{w} GROUP BY 1 ORDER BY 2 DESC, 1", *a)]
        w, a = _where(f, "s")
        out["s"] = dict((r["v"], r["n"]) for r in await c.fetch(
            f"SELECT CASE WHEN x.sightings > 0 THEN 'yes' ELSE 'no' END AS v, count(*) AS n FROM {src}{w} GROUP BY 1", *a))
        w, a = _where(f, "tag")
        out["tag"] = [(r["v"], r["n"]) for r in await c.fetch(
            f"SELECT t AS v, count(*) AS n FROM {src}, unnest(x.tags) t{w} GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT 30", *a)]
        w, a = _where(f, "y")
        out["y"] = await c.fetchrow(f"SELECT min(x.yr) lo, max(x.yr) hi, count(x.yr) n FROM {src}{w}", *a)
        out["all"] = await c.fetchval("SELECT count(*) FROM documents")
    return out


def _url(token: str, flt: dict, /, **change) -> str:
    g = {**flt, **change}
    pairs = [("t", token)]
    if g["q"]:
        pairs += [("q", g["q"])] + ([("in", "text")] if g["in"] == "text" else [])
    for k in ("c", "k", "f", "tag"):
        pairs += [(k, v) for v in g[k]]
    for k in ("s", "y0", "y1"):
        if g[k]:
            pairs.append((k, g[k]))
    if g["sort"] != "title":
        pairs.append(("sort", g["sort"]))
    if g.get("page", 1) > 1:
        pairs.append(("page", g["page"]))
    return "/library?" + urlencode(pairs)


def _fmt_badge(fmt: str) -> str:
    """Page images, image and video get a small pill (they open beside the scan or player); text-only gets none."""
    if fmt not in ("pdf", "image", "video"):
        return ""
    hue = {"pdf": "h3", "image": "h2", "video": "h4"}[fmt]
    return f'<span class="pill fmt {hue}">{_h(FORMATS[fmt])}</span>'


def _toggle(f: dict, key: str, v: str) -> dict:
    cur = list(f[key])
    return {key: [x for x in cur if x != v] if v in cur else cur + [v], "page": 1}


def _facet(token: str, f: dict, key: str, title: str, items: list, label=lambda v: v, more: int = 12,
           dot: bool = False) -> str:
    if not items:
        return ""
    lis = []
    for i, (v, n) in enumerate(items):
        on = v in f[key]
        cls = ' class="more"' if i >= more and not on else ""
        lis.append(f'<li{cls}><a href="{_h(_url(token, f, **_toggle(f, key, v)))}" aria-pressed="{str(on).lower()}"'
                   f'{" class=on" if on else ""}><span class="box" aria-hidden="true">{"✓" if on else ""}</span>'
                   f'<span class="lab">{f'<i class="sw h{_hue(v)}"></i>' if dot else ""}{_h(label(v))}</span>'
                   f'<span class="n">{n:,}</span></a></li>')
    extra = (f'<details class="morebox"><summary>{len(items) - more} more</summary></details>'
             if len(items) > more and sum(1 for v, _ in items[more:] if v not in f[key]) else "")
    return f'<section class="facet"><h3>{_h(title)}</h3><ul>{"".join(lis)}</ul>{extra}</section>'


def render(f: dict, d: dict, token: str, title: str) -> str:
    from .pageview import STYLE   # the shared look (colours, light and dark)
    from .web_nav import TOPBAR_CSS, topbar
    side = [_facet(token, f, "c", "Collection", d["c"], dot=True),
            _facet(token, f, "k", "Type", d["k"]),
            _facet(token, f, "f", "Format", d["f"], lambda v: FORMATS.get(v, v))]
    s_items = [(v, d["s"].get(v, 0)) for v in ("yes", "no") if d["s"].get(v)]
    if s_items:
        lis = "".join(
            f'<li><a href="{_h(_url(token, f, s="" if f["s"] == v else v, page=1))}" aria-pressed="{str(f["s"] == v).lower()}"'
            f'{" class=on" if f["s"] == v else ""}><span class="box" aria-hidden="true">{"✓" if f["s"] == v else ""}</span>'
            f'<span class="lab">{"With sightings" if v == "yes" else "Without sightings"}</span><span class="n">{n:,}</span></a></li>'
            for v, n in s_items)
        side.append(f'<section class="facet"><h3>Sightings</h3><ul>{lis}</ul></section>')
    y = d["y"]
    if y and y["n"]:
        side.append(
            f'<section class="facet"><h3>Year</h3><form method="get" action="/library" class="years">'
            + "".join(f'<input type="hidden" name="{k}" value="{_h(v)}">' for k, v in _hidden(token, f, drop=("y0", "y1", "page")))
            + f'<input name="y0" inputmode="numeric" pattern="\\d{{4}}" placeholder="{y["lo"]}" value="{_h(f["y0"] or "")}" aria-label="From year">'
            f'<span>–</span><input name="y1" inputmode="numeric" pattern="\\d{{4}}" placeholder="{y["hi"]}" value="{_h(f["y1"] or "")}" aria-label="To year">'
            f'<button>Set</button></form><p class="k">{y["n"]:,} with a known year</p></section>')
    side.append(_facet(token, f, "tag", "Tags", d["tag"], more=10))

    chips = []
    if f["q"]:
        chips.append((f'“{f["q"]}”' + (" in full text" if f["in"] == "text" else ""), _url(token, f, q="", page=1)))
    for key, name in (("c", ""), ("k", "type: "), ("f", "format: "), ("tag", "#")):
        for v in f[key]:
            chips.append((name + (FORMATS.get(v, v) if key == "f" else v), _url(token, f, **_toggle(f, key, v))))
    if f["s"]:
        chips.append(("with sightings" if f["s"] == "yes" else "without sightings", _url(token, f, s="", page=1)))
    if f["y0"] or f["y1"]:
        chips.append((f"years {f['y0'] or '…'}–{f['y1'] or '…'}", _url(token, f, y0=None, y1=None, page=1)))
    chip_html = "".join(f'<a class="chip" href="{_h(u)}" aria-label="Remove filter {_h(t)}">{_h(t)} <span aria-hidden="true">×</span></a>'
                        for t, u in chips)
    if chips:
        chip_html += f'<a class="clear" href="/library?t={_h(token)}">Clear all</a>'

    rows = []
    for r in d["rows"]:
        meta = " · ".join(str(x) for x in (r.get("author"), r.get("published")) if x)
        tags = " ".join(f'<a class="tag" href="{_h(_url(token, f, **_toggle(f, "tag", t)))}">#{_h(t)}</a>'
                        for t in (r["tags"] or [])[:4])
        sg = f'<b class="sg">{r["sightings"]:,}</b>' if r["sightings"] else '<span class="zero">0</span>'
        coll = f'<span class="pill dot h{_hue(r["collection"])}">{_h(r["collection"])}</span>'
        rows.append(
            f'<tr><td><a class="doc" href="/doc/{r["id"]}?t={_h(token)}">{_h(r["title"])}</a>'
            f'{"<div class=k>" + _h(meta) + "</div>" if meta else ""}{"<div>" + tags + "</div>" if tags else ""}'
            f'<span class="mob">{coll}{_fmt_badge(r["fmt"])}</span></td>'
            f'<td>{coll}</td>'
            f'<td><span class="kind">{_h(r["kind"])}</span>{_fmt_badge(r["fmt"])}</td>'
            f'<td class="n">{r["pages"]:,}</td>'
            f'<td class="n">{sg}</td>'
            f'<td class="n k">{r["created_at"]:%Y-%m-%d}</td></tr>')
    total, page, pages = d["total"], f["page"], d["pages"]
    first = (page - 1) * PER_PAGE + 1 if total else 0
    count = (f"<b>{total:,}</b> of {d['all']:,} documents" if chips else f"<b>{total:,}</b> documents") + \
        (f" · showing {first:,}–{min(page * PER_PAGE, total):,}" if total > PER_PAGE else "")
    sort_opts = "".join(f'<option value="{k}"{" selected" if f["sort"] == k else ""}>{_h(v[0])}</option>'
                        for k, v in SORTS.items())
    pager = _pager(token, f, page, pages)
    # stat cards: each one is a shortcut that applies (or removes) its filter
    fmts = dict(d["f"])
    stats = [("Documents", f"{d['all']:,}", f"{total:,} match" if chips else "in the library", "/library?t=" + _h(token), "", False)]
    with_s = d["s"].get("yes", 0)
    stats.append(("With sightings", f"{with_s:,}", "have extracted sightings", _h(_url(token, f, s="" if f["s"] == "yes" else "yes", page=1)),
                  "g1", f["s"] == "yes"))
    for k, lab, g in (("pdf", "Page images", "g3"), ("video", "Video / audio", "g4"), ("image", "Images", "g2")):
        stats.append((lab, f"{fmts.get(k, 0):,}", "open beside the scan" if k == "pdf" else "open beside the player" if k == "video" else "open beside the picture",
                      _h(_url(token, f, **_toggle(f, "f", k))), g, k in f["f"]))
    stat_html = "".join(f'<a class="stat {g}{" on" if on else ""}" href="{u}"><span class="lab">{_h(lab)}</span>'
                        f'<span class="val">{v}</span><span class="sub">{_h(sub)}</span></a>'
                        for lab, v, sub, u, g, on in stats)
    n_coll = len([c for c, _ in d["c"] if c != "(no collection)"])
    sub = f"{d['all']:,} documents in {n_coll} collection{'s' if n_coll != 1 else ''}: search titles or full text, filter, open beside the scan"
    bar = topbar(token, "Library", active="library", site=title)
    return (PAGE.replace("__STYLE__", STYLE).replace("__TOPBAR__", TOPBAR_CSS + bar).replace("__TITLE__", _h(title)).replace("__T__", _h(token))
            .replace("__SUB__", _h(sub)).replace("__STATS__", stat_html)
            .replace("__Q__", _h(f["q"])).replace("__INTEXT__", " checked" if f["in"] == "text" else "")
            .replace("__INTITLE__", "" if f["in"] == "text" else " checked")
            .replace("__HIDDEN__", "".join(f'<input type="hidden" name="{k}" value="{_h(v)}">'
                                           for k, v in _hidden(token, f, drop=("q", "in", "page", "t", "sort"))))
            .replace("__SORTOPTS__", sort_opts)
            .replace("__SIDE__", "".join(side)).replace("__CHIPS__", chip_html).replace("__COUNT__", count)
            .replace("__PAGER__", pager)
            .replace("__ROWS__", "".join(rows) or _empty(token, f)))


def _empty(token: str, f: dict) -> str:
    """No rows: say why, and offer the next step that is most likely to find something."""
    tips = []
    if f["q"] and f["in"] != "text":
        tips.append(f'<a href="{_h(_url(token, f, page=1, **{"in": "text"}))}">search the full text for “{_h(f["q"])}”</a>')
    if any(f[k] for k in ("c", "k", "f", "tag", "s", "y0", "y1")):
        tips.append(f'<a href="{_h(_url(token, {**f, "c": [], "k": [], "f": [], "tag": [], "s": "", "y0": None, "y1": None}, page=1))}">'
                    'keep the search, drop the filters</a>')
    tips.append(f'<a href="/add?t={_h(token)}">add documents</a>')
    return ('<tr><td colspan="6" class="empty"><b>Nothing matches.</b><br>Try: ' + " · ".join(tips) + '</td></tr>')


def _hidden(token: str, f: dict, drop=()) -> list[tuple[str, str]]:
    pairs = [("t", token)] if "t" not in drop else []
    if f["q"] and "q" not in drop:
        pairs.append(("q", f["q"]))
        if f["in"] == "text" and "in" not in drop:
            pairs.append(("in", "text"))
    for k in ("c", "k", "f", "tag"):
        if k not in drop:
            pairs += [(k, v) for v in f[k]]
    for k in ("s", "y0", "y1", "sort"):
        if f.get(k) and k not in drop and not (k == "sort" and f[k] == "title"):
            pairs.append((k, str(f[k])))
    return pairs


def _pager(token: str, f: dict, page: int, pages: int) -> str:
    if pages <= 1:
        return ""
    show = sorted({1, pages, *range(max(1, page - 2), min(pages, page + 2) + 1)})
    out, prev = [], 0
    for p in show:
        if p - prev > 1:
            out.append('<span class="gap">…</span>')
        out.append(f'<span class="cur" aria-current="page">{p}</span>' if p == page
                   else f'<a href="{_h(_url(token, f, page=p))}">{p}</a>')
        prev = p
    prev_a = f'<a href="{_h(_url(token, f, page=page - 1))}" rel="prev">← Previous</a>' if page > 1 else ""
    next_a = f'<a href="{_h(_url(token, f, page=page + 1))}" rel="next">Next →</a>' if page < pages else ""
    return f'<nav class="pager" aria-label="Pages">{prev_a}{"".join(out)}{next_a}</nav>'


PAGE = asset("library.html")
