"""Timelines for people, organisations and programmes: who was where and when, from the graph's dated links.

For one entity, every link it has becomes a fact on a timeline when a date can be found for it, and each fact says
where its date came from:

  explicit   the relation's own date_from/date_to (high confidence)
  case       the case it is linked to (an event entity), dated by a year in the case's name or the dates on the case's
             own links (medium)
  quote      a single year written in the quote behind the link (medium-low)
  source     the date of the document the link was read in: publication year, or for official records the record's
             own date (low; it dates the source, not the act)

Facts fall into roles (works_for, member_of, leads, affiliated_with, founded: spans when the relation gives one),
cases (investigated, witnessed, participated_in, testified_to, reported an event), publications (authored,
published), statements (supports, contradicts, claimed, accused, reported a claim) and places (located_in).

Warnings point at impossible or implausible timelines, the usual sign of a bad merge: acts dated after the person's
death or before their birth (when the graph knows those), and a person whose firmly dated acts span far more than a
working life. Nothing is stored; results are cached for a few minutes.
"""
from __future__ import annotations

import collections
import re
import time
from typing import Any

ROLE = {"works_for", "member_of", "leads", "affiliated_with", "founded"}
CASE = {"investigated", "witnessed", "participated_in", "testified_to"}
PUBLICATION = {"authored", "published"}
STATEMENT = {"supports", "contradicts", "claimed", "accused", "supported"}
PLACE = {"located_in"}
REPORTED = {"reported", "reports"}           # a case when the other side is an event, a statement when a claim
CATEGORIES = ("role", "case", "publication", "statement", "place")
CONFIDENCE = {"explicit": "high", "case": "medium", "quote": "medium-low", "source": "low"}
WORKING_LIFE = 80                           # years; a person's firmly dated acts spanning more than this is flagged
                                            # (a child witness interviewed seventy years later is real enough)
ERA_GAP = 40                                # years outside the bulk of an entity's dated acts that count as out of era
# acts that need the entity there at the time (researching an old case doesn't: "investigated" is left out)
PRESENCE = ROLE | PLACE | {"witnessed", "participated_in", "testified_to"}
_YEAR = re.compile(r"\b(1[5-9]\d\d|20[0-3]\d)\b")
_cache: dict[tuple, tuple[float, dict]] = {}
TTL = 300


def _year(s: Any) -> int | None:
    m = _YEAR.search(str(s or ""))
    return int(m.group(1)) if m else None


def category(rel: str, other_type: str | None) -> str | None:
    if rel in ROLE:
        return "role"
    if rel in CASE:
        return "case"
    if rel in PUBLICATION:
        return "publication"
    if rel in STATEMENT:
        return "statement"
    if rel in PLACE:
        return "place"
    if rel in REPORTED:
        return "case" if other_type == "event" else "statement"
    return None


def life_dates(e: dict) -> tuple[int | None, int | None]:
    """Birth and death years when the graph knows them: Wikidata attrs (born/died), or a description such as
    '(1910–1986)', 'born 1910', 'died in 1986'."""
    attrs = e.get("attrs") or {}
    born, died = _year(attrs.get("born")), _year(attrs.get("died"))
    text = " ".join([e.get("description") or ""])
    if born is None or died is None:
        m = re.search(r"\((?:b\.\s*)?(1[5-9]\d\d|20[0-2]\d)\s*[–-]\s*(1[5-9]\d\d|20[0-2]\d)\)", text)
        if m:
            born, died = born or int(m.group(1)), died or int(m.group(2))
    if born is None and (m := re.search(r"\bborn\b[^.;]{0,40}?\b(1[5-9]\d\d|20[0-2]\d)\b", text, re.I)):
        born = int(m.group(1))
    if died is None and (m := re.search(r"\bdied\b[^.;]{0,40}?\b(1[5-9]\d\d|20[0-2]\d)\b", text, re.I)):
        died = int(m.group(1))
    return born, died


FACTS_SQL = """
SELECT r.id, r.rel, r.src_id, r.dst_id, r.date_from, r.date_to,
       o.id AS other_id, o.name AS other, o.type AS other_type,
       v.quote, v.document_id, v.page_idx, d.title AS doc_title, d.published, c.kind AS coll_kind, p.label AS page_label
FROM relations r
JOIN entities o ON o.id = CASE WHEN r.src_id = $1 THEN r.dst_id ELSE r.src_id END
LEFT JOIN LATERAL (SELECT quote, document_id, page_idx FROM evidence WHERE relation_id = r.id
                   ORDER BY length(quote) DESC LIMIT 1) v ON true
LEFT JOIN documents d ON d.id = v.document_id
LEFT JOIN collections c ON c.id = d.collection_id
LEFT JOIN doc_pages p ON p.document_id = v.document_id AND p.idx = v.page_idx
WHERE (r.src_id = $1 OR r.dst_id = $1) AND r.src_id <> r.dst_id AND r.rel = ANY($2::text[])
"""

CASE_DATES_SQL = """
SELECT e.id, e.name, e.aliases, e.attrs->>'date' AS attr_date,
       (SELECT array_agg(coalesce(r.date_from, r.date_to)) FROM relations r
        WHERE (r.src_id = e.id OR r.dst_id = e.id) AND coalesce(r.date_from, r.date_to) IS NOT NULL) AS dates
FROM entities e WHERE e.id = ANY($1::int[])
"""


def _case_year(row) -> int | None:
    """A case's year: from its own date attribute, a year in its name or aliases, else the commonest year on its
    dated links (only when that year is clearly the commonest)."""
    if (y := _year(row["attr_date"])):
        return y
    for n in [row["name"], *(row["aliases"] or [])]:
        if (y := _year(n)):
            return y
    ys = [y for y in map(_year, row["dates"] or []) if y]
    if ys:
        (top, n), *rest = collections.Counter(ys).most_common(2) + [(None, 0)]
        if n >= 2 and n > rest[0][1]:
            return top
        if len(ys) == 1:
            return ys[0]
    return None


def _quote_year(quote: str | None, ceiling: int | None) -> int | None:
    """A single distinct year written in the quote (and not after the source's own date)."""
    ys = {int(y) for y in _YEAR.findall(quote or "")}
    if ceiling:
        ys = {y for y in ys if y <= ceiling}
    return ys.pop() if len(ys) == 1 else None


async def resolve(repo, ref: Any):
    from .graph import GraphStore
    g = GraphStore(repo.db)
    e = await g.resolve(ref)
    if e is None and isinstance(ref, str):
        async with repo.db.acquire() as c:
            row = await c.fetchrow(
                "SELECT e.id FROM entities e WHERE e.name ILIKE '%' || $1 || '%' AND e.type IN "
                "('person','org','program') ORDER BY (SELECT count(*) FROM relations r WHERE r.src_id=e.id "
                "OR r.dst_id=e.id) DESC LIMIT 1", ref.strip())
        e = await g.get(row["id"]) if row else None
    if e is None:
        raise ValueError(f"no entity matches {ref!r}")
    return e


async def timeline(repo, ref: Any, categories: tuple[str, ...] = CATEGORIES) -> dict:
    """The timeline of one entity: dated facts (oldest first), facts no date could be found for (counted), and
    warnings."""
    from .claims import record_years
    e = await resolve(repo, ref)
    key = (getattr(repo.db, "dsn", None), e.id, categories)
    hit = _cache.get(key)
    if hit and time.monotonic() - hit[0] < TTL:
        return hit[1]
    rels = sorted({r for r in ROLE | CASE | PUBLICATION | STATEMENT | PLACE | REPORTED})
    async with repo.db.acquire() as c:
        rows = [dict(r) for r in await c.fetch(FACTS_SQL, e.id, rels)]
        cases = [r["other_id"] for r in rows if r["other_type"] == "event"]
        case_year = {r["id"]: _case_year(r) for r in await c.fetch(CASE_DATES_SQL, cases)} if cases else {}
        docs = list({r["document_id"] for r in rows if r["document_id"] is not None})
        rec_year = await record_years(c, docs) if docs else {}
    facts, undated = [], collections.Counter()
    for r in rows:
        cat = category(r["rel"], r["other_type"])
        if cat is None or cat not in categories:
            continue
        doc_year = rec_year.get(r["document_id"]) or _year(r["published"])
        start = end = None
        if (y := _year(r["date_from"])) or _year(r["date_to"]):
            start, end, basis = y or _year(r["date_to"]), _year(r["date_to"]) or y, "explicit"
        elif cat == "case" and case_year.get(r["other_id"]):
            start = end = case_year[r["other_id"]]
            basis = "case"
        elif (y := _quote_year(r["quote"], doc_year)):
            start = end = y
            basis = "quote"
        elif doc_year:
            start = end = doc_year
            basis = "source"
        else:
            undated[cat] += 1
            continue
        outgoing = r["src_id"] == e.id
        facts.append({
            "category": cat, "rel": r["rel"], "start": min(start, end), "end": max(start, end),
            "date_from": r["date_from"], "date_to": r["date_to"], "basis": basis, "confidence": CONFIDENCE[basis],
            "text": (f"{e.name} {r['rel']} {r['other']}" if outgoing else f"{r['other']} {r['rel']} {e.name}"),
            "other_id": r["other_id"], "other": r["other"], "other_type": r["other_type"], "relation_id": r["id"],
            "quote": " ".join((r["quote"] or "").split())[:400], "document_id": r["document_id"],
            "page_idx": r["page_idx"], "page_label": r["page_label"], "doc_title": r["doc_title"],
            "source_year": doc_year})
    facts.sort(key=lambda f: (f["start"], f["end"], CATEGORIES.index(f["category"]), f["text"]))
    edict = {"id": e.id, "name": e.name, "type": e.type, "aliases": e.aliases, "description": e.description,
             "attrs": e.attrs}
    out = {"entity": edict, "facts": facts, "undated": dict(undated), "warnings": warnings(edict, facts),
           "counts": dict(collections.Counter(f["basis"] for f in facts)),
           "by_category": dict(collections.Counter(f["category"] for f in facts))}
    odd = {id(f) for w in out["warnings"] if w["kind"] == "out of era" for f in w["facts"]}
    out["active"] = active_range([f for f in facts if id(f) not in odd])   # flagged links don't stretch the range
    _cache[key] = (time.monotonic(), out)
    return out


def _presence(facts: list[dict]) -> list[dict]:
    return [f for f in facts if f["rel"] in PRESENCE and f["basis"] in ("explicit", "case")]


def _quantile(ys: list[int], q: float) -> int:
    ys = sorted(ys)
    return ys[min(len(ys) - 1, max(0, int(round(q * (len(ys) - 1)))))]


def active_range(facts: list[dict]) -> list[int] | None:
    """Years the entity was active: the middle 90% of its firmly dated presence acts (roles, places, cases it was at),
    else of all its firmly dated facts, else of everything."""
    for pool in (_presence(facts), [f for f in facts if f["basis"] in ("explicit", "case")], facts):
        if pool:
            ys = [y for f in pool for y in (f["start"], f["end"])]
            return [_quantile(ys, .05), _quantile(ys, .95)] if len(pool) >= 5 else [min(ys), max(ys)]
    return None


def warnings(e: dict, facts: list[dict]) -> list[dict]:
    """Impossible or implausible dates: acts before birth or after death, and a working life far too long for one
    person. Publications and statements dated by their source are left out of the death check (books are
    reprinted, statements quoted later)."""
    out: list[dict] = []
    born, died = life_dates(e)
    acts = _presence(facts)
    if born:
        early = [f for f in facts if f["basis"] in ("explicit", "case", "quote") and f["end"] < born]
        if early:
            out.append({"kind": "before birth", "detail": f"{len(early)} fact(s) dated before {born}, the year of "
                        f"birth the graph has", "facts": early[:8]})
    if died:
        late = [f for f in acts if f["start"] > died + 1]
        if late:
            out.append({"kind": "after death", "detail": f"{len(late)} act(s) dated after {died}, the year of "
                        f"death the graph has", "facts": late[:8]})
    # acts far outside the bulk of the others: links that belong elsewhere? (people and programmes only: an
    # organisation such as the Air Force legitimately spans eras)
    if e.get("type") in ("person", "program") and len(acts) >= 5:
        ys = [y for f in acts for y in (f["start"], f["end"])]
        lo, hi = _quantile(ys, .1), _quantile(ys, .9)
        odd = [f for f in acts if f["end"] < lo - ERA_GAP or f["start"] > hi + ERA_GAP]
        if odd:
            out.append({"kind": "out of era",
                        "detail": f"{len(odd)} act(s) dated more than {ERA_GAP} years outside the bulk of this "
                                  f"entity's dated acts ({lo}–{hi}): links that may belong to someone or something else",
                        "facts": odd})
    if e.get("type") == "person" and len(acts) >= 4:
        ys = sorted(y for f in acts for y in (f["start"], f["end"]))
        lo, hi = ys[len(ys) // 20], ys[-1 - len(ys) // 20]          # trim the outer 5% on each side
        if hi - lo > WORKING_LIFE:
            out.append({"kind": "implausible span",
                        "detail": f"firmly dated acts run from {lo} to {hi} ({hi - lo} years): more than one "
                                  f"person may have been merged here",
                        "facts": [f for f in acts if f["start"] <= lo][:4] + [f for f in acts if f["end"] >= hi][:4]})
    return out


async def compare(repo, refs: list[Any]) -> list[dict]:
    """Timelines of several entities, for one shared time axis."""
    return [await timeline(repo, r) for r in refs]


def describe(t: dict, limit: int = 40) -> str:
    e = t["entity"]
    lines = [f"{e['name']} [{e['type']}] (entity {e['id']}): {len(t['facts'])} dated fact(s)"
             + (f", active {t['active'][0]}–{t['active'][1]}" if t.get("active") else "")
             + (f"; {sum(t['undated'].values())} link(s) with no date found" if t["undated"] else "")]
    if t["counts"]:
        lines.append("dates from: " + ", ".join(f"{k} {v}" for k, v in sorted(t["counts"].items(),
                                                                         key=lambda kv: list(CONFIDENCE).index(kv[0]))))
    for w in t["warnings"]:
        lines.append(f"WARNING {w['kind']}: {w['detail']}")
        for f in w["facts"][:4]:
            lines.append(f"    {f['start']}  {f['text']}")
    facts = t["facts"]
    if len(facts) > limit:
        firm = [f for f in facts if f["basis"] in ("explicit", "case")]
        facts = (firm if len(firm) >= limit // 2 else facts)[:limit]
        lines.append(f"(first {len(facts)} shown{', firmly dated only' if facts and all(f['basis'] in ('explicit', 'case') for f in facts) else ''})")
    for f in facts:
        when = f"{f['start']}" + (f"–{f['end']}" if f["end"] != f["start"] else "")
        src = f" — {f['doc_title'][:50]}, p.{f['page_label'] or f['page_idx']}" if f.get("doc_title") else ""
        lines.append(f"{when:>9}  [{f['category']}, {f['basis']}] {f['text'][:110]}{src}")
    return "\n".join(lines)


# ------------------------------------------------------------------ agent tool
from .tools import ToolContext, ToolError, tool  # noqa: E402


@tool("entity_timeline", "The timeline of a person, organisation or programme: roles held, cases investigated or "
      "witnessed, publications and statements, each with its date, where the date came from (the link's own date, "
      "the case's date, a year in the quote, or only the source's date) and the source page. Warns about impossible "
      "timelines (acts after death, before birth, or spanning more than a working life), which usually mean a bad "
      "merge. Give an entity id or name; add others in 'with' to compare on one time axis.",
      {"entity": {"type": "string", "description": "Entity id or name"},
       "with": {"type": "string", "description": "Optional: other entities to compare, comma-separated"},
       "limit": {"type": "integer", "description": "How many facts to list per entity (default 40)"}},
      required=["entity"], summary_keys=("entity",))
async def entity_timeline(ctx: ToolContext, entity: str, limit: int = 40, **kw) -> str:
    refs = [entity] + [x.strip() for x in str(kw.get("with") or "").split(",") if x.strip()]
    try:
        ts = await compare(ctx.repo, refs)
    except ValueError as exc:
        raise ToolError(str(exc))
    lim = max(5, min(int(limit or 40), 200))
    return "\n\n".join(describe(t, lim) for t in ts)
