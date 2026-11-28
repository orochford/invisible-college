"""Match the names a link sort couldn't place to entities already in the graph, and find duplicates on the way.

link_assign leaves a link where it is when the model names its subject but no entity has exactly that name
("the 1945 Trinity crash" while the graph calls it "Trinity"). Here each such name gets candidate entities
that share its words, and the model says which one it is, or none; and which candidates are the same thing as
each other (duplicates to merge). plan_matches() only asks; apply_matches() moves the links (with
link_assign's page-name guard) and merges confirmed duplicates of the same type. Backed up by the caller.
"""
from __future__ import annotations

import asyncio
import json
import re
from collections import defaultdict

from .link_assign import _norm, apply_assign

STOP = {"the", "and", "of", "for", "from", "with", "this", "that", "into", "near", "about", "report", "case",
        "incident", "sighting", "document", "file", "letter", "memo", "memorandum", "issue", "event", "story"}

PROMPT = """These names were given for the subjects of quotes in a UAP/UFO research graph, but no entity has \
exactly that name. For each numbered name, the quote(s) it came from and candidate entities already in the \
graph are listed. Decide:
- "match": the candidate id that is this very person/thing/event/document, or null if none is (don't pick a \
merely related one: a book is not its author, a site is not an event at it);
- "same": ids of OTHER candidates that are the same thing as the match (duplicates in the graph), else [];
- "new": if no candidate matches and the name is one specific, nameable person/thing/event/document, give \
{{"name": "<best proper name>", "type": "person|org|program|place|event|artifact|document|concept"}}; null \
for descriptions, pronouns, body parts or several things at once.

{items}

Reply with JSON only: {{"1": {{"match": 123, "same": [456], "new": null}}, "2": {{"match": null, "same": [], \
"new": {{"name": "Cabell JIC estimate (1948)", "type": "document"}}}}, ...}}"""


def junk(name: str) -> bool:
    """Names that can't be one entity: too short/long, placeholders, or a list of several things. A list needs
    "and"/"&" or two commas outside brackets, so "Tremonton, Utah sighting (Utah, 1952)" is still one name."""
    n = name.strip().lower()
    if len(n) < 3 or len(n) > 90 or n in {"the author", "author", "unknown", "unnamed"}:
        return True
    bare = re.sub(r"\([^)]*\)|\[[^\]]*\]", " ", n)
    listy = bool(re.search(r"\band\b|&", bare)) or bare.count(",") >= 2
    return listy and not re.search(r"\b(of|and) the\b", bare)


def collect(plans: list[dict]) -> dict[str, dict]:
    """{folded name: {name, items:[(plan_index, item_index)], sources}} for confident, unplaced names."""
    out: dict[str, dict] = {}
    for pi, p in enumerate(plans):
        for ii, it in enumerate(p["items"]):
            n = (it.get("named") or "").strip()
            if not n or it.get("target") or it.get("confidence") != "high" or junk(n):
                continue
            slot = out.setdefault(n.lower(), {"name": n, "items": [], "type": p["type"]})
            slot["items"].append((pi, ii))
    return out


def words(name: str) -> list[str]:
    return [w for w in re.findall(r"[A-Za-zÀ-ÿ0-9][\w'’-]{2,}", name) if w.lower() not in STOP and
            (len(w) >= 4 or w.isupper() or w.isdigit())]


async def candidates(c, name: str, limit: int = 8) -> list[dict]:
    ws = words(name)[:6]
    if not ws:
        return []
    pats = [f"%{w.lower()}%" for w in ws]
    rows = await c.fetch(
        "WITH hit AS (SELECT e.id, e.name, e.type, e.aliases, (SELECT count(*) FROM unnest($1::text[]) p "
        "WHERE lower(e.name) LIKE p) AS score FROM entities e WHERE lower(e.name) LIKE ANY($1::text[])) "
        "SELECT h.id, h.name, h.type, h.aliases, h.score, (SELECT count(*) FROM relations r WHERE r.src_id=h.id "
        "OR r.dst_id=h.id) AS n FROM hit h ORDER BY h.score DESC, n DESC LIMIT $2", pats, limit * 3)
    need = 2 if len(ws) >= 3 else 1
    rows = [r for r in rows if r["score"] >= need] or rows[:limit]
    return [{"id": r["id"], "name": r["name"], "type": r["type"], "links": r["n"],
             "aka": [a for a in r["aliases"]][:4]} for r in rows[:limit]]


async def plan_matches(repo, plans: list[dict], model: str = "small", batch: int = 8, concurrency: int = 4,
                       min_links: int = 1, progress=None) -> dict:
    from . import llm
    from .graph_tools import _json_object
    names = {k: v for k, v in collect(plans).items() if len(v["items"]) >= min_links}
    async with repo.db.acquire() as c:
        for v in names.values():
            v["candidates"] = await candidates(c, v["name"])
    todo = list(names.values())
    ref = await llm.resolve(repo, model)
    sem = asyncio.Semaphore(concurrency)
    done = 0

    def block(n: int, v: dict) -> str:
        quotes = []
        for pi, ii in v["items"][:2]:
            it = plans[pi]["items"][ii]
            ctx = it.get("context") or ""
            i = ctx.find(">>")
            quotes.append(f'   "{_norm(it["quotes"][0])[:200]}" — {it.get("book", "?")[:80]}'
                          + (f'\n     page: …{ctx[max(0, i - 300):i + 250]}…' if i >= 0 else ""))
        cands = "\n".join(f'   [{x["id"]}] {x["name"]} ({x["type"]}, {x["links"]} links)'
                          + (f' aka {", ".join(x["aka"])}' if x["aka"] else "") for x in v["candidates"]) or "   (none)"
        return f'{n}. "{v["name"]}" ({len(v["items"])} link(s))\n  quotes:\n' + "\n".join(quotes) + \
            f"\n  candidates:\n{cands}"

    async def one(chunk: list[dict]) -> None:
        nonlocal done
        prompt = PROMPT.format(items="\n\n".join(block(i, v) for i, v in enumerate(chunk, 1)))
        async with sem:
            try:
                raw = await llm._retry(lambda: llm.complete(
                    ref, [{"role": "user", "content": prompt}], temperature=0, max_tokens=16000,
                    usage_meta=("graph_match", None, None)), attempts=3, base=10)
                ans = _json_object(raw) if raw.strip() else {}
            except Exception as exc:
                ans = {"_error": f"{type(exc).__name__}: {exc}"}
        for i, v in enumerate(chunk, 1):
            a = ans.get(str(i)) if isinstance(ans.get(str(i)), dict) else {}
            ids = {x["id"]: x for x in v["candidates"]}
            m = a.get("match")
            v["match"] = ids[m] if isinstance(m, int) and m in ids else None
            v["same"] = [ids[s] for s in (a.get("same") or []) if isinstance(s, int) and s in ids
                         and v["match"] and s != v["match"]["id"] and ids[s]["type"] == v["match"]["type"]]
            new = a.get("new")
            v["new"] = new if (v["match"] is None and isinstance(new, dict) and new.get("name")) else None
        done += len(chunk)
        if progress:
            await progress(f"  {done}/{len(todo)} names checked")

    await asyncio.gather(*(one(todo[i:i + batch]) for i in range(0, len(todo), batch)))
    return {"names": todo}


def describe(m: dict, plans: list[dict]) -> str:
    names = m["names"]
    hit = [v for v in names if v["match"]]
    new = [v for v in names if v.get("new")]
    lines = [f"{len(names)} names: {len(hit)} matched to an existing entity "
             f"({sum(len(v['items']) for v in hit)} links), {len(new)} look new "
             f"({sum(len(v['items']) for v in new)} links), {len(names) - len(hit) - len(new)} neither"]
    for v in sorted(hit, key=lambda v: -len(v["items"]))[:40]:
        same = f"  + duplicates: {', '.join(s['name'] for s in v['same'])}" if v["same"] else ""
        lines.append(f"  {len(v['items']):3} {v['name'][:50]!r} → {v['match']['name']} [{v['match']['id']}]{same}")
    if new:
        lines.append("new:")
        for v in sorted(new, key=lambda v: -len(v["items"]))[:40]:
            lines.append(f"  {len(v['items']):3} {v['new']['name']} ({v['new'].get('type', '?')})")
    return "\n".join(lines)


async def apply_matches(repo, plans: list[dict], m: dict, merge: bool = True, progress=None) -> dict:
    """Merge confirmed duplicates (into the better-connected one), then move the matched links."""
    from .graph import GraphStore
    g = GraphStore(repo.db)
    merged: dict[int, int] = {}                     # gone id -> kept id

    def final(i: int) -> int:
        while i in merged:
            i = merged[i]
        return i
    merges = 0
    if merge:
        for v in m["names"]:
            if not v.get("match") or not v.get("same"):
                continue
            group = sorted([v["match"], *v["same"]], key=lambda x: -x["links"])
            keep = final(group[0]["id"])
            for x in group[1:]:
                gone = final(x["id"])
                if gone == keep:
                    continue
                if await g.merge(keep, gone):
                    merged[gone] = keep
                    merges += 1
    by_plan: dict[int, list[int]] = defaultdict(list)
    for v in m["names"]:
        if v.get("match"):
            tid = final(v["match"]["id"])
            if not await g.get(tid):                  # merged away in an earlier run: its name lives on as an alias
                now = await g.find(v["match"]["name"], v["match"]["type"])
                if not now:
                    continue
                tid = now.id
            for pi, ii in v["items"]:
                it = plans[pi]["items"][ii]
                it["target"], it["target_name"] = tid, v["match"]["name"]
                it["move"] = it.get("other") != tid and tid != plans[pi]["id"]
                by_plan[pi].append(ii)
    moved = held = 0
    for pi, idx in by_plan.items():
        p = plans[pi]
        sub = {**p, "items": [p["items"][i] for i in idx]}
        r = await apply_assign(repo, sub, progress)
        moved += r["relations_moved"] + r["evidence_moved"]
        held += r["held"]
    return {"merged": merges, "moved": moved, "held": held}


__all__ = ["plan_matches", "apply_matches", "describe", "collect", "candidates", "junk", "json"]
