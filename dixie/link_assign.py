"""Model-checked sorting of the links left on a catch-all entity.

After a bad merge is split (graph_audit.apply_plan), most of its links stay on the original entity because the
quote rarely names who it is about ("I noticed an object between sorties"). Here a model reads each link with
its page and the book's title and author, and says who the [X] side of the link really is: the entity itself,
one of the entities split off from it, another named person or thing, or "unclear".

plan_assign() only asks and writes a decisions file; apply_assign() moves the links the model was sure about and
that resolve to exactly one existing entity. Nothing new is created; unresolved names are listed for review.
"""
from __future__ import annotations

import asyncio
import json
import random
import re
from pathlib import Path

from .graph_audit import GENERIC_WORDS, _distinctive, _mentions, fold

PROMPT = """A knowledge-graph entity, "{name}" ({type}{desc}), was a bad merge: it absorbed links that belong to \
other people and things. For each numbered link below, decide who or what [X] really is: the subject that fills \
the [X] role in that link, judged from the quote and the page around it.

Possible answers for each link:
- 0 if [X] really is "{name}" itself;
- the number of a candidate below, if it is that one;
- "name: <proper name>" if [X] is a specific, named person or thing not in the list (give the fullest name the \
text supports; the "I" of a first-person passage is the book's author unless the page says otherwise);
- "unclear" if the text does not identify [X] (a description such as "the pilot" with no name is unclear).

Candidates:
{candidates}

Links:
{items}

Reply with JSON only, one entry per link number, "c" being your confidence (high or low):
{{"1": {{"x": 0, "c": "high"}}, "2": {{"x": 3, "c": "high"}}, "3": {{"x": "name: Jacques Vallée", "c": "low"}}, \
"4": {{"x": "unclear", "c": "high"}}}}"""

CONTEXT = 900      # characters of page text on each side of the quote


def _norm(s: str) -> str:
    return re.sub(r"\s+", " ", s or "").strip()


def page_window(text: str, quote: str, width: int = CONTEXT) -> str:
    """The page around the quote, the quote marked with >> <<. Falls back to the start of the page."""
    t, q = _norm(text), _norm(quote)
    i = t.find(q[:60]) if q else -1
    if i < 0 and q:
        i = t.lower().find(q[:40].lower())
    if i < 0:
        return t[:2 * width]
    end = i + len(q)
    return ("…" if i > width else "") + t[max(0, i - width):i] + ">>" + t[i:end] + "<<" + t[end:end + width // 2]


async def split_targets(repo, ws: Path, entity_id: int) -> list[dict]:
    """Entities split off from this one, from the fix-plan files that mention it."""
    names: dict[str, list[str]] = {}
    for f in sorted((ws / "graph").glob("fix-plan-*.json")):
        try:
            plans = json.loads(f.read_text())
        except (OSError, ValueError):
            continue
        for p in plans:
            if p.get("id") == entity_id:
                for g in p.get("groups") or []:
                    names.setdefault(g["name"], []).extend(g.get("aliases") or [])
    out, seen = [], set()
    async with repo.db.acquire() as c:
        for gname, aliases in names.items():
            tid = await c.fetchval(
                "SELECT id FROM entities WHERE id <> $1 AND (lower(name)=lower($2) OR lower($2) = ANY("
                "SELECT lower(a) FROM unnest(aliases) a)) ORDER BY (lower(name)=lower($2)) DESC, id LIMIT 1",
                entity_id, gname)
            if tid and tid not in seen:
                seen.add(tid)
                row = await c.fetchrow("SELECT id, name, type, aliases FROM entities WHERE id=$1", tid)
                out.append({"id": row["id"], "name": row["name"], "type": row["type"],
                            "names": [n for n in [row["name"], *row["aliases"], *aliases] if _distinctive(n)]})
    return out


async def load_items(repo, entity_id: int) -> list[dict]:
    """Every quoted link on the entity: relations it is part of, and quotes attached to it directly."""
    async with repo.db.acquire() as c:
        rels = await c.fetch(
            "SELECT r.id, r.src_id, r.dst_id, r.rel, s.name AS src, d.name AS dst, "
            "(array_agg(v.quote ORDER BY length(v.quote) DESC))[1:2] AS quotes, "
            "(array_agg(v.document_id ORDER BY length(v.quote) DESC))[1] AS doc, "
            "(array_agg(v.page_idx ORDER BY length(v.quote) DESC))[1] AS page "
            "FROM relations r JOIN entities s ON s.id=r.src_id JOIN entities d ON d.id=r.dst_id "
            "JOIN evidence v ON v.relation_id=r.id WHERE (r.src_id=$1 OR r.dst_id=$1) AND v.quote <> '' "
            "GROUP BY r.id, s.name, d.name ORDER BY r.id", entity_id)
        evs = await c.fetch("SELECT id, quote, document_id AS doc, page_idx AS page FROM evidence "
                            "WHERE entity_id=$1 AND quote <> '' ORDER BY id", entity_id)
    items = []
    for r in rels:
        if r["src_id"] == entity_id and r["dst_id"] == entity_id:
            continue
        link = (f"[X] {r['rel']} {r['dst']}" if r["src_id"] == entity_id else f"{r['src']} {r['rel']} [X]")
        items.append({"kind": "rel", "id": r["id"], "link": link, "quotes": [q for q in r["quotes"] if q],
                      "doc": r["doc"], "page": r["page"],
                      "other": r["dst_id"] if r["src_id"] == entity_id else r["src_id"]})
    for e in evs:
        items.append({"kind": "ev", "id": e["id"], "link": "[X] is mentioned", "quotes": [e["quote"]],
                      "doc": e["doc"], "page": e["page"], "other": None})
    return items


async def _contexts(repo, items: list[dict]) -> None:
    async with repo.db.acquire() as c:
        for it in items:
            if it.get("context") is not None:
                continue
            d = await c.fetchrow("SELECT title, author FROM documents WHERE id=$1", it["doc"]) if it["doc"] else None
            text = ""
            if it["doc"] is not None and it["page"] is not None:
                text = await c.fetchval("SELECT text FROM doc_pages WHERE document_id=$1 AND idx=$2",
                                        it["doc"], it["page"]) or ""
            it["book"] = (f'"{d["title"]}"' + (f' by {d["author"]}' if d and d["author"] else "")) if d else "?"
            it["context"] = page_window(text, it["quotes"][0]) if text else ""


def _item_block(n: int, it: dict) -> str:
    quotes = " / ".join(f'"{_norm(q)[:400]}"' for q in it["quotes"])
    ctx = f"\n   Page: {it['context']}" if it["context"] else ""
    return f"{n}. Source: {it['book']}\n   Link: {it['link']}\n   Quote: {quotes}{ctx}"


async def resolve_name(c, name: str, etype: str) -> int | None:
    """An existing entity with exactly this name or alias; prefers the same type, then the best connected.
    None when there is none or the name is ambiguous across several equally likely entities."""
    rows = await c.fetch(
        "SELECT e.id, e.type, (SELECT count(*) FROM relations r WHERE r.src_id=e.id OR r.dst_id=e.id) AS n "
        "FROM entities e WHERE lower(e.name)=lower($1) OR lower($1) = ANY(SELECT lower(a) FROM unnest(e.aliases) a)",
        name)
    if not rows:
        return None
    same = [r for r in rows if r["type"] == etype] or rows
    same.sort(key=lambda r: -r["n"])
    if len(same) > 1 and same[1]["n"] >= same[0]["n"] * 0.5:
        return None
    return same[0]["id"]


CITED_SQL = """
SELECT e.id, e.name, e.type, count(*) AS n FROM evidence v LEFT JOIN relations r ON r.id=v.relation_id
CROSS JOIN LATERAL unnest(CASE WHEN v.entity_id IS NOT NULL THEN ARRAY[v.entity_id] ELSE ARRAY[r.src_id, r.dst_id] END)
  AS x(eid)
JOIN entities e ON e.id=x.eid
WHERE (v.document_id, v.page_idx) IN (SELECT * FROM unnest($1::int[], $2::int[])) AND e.type=$3 AND e.id <> ALL($4::int[])
GROUP BY e.id, e.name, e.type ORDER BY n DESC LIMIT 60"""


async def page_cited(repo, items: list[dict], etype: str, exclude: list[int], limit: int = 25) -> list[dict]:
    """Entities of this type that the items' own pages cite (specific names only), most cited first."""
    pairs = {(it["doc"], it["page"]) for it in items if it.get("doc") is not None and it.get("page") is not None}
    if not pairs:
        return []
    docs, pages = zip(*pairs)
    async with repo.db.acquire() as c:
        rows = await c.fetch(CITED_SQL, list(docs), list(pages), etype, exclude)
    return [{"id": r["id"], "name": r["name"], "type": r["type"], "names": [r["name"]]}
            for r in rows if _distinctive(r["name"])][:limit]


async def plan_assign(repo, ws: Path, entity_id: int, model: str = "small", sample: int | None = None,
                      batch: int = 8, concurrency: int = 4, seed: int = 7, progress=None,
                      page_candidates: bool = False, exclude: list[int] | None = None) -> dict:
    """Ask the model about the entity's links (all, or a random sample). Returns the decisions; changes nothing."""
    from . import llm
    from .graph_tools import _json_object
    async with repo.db.acquire() as c:
        e = await c.fetchrow("SELECT id, name, type, description FROM entities WHERE id=$1", entity_id)
    if e is None:
        raise ValueError(f"no entity {entity_id}")
    targets = await split_targets(repo, ws, entity_id)
    items = await load_items(repo, entity_id)
    total = len(items)
    if sample and sample < total:
        items = random.Random(seed).sample(items, sample)
    await _contexts(repo, items)
    ref = await llm.resolve(repo, model)
    desc = f"; described as: {_norm(e['description'])[:200]}" if e["description"] else ""
    sem = asyncio.Semaphore(concurrency)
    done = 0

    async def one(chunk: list[dict]) -> None:
        nonlocal done
        # only offer the split-off entities whose names occur near these quotes, so the list stays short
        hay = " ".join(it["context"] + " " + " ".join(it["quotes"]) for it in chunk)
        cands = [t for t in targets if _mentions(hay, t["names"])]
        cited_error = None
        if page_candidates:                 # also the cases these pages cite; the model must choose among them
            have = {t["id"] for t in cands}
            for attempt in range(3):        # the database can be busy with other jobs; retry, then give up on
                try:                        # this batch (its links stay where they are, marked as errors)
                    cands += [t for t in await page_cited(repo, chunk, e["type"], [entity_id, *(exclude or [])])
                              if t["id"] not in have]
                    break
                except Exception as exc:
                    cited_error = f"page lookup: {type(exc).__name__}: {exc}"
                    await asyncio.sleep(5 * (attempt + 1))
            else:
                for it in chunk:
                    it.update(answer="unclear", confidence="low", error=cited_error)
                done += len(chunk)
                return
        cand_text = "\n".join(f"{i}. {t['name']} ({t['type']})" for i, t in enumerate(cands, 1)) or "(none)"
        prompt = PROMPT.format(name=e["name"], type=e["type"], desc=desc, candidates=cand_text,
                               items="\n\n".join(_item_block(i, it) for i, it in enumerate(chunk, 1)))
        async with sem:
            try:
                raw = await llm._retry(lambda: llm.complete(
                    ref, [{"role": "user", "content": prompt}], temperature=0, max_tokens=16000,
                    usage_meta=("graph_assign", None, None)), attempts=3, base=10)
                ans = _json_object(raw) if raw.strip() else {}
            except Exception as exc:
                ans = {"_error": f"{type(exc).__name__}: {exc}"}
        for i, it in enumerate(chunk, 1):
            a = ans.get(str(i)) or {}
            it["answer"] = a.get("x", "unclear") if isinstance(a, dict) else "unclear"
            it["confidence"] = (a.get("c") if isinstance(a, dict) else None) or "low"
            if "_error" in ans:
                it["error"] = ans["_error"]
            x = it["answer"]
            if isinstance(x, str) and x.strip().isdigit():
                x = int(x.strip())
            if isinstance(x, int):
                if x == 0:
                    it["target"], it["target_name"] = entity_id, e["name"]
                elif 1 <= x <= len(cands):
                    it["target"], it["target_name"] = cands[x - 1]["id"], cands[x - 1]["name"]
            elif isinstance(x, str) and x.lower().startswith("name:"):
                it["named"] = x.split(":", 1)[1].strip()
        done += len(chunk)
        if progress:
            await progress(f"  {e['name'][:40]}: {done}/{len(items)} links read")

    await asyncio.gather(*(one(items[i:i + batch]) for i in range(0, len(items), batch)))
    found: dict[str, int | None] = {}            # each distinct name looked up once (a lookup scans the graph)
    async with repo.db.acquire() as c:
        for it in items:
            if it.get("named"):
                key = it["named"].lower()
                if key not in found:
                    found[key] = await resolve_name(c, it["named"], e["type"])
                tid = found[key]
                if tid:
                    it["target"] = tid
                    it["target_name"] = await c.fetchval("SELECT name FROM entities WHERE id=$1", tid)
    for it in items:
        it["move"] = bool(it.get("target") and it["target"] != entity_id and it["confidence"] == "high"
                          and it.get("target") != it.get("other"))
    return {"id": entity_id, "name": e["name"], "type": e["type"], "total": total, "asked": len(items),
            "items": items}


def summarize(p: dict) -> dict:
    items = p["items"]
    return {"asked": len(items), "move": sum(it["move"] for it in items),
            "keep": sum(1 for it in items if it.get("target") == p["id"]),
            "unresolved_names": sum(1 for it in items if it.get("named") and not it.get("target")),
            "unclear": sum(1 for it in items if it["answer"] == "unclear"),
            "low_confidence": sum(1 for it in items if it.get("target") and it["confidence"] != "high"),
            "errors": sum(1 for it in items if it.get("error"))}


def describe(p: dict, show: int = 0) -> str:
    s = summarize(p)
    lines = [f"{p['id']} {p['name']}: {s['asked']} of {p['total']} links read · move {s['move']} · stays "
             f"{s['keep']} · named but not in the graph {s['unresolved_names']} · unclear {s['unclear']} · "
             f"low confidence {s['low_confidence']}" + (f" · errors {s['errors']}" if s["errors"] else "")]
    for it in p["items"][:show]:
        to = (f"→ {it['target_name']}" if it.get("target") else
              f"→ ? {it['named']} (not in graph)" if it.get("named") else "→ unclear")
        flag = "MOVE" if it["move"] else "    "
        lines.append(f"  {flag} {to} [{it['confidence']}] | {it['link'][:60]} | {_norm(it['quotes'][0])[:110]}")
    return "\n".join(lines)


def _surname(name: str) -> str | None:
    words = re.findall(r"[A-ZÀ-Þ][\w'’-]+", name)
    return words[-1] if words and len(words[-1]) >= 4 else None


async def ground(repo, p: dict) -> int:
    """Hold back moves whose target is never named near the quote (by a distinctive name, or a surname) and is
    not the book's author: the model sometimes picks a plausible entity the page doesn't support. Held-back
    links stay where they are. Returns how many were held back."""
    ids = list({it["target"] for it in p["items"] if it.get("move")})
    if not ids:
        return 0
    async with repo.db.acquire() as c:
        rows = await c.fetch("SELECT id, name, type, aliases FROM entities WHERE id = ANY($1::int[])", ids)
    names = {r["id"]: [n for n in [r["name"], *r["aliases"]] if _distinctive(n)] or [r["name"]] for r in rows}
    # events, places, documents...: one distinctive word of a name is enough ("Portage", "Walton"); not for
    # people, where a first name alone ("Betty") points at the wrong person too often
    keywords = {r["id"]: {w for n in [r["name"], *r["aliases"]] for w in re.findall(r"[A-ZÀ-Þ][\w'’-]{4,}", n)
                          if w.lower() not in GENERIC_WORDS and _distinctive(w)}
                for r in rows if r["type"] != "person"}
    held = 0
    for it in p["items"]:
        if not it.get("move"):
            continue
        hay = (it.get("context") or "") + " " + " ".join(it["quotes"])
        ns = names.get(it["target"], [])
        sns = {s for s in map(_surname, ns) if s}
        if not (_mentions(hay, ns) or any(_mentions(hay, [s]) for s in sns)
                or any(_mentions(hay, [w]) for w in keywords.get(it["target"], ()))
                or any(fold(s) in fold(it.get("book") or "") for s in sns)):
            it["move"], it["held"] = False, "target not named on the page"
            held += 1
    return held


async def apply_assign(repo, p: dict, progress=None) -> dict:
    """Move the links marked move=True that pass ground(). Re-checks each link is still on the entity."""
    eid = p["id"]
    held = await ground(repo, p)
    moved_rel = moved_ev = skipped = 0
    async with repo.db.acquire() as c:
        async with c.transaction():
            for it in p["items"]:
                if not it.get("move"):
                    continue
                tid = it["target"]
                if not await c.fetchval("SELECT 1 FROM entities WHERE id=$1", tid):
                    skipped += 1
                    continue
                if it["kind"] == "ev":
                    n = await c.execute("UPDATE evidence SET entity_id=$2 WHERE id=$1 AND entity_id=$3",
                                        it["id"], tid, eid)
                    moved_ev += n == "UPDATE 1"
                    skipped += n != "UPDATE 1"
                    continue
                r = await c.fetchrow("SELECT * FROM relations WHERE id=$1 AND (src_id=$2 OR dst_id=$2)", it["id"], eid)
                if r is None:
                    skipped += 1
                    continue
                src = tid if r["src_id"] == eid else r["src_id"]
                dst = tid if r["dst_id"] == eid else r["dst_id"]
                if src == dst:
                    skipped += 1
                    continue
                dup = await c.fetchval("SELECT id FROM relations WHERE src_id=$1 AND dst_id=$2 AND rel=$3",
                                       src, dst, r["rel"])
                if dup:
                    await c.execute("UPDATE evidence SET relation_id=$2 WHERE relation_id=$1", r["id"], dup)
                    await c.execute("DELETE FROM relations WHERE id=$1", r["id"])
                else:
                    await c.execute("UPDATE relations SET src_id=$2, dst_id=$3 WHERE id=$1", r["id"], src, dst)
                moved_rel += 1
    out = {"relations_moved": moved_rel, "evidence_moved": moved_ev, "skipped": skipped, "held": held}
    if progress:
        await progress(f"{eid} {p['name']}: {moved_rel} links and {moved_ev} quotes moved, {held} held back "
                       f"(target not named on the page), {skipped} skipped")
    return out


__all__ = ["plan_assign", "apply_assign", "describe", "summarize", "page_window", "resolve_name", "fold"]
