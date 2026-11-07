"""News triage: score new RSS items for UAP relevance, link them to graph entities, and match a watchlist.

- Relevance: the 'small' model (GLM Flash) reads title and opening lines in batches and gives 0–3:
  3 central to UAP research (cases, disclosure, AARO, legislation, witnesses, analyses), 2 relevant,
  1 tangential (space, drones, defence, science with a UAP angle), 0 unrelated. With a one-line reason.
- Entities: names and aliases of well-connected graph entities (people, organisations, programmes, places,
  events, artifacts) found in the item's text, by exact phrase match (no model). Acronyms must appear in
  capitals.
- Watchlist: terms (words, phrases or entity names). An item matches when a term appears in it, or when a
  watched entity is linked to it. New matches are reported after each refresh (the app says so in chat).
"""
from __future__ import annotations

import asyncio
import re
import time

SCORE_PROMPT = """You triage news items for a research collection on UAP (UFOs, unidentified anomalous phenomena).
Score each item 0-3:
3 = central: UAP/UFO cases, sightings, videos, AARO, disclosure, UAP legislation or hearings, whistleblowers,
    government UAP programmes, scientific UAP studies, notable debunks
2 = relevant: substantial UAP content inside a broader story, UAP researchers or organisations, related FOIA
1 = tangential: drones, space, defence, astronomy or science with at most a passing UAP angle
0 = unrelated
Reply with JSON only: {{"scores": [{{"n": <item number>, "score": <0-3>, "why": "<at most 12 words>"}}]}}

Items:
{items}"""

LINK_TYPES = ("person", "org", "program", "place", "event", "artifact")
MIN_DEGREE = 3
GENERIC = {"ufo", "ufos", "uap", "uaps", "usa", "us", "u s", "the us", "america", "earth", "the government",
           "government", "military", "the military", "news", "today", "report", "the report", "congress members",
           "united states", "the united states", "u s government", "united states government", "twitter", "x",
           "facebook", "youtube", "the debrief", "new york", "the world"}
MAX_ALIASES = 60          # entities holding more names than this are catch-alls (graph-audit), not linked
_index: dict = {"at": 0.0, "phrases": {}, "acronyms": {}, "names": {}}
INDEX_TTL = 3600


async def _tables(repo) -> None:
    from .rss import ensure_tables as rss_tables
    await rss_tables(repo)      # creates the RSS tables, then calls ensure_tables below


async def ensure_tables(repo) -> None:
    async with repo.db.acquire() as c:
        await c.execute("""
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS relevance SMALLINT;
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS relevance_why TEXT;
            CREATE TABLE IF NOT EXISTS rss_item_entities (
                item_id INTEGER NOT NULL REFERENCES rss_items(id) ON DELETE CASCADE,
                entity_id INTEGER NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
                PRIMARY KEY (item_id, entity_id));
            CREATE INDEX IF NOT EXISTS rss_item_entities_entity ON rss_item_entities(entity_id);
            CREATE TABLE IF NOT EXISTS news_watch (
                id SERIAL PRIMARY KEY, term TEXT NOT NULL, entity_id INTEGER REFERENCES entities(id) ON DELETE SET NULL,
                created_at TIMESTAMPTZ NOT NULL DEFAULT now(), UNIQUE (term));
            CREATE TABLE IF NOT EXISTS news_watch_hits (
                watch_id INTEGER NOT NULL REFERENCES news_watch(id) ON DELETE CASCADE,
                item_id INTEGER NOT NULL REFERENCES rss_items(id) ON DELETE CASCADE,
                created_at TIMESTAMPTZ NOT NULL DEFAULT now(), PRIMARY KEY (watch_id, item_id));""")


def _norm(s: str) -> str:
    return " ".join(re.sub(r"[^\w]+", " ", s.lower()).split())


def _item_text(it: dict, limit: int = 20000) -> str:
    return f"{it.get('title') or ''}\n{it.get('summary') or ''}\n{it.get('content') or ''}"[:limit]


# ------------------------------------------------------------- relevance
async def score_items(repo, items: list[dict], model: str = "small", batch: int = 20, concurrency: int = 4) -> int:
    """Score items for UAP relevance and store it. Returns how many were scored."""
    from . import llm
    from .graph_tools import _json_object
    if not items:
        return 0
    ref = await llm.resolve(repo, model)
    sem = asyncio.Semaphore(concurrency)
    scored = 0

    async def one(chunk: list[dict]) -> None:
        nonlocal scored
        text = "\n\n".join(f"{n}. [{it.get('feed_title') or ''}] {it['title']}\n"
                           f"{' '.join((it.get('summary') or it.get('content') or '').split())[:500]}"
                           for n, it in enumerate(chunk, 1))
        async with sem:
            try:
                raw = await llm._retry(lambda: llm.complete(
                    ref, [{"role": "user", "content": SCORE_PROMPT.format(items=text)}], temperature=0,
                    max_tokens=3000, usage_meta=("news_score", None, None)), attempts=3, base=5)
                rows = _json_object(raw).get("scores") or []
            except Exception:
                return
        out = []
        for r in rows:
            try:
                n, s = int(r.get("n")), int(r.get("score"))
            except (TypeError, ValueError):
                continue
            if 1 <= n <= len(chunk) and 0 <= s <= 3:
                out.append((chunk[n - 1]["id"], s, str(r.get("why") or "")[:200]))
        if out:
            async with repo.db.acquire() as c:
                await c.executemany("UPDATE rss_items SET relevance=$2, relevance_why=$3 WHERE id=$1", out)
            scored += len(out)

    await asyncio.gather(*(one(items[i:i + batch]) for i in range(0, len(items), batch)))
    return scored


# ---------------------------------------------------------------- entities
async def _load_index(repo, force: bool = False) -> dict:
    key = getattr(repo.db, "dsn", None)
    if not force and _index["phrases"] and _index.get("db") == key and time.monotonic() - _index["at"] < INDEX_TTL:
        return _index
    async with repo.db.acquire() as c:
        rows = await c.fetch(
            "WITH deg AS (SELECT id, sum(n) AS n FROM ("
            "  SELECT src_id AS id, count(*) AS n FROM relations GROUP BY 1 UNION ALL "
            "  SELECT dst_id, count(*) FROM relations GROUP BY 1 UNION ALL "
            "  SELECT entity_id, count(*) FROM evidence WHERE entity_id IS NOT NULL GROUP BY 1) x GROUP BY id) "
            "SELECT e.id, e.name, e.aliases, e.type, deg.n FROM entities e JOIN deg ON deg.id=e.id "
            "WHERE e.type = ANY($1::text[]) AND deg.n >= $2 AND cardinality(e.aliases) <= $3",
            list(LINK_TYPES), MIN_DEGREE, MAX_ALIASES)
        # words the news itself uses in lowercase are ordinary words ("intelligence", "director"), not names
        ordinary: set[str] = set()
        for r2 in await c.fetch("SELECT title, summary, left(content, 5000) AS content FROM rss_items "
                                "ORDER BY id DESC LIMIT 5000"):
            ordinary.update(re.findall(r"(?<![\w.])([a-z]{3,})\b", f"{r2['title']} {r2['summary']} {r2['content']}"))
    phrases: dict[str, tuple[int, int]] = {}     # normalised phrase -> (entity id, degree)
    acronyms: dict[str, tuple[int, int]] = {}
    names: dict[int, str] = {}
    for r in rows:
        names[r["id"]] = r["name"]
        for nm in [r["name"], *(r["aliases"] or [])]:
            nm = (nm or "").strip()
            if not nm or len(nm) > 80:
                continue
            key = _norm(nm)
            if not key or key in GENERIC:
                continue
            if " " in key:
                caps = [w for w in re.findall(r"[A-Za-zÀ-ÿ'.-]+", nm)
                        if w[:1].isupper() and w.lower() not in ("the", "a", "an", "of", "and")]
                if len(key) < 6 or len(caps) < 2:      # proper names only: not "the object", "the authors"
                    continue
                if key not in phrases or phrases[key][1] < r["n"]:
                    phrases[key] = (r["id"], r["n"])
            elif re.fullmatch(r"[A-Z][A-Z0-9]{2,9}", nm) and key not in GENERIC:
                if nm not in acronyms or acronyms[nm][1] < r["n"]:
                    acronyms[nm] = (r["id"], r["n"])
            elif r["type"] == "place" and len(key) >= 6 and nm[:1].isupper() and key not in ordinary:
                # single distinctive place names (Roswell, Rendlesham): matched only when capitalised in text;
                # people need two names (first names alone match everyone called Robert)
                k = "^" + nm
                if k not in acronyms or acronyms[k][1] < r["n"]:
                    acronyms[k] = (r["id"], r["n"])
    _index.update(at=time.monotonic(), phrases=phrases, acronyms=acronyms, names=names, db=key)
    return _index


def find_entities(text: str, index: dict, max_words: int = 6) -> set[int]:
    toks = _norm(text).split()
    phrases = index["phrases"]
    found: set[int] = set()
    for i in range(len(toks)):
        for n in range(2, max_words + 1):
            if i + n > len(toks):
                break
            hit = phrases.get(" ".join(toks[i:i + n]))
            if hit:
                found.add(hit[0])
    acr = index["acronyms"]
    for w in set(re.findall(r"\b[A-Z][A-Za-z0-9]{2,}\b", text)):
        hit = acr.get(w) if w.isupper() else acr.get("^" + w)
        if hit:
            found.add(hit[0])
    return found


async def link_items(repo, items: list[dict]) -> int:
    """Link items to the graph entities named in them. Returns the number of links made."""
    if not items:
        return 0
    index = await _load_index(repo)
    pairs = [(it["id"], e) for it in items for e in find_entities(_item_text(it), index)]
    if not pairs:
        return 0
    async with repo.db.acquire() as c:
        # entities merged away since the index was built are skipped
        await c.execute("INSERT INTO rss_item_entities(item_id, entity_id) SELECT x.i, x.e FROM "
                        "unnest($1::int[], $2::int[]) AS x(i, e) JOIN entities en ON en.id = x.e ON CONFLICT DO NOTHING",
                        [i for i, _ in pairs], [e for _, e in pairs])
    return len(pairs)


# --------------------------------------------------------------- watchlist
async def add_watch(repo, term: str) -> dict:
    """Watch a word, phrase or entity name. Links to the best-connected entity of that name if there is one."""
    await _tables(repo)
    term = term.strip()
    if not term:
        raise ValueError("empty watch term")
    async with repo.db.acquire() as c:
        ent = await c.fetchval(
            "SELECT e.id FROM entities e WHERE lower(e.name)=lower($1) OR lower($1) = ANY("
            "SELECT lower(a) FROM unnest(e.aliases) a) ORDER BY (SELECT count(*) FROM relations r WHERE "
            "r.src_id=e.id OR r.dst_id=e.id) DESC LIMIT 1", term)
        row = await c.fetchrow("INSERT INTO news_watch(term, entity_id) VALUES($1,$2) ON CONFLICT(term) DO UPDATE "
                               "SET entity_id=EXCLUDED.entity_id RETURNING *", term, ent)
    w = dict(row)
    # match what's already there, quietly
    async with repo.db.acquire() as c:
        items = [dict(r) for r in await c.fetch("SELECT id, title, summary, content FROM rss_items")]
    await match_watch(repo, items, [w])
    return w


async def list_watch(repo) -> list[dict]:
    await _tables(repo)
    async with repo.db.acquire() as c:
        return [dict(r) for r in await c.fetch(
            "SELECT w.*, e.name AS entity_name, (SELECT count(*) FROM news_watch_hits h WHERE h.watch_id=w.id) AS hits "
            "FROM news_watch w LEFT JOIN entities e ON e.id=w.entity_id ORDER BY lower(w.term)")]


async def remove_watch(repo, key: str) -> bool:
    async with repo.db.acquire() as c:
        res = (await c.execute("DELETE FROM news_watch WHERE id=$1", int(key)) if key.isdigit()
               else await c.execute("DELETE FROM news_watch WHERE lower(term)=lower($1)", key))
    return res == "DELETE 1"


def _term_re(term: str) -> re.Pattern:
    words = [re.escape(w) for w in term.split()]
    return re.compile(r"(?<!\w)" + r"[\W_]+".join(words) + r"(?!\w)", re.I)


async def match_watch(repo, items: list[dict], watches: list[dict] | None = None) -> list[tuple[dict, dict]]:
    """Record watchlist hits for these items. Returns the new (watch, item) hits."""
    watches = watches if watches is not None else await list_watch(repo)
    if not watches or not items:
        return []
    ids = [it["id"] for it in items]
    async with repo.db.acquire() as c:
        linked = {}
        for r in await c.fetch("SELECT item_id, entity_id FROM rss_item_entities WHERE item_id = ANY($1::int[])", ids):
            linked.setdefault(r["item_id"], set()).add(r["entity_id"])
    hits = []
    for w in watches:
        rx = _term_re(w["term"])
        for it in items:
            if rx.search(_item_text(it)) or (w.get("entity_id") and w["entity_id"] in linked.get(it["id"], ())):
                hits.append((w, it))
    if not hits:
        return []
    async with repo.db.acquire() as c:
        new = await c.fetch(
            "INSERT INTO news_watch_hits(watch_id, item_id) SELECT * FROM unnest($1::int[], $2::int[]) "
            "ON CONFLICT DO NOTHING RETURNING watch_id, item_id",
            [w["id"] for w, _ in hits], [it["id"] for _, it in hits])
    fresh = {(r["watch_id"], r["item_id"]) for r in new}
    return [(w, it) for w, it in hits if (w["id"], it["id"]) in fresh]


# ------------------------------------------------------------------ driver
async def process_items(repo, item_ids: list[int], score: bool = True, progress=None) -> dict:
    """Score, link and watch-match these items (new ones from a refresh)."""
    await _tables(repo)
    if not item_ids:
        return {"scored": 0, "linked": 0, "hits": []}
    async with repo.db.acquire() as c:
        items = [dict(r) for r in await c.fetch(
            "SELECT i.id, i.title, i.summary, i.content, i.link, f.title AS feed_title FROM rss_items i "
            "JOIN rss_feeds f ON f.id=i.feed_id WHERE i.id = ANY($1::int[]) ORDER BY i.id", item_ids)]
    scored = 0
    if score:
        try:
            scored = await score_items(repo, items)
        except Exception as exc:
            if progress:
                await progress(f"news scoring failed: {type(exc).__name__}: {exc}")
    linked = await link_items(repo, items)
    hits = await match_watch(repo, items)
    return {"scored": scored, "linked": linked, "hits": hits}


async def backfill(repo, redo: bool = False, progress=None) -> dict:
    """Score and link every item not done yet (or all with redo)."""
    await _tables(repo)
    async with repo.db.acquire() as c:
        ids = [r["id"] for r in await c.fetch(
            "SELECT id FROM rss_items" + ("" if redo else " WHERE relevance IS NULL") + " ORDER BY id")]
    if progress:
        await progress(f"scoring and linking {len(ids)} item(s)…")
    res = {"scored": 0, "linked": 0, "hits": []}
    for i in range(0, len(ids), 200):
        r = await process_items(repo, ids[i:i + 200], progress=progress)
        res["scored"] += r["scored"]
        res["linked"] += r["linked"]
        res["hits"] += r["hits"]
    return res


async def relink_all(repo) -> int:
    """Rebuild every item's entity links (after the graph changed or the matching rules did)."""
    await _tables(repo)
    await _load_index(repo, force=True)
    async with repo.db.acquire() as c:
        await c.execute("DELETE FROM rss_item_entities")
        items = [dict(r) for r in await c.fetch("SELECT id, title, summary, content FROM rss_items")]
    return await link_items(repo, items)


async def entities_for(repo, item_id: int) -> list[dict]:
    async with repo.db.acquire() as c:
        return [dict(r) for r in await c.fetch(
            "SELECT e.id, e.name, e.type FROM rss_item_entities x JOIN entities e ON e.id=x.entity_id "
            "WHERE x.item_id=$1 ORDER BY e.type, e.name", item_id)]


async def watch_for(repo, item_id: int) -> list[str]:
    async with repo.db.acquire() as c:
        return [r["term"] for r in await c.fetch(
            "SELECT w.term FROM news_watch_hits h JOIN news_watch w ON w.id=h.watch_id WHERE h.item_id=$1", item_id)]


def describe_hits(hits: list[tuple[dict, dict]], limit: int = 12) -> str:
    by: dict[str, list[dict]] = {}
    for w, it in hits:
        by.setdefault(w["term"], []).append(it)
    lines = []
    for term, its in by.items():
        lines.append(f"- **{term}**: " + "; ".join(f"{it['title'][:90]} (item {it['id']})" for it in its[:limit]))
    return "\n".join(lines)
