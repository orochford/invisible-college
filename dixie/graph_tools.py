"""Agent tools for the research graph: build it, query it, extract it from sources, enrich it."""
from __future__ import annotations

import json
import re

from .graph import ENTITY_TYPES, SUGGESTED_RELATIONS, GraphStore, format_entity_card, is_junk
from .tools import TAGS_PARAM, ToolContext, ToolError, locate_quote, tool, truncate  # noqa: F401

TYPE_PARAM = {"type": "string", "enum": list(ENTITY_TYPES)}
REF_PARAM = {"type": "string", "description": "Entity name, alias or id"}


def _g(ctx: ToolContext) -> GraphStore:
    return GraphStore(ctx.repo.db)


async def _entity(ctx: ToolContext, ref: str, type: str | None = None):
    e = await _g(ctx).resolve(ref, type)
    if not e:
        raise ToolError(f"no entity '{ref}'; add it with graph_add or search with graph_search")
    return e


async def _locate(ctx: ToolContext, document_id: int | None, quote: str | None, page: int | None):
    """Find the page a quote is on; returns (page_idx, exact_quote)."""
    if not document_id:
        return None, quote or ""
    pages = await ctx.repo.get_pages(document_id)
    if not pages:
        raise ToolError(f"no document {document_id}")
    if quote:
        loc = locate_quote(pages, quote, page - 1 if page else None)
        if loc:
            idx, s, e = loc
            return idx, pages[idx][2][s:e]
    return (page - 1 if page else None), quote or ""


@tool("graph_add", "Add an entity to the research graph (or update it: new aliases are merged, an empty "
      "description is filled). Types: " + ", ".join(ENTITY_TYPES) + ".",
      {"name": {"type": "string"}, "type": TYPE_PARAM, "aliases": TAGS_PARAM, "description": {"type": "string"},
       "document_id": {"type": "integer", "description": "Source the entity was read in"},
       "quote": {"type": "string", "description": "Where it appears, verbatim"}},
      ["name", "type"], summary_keys=("name", "type"))
async def graph_add(ctx: ToolContext, name: str, type: str, aliases: list[str] | None = None, description: str = "",
                    document_id: int | None = None, quote: str | None = None) -> str:
    e, created = await _g(ctx).upsert(name, type, aliases, description, ctx.agent.name)
    if document_id:
        page_idx, exact = await _locate(ctx, document_id, quote, None)
        await _g(ctx).add_evidence(entity_id=e.id, document_id=document_id, page_idx=page_idx, quote=exact,
                                   created_by=ctx.agent.name)
    return f"{'added' if created else 'updated'} entity {e.id}: {e.label}" + (f" aka {', '.join(e.aliases)}" if e.aliases else "")


@tool("graph_link", "Link two entities with a typed, directed relation, e.g. Grusch —testified_to→ House Oversight "
      "Committee. Missing entities are created with the given types. Give document_id and a verbatim quote so the "
      "link is traceable. Suggested relations: " + ", ".join(SUGGESTED_RELATIONS) + ".",
      {"src": REF_PARAM, "rel": {"type": "string"}, "dst": REF_PARAM, "src_type": TYPE_PARAM, "dst_type": TYPE_PARAM,
       "note": {"type": "string"}, "confidence": {"type": "number", "minimum": 0, "maximum": 1},
       "date_from": {"type": "string", "description": "YYYY, YYYY-MM or YYYY-MM-DD"}, "date_to": {"type": "string"},
       "document_id": {"type": "integer"}, "page": {"type": "integer", "description": "1-based page hint"},
       "quote": {"type": "string"}},
      ["src", "rel", "dst"], summary_keys=("src", "rel", "dst"))
async def graph_link(ctx: ToolContext, src: str, rel: str, dst: str, src_type: str | None = None,
                     dst_type: str | None = None, note: str = "", confidence: float | None = None,
                     date_from: str | None = None, date_to: str | None = None, document_id: int | None = None,
                     page: int | None = None, quote: str | None = None) -> str:
    g = _g(ctx)
    rel = rel.strip().lower().replace(" ", "_").replace("-", "_")
    a = await g.resolve(src, src_type) or (await g.upsert(src, src_type or "concept", created_by=ctx.agent.name))[0]
    b = await g.resolve(dst, dst_type) or (await g.upsert(dst, dst_type or "concept", created_by=ctx.agent.name))[0]
    try:
        rid, created = await g.link(a.id, rel, b.id, note=note, confidence=confidence, date_from=date_from,
                                    date_to=date_to, created_by=ctx.agent.name)
    except ValueError as exc:
        raise ToolError(str(exc))
    src_note = ""
    if document_id or quote:
        page_idx, exact = await _locate(ctx, document_id, quote, page)
        await g.add_evidence(relation_id=rid, document_id=document_id, page_idx=page_idx, quote=exact,
                             created_by=ctx.agent.name)
        src_note = f" with evidence from doc {document_id}" if document_id else " with a quote"
    return f"{'linked' if created else 'updated'} rel {rid}: {a.name} —{rel}→ {b.name}{src_note}"


@tool("graph_entity", "Show an entity: type, aliases, description, every link grouped by relation, and the sources "
      "it was read in.", {"entity": REF_PARAM}, ["entity"])
async def graph_entity(ctx: ToolContext, entity: str) -> str:
    e = await _entity(ctx, entity)
    g = _g(ctx)
    return truncate(format_entity_card(e, await g.edges(e.id), await g.evidence_around(e.id)))


@tool("graph_search", "Find entities by name, alias or description, optionally of one type. Empty query lists the "
      "most connected entities.", {"query": {"type": "string"}, "type": TYPE_PARAM,
                                   "limit": {"type": "integer", "description": "Default 30"}},
      summary_keys=("query", "type"))
async def graph_search(ctx: ToolContext, query: str = "", type: str | None = None, limit: int = 30) -> str:
    rows = await _g(ctx).search(query, type, min(max(limit, 1), 200))
    if not rows:
        return "No entities match."
    return "\n".join(f"{e.id}: {e.label} · {e.degree} links · {e.sources} sources" +
                     (f" · aka {', '.join(e.aliases[:3])}" if e.aliases else "") +
                     (f" · {e.description[:80]}" if e.description else "") for e in rows)


@tool("graph_neighbors", "The neighbourhood of an entity: everything within 1 or 2 hops and how each is connected.",
      {"entity": REF_PARAM, "depth": {"type": "integer", "minimum": 1, "maximum": 3}}, ["entity"],
      summary_keys=("entity", "depth"))
async def graph_neighbors(ctx: ToolContext, entity: str, depth: int = 1) -> str:
    e = await _entity(ctx, entity)
    g = _g(ctx)
    hood = await g.neighbors(e.id, min(max(depth, 1), 3))
    lines = [f"{e.label}: {len(hood) - 1} entities within {depth} hop(s)"]
    for nid, (hops, edge) in sorted(hood.items(), key=lambda kv: (kv[1][0], kv[0])):
        if edge is None:
            continue
        parent = edge.src_id if edge.direction == "out" else edge.dst_id   # the node this one was reached from
        via = await g.get(parent) if hops > 1 else None
        arrow = f"—{edge.rel}→" if edge.direction == "out" else f"←{edge.rel}—"
        lines.append(f"  [{hops}] {arrow} {edge.other_name} ({edge.other_type}, entity {edge.other_id})"
                     + (f" via {via.name}" if via and hops > 1 else ""))
    return truncate("\n".join(lines))


@tool("graph_path", "Shortest chain of links connecting two entities, if any (undirected, up to 6 hops).",
      {"a": REF_PARAM, "b": REF_PARAM}, ["a", "b"], summary_keys=("a", "b"))
async def graph_path(ctx: ToolContext, a: str, b: str) -> str:
    ea, eb = await _entity(ctx, a), await _entity(ctx, b)
    path = await _g(ctx).path(ea.id, eb.id, 6)
    if path is None:
        return f"No path between {ea.name} and {eb.name} within 6 hops."
    if not path:
        return "Same entity."
    g = _g(ctx)
    steps = []
    for edge in path:
        s, d = await g.get(edge.src_id), await g.get(edge.dst_id)
        steps.append(f"{s.name} —{edge.rel}→ {d.name} (rel {edge.id})")
    return f"{len(path)} hop(s):\n" + "\n".join(steps)


@tool("graph_timeline", "Dated links and events in order, for one entity or the whole graph.",
      {"entity": REF_PARAM}, summary_keys=("entity",))
async def graph_timeline(ctx: ToolContext, entity: str | None = None) -> str:
    e = await _entity(ctx, entity) if entity else None
    rows = await _g(ctx).timeline(e.id if e else None)
    if not rows:
        return "No dated links. Add date_from/date_to with graph_link."
    return "\n".join(f"{r['date']}{'–' + r['date_to'] if r.get('date_to') else ''}  {r['src']} {r['rel']} {r['dst']}"
                     + (f"  ({r['note'][:80]})" if r.get("note") else "") for r in rows)


@tool("graph_crossref", "Every page in the library that mentions an entity (by name or alias), most mentions "
      "first, with context. Use it to cross-reference a person or claim across sources.",
      {"entity": REF_PARAM, "record": {"type": "boolean", "description": "Also store each mention as evidence"}},
      ["entity"], summary_keys=("entity",))
async def graph_crossref(ctx: ToolContext, entity: str, record: bool = False) -> str:
    e = await _entity(ctx, entity)
    hits = await _g(ctx).mentions(e)
    if not hits:
        return f"No page in the library mentions {e.name}" + (f" or {', '.join(e.aliases)}" if e.aliases else "") + "."
    if record:
        for h in hits:
            await _g(ctx).add_evidence(entity_id=e.id, document_id=h["document_id"], page_idx=h["idx"],
                                       quote="", created_by=ctx.agent.name)
    lines = [f"{e.name}: mentioned on {len(hits)} page(s) in {len({h['document_id'] for h in hits})} document(s)"]
    for h in hits:
        where = f"p. {h['label']}" if h["label"].isdigit() else h["label"]
        ctxt = " ".join((h["context"] or "").split())
        lines.append(f"- doc {h['document_id']} {h['title']}, {where} ({h['hits']}×): …{ctxt[:240]}…")
    return truncate("\n".join(lines))


@tool("graph_merge", "Merge a duplicate entity into another: links and evidence move over, its names become "
      "aliases, the duplicate is deleted.", {"keep": REF_PARAM, "merge": REF_PARAM}, ["keep", "merge"],
      approval=True, summary_keys=("keep", "merge"))
async def graph_merge(ctx: ToolContext, keep: str, merge: str) -> str:
    a, b = await _entity(ctx, keep), await _entity(ctx, merge)
    try:
        e = await _g(ctx).merge(a.id, b.id)
    except ValueError as exc:
        raise ToolError(str(exc))
    return f"merged {b.label} into {e.label}; aliases now {', '.join(e.aliases)}"


@tool("graph_delete", "Delete an entity and its links.", {"entity": REF_PARAM}, ["entity"], approval=True)
async def graph_delete(ctx: ToolContext, entity: str) -> str:
    e = await _entity(ctx, entity)
    await _g(ctx).delete(e.id)
    return f"deleted {e.label}"


@tool("graph_unlink", "Delete one relation by its id (shown as 'rel N' in graph_entity).",
      {"relation_id": {"type": "integer"}}, ["relation_id"], approval=True)
async def graph_unlink(ctx: ToolContext, relation_id: int) -> str:
    if not await _g(ctx).unlink(relation_id):
        raise ToolError(f"no relation {relation_id}")
    return f"deleted rel {relation_id}"


# ── extraction ────────────────────────────────────────────────────────────────

EXTRACT_PROMPT = """Extract a knowledge graph from the text below, for a research project.

Return ONLY one JSON object:
{{"entities": [{{"name": "...", "type": "<one of {types}>", "aliases": ["..."], "description": "one short line"}}],
  "relations": [{{"src": "<entity name>", "rel": "<relation>", "dst": "<entity name>",
                 "date_from": "YYYY[-MM[-DD]] or null", "date_to": "... or null",
                 "quote": "<the exact words from the text that state this relation>"}}]}}

Rules:
- Only what the text states. No outside knowledge, no guesses.
- Use full names ("David Fravor", not "Fravor"); put short forms in aliases.
- Prefer these relations: {rels}. Use snake_case.
- Every relation needs a quote copied exactly from the text.
- Claims or allegations can be entities of type "claim" (name = a short statement).

TEXT:
{text}"""


def _json_object(text: str) -> dict:
    text = re.sub(r"^<think>[\s\S]*?</think>\s*", "", (text or "").strip(), flags=re.I)
    text = re.sub(r"^```(?:json)?|```$", "", text.strip(), flags=re.M).strip()
    m = re.search(r"\{[\s\S]*\}", text)
    if not m:
        raise ValueError("no JSON object in the model's reply")
    return json.loads(m.group(0))


@tool("graph_extract", "Extract entities and relations from a document into the graph with a cheap model, each "
      "relation backed by a verbatim quote that is located in the source. scope 'marks' reads only the "
      "highlights and notes (curated, cheap); 'pages' reads page text.",
      {"document_id": {"type": "integer"}, "scope": {"type": "string", "enum": ["marks", "pages"]},
       "start": {"type": "integer", "description": "First page for scope 'pages' (1-based, default 1)"},
       "count": {"type": "integer", "description": "Pages to read for scope 'pages' (default 5)"},
       "model": {"type": "string", "description": "Alias or model, default 'small'"}},
      ["document_id"], summary_keys=("document_id", "scope", "start", "count"))
async def graph_extract(ctx: ToolContext, document_id: int, scope: str = "marks", start: int = 1, count: int = 5,
                        model: str = "small") -> str:
    from . import llm

    pages = await ctx.repo.get_pages(document_id)
    if not pages:
        raise ToolError(f"no document {document_id}")
    found = await ctx.repo.get_document(document_id)
    title = found[0].title if found else f"doc {document_id}"
    units: list[tuple[int, str]] = []   # (page_idx, text)
    if scope == "marks":
        marks = await ctx.repo.list_annotations(document_id)
        if not marks:
            raise ToolError("this document has no highlights or notes; use scope 'pages'")
        by_page: dict[int, list[str]] = {}
        for a in marks:
            by_page.setdefault(a.page_idx, []).append(a.quote + (f"  [note: {a.note}]" if a.note else ""))
        units = [(p, "\n".join(q)) for p, q in sorted(by_page.items())]
    else:
        sel = pages[max(start, 1) - 1:max(start, 1) - 1 + max(1, min(count, 30))]
        for idx, _, text in sel:
            for i in range(0, len(text), 6000):
                units.append((idx, text[i:i + 6000]))
    try:
        ref = await llm.resolve(ctx.repo, model)
    except llm.ModelUnavailable as exc:
        raise ToolError(str(exc))
    g = _g(ctx)
    n_ent = n_rel = n_ev = 0
    created_names: list[str] = []
    errors: list[str] = []
    for page_idx, text in units:
        prompt = EXTRACT_PROMPT.format(types=", ".join(ENTITY_TYPES), rels=", ".join(SUGGESTED_RELATIONS),
                                       text=f"(from \"{title}\")\n{text}")
        try:
            # Rate limits, gateway errors and timeouts are retried with backoff (20 s, 40 s, 80 s, 160 s), so a
            # provider's bad minutes don't empty a whole run.
            raw = await llm._retry(lambda: llm.complete(ref, [{"role": "user", "content": prompt}], temperature=0.1,
                                                        max_tokens=4000,
                                                        usage_meta=("graph_extract", ctx.agent.name, ctx.task_id)),
                                   attempts=5, base=20.0)
            data = _json_object(raw)
        except Exception as exc:  # one bad unit should not sink the whole extraction
            errors.append(f"page {page_idx + 1}: {type(exc).__name__}: {str(exc)[:80]}")
            continue
        ids: dict[str, int] = {}
        for ent in data.get("entities") or []:
            name = str(ent.get("name") or "").strip()
            if not name:
                continue
            etype = str(ent.get("type") or "concept").lower()
            etype = etype if etype in ENTITY_TYPES else "concept"
            if is_junk(name, etype):
                continue
            e, created = await g.upsert(name, etype, [str(a) for a in ent.get("aliases") or []],
                                        str(ent.get("description") or ""), ctx.agent.name)
            ids[name.lower()] = e.id
            for a in e.aliases:
                ids.setdefault(a.lower(), e.id)
            n_ent += created
            if created:
                created_names.append(e.name)
            await g.add_evidence(entity_id=e.id, document_id=document_id, page_idx=page_idx, created_by=ctx.agent.name)
        for r in data.get("relations") or []:
            s, d, rel = str(r.get("src") or ""), str(r.get("dst") or ""), str(r.get("rel") or "related_to")
            if not s or not d:
                continue
            if (s.lower() not in ids and is_junk(s)) or (d.lower() not in ids and is_junk(d)):
                continue
            sid = ids.get(s.lower()) or ((await g.resolve(s)) or (await g.upsert(s, "concept", created_by=ctx.agent.name))[0]).id
            did = ids.get(d.lower()) or ((await g.resolve(d)) or (await g.upsert(d, "concept", created_by=ctx.agent.name))[0]).id
            if sid == did:
                continue
            rid, created = await g.link(sid, rel, did, date_from=r.get("date_from") or None,
                                        date_to=r.get("date_to") or None, created_by=ctx.agent.name)
            n_rel += created
            quote = str(r.get("quote") or "")
            loc = locate_quote([pages[page_idx]], quote) if quote and page_idx < len(pages) else None
            exact = pages[page_idx][2][loc[1]:loc[2]] if loc else ""
            await g.add_evidence(relation_id=rid, document_id=document_id, page_idx=page_idx, quote=exact,
                                 created_by=ctx.agent.name)
            n_ev += 1 if exact else 0
    out = (f"Extracted from doc {document_id} ({scope}, {len(units)} unit(s)) with {ref.label}: "
           f"{n_ent} new entities, {n_rel} new relations, {n_ev} relations with a located quote.")
    if created_names:
        out += "\nNew: " + ", ".join(created_names[:40])
    if errors:
        out += "\nSkipped: " + "; ".join(errors)
    return out


# ── enrichment: Wikidata ──────────────────────────────────────────────────────

WIKIDATA_PROPS = {   # property -> (attr name, relation or None, target type)
    "P31": ("instance_of", None, None), "P569": ("born", None, None), "P570": ("died", None, None),
    "P571": ("founded", None, None), "P856": ("website", None, None), "P27": ("citizenship", "citizen_of", "place"),
    "P108": ("employer", "works_for", "org"), "P463": ("member_of", "member_of", "org"),
    "P102": ("party", "member_of", "org"), "P39": ("positions", "held_position", "concept"),
    "P17": ("country", "located_in", "place"), "P159": ("headquarters", "located_in", "place"),
    "P69": ("educated_at", "educated_at", "org"), "P241": ("military_branch", "member_of", "org"),
}
def wikimedia_headers() -> dict:
    """Wikimedia's API policy requires a User-Agent with contact details; it answers 403 otherwise."""
    import os

    contact = os.getenv("DIXIE_CONTACT", "").strip()
    if not contact:
        raise ToolError("Wikidata needs contact details in the User-Agent (Wikimedia API policy). "
                        "Set DIXIE_CONTACT=<your email or a URL> in .env and restart.")
    return {"User-Agent": f"DixieResearch/0.1 (personal research harness; {contact}) python-httpx"}


async def wikidata_lookup(name: str, qid: str | None = None) -> dict | None:
    import httpx

    async with httpx.AsyncClient(timeout=20, headers=wikimedia_headers()) as client:
        if not qid:
            r = await client.get("https://www.wikidata.org/w/api.php", params={
                "action": "wbsearchentities", "search": name, "language": "en", "limit": 5, "format": "json"})
            hits = r.json().get("search") or []
            if not hits:
                return None
            qid = hits[0]["id"]
        r = await client.get(f"https://www.wikidata.org/wiki/Special:EntityData/{qid}.json")
        if r.status_code != 200:
            return None
        ent = r.json()["entities"][qid]
        claims = ent.get("claims", {})
        values: dict[str, list] = {}
        item_ids: set[str] = set()
        for prop in WIKIDATA_PROPS:
            for c in claims.get(prop, [])[:6]:
                dv = (c.get("mainsnak") or {}).get("datavalue") or {}
                v = dv.get("value")
                if isinstance(v, dict) and "id" in v:
                    values.setdefault(prop, []).append(("item", v["id"]))
                    item_ids.add(v["id"])
                elif isinstance(v, dict) and "time" in v:
                    values.setdefault(prop, []).append(("time", v["time"].lstrip("+").split("T")[0].replace("-00", "")))
                elif isinstance(v, str):
                    values.setdefault(prop, []).append(("str", v))
        labels: dict[str, str] = {}
        ids = sorted(item_ids)
        for i in range(0, len(ids), 50):
            r = await client.get("https://www.wikidata.org/w/api.php", params={
                "action": "wbgetentities", "ids": "|".join(ids[i:i + 50]), "props": "labels", "languages": "en",
                "format": "json"})
            for k, v in (r.json().get("entities") or {}).items():
                labels[k] = ((v.get("labels") or {}).get("en") or {}).get("value", k)
    return {
        "qid": qid,
        "label": ((ent.get("labels") or {}).get("en") or {}).get("value"),
        "description": ((ent.get("descriptions") or {}).get("en") or {}).get("value", ""),
        "aliases": [a["value"] for a in (ent.get("aliases") or {}).get("en", [])][:10],
        "wikipedia": ((ent.get("sitelinks") or {}).get("enwiki") or {}).get("url")
        or (f"https://en.wikipedia.org/wiki/{ent['sitelinks']['enwiki']['title'].replace(' ', '_')}"
            if (ent.get("sitelinks") or {}).get("enwiki") else None),
        "values": {p: [(kind, labels.get(v, v) if kind == "item" else v) for kind, v in vs] for p, vs in values.items()},
    }


@tool("enrich_entity", "Enrich an entity from Wikidata: description, aliases, dates, website, Wikipedia link, and "
      "(with link=true) relations such as employer, membership, party, positions held, citizenship.",
      {"entity": REF_PARAM, "wikidata_id": {"type": "string", "description": "Q-id if the first search hit is wrong"},
       "link": {"type": "boolean", "description": "Add relations from Wikidata (default true)"}},
      ["entity"], summary_keys=("entity", "wikidata_id"))
async def enrich_entity(ctx: ToolContext, entity: str, wikidata_id: str | None = None, link: bool = True) -> str:
    e = await _entity(ctx, entity)
    data = await wikidata_lookup(e.name, wikidata_id or e.wikidata_id)
    if not data:
        return f"No Wikidata match for {e.name}."
    g = _g(ctx)
    attrs = {"wikipedia": data["wikipedia"]} if data["wikipedia"] else {}
    for prop, vals in data["values"].items():
        name, rel, _ = WIKIDATA_PROPS[prop]
        texts = [v for _, v in vals]
        attrs[name] = texts[0] if len(texts) == 1 and prop not in ("P31", "P39") else texts
    e = await g.update(e.id, description=e.description or data["description"], add_aliases=data["aliases"],
                       attrs=attrs, wikidata_id=data["qid"])
    added = []
    if link:
        url = f"https://www.wikidata.org/wiki/{data['qid']}"
        for prop, vals in data["values"].items():
            _, rel, ttype = WIKIDATA_PROPS[prop]
            if not rel:
                continue
            for kind, label in vals[:5]:
                if kind != "item":
                    continue
                target = await g.resolve(label, ttype) or (await g.upsert(label, ttype, created_by="wikidata"))[0]
                if target.id == e.id:
                    continue
                rid, created = await g.link(e.id, rel, target.id, created_by="wikidata")
                await g.add_evidence(relation_id=rid, url=url, quote=f"Wikidata {prop}", created_by="wikidata")
                if created:
                    added.append(f"{rel}→{label}")
    return (f"{e.label} ↔ Wikidata {data['qid']} ({data['label']}): {data['description']}"
            + (f"\nattrs: {', '.join(f'{k}={v}' for k, v in attrs.items() if k != 'wikipedia')[:400]}" if attrs else "")
            + (f"\nnew links: {', '.join(added)}" if added else ""))


@tool("graph_audit", "Find likely bad merges in the graph: people whose names clash (two surnames, or one surname "
      "with different first names), people carrying descriptions as aliases ('ten-year old boy'), and catch-all "
      "entities with a generic name ('the committee', 'Subject') holding several different proper names. Worst "
      "first. Fix one with graph_split.",
      {"limit": {"type": "integer", "description": "Default 20"},
       "type": {"type": "string", "description": "Only this entity type (person, org, program, …)"}},
      summary_keys=("type",))
async def graph_audit(ctx: ToolContext, limit: int = 20, type: str | None = None) -> str:
    from .graph_audit import audit
    found = await audit(ctx.repo.db, min(max(1, limit), 100), [type] if type else None)
    if not found:
        return "no suspect entities found"
    lines = []
    for f in found:
        lines.append(f"- entity {f['id']} '{f['name']}' ({f['type']}, {f['degree']} links, {f['sources']} sources, "
                     f"{f['n_aliases']} aliases)")
        lines += [f"    {p['kind']}: {p['detail']}" for p in f["problems"]]
    return truncate("\n".join(lines))


@tool("graph_split", "Undo a bad merge: move the given aliases out of an entity into an entity of their own (or into "
      "an existing entity with new_name). Links and evidence move with them when their quotes mention only the moved "
      "names; links with no quote naming either side stay and are reported.",
      {"entity_id": {"type": "integer"},
       "aliases": {"type": "array", "items": {"type": "string"}, "description": "Aliases to move, exactly as listed"},
       "new_name": {"type": "string", "description": "Name of the new entity (default: the longest moved alias)"},
       "new_type": {"type": "string", "description": "Type of the new entity (default: the same)"}},
      ["entity_id", "aliases"], approval=True, summary_keys=("entity_id", "new_name"))
async def graph_split(ctx: ToolContext, entity_id: int, aliases: list[str], new_name: str | None = None,
                      new_type: str | None = None) -> str:
    from .graph_audit import split_entity
    try:
        r = await split_entity(ctx.repo, entity_id, aliases, new_name, new_type)
    except ValueError as exc:
        raise ToolError(str(exc))
    return (f"split {len(r['aliases_moved'])} alias(es) from '{r['from']}' (entity {r['from_id']}) into "
            f"{'new ' if r['created'] else 'existing '}entity {r['to_id']} '{r['to']}': {r['relations_moved']} "
            f"link(s) and {r['evidence_moved']} evidence row(s) moved; {r['relations_kept']} link(s) stayed "
            "(their quotes don't name only the moved aliases)")
