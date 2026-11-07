"""The research graph: entities, typed relations between them, and evidence tying both to sources.

Entities are people, organisations, places, events, programmes, claims, concepts, artifacts and
documents. Relations are directed and typed ("works_for", "testified_to", "contradicts", ...), with
optional dates and a confidence. Every entity and relation can carry evidence: a document, page, quote
or annotation, so any edge in the graph can be traced back to where it was read.

Names are matched case-insensitively against names and aliases within a type, so repeated extraction
converges on one node instead of duplicating it.
"""
from __future__ import annotations

import json
import re
from collections import deque
from dataclasses import dataclass, field
from datetime import datetime
from typing import Any

ENTITY_TYPES = ("person", "org", "place", "event", "program", "claim", "concept", "artifact", "document", "date")
SUGGESTED_RELATIONS = (
    "works_for", "member_of", "leads", "founded", "funded", "part_of", "located_in", "participated_in",
    "witnessed", "testified_to", "reported", "investigated", "authored", "cites", "mentions", "supports",
    "contradicts", "same_as", "preceded", "caused", "related_to", "affiliated_with", "owns", "accused",
)


@dataclass
class Entity:
    id: int
    name: str
    type: str
    aliases: list[str] = field(default_factory=list)
    description: str = ""
    attrs: dict = field(default_factory=dict)
    wikidata_id: str | None = None
    created_by: str = "you"
    created_at: datetime | None = None
    updated_at: datetime | None = None
    degree: int = 0
    sources: int = 0

    @property
    def label(self) -> str:
        return f"{self.name} ({self.type})"


@dataclass
class Edge:
    id: int
    src_id: int
    rel: str
    dst_id: int
    other_id: int
    other_name: str
    other_type: str
    direction: str            # "out" (this -> other) or "in" (other -> this)
    note: str = ""
    confidence: float | None = None
    date_from: str | None = None
    date_to: str | None = None
    created_by: str = "you"
    sources: int = 0


def _norm(name: str) -> str:
    return " ".join(name.split()).strip()


def entity_key(name: str) -> str:
    """Matching key: lower case, letters and digits only ("Case #16814" and "Case 16814" share one)."""
    return re.sub(r"[^a-z0-9]", "", (name or "").lower())


# Names that are document furniture, not things: classification and declassification markings, FOIA
# exemption codes, archive stamps, bare punctuation. graph_extract skips them; graph cleanup deletes them.
JUNK_NAME = re.compile(
    r"^(?:"
    r"\(?\d\.\d\s*\(?[a-h]\)?(?:\s*,\s*\(?[a-h]\)?)*"                 # 1.4(a), 1.4a, 1.4(c), (d)
    r"|\(?b\)?\s*\(\s*\d\s*\)(?:\s*\([a-z]\))?(?:\s*[,;&]?\s*\(?b\)?\s*\(\s*\d\s*\)(?:\s*\([a-z]\))?)*"  # (b)(1), b(3)(A)
    r"|(?:nnd|nara)\s*[-#]?\s*\d{3,}"                                  # NND 917033
    r"|(?:top\s+)?secret|confidential|unclassified|noforn|fouo|cui|orcon|nofor|limdis|rel\s+to\b.*"
    r"|(?:(?:top\s+)?secret|confidential|unclassified|cui)\s*//.*"
    r"|redacted|\[redacted\]|illegible|\[illegible\]|unknown|n/?a|none|page\s*\d+"
    r"|declassified(?:\s+authority.*)?|authority\s+nnd.*"
    r")$", re.I)


def is_junk(name: str, type: str = "concept") -> bool:
    n = " ".join((name or "").split())
    if len(n) < 2 or JUNK_NAME.match(n):
        return True
    if type not in ("date", "document") and not re.search(r"[A-Za-z]", n):
        return True                     # no letters at all (dates and document numbers are fine)
    return False


def _dedupe(names: list[str], exclude: str = "") -> list[str]:
    """Case-insensitive de-duplication that keeps the first spelling and drops the entity's own name."""
    seen, out = {exclude.lower()} if exclude else set(), []
    for n in names:
        if n and n.lower() not in seen:
            seen.add(n.lower())
            out.append(n)
    return out


class GraphStore:
    def __init__(self, db) -> None:
        self.db = db

    @staticmethod
    def _entity(r) -> Entity:
        attrs = r["attrs"]
        if isinstance(attrs, str):
            attrs = json.loads(attrs or "{}")
        return Entity(id=r["id"], name=r["name"], type=r["type"], aliases=list(r["aliases"] or []),
                      description=r["description"], attrs=attrs or {}, wikidata_id=r["wikidata_id"],
                      created_by=r["created_by"], created_at=r["created_at"], updated_at=r["updated_at"],
                      degree=r.get("degree", 0) or 0, sources=r.get("sources", 0) or 0)

    ENTITY_COLS = ("e.*, (SELECT count(*) FROM relations r WHERE r.src_id=e.id OR r.dst_id=e.id) AS degree, "
                   "(SELECT count(DISTINCT coalesce(ev.document_id::text, ev.url)) FROM evidence ev "
                   " LEFT JOIN relations r2 ON r2.id = ev.relation_id "
                   " WHERE ev.entity_id=e.id OR r2.src_id=e.id OR r2.dst_id=e.id) AS sources")

    # ── entities ──
    async def find(self, name: str, type: str | None = None) -> Entity | None:
        """Exact (case-insensitive) match on name or alias, optionally within a type."""
        name = _norm(name)
        async with self.db.acquire() as c:
            r = await c.fetchrow(
                f"SELECT {self.ENTITY_COLS} FROM entities e WHERE ($2::text IS NULL OR e.type=$2) AND "
                "(lower(e.name)=lower($1) OR lower($1) = ANY(SELECT lower(a) FROM unnest(e.aliases) a)) "
                "ORDER BY (lower(e.name)=lower($1)) DESC, e.id LIMIT 1", name, type)
            key = entity_key(name)
            if r is None and len(key) >= 4:
                r = await c.fetchrow(
                    f"SELECT {self.ENTITY_COLS} FROM entities e WHERE ($2::text IS NULL OR e.type=$2) AND "
                    "lower(regexp_replace(e.name, '[^a-zA-Z0-9]', '', 'g'))=$1 ORDER BY e.id LIMIT 1", key, type)
        return self._entity(r) if r else None

    async def get(self, entity_id: int) -> Entity | None:
        async with self.db.acquire() as c:
            r = await c.fetchrow(f"SELECT {self.ENTITY_COLS} FROM entities e WHERE e.id=$1", entity_id)
        return self._entity(r) if r else None

    async def resolve(self, ref: str | int, type: str | None = None) -> Entity | None:
        """An id, or a name/alias (preferring the given type, then any type)."""
        if isinstance(ref, int) or (isinstance(ref, str) and ref.strip().isdigit()):
            return await self.get(int(ref))
        return await self.find(str(ref), type) or (await self.find(str(ref)) if type else None)

    async def upsert(self, name: str, type: str = "concept", aliases: list[str] | None = None,
                     description: str = "", created_by: str = "you", attrs: dict | None = None) -> tuple[Entity, bool]:
        """Return (entity, created). Existing entities gain new aliases, and a description if they had none."""
        name = _norm(name)
        type = (type or "concept").strip().lower()
        if not name:
            raise ValueError("entity name is empty")
        aliases = [_norm(a) for a in (aliases or []) if _norm(a) and _norm(a).lower() != name.lower()]
        existing = await self.find(name, type)
        if existing is None:
            for a in aliases:
                existing = await self.find(a, type)
                if existing:
                    break
        async with self.db.acquire() as c:
            if existing:
                merged = _dedupe(existing.aliases + aliases + [name], exclude=existing.name)
                await c.execute(
                    "UPDATE entities SET aliases=$2, description=CASE WHEN description='' THEN $3 ELSE description END, "
                    "attrs = attrs || $4::jsonb, updated_at=now() WHERE id=$1",
                    existing.id, merged, description, json.dumps(attrs or {}))
                return await self.get(existing.id), False
            eid = await c.fetchval(
                "INSERT INTO entities(name,type,aliases,description,created_by,attrs) VALUES($1,$2,$3,$4,$5,$6::jsonb) "
                "RETURNING id", name, type, _dedupe(aliases, exclude=name), description, created_by,
                json.dumps(attrs or {}))
        return await self.get(eid), True

    async def update(self, entity_id: int, *, name: str | None = None, type: str | None = None,
                     description: str | None = None, add_aliases: list[str] | None = None,
                     attrs: dict | None = None, wikidata_id: str | None = None) -> Entity | None:
        e = await self.get(entity_id)
        if not e:
            return None
        aliases = _dedupe(e.aliases + [_norm(a) for a in (add_aliases or []) if _norm(a)], exclude=_norm(name or e.name))
        async with self.db.acquire() as c:
            await c.execute(
                "UPDATE entities SET name=coalesce($2,name), type=coalesce($3,type), description=coalesce($4,description), "
                "aliases=$5, attrs = attrs || $6::jsonb, wikidata_id=coalesce($7,wikidata_id), updated_at=now() WHERE id=$1",
                entity_id, _norm(name) if name else None, type, description, aliases, json.dumps(attrs or {}),
                wikidata_id)
        return await self.get(entity_id)

    async def delete(self, entity_id: int) -> bool:
        async with self.db.acquire() as c:
            return (await c.execute("DELETE FROM entities WHERE id=$1", entity_id)) == "DELETE 1"

    async def search(self, query: str = "", type: str | None = None, limit: int = 100) -> list[Entity]:
        q = _norm(query)
        async with self.db.acquire() as c:
            rows = await c.fetch(
                f"SELECT {self.ENTITY_COLS} FROM entities e WHERE ($2::text IS NULL OR e.type=$2) AND "
                "($1 = '' OR e.name ILIKE '%'||$1||'%' OR e.description ILIKE '%'||$1||'%' OR "
                " EXISTS (SELECT 1 FROM unnest(e.aliases) a WHERE a ILIKE '%'||$1||'%')) "
                "ORDER BY (lower(e.name)=lower($1)) DESC, degree DESC, e.name LIMIT $3", q, type, limit)
        return [self._entity(r) for r in rows]

    async def merge(self, keep_id: int, merge_id: int) -> Entity | None:
        """Fold merge_id into keep_id: relations and evidence move over, names become aliases."""
        if keep_id == merge_id:
            raise ValueError("cannot merge an entity into itself")
        keep, gone = await self.get(keep_id), await self.get(merge_id)
        if not keep or not gone:
            return None
        async with self.db.acquire() as c:
            async with c.transaction():
                # move relations, dropping ones that would duplicate an existing triple or become self-loops
                for col, other in (("src_id", "dst_id"), ("dst_id", "src_id")):
                    await c.execute(
                        f"UPDATE evidence ev SET relation_id = x.id FROM relations r, relations x "
                        f"WHERE ev.relation_id=r.id AND r.{col}=$2 AND x.{col}=$1 AND x.{other}=r.{other} "
                        f"AND x.rel=r.rel", keep_id, merge_id)
                    await c.execute(
                        f"DELETE FROM relations r WHERE r.{col}=$2 AND (r.{other}=$1 OR EXISTS (SELECT 1 FROM relations x "
                        f"WHERE x.{col}=$1 AND x.{other}=r.{other} AND x.rel=r.rel))", keep_id, merge_id)
                    await c.execute(f"UPDATE relations SET {col}=$1 WHERE {col}=$2", keep_id, merge_id)
                await c.execute("UPDATE evidence SET entity_id=$1 WHERE entity_id=$2", keep_id, merge_id)
                aliases = _dedupe(keep.aliases + [gone.name] + gone.aliases, exclude=keep.name)
                await c.execute(
                    "UPDATE entities SET aliases=$2, description=CASE WHEN description='' THEN $3 ELSE description END, "
                    "attrs = $4::jsonb || attrs, wikidata_id=coalesce(wikidata_id,$5), updated_at=now() WHERE id=$1",
                    keep_id, aliases, gone.description,
                    json.dumps(gone.attrs), gone.wikidata_id)
                await c.execute("DELETE FROM entities WHERE id=$1", merge_id)
        return await self.get(keep_id)

    # ── relations ──
    async def link(self, src_id: int, rel: str, dst_id: int, *, note: str = "", confidence: float | None = None,
                   date_from: str | None = None, date_to: str | None = None, created_by: str = "you") -> tuple[int, bool]:
        rel = rel.strip().lower().replace(" ", "_")
        if src_id == dst_id:
            raise ValueError("an entity cannot be linked to itself")
        async with self.db.acquire() as c:
            rid = await c.fetchval("SELECT id FROM relations WHERE src_id=$1 AND rel=$2 AND dst_id=$3", src_id, rel, dst_id)
            if rid:
                await c.execute(
                    "UPDATE relations SET note=CASE WHEN $2<>'' THEN $2 ELSE note END, confidence=coalesce($3,confidence), "
                    "date_from=coalesce($4,date_from), date_to=coalesce($5,date_to) WHERE id=$1",
                    rid, note, confidence, date_from, date_to)
                return rid, False
            rid = await c.fetchval(
                "INSERT INTO relations(src_id,rel,dst_id,note,confidence,date_from,date_to,created_by) "
                "VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id",
                src_id, rel, dst_id, note, confidence, date_from, date_to, created_by)
        return rid, True

    async def unlink(self, relation_id: int) -> bool:
        async with self.db.acquire() as c:
            return (await c.execute("DELETE FROM relations WHERE id=$1", relation_id)) == "DELETE 1"

    async def edges(self, entity_id: int, rel: str | None = None) -> list[Edge]:
        async with self.db.acquire() as c:
            rows = await c.fetch(
                "SELECT r.*, CASE WHEN r.src_id=$1 THEN 'out' ELSE 'in' END AS direction, o.id AS other_id, "
                "o.name AS other_name, o.type AS other_type, "
                "(SELECT count(*) FROM evidence ev WHERE ev.relation_id=r.id) AS sources "
                "FROM relations r JOIN entities o ON o.id = CASE WHEN r.src_id=$1 THEN r.dst_id ELSE r.src_id END "
                "WHERE (r.src_id=$1 OR r.dst_id=$1) AND ($2::text IS NULL OR r.rel=$2) "
                "ORDER BY r.rel, direction, o.name", entity_id, rel)
        return [Edge(id=r["id"], src_id=r["src_id"], rel=r["rel"], dst_id=r["dst_id"], other_id=r["other_id"],
                     other_name=r["other_name"], other_type=r["other_type"], direction=r["direction"],
                     note=r["note"], confidence=r["confidence"], date_from=r["date_from"], date_to=r["date_to"],
                     created_by=r["created_by"], sources=r["sources"]) for r in rows]

    async def neighbors(self, entity_id: int, depth: int = 1, limit: int = 200) -> dict[int, tuple[int, Edge | None]]:
        """{entity_id: (hops, edge that reached it)} breadth-first up to depth."""
        seen: dict[int, tuple[int, Edge | None]] = {entity_id: (0, None)}
        frontier = deque([entity_id])
        while frontier and len(seen) < limit:
            cur = frontier.popleft()
            hops = seen[cur][0]
            if hops >= depth:
                continue
            for e in await self.edges(cur):
                if e.other_id not in seen:
                    seen[e.other_id] = (hops + 1, e)
                    frontier.append(e.other_id)
        return seen

    async def path(self, a_id: int, b_id: int, max_depth: int = 5) -> list[Edge] | None:
        """Shortest undirected path as a list of edges, or None."""
        prev: dict[int, tuple[int, Edge] | None] = {a_id: None}
        frontier = deque([(a_id, 0)])
        while frontier:
            cur, d = frontier.popleft()
            if cur == b_id:
                break
            if d >= max_depth:
                continue
            for e in await self.edges(cur):
                if e.other_id not in prev:
                    prev[e.other_id] = (cur, e)
                    frontier.append((e.other_id, d + 1))
        if b_id not in prev:
            return None
        out: list[Edge] = []
        node = b_id
        while prev[node] is not None:
            parent, edge = prev[node]
            out.append(edge)
            node = parent
        return list(reversed(out))

    # ── evidence ──
    async def add_evidence(self, *, entity_id: int | None = None, relation_id: int | None = None,
                           document_id: int | None = None, page_idx: int | None = None,
                           annotation_id: int | None = None, quote: str = "", url: str | None = None,
                           created_by: str = "you") -> int:
        async with self.db.acquire() as c:
            dup = await c.fetchval(
                "SELECT id FROM evidence WHERE entity_id IS NOT DISTINCT FROM $1 AND relation_id IS NOT DISTINCT FROM $2 "
                "AND document_id IS NOT DISTINCT FROM $3 AND page_idx IS NOT DISTINCT FROM $4 AND quote=$5",
                entity_id, relation_id, document_id, page_idx, quote)
            if dup:
                return dup
            return await c.fetchval(
                "INSERT INTO evidence(entity_id,relation_id,document_id,page_idx,annotation_id,quote,url,created_by) "
                "VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id",
                entity_id, relation_id, document_id, page_idx, annotation_id, quote, url, created_by)

    async def evidence_around(self, entity_id: int) -> list[dict]:
        """Evidence on the entity and on every relation touching it, with the relation spelled out."""
        async with self.db.acquire() as c:
            rows = await c.fetch(
                "SELECT ev.*, d.title AS document_title, pg.label AS page_label, "
                "CASE WHEN ev.relation_id IS NULL THEN NULL ELSE s.name || ' ' || r.rel || ' ' || t.name END AS about "
                "FROM evidence ev LEFT JOIN relations r ON r.id=ev.relation_id "
                "LEFT JOIN entities s ON s.id=r.src_id LEFT JOIN entities t ON t.id=r.dst_id "
                "LEFT JOIN documents d ON d.id=ev.document_id "
                "LEFT JOIN doc_pages pg ON pg.document_id=ev.document_id AND pg.idx=ev.page_idx "
                "WHERE ev.entity_id=$1 OR r.src_id=$1 OR r.dst_id=$1 "
                "ORDER BY (ev.quote <> '') DESC, ev.document_id NULLS LAST, ev.page_idx", entity_id)
        return [dict(r) for r in rows]

    async def evidence_for(self, *, entity_id: int | None = None, relation_id: int | None = None) -> list[dict]:
        async with self.db.acquire() as c:
            rows = await c.fetch(
                "SELECT ev.*, d.title AS document_title, pg.label AS page_label FROM evidence ev "
                "LEFT JOIN documents d ON d.id=ev.document_id "
                "LEFT JOIN doc_pages pg ON pg.document_id=ev.document_id AND pg.idx=ev.page_idx "
                "WHERE ($1::int IS NOT NULL AND ev.entity_id=$1) OR ($2::int IS NOT NULL AND ev.relation_id=$2) "
                "ORDER BY ev.document_id NULLS LAST, ev.page_idx", entity_id, relation_id)
        return [dict(r) for r in rows]

    # ── cross-reference and timeline ──
    async def mentions(self, entity: Entity, limit: int = 50) -> list[dict]:
        """Pages in the library that mention the entity's name or an alias (case-insensitive, word-bounded)."""
        names = [n for n in [entity.name, *entity.aliases] if len(n) >= 3]
        if not names:
            return []
        import re
        pattern = r"\m(" + "|".join(re.escape(n) for n in names) + r")\M"
        async with self.db.acquire() as c:
            rows = await c.fetch(
                "SELECT pg.document_id, pg.idx, pg.label, d.title, "
                "substring(pg.text from greatest(1, position(lower($3) in lower(pg.text)) - 160) for 360) AS context, "
                "(SELECT count(*) FROM regexp_matches(pg.text, $1, 'gi')) AS hits "
                "FROM doc_pages pg JOIN documents d ON d.id=pg.document_id WHERE pg.text ~* $1 "
                "ORDER BY hits DESC, pg.document_id, pg.idx LIMIT $2", pattern, limit, entity.name)
        return [dict(r) for r in rows]

    async def timeline(self, entity_id: int | None = None, limit: int = 200) -> list[dict]:
        """Dated relations (and events with a date attribute), oldest first."""
        async with self.db.acquire() as c:
            rows = await c.fetch(
                "SELECT r.id, coalesce(r.date_from, r.date_to) AS date, r.date_to, s.name AS src, r.rel, d.name AS dst, "
                "r.note FROM relations r JOIN entities s ON s.id=r.src_id JOIN entities d ON d.id=r.dst_id "
                "WHERE coalesce(r.date_from, r.date_to) IS NOT NULL AND ($1::int IS NULL OR $1 IN (r.src_id, r.dst_id)) "
                "UNION ALL "
                "SELECT NULL, e.attrs->>'date', NULL, e.name, 'event', '', e.description FROM entities e "
                "WHERE e.attrs ? 'date' AND ($1::int IS NULL OR e.id=$1 OR EXISTS (SELECT 1 FROM relations r "
                "  WHERE (r.src_id=e.id AND r.dst_id=$1) OR (r.dst_id=e.id AND r.src_id=$1))) "
                "ORDER BY 2 LIMIT $2", entity_id, limit)
        return [dict(r) for r in rows]

    async def stats(self) -> dict[str, Any]:
        async with self.db.acquire() as c:
            r = await c.fetchrow("SELECT (SELECT count(*) FROM entities) AS entities, "
                                 "(SELECT count(*) FROM relations) AS relations, (SELECT count(*) FROM evidence) AS evidence")
            types = await c.fetch("SELECT type, count(*) AS n FROM entities GROUP BY type ORDER BY n DESC")
        return {**dict(r), "types": {t["type"]: t["n"] for t in types}}


def format_entity_card(e: Entity, edges: list[Edge], evidence: list[dict], *, markdown: bool = False) -> str:
    """A readable card: what the entity is, its links grouped by relation, and where it was read."""
    b = (lambda s: f"**{s}**") if markdown else (lambda s: s)
    lines = [f"{b(e.name)} [{e.type}] (entity {e.id})" + (f" · wikidata {e.wikidata_id}" if e.wikidata_id else "")]
    if e.aliases:
        lines.append("aka " + ", ".join(e.aliases))
    if e.description:
        lines.append(e.description)
    if e.attrs:
        lines.append(" · ".join(f"{k}: {v}" for k, v in e.attrs.items() if not isinstance(v, (dict, list)))[:400])
    if edges:
        lines.append("")
        lines.append(b(f"{len(edges)} links"))
        for ed in edges:
            arrow = f"—{ed.rel}→ {ed.other_name}" if ed.direction == "out" else f"←{ed.rel}— {ed.other_name}"
            extra = " ".join(x for x in (
                f"[{ed.date_from}{'–' + ed.date_to if ed.date_to else ''}]" if ed.date_from or ed.date_to else "",
                f"(p={ed.confidence:.2f})" if ed.confidence is not None else "",
                f"{ed.sources} src" if ed.sources else "", ed.note[:100]) if x)
            lines.append(f"  {arrow} ({ed.other_type}, entity {ed.other_id}, rel {ed.id}) {extra}".rstrip())
    if evidence:
        lines.append("")
        lines.append(b("evidence"))
        for ev in evidence[:20]:
            where = (f"p. {ev['page_label']}" if (ev.get("page_label") or "").isdigit() else ev.get("page_label")) or ""
            src = f"doc {ev['document_id']} {ev.get('document_title') or ''} {where}".strip() if ev.get("document_id") \
                else (ev.get("url") or "")
            quote = f' "{ev["quote"][:200]}"' if ev.get("quote") else ""
            about = f" [{ev['about']}]" if ev.get("about") else ""
            lines.append(f"  {src}{quote}{about}")
    return "\n".join(lines)
