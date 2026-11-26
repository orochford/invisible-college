"""Find and undo bad merges in the graph: entities whose names and aliases can't all be the same thing.

audit() flags three patterns, worst first (most links):
  - people whose names clash: two surnames ("Michael Collins" with "Mike Levine") or one surname with different
    first names ("Neil Armstrong" with "Mary Lou Armstrong");
  - people carrying descriptions as aliases ("ten-year old boy", "the witness", "he");
  - catch-alls: a generic name ("the committee", "Subject") that has collected several different proper names.
split_entity() moves chosen aliases into an entity of their own. Links and quoted evidence move with them when
their quotes mention only the moved names; the rest stays and is reported, since a link with no quote naming
either side can't be assigned safely.
"""
from __future__ import annotations

import difflib
import re

from .graph_clean import TITLES

TITLES_X = TITLES | {"congressman", "congresswoman", "officer", "sheriff", "deputy", "agent", "father", "doctor",
                     "brother", "sister", "mother", "lieutenant", "sergeant", "corporal", "private", "chief", "dt"}
# words that make a capitalised phrase a description, not a person's name ("Swedish Air Force pilot")
ROLE_WORDS = {"force", "navy", "army", "air", "police", "department", "committee", "office", "pilot", "pilots",
              "witness", "witnesses", "crew", "officer", "station", "base", "agency", "bureau", "project", "group",
              "team", "staff", "corps", "unit", "squadron", "command", "university", "institute", "society",
              "observer", "observers", "investigator", "author", "subject", "the", "of", "and", "unnamed", "anonymous"}
GENERIC_WORDS = {"subject", "witness", "witnesses", "committee", "project", "program", "programme", "object", "person",
                 "individual", "pilot", "group", "unknown", "unidentified", "unnamed", "anonymous", "observer",
                 "interviewee", "source", "author", "narrator", "the", "a", "an", "this", "that", "redacted"}
PRONOUNS = {"he", "she", "him", "her", "it", "they", "we", "i", "me", "us", "them", "my", "his", "hers", "you"}
GENERIC_HEAD = re.compile(r"^(the|a|an|this|that|unnamed|unidentified|anonymous|unknown|subject|witness|"
                          r"committee|project|program|group|person|individual|redacted)\b", re.I)


def fold(text: str) -> str:
    import unicodedata
    return "".join(ch for ch in unicodedata.normalize("NFKD", text) if not unicodedata.combining(ch)).lower()


def same_surname(a: str, b: str) -> bool:
    """Vallée = Vallee = Valle, Keyhoe = Kehoe = Keyhoi: one surname in different spellings or OCR."""
    a, b = fold(a), fold(b)
    return a == b or (min(len(a), len(b)) >= 4 and (a.startswith(b) or b.startswith(a))) or \
        difflib.SequenceMatcher(None, a, b).ratio() >= 0.75


def person_name(text: str) -> tuple[str, str] | None:
    """(first, surname) of a personal name, or None for a description. 'Kuchar, Mike' is ('mike', 'kuchar')."""
    t = text.strip()
    if any(w.lower() in ROLE_WORDS for w in re.findall(r"[A-Za-zÀ-ÿ'-]+", t)):
        return None
    if "," in t:
        last, _, first = t.partition(",")
        lw = re.findall(r"[A-Za-zÀ-ÿ'-]+", last)
        fw = [w for w in re.findall(r"[A-Za-zÀ-ÿ'-]+", first) if w.lower() not in TITLES_X]
        if len(lw) == 1 and lw[0][:1].isupper() and fw and fw[0][:1].isupper():
            return fw[0].lower(), lw[0].lower()
        return None
    raw = re.findall(r"[A-Za-zÀ-ÿ'-]+", t)
    if not raw or len(raw) > 4 or not all(w[:1].isupper() or w.lower() in TITLES_X or len(w) == 1 for w in raw):
        return None
    words = [w.lower() for w in raw if w.lower() not in TITLES_X]
    if not words or len(words[-1]) < 2:
        return None
    return (words[0] if len(words) > 1 else ""), words[-1]      # "J. Allen Hynek" -> first name "j"


def is_description(alias: str) -> bool:
    a = alias.strip()
    if a.lower() in PRONOUNS:
        return True
    words = re.findall(r"[A-Za-zÀ-ÿ'-]+", a)
    return len(words) >= 2 and not any(w[:1].isupper() for w in words)


def _proper(alias: str) -> bool:
    words = re.findall(r"[A-Za-zÀ-ÿ'-]+", alias)
    caps = [w for w in words if w[:1].isupper() and w.lower() not in ("the", "a", "an")]
    return len(caps) >= 2


def check_entity(e: dict) -> list[dict]:
    """The problems with one entity's names: [{kind, detail, names}]."""
    names = [e["name"]] + list(e.get("aliases") or [])
    out = []
    if e["type"] == "person":
        parsed = {n: p for n in names if (p := person_name(n)) and p[0]}
        surnames: dict[str, list[str]] = {}
        for n, (first, sur) in parsed.items():
            key = next((k for k in surnames if same_surname(k, sur)), sur)
            surnames.setdefault(key, []).append(n)
        if len(surnames) >= 2:
            groups = sorted(surnames.values(), key=len, reverse=True)
            out.append({"kind": "different surnames", "detail": " | ".join(", ".join(g[:3]) for g in groups[:5]),
                        "names": groups})
        def given(n: str) -> set[str]:
            """Given names and initials: {'j', 'allen'} for 'J. Allen Hynek'."""
            ws = [fold(w) for w in re.findall(r"[A-Za-zÀ-ÿ'-]+", n) if w.lower() not in TITLES_X]
            sur = parsed[n][1]
            return {w for w in ws if not same_surname(w, sur)} | {w[0] for w in ws if not same_surname(w, sur)}

        for sur, ns in surnames.items():
            groups_: list[list[str]] = []
            for n in ns:
                g = given(n)
                home = next((grp for grp in groups_ if any(given(m) & g for m in grp)), None)
                (home.append(n) if home is not None else groups_.append([n]))
            initials = {i: grp for i, grp in enumerate(groups_)}
            if len(initials) >= 2:
                groups = sorted(initials.values(), key=len, reverse=True)
                out.append({"kind": f"different first names ({sur})",
                            "detail": " | ".join(", ".join(g[:3]) for g in groups), "names": groups})
        desc = [n for n in names[1:] if is_description(n)]
        if desc and (parsed or not is_description(e["name"])):
            out.append({"kind": "descriptions as aliases", "detail": ", ".join(desc[:8]) +
                        (f" (+{len(desc) - 8})" if len(desc) > 8 else ""), "names": [desc]})
    words = [w for w in re.findall(r"[A-Za-zÀ-ÿ'-]+", re.sub(r"\(.*?\)", "", e["name"]))]
    generic = bool(words) and all(w.lower() in GENERIC_WORDS or w[:1].islower() for w in words)
    proper = [n for n in names[1:] if _proper(n)]
    distinct: list[str] = []
    for n in proper:
        if all(difflib.SequenceMatcher(None, fold(n), fold(d)).ratio() < 0.6 for d in distinct):
            distinct.append(n)
    many = len(names) >= 40 and len(distinct) >= 10 and e["type"] in ("person", "event", "artifact", "document")
    # a named thing (not a person) whose aliases mostly don't share a word with its name: other things merged in
    if e["type"] not in ("person", "claim", "concept", "date") and not re.fullmatch(r"[A-Z][A-Z0-9.&-]{1,7}", e["name"].strip()):
        keys = _keys(e["name"])
        if keys:
            rx = re.compile("|".join(re.escape(k) for k in keys))
            stray = [n for n in names[1:] if not rx.search(n.lower())
                     and not re.fullmatch(r"[A-Z][A-Z0-9.&-]{1,7}", n.strip())]
            if len(stray) >= 8:
                out.append({"kind": "unrelated aliases", "detail": f"{len(stray)} of {len(names) - 1} aliases don't "
                            f"mention {', '.join(keys[:3])}: " + ", ".join(stray[:6]) + (" …" if len(stray) > 6 else ""),
                            "names": [stray]})
    if (generic and len(distinct) >= 2) or many:
        why = "generic name holding" if generic else f"{len(names) - 1} aliases spanning"
        out.append({"kind": "catch-all", "detail": f"{why} {len(distinct)} different names: "
                    + ", ".join(distinct[:6]) + (" …" if len(distinct) > 6 else ""), "names": [distinct]})
    return out


async def audit(db, limit: int = 40, types: list[str] | None = None) -> list[dict]:
    async with db.acquire() as c:
        rows = await c.fetch(
            "SELECT e.id, e.name, e.type, e.aliases, "
            "(SELECT count(*) FROM relations r WHERE r.src_id=e.id) + "
            "(SELECT count(*) FROM relations r WHERE r.dst_id=e.id) AS degree, "
            "(SELECT count(DISTINCT document_id) FROM evidence v WHERE v.entity_id=e.id) AS sources "
            "FROM entities e WHERE cardinality(e.aliases) >= 1" + (" AND e.type = ANY($1::text[])" if types else ""),
            *([types] if types else []))
    found = []
    for r in rows:
        probs = check_entity(dict(r))
        if probs:
            weight = {"different surnames": 3, "catch-all": 3, "unrelated aliases": 3, "descriptions as aliases": 1}
            score = r["degree"] * max(weight.get(p["kind"], 2) for p in probs)
            found.append({"id": r["id"], "name": r["name"], "type": r["type"], "degree": r["degree"],
                          "sources": r["sources"], "n_aliases": len(r["aliases"]), "problems": probs, "score": score})
    found.sort(key=lambda f: -f["score"])
    return found[:limit]


def _mentions(text: str, names: list[str]) -> bool:
    low = text.lower()
    return any(re.search(r"(?<![a-z])" + re.escape(n.lower()) + r"(?![a-z])", low) for n in names if len(n) >= 3)


async def split_entity(repo, entity_id: int, aliases: list[str], new_name: str | None = None,
                       new_type: str | None = None) -> dict:
    """Move `aliases` out of the entity into a new one (or an existing one with that name), with the links and
    evidence whose quotes name only the moved aliases."""
    from .graph import GraphStore
    g = GraphStore(repo.db)
    e = await g.get(entity_id)
    if e is None:
        raise ValueError(f"no entity {entity_id}")
    have = {a.lower(): a for a in e.aliases}
    moving = [have[a.lower()] for a in aliases if a.lower() in have]
    if new_name and new_name.lower() in have and new_name not in moving:
        moving.append(have[new_name.lower()])
    if not moving:
        raise ValueError(f"none of those are aliases of entity {entity_id} ({e.name})")
    target_name = new_name or max(moving, key=len)
    staying = [e.name] + [a for a in e.aliases if a not in moving]
    async with repo.db.acquire() as c:
        async with c.transaction():
            await c.execute("UPDATE entities SET aliases=$2, updated_at=now() WHERE id=$1", entity_id, staying[1:])
    new, created = await g.upsert(target_name, new_type or e.type, [a for a in moving if a != target_name],
                                  f"split from '{e.name}' (entity {entity_id})", "graph_split")
    if new.id == entity_id:
        async with repo.db.acquire() as c:          # put the aliases back
            await c.execute("UPDATE entities SET aliases=$2 WHERE id=$1", entity_id, list(e.aliases))
        raise ValueError("the new name resolves back to the same entity; give a different new_name")
    moved_rel = kept_rel = moved_ev = 0
    async with repo.db.acquire() as c:
        async with c.transaction():
            for ev in await c.fetch("SELECT id, quote FROM evidence WHERE entity_id=$1 AND quote <> ''", entity_id):
                if _mentions(ev["quote"], moving) and not _mentions(ev["quote"], staying):
                    await c.execute("UPDATE evidence SET entity_id=$2 WHERE id=$1", ev["id"], new.id)
                    moved_ev += 1
            rels = await c.fetch("SELECT id, src_id, dst_id, rel FROM relations WHERE src_id=$1 OR dst_id=$1",
                                 entity_id)
            for r in rels:
                quotes = [q["quote"] for q in await c.fetch(
                    "SELECT quote FROM evidence WHERE relation_id=$1 AND quote <> ''", r["id"])]
                if quotes and any(_mentions(q, moving) for q in quotes) and \
                        not any(_mentions(q, staying) for q in quotes):
                    col = "src_id" if r["src_id"] == entity_id else "dst_id"
                    src = new.id if col == "src_id" else r["src_id"]
                    dst = new.id if col == "dst_id" else r["dst_id"]
                    if src == dst:
                        kept_rel += 1
                        continue
                    dup = await c.fetchval("SELECT id FROM relations WHERE src_id=$1 AND dst_id=$2 AND rel=$3",
                                           src, dst, r["rel"])
                    if dup:
                        await c.execute("UPDATE evidence SET relation_id=$2 WHERE relation_id=$1", r["id"], dup)
                        await c.execute("DELETE FROM relations WHERE id=$1", r["id"])
                    else:
                        await c.execute(f"UPDATE relations SET {col}=$2 WHERE id=$1", r["id"], new.id)
                    moved_rel += 1
                else:
                    kept_rel += 1
    return {"from": e.name, "from_id": entity_id, "to": new.name, "to_id": new.id, "created": created,
            "aliases_moved": moving, "relations_moved": moved_rel, "relations_kept": kept_rel,
            "evidence_moved": moved_ev}


# ------------------------------------------------------------ fixing
FIX_PROMPT = """An entity in a UAP/UFO research graph has collected names through bad merges. Sort its numbered names.

Entity: "{name}" (type {type}){desc}
{names}

Reply with JSON only, using the numbers:
{{"keep": [numbers that are this entity: spelling variants, initials, titles, pen names, birth or married names],
  "groups": [{{"name": "<best full name>", "type": "person|org|program|place|event|artifact|document|concept",
              "ids": [numbers that are one other specific person or thing]}}],
  "drop": [numbers that are pronouns, roles or descriptions naming nobody in particular]}}
Leave out any number you are unsure about; it stays with the entity. Decide quickly from what you know of the
UAP literature (John Keel was born Alva John Kiehl; Jacques Vallée wrote as Jérôme Sériel). Citations such as
"Keel, 1971a" are the author: keep. If the entity's own name is a description covering many different things
(e.g. "U.S. Navy F/A-18F pilot"), keep only names that are that description and group each specific one."""


async def plan_fix(repo, entity_id: int, model: str = "small", batch: int = 60) -> dict:
    """Ask the model how to sort one entity's aliases. Returns {id, name, type, keep, groups, drop}."""
    from . import llm
    from .graph_tools import _json_object
    async with repo.db.acquire() as c:
        e = await c.fetchrow("SELECT id, name, type, aliases, description FROM entities WHERE id=$1", entity_id)
    if e is None:
        raise ValueError(f"no entity {entity_id}")
    aliases = list(e["aliases"] or [])
    auto_drop = [a for a in aliases if a.lower() in PRONOUNS]
    rest = [a for a in aliases if a not in auto_drop]
    ref = await llm.resolve(repo, model)
    keep: list[str] = []
    drop: list[str] = list(auto_drop)
    groups: dict[str, dict] = {}
    desc = f", described as: {e['description'][:300]}" if e["description"] else ""
    for i in range(0, len(rest), batch):
        chunk = rest[i:i + batch]
        raw = await llm._retry(lambda: llm.complete(
            ref, [{"role": "user", "content": FIX_PROMPT.format(name=e["name"], type=e["type"], desc=desc,
                                                                 names="\n".join(f"{n}. {a}" for n, a in
                                                                                  enumerate(chunk, 1)))}],
            temperature=0, max_tokens=24000, usage_meta=("graph_fix", None, None)), attempts=3, base=10)
        if not raw.strip():
            raise ValueError("the model used its whole budget thinking and gave no answer")
        ans = _json_object(raw)
        valid = {a.lower(): a for a in chunk}
        seen: set[str] = set()

        def take(names) -> list[str]:
            out = []
            for n in names or []:
                if isinstance(n, int) or str(n).isdigit():
                    k = chunk[int(n) - 1].lower() if 1 <= int(n) <= len(chunk) else None
                else:
                    k = str(n).lower()
                if k in valid and k not in seen:
                    seen.add(k)
                    out.append(valid[k])
            return out
        keep += take(ans.get("keep"))
        drop += take(ans.get("drop"))
        for g in ans.get("groups") or []:
            names = take(g.get("ids") or g.get("aliases"))
            gname = str(g.get("name") or "").strip()
            if not names or not gname:
                continue
            key = fold(gname)
            slot = groups.setdefault(key, {"name": gname, "type": g.get("type") or e["type"], "aliases": []})
            slot["aliases"] += names
        keep += [valid[k] for k in valid if k not in seen]          # anything unanswered stays put
    return {"id": e["id"], "name": e["name"], "type": e["type"], "keep": keep,
            "groups": sorted(groups.values(), key=lambda g: -len(g["aliases"])), "drop": drop}


def describe_plan(p: dict, width: int = 6) -> str:
    lines = [f"{p['id']} {p['name']} ({p['type']}): keep {len(p['keep'])}, split {len(p['groups'])} group(s), "
             f"drop {len(p['drop'])}"]
    if p["keep"]:
        lines.append("  keep: " + ", ".join(p["keep"][:10]) + (" …" if len(p["keep"]) > 10 else ""))
    for g in p["groups"][:width * 4]:
        lines.append(f"  → {g['name']} [{g['type']}]: " + ", ".join(g["aliases"][:width])
                     + (" …" if len(g["aliases"]) > width else ""))
    if len(p["groups"]) > width * 4:
        lines.append(f"  … and {len(p['groups']) - width * 4} more group(s)")
    if p["drop"]:
        lines.append("  drop: " + ", ".join(p["drop"][:12]) + (" …" if len(p["drop"]) > 12 else ""))
    return "\n".join(lines)


def clean_plan(e: dict, plan: dict) -> dict:
    """Check a plan sent from outside (the web page) against the entity: only its own aliases, each in one place,
    groups with a name. Raises ValueError on anything else."""
    have = {a.lower(): a for a in e["aliases"]}
    seen: set[str] = set()

    def take(names) -> list[str]:
        out = []
        for n in names or []:
            k = str(n).lower()
            if k not in have:
                raise ValueError(f"'{n}' is not a name of entity {e['id']}")
            if k in seen:
                raise ValueError(f"'{n}' is in two places")
            seen.add(k)
            out.append(have[k])
        return out
    groups = []
    for g in plan.get("groups") or []:
        name = " ".join(str(g.get("name") or "").split())[:200]
        aliases = take(g.get("aliases"))
        if not aliases:
            continue
        if not name:
            raise ValueError("every group needs a name")
        if name.lower() == e["name"].lower():
            raise ValueError(f"a group can't be named '{e['name']}' itself")
        gtype = str(g.get("type") or e["type"]).strip().lower()[:30] or e["type"]
        groups.append({"name": name, "type": gtype, "aliases": aliases})
    drop = take(plan.get("drop"))
    keep = [a for a in e["aliases"] if a.lower() not in seen]
    return {"id": e["id"], "name": e["name"], "type": e["type"], "keep": keep, "groups": groups, "drop": drop}


async def preview_plan(repo, p: dict) -> dict:
    """What apply_plan would do, without changing anything: for each group, whether it joins an existing entity
    and how many links and quotes would go with it (same rules, groups taken in order)."""
    from .graph import entity_key
    async with repo.db.acquire() as c:
        e = await c.fetchrow("SELECT name, aliases FROM entities WHERE id=$1", p["id"])
        if e is None:
            raise ValueError(f"no entity {p['id']}")
        evs = [r["quote"] for r in await c.fetch(
            "SELECT quote FROM evidence WHERE entity_id=$1 AND quote <> ''", p["id"])]
        rels = {}
        for r in await c.fetch("SELECT r.id, v.quote FROM relations r JOIN evidence v ON v.relation_id=r.id "
                               "WHERE (r.src_id=$1 OR r.dst_id=$1) AND r.src_id <> r.dst_id AND v.quote <> ''", p["id"]):
            rels.setdefault(r["id"], []).append(r["quote"])
        total_rels = await c.fetchval("SELECT count(*) FROM relations WHERE src_id=$1 OR dst_id=$1", p["id"])
        out = []
        aliases = list(e["aliases"])
        ev_left, rel_left = list(evs), dict(rels)
        for g in p["groups"]:
            moving = [a for a in g["aliases"] if a in aliases]
            if g["name"].lower() in {a.lower() for a in aliases} and g["name"] not in moving:
                moving.append(next(a for a in aliases if a.lower() == g["name"].lower()))
            aliases = [a for a in aliases if a not in moving]
            staying = [e["name"]] + aliases
            target = None        # the lookup split_entity's upsert does, once the names have left this entity
            for n in [g["name"], *[a for a in moving if a != g["name"]]]:
                n = " ".join(n.split())
                found = await c.fetchrow(
                    "SELECT id, name, type FROM entities e WHERE e.id <> $3 AND e.type=$2 AND (lower(e.name)=lower($1) "
                    "OR lower($1) = ANY(SELECT lower(a) FROM unnest(e.aliases) a)) "
                    "ORDER BY (lower(e.name)=lower($1)) DESC, e.id LIMIT 1", n, g["type"], p["id"])
                key = entity_key(n)
                if found is None and len(key) >= 4:
                    found = await c.fetchrow(
                        "SELECT id, name, type FROM entities e WHERE e.id <> $3 AND e.type=$2 AND "
                        "lower(regexp_replace(e.name, '[^a-zA-Z0-9]', '', 'g'))=$1 ORDER BY e.id LIMIT 1",
                        key, g["type"], p["id"])
                if found:
                    target = dict(found)
                    break
            n_ev = sum(1 for q in ev_left if _mentions(q, moving) and not _mentions(q, staying))
            ev_left = [q for q in ev_left if not (_mentions(q, moving) and not _mentions(q, staying))]
            gone = [rid for rid, qs in rel_left.items()
                    if any(_mentions(q, moving) for q in qs) and not any(_mentions(q, staying) for q in qs)]
            for rid in gone:
                rel_left.pop(rid)
            out.append({"name": g["name"], "type": g["type"], "aliases": moving,
                        "joins": target, "relations": len(gone), "evidence": n_ev})
    return {"groups": out, "drop": p["drop"], "keep": p["keep"], "relations_total": total_rels,
            "relations_staying": total_rels - sum(g["relations"] for g in out),
            "evidence_total": len(evs), "evidence_staying": len(ev_left)}


async def apply_plan(repo, p: dict, progress=None) -> dict:
    """Carry out a plan: split each group off (links and quotes that name only that group go with it), then drop
    the descriptions from the aliases (kept in attrs.dropped_aliases). Quotes naming nobody stay where they are."""
    import json as _json
    done = {"split": 0, "relations_moved": 0, "evidence_moved": 0, "dropped": 0, "errors": []}
    for g in p["groups"]:
        try:
            r = await split_entity(repo, p["id"], g["aliases"], g["name"], g["type"])
            done["split"] += 1
            done["relations_moved"] += r["relations_moved"]
            done["evidence_moved"] += r["evidence_moved"]
        except ValueError as exc:
            done["errors"].append(f"{g['name']}: {exc}")
    if p["drop"]:
        async with repo.db.acquire() as c:
            row = await c.fetchrow("SELECT aliases, attrs FROM entities WHERE id=$1", p["id"])
            if row:
                gone = {d.lower() for d in p["drop"]}
                attrs = _json.loads(row["attrs"]) if isinstance(row["attrs"], str) else dict(row["attrs"] or {})
                attrs["dropped_aliases"] = sorted(set(attrs.get("dropped_aliases", [])) | set(p["drop"]))
                left = [a for a in row["aliases"] if a.lower() not in gone]
                await c.execute("UPDATE entities SET aliases=$2, attrs=$3::jsonb, updated_at=now() WHERE id=$1",
                                p["id"], left, _json.dumps(attrs))
                done["dropped"] = len(row["aliases"]) - len(left)
    if progress:
        await progress(f"{p['id']} {p['name']}: {done['split']} split off, {done['relations_moved']} links and "
                       f"{done['evidence_moved']} quotes moved, {done['dropped']} description(s) dropped"
                       + (f"; {len(done['errors'])} problem(s): " + "; ".join(done["errors"][:3]) if done["errors"] else ""))
    return done


def _distinctive(name: str) -> bool:
    """A name specific enough to decide where a quote belongs: two capitalised words, an acronym, or a
    capitalised word of 5+ letters (Lacatski, Varginha); not 'pilot' or 'the object'."""
    if _proper(name) or re.fullmatch(r"[A-Z][A-Z0-9-]{2,}", name.strip()):
        return True
    words = re.findall(r"[A-Za-zÀ-ÿ'-]+", name)
    return any(w[:1].isupper() and len(w) >= 5 and w.lower() not in GENERIC_WORDS for w in words) and \
        not is_description(name)


KEY_GENERIC = GENERIC_WORDS | {"sighting", "sightings", "incident", "encounter", "object", "objects", "craft",
                               "light", "lights", "report", "case", "resolution", "event", "events", "video",
                               "photo", "unidentified", "anomalous", "phenomena", "phenomenon", "flying"}


def _keys(name: str) -> list[str]:
    """The words a quote must contain to be about this entity: the distinctive words of its own name (5+ letters,
    not generic) and acronyms. Aliases are left out on purpose: in a bad merge they are the damage."""
    out = set()
    for w in re.findall(r"[A-Za-zÀ-ÿ0-9'-]+", name or ""):
        if re.fullmatch(r"[A-Z][A-Z0-9-]{2,}", w) or (len(w) >= 5 and w.lower() not in KEY_GENERIC):
            out.add(w.lower())
    return sorted(out)


async def ungrounded(db, min_cites: int = 20, limit: int = 40, sample: int = 4) -> list[dict]:
    """Entities whose evidence quotes often don't name them at all: the mark of an over-merged entity (a
    specific case that soaked up generic mentions, e.g. 'The Al Taqaddum Object' cited for every object in an
    encyclopedia). Ranked by the number of quotes that name none of the entity's distinctive words."""
    async with db.acquire() as c:
        ents = await c.fetch(
            "SELECT e.id, e.name, e.type, e.aliases, count(*) AS cites, count(DISTINCT v.document_id) AS docs "
            "FROM entities e JOIN evidence v ON v.entity_id = e.id "
            "GROUP BY e.id HAVING count(*) >= $1", min_cites)
        found = []
        for e in ents:
            keys = _keys(e["name"])
            if not keys:
                continue                    # nothing distinctive to look for ("the object"): can't judge
            rx = "(" + "|".join(re.escape(k) for k in keys) + ")"
            r = await c.fetchrow(
                "SELECT count(*) FILTER (WHERE NOT (lower(v.quote) ~ $2)) AS bad, "
                "count(DISTINCT v.document_id) FILTER (WHERE NOT (lower(v.quote) ~ $2)) AS bad_docs, "
                "count(*) FILTER (WHERE coalesce(v.quote, '') = '') AS empty, "
                "(array_agg(v.quote ORDER BY random()) FILTER (WHERE NOT (lower(v.quote) ~ $2) AND v.quote <> ''))[1:$3] AS samples, "
                "(array_agg(DISTINCT d.title) FILTER (WHERE NOT (lower(v.quote) ~ $2)))[1:5] AS titles "
                "FROM evidence v JOIN documents d ON d.id = v.document_id WHERE v.entity_id = $1",
                e["id"], rx, sample)
            if r["bad"] and r["bad"] / e["cites"] >= 0.3:
                found.append({"id": e["id"], "name": e["name"], "type": e["type"], "cites": e["cites"],
                              "empty": r["empty"], "aliases": len(e["aliases"] or []),
                              "docs": e["docs"], "ungrounded": r["bad"], "ungrounded_docs": r["bad_docs"],
                              "share": round(r["bad"] / e["cites"], 2), "keys": keys,
                              "samples": [q[:200] for q in (r["samples"] or [])], "titles": list(r["titles"] or [])})
    found.sort(key=lambda f: -f["ungrounded"])
    return found[:limit]


def describe_ungrounded(found: list[dict]) -> str:
    lines = ["# Entities with evidence that doesn't name them", "",
             "Each quote below is cited as evidence for the entity but contains none of its distinctive words. "
             "Usually a specific entity has absorbed generic mentions. Fix with `graph-audit --assign IDS` "
             "(the model reads each link and says who it is really about; nothing changes until "
             "`--apply-assign`).", ""]
    for f in found:
        lines += [f"## {f['id']} · {f['name']} ({f['type']})",
                  f"{f['ungrounded']:,} of {f['cites']:,} citations ({100 * f['share']:.0f}%) in {f['ungrounded_docs']} "
                  f"document(s) don't name it ({f['empty']:,} have no quote at all; looked for: "
                  f"{', '.join(f['keys'][:8])}) · {f['aliases']} aliases",
                  f"Documents: {'; '.join(f['titles'])}", ""] + [f"> {q}" for q in f["samples"]] + [""]
    return "\n".join(lines)


async def reassign_links(repo, p: dict, progress=None, dry_run: bool = False) -> dict:
    """After a plan was applied: move the links and quotes still on the entity to the split-off entity that
    their quotes name, when they name exactly one and no distinctive name of the entity itself."""
    targets: list[tuple[int, list[str]]] = []
    async with repo.db.acquire() as c:
        for g in p["groups"]:
            names = [n for n in [g["name"], *g["aliases"]] if _distinctive(n)]
            if not names:
                continue
            tid = await c.fetchval(
                "SELECT id FROM entities WHERE id <> $1 AND (lower(name) = ANY($2::text[]) OR EXISTS ("
                "SELECT 1 FROM unnest(aliases) a WHERE lower(a) = ANY($2::text[]))) ORDER BY "
                "(lower(name) = lower($3)) DESC, id LIMIT 1", p["id"], [n.lower() for n in names], g["name"])
            if tid:
                targets.append((tid, names))
        self_names = [n for n in [p["name"], *p["keep"]] if _distinctive(n)]
        rels = await c.fetch(
            "SELECT r.id, r.src_id, r.dst_id, r.rel, string_agg(v.quote, ' ') AS quotes, "
            "array_agg(DISTINCT v.document_id) AS docs, array_agg(DISTINCT v.document_id::text || ':' || "
            "coalesce(v.page_idx, -1)) AS pages FROM relations r "
            "JOIN evidence v ON v.relation_id = r.id WHERE (r.src_id=$1 OR r.dst_id=$1) AND v.quote <> '' "
            "GROUP BY r.id", p["id"])
        evs = await c.fetch("SELECT id, quote, document_id, page_idx FROM evidence WHERE entity_id=$1 AND quote <> ''",
                            p["id"])

    def named(text: str) -> set[int]:
        return {tid for tid, names in targets if _mentions(text, names)}

    def owner(text: str, docs: list, pages: list) -> int | None:
        if self_names and _mentions(text, self_names):
            return None
        # only the quote itself decides; page context and authorship proved unreliable (a quote often names the
        # other party of the link, not its subject)
        hit = named(text)
        return hit.pop() if len(hit) == 1 else None

    moved_rel = moved_ev = 0
    sample: list[tuple[int, str]] = []
    if dry_run:
        for r in rels:
            tid = owner(r["quotes"] or "", r["docs"], r["pages"])
            if tid is not None:
                moved_rel += 1
                sample.append((tid, r["rel"], (r["quotes"] or "")[:140]))
        return {"relations_moved": moved_rel, "relations_left": len(rels) - moved_rel, "sample": sample}
    async with repo.db.acquire() as c:
        async with c.transaction():
            for r in rels:
                tid = owner(r["quotes"] or "", r["docs"], r["pages"])
                if tid is None:
                    continue
                src = tid if r["src_id"] == p["id"] else r["src_id"]
                dst = tid if r["dst_id"] == p["id"] else r["dst_id"]
                if src == dst:
                    continue
                dup = await c.fetchval("SELECT id FROM relations WHERE src_id=$1 AND dst_id=$2 AND rel=$3",
                                       src, dst, r["rel"])
                if dup:
                    await c.execute("UPDATE evidence SET relation_id=$2 WHERE relation_id=$1", r["id"], dup)
                    await c.execute("DELETE FROM relations WHERE id=$1", r["id"])
                else:
                    await c.execute("UPDATE relations SET src_id=$2, dst_id=$3 WHERE id=$1", r["id"], src, dst)
                moved_rel += 1
            for ev in evs:
                tid = owner(ev["quote"], [ev["document_id"]],
                            [f"{ev['document_id']}:{ev['page_idx'] if ev['page_idx'] is not None else -1}"])
                if tid is not None:
                    await c.execute("UPDATE evidence SET entity_id=$2 WHERE id=$1", ev["id"], tid)
                    moved_ev += 1
    out = {"relations_moved": moved_rel, "relations_left": len(rels) - moved_rel, "evidence_moved": moved_ev,
           "targets": len(targets)}
    if progress:
        await progress(f"{p['id']} {p['name']}: {moved_rel} of {len(rels)} quoted links and {moved_ev} of "
                       f"{len(evs)} quotes moved to the {len(targets)} split-off entities")
    return out
