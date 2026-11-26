"""New sightings from the news.

Relevant news items (relevance 2–3) are asked, in cheap batches, whether they report a specific sighting or
incident: a new one, a retelling of an older case, or neither (policy, hearings, opinion). Each item that does
is saved as a library document in the "News reports" collection (the full article when the site allows it,
otherwise the text the feed carried, marked as such), and the usual sightings extraction runs over it: same
model, same rules, the quote located on the page. Rows get source_class "news report" (or "news report
(retelling)" for older cases told again), then geocoding and the sky checks; the events grouping joins reports
of the same incident from several outlets on its next run.

Each item is processed once; processing it again replaces its rows. A refresh handles at most a few items and
leaves the rest queued for the next one.
"""
from __future__ import annotations

import json
from datetime import datetime, timezone

COLLECTION = "News reports"
SOURCE_CLASS = {"new": "news report", "retelling": "news report (retelling)"}
SETTING = "news_sightings"
PER_REFRESH = 5

CLASSIFY_PROMPT = """For each numbered news item, say whether it reports a specific UFO/UAP sighting or incident \
(something seen or detected at a particular time and place by particular witnesses or sensors).
- "new": it reports a sighting or incident that happened recently (this year or last), as news;
- "retelling": it recounts a specific older sighting or incident (a historical case, an anniversary, a new \
look at an old case);
- "none": anything else — policy, legislation, hearings, statements, disclosure debate, opinion, books, \
interviews about the subject in general, events, science without a specific sighting.

{items}

Reply with JSON only: {{"1": {{"kind": "new|retelling|none", "why": "<a few words>"}}, ...}}"""


async def ensure_tables(repo) -> None:
    from . import rss
    await rss.ensure_tables(repo)
    async with repo.db.acquire() as c:
        await c.execute("""
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS sighting_kind TEXT;
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS sighting_why TEXT;
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS sightings_doc INTEGER;
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS sightings_rows INTEGER;
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS sightings_text TEXT;
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS sightings_at TIMESTAMPTZ;
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS sightings_error TEXT;
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS resolved_link TEXT;""")


async def enabled(repo) -> bool:
    return (await repo.get_setting(SETTING, "on")) != "off"


def _item_text(it: dict, limit: int = 1500) -> str:
    from .rss import to_text
    body = to_text(it.get("content") or it.get("summary") or "")
    return f"{it['title']}\n{body[:limit]}"


async def classify(repo, items: list[dict], model: str = "small", batch: int = 10) -> int:
    """Ask, in batches, which items report a sighting; store kind and reason on each. Returns how many were
    answered. Items the model didn't answer stay unclassified (asked again next time)."""
    from . import llm
    from .graph_tools import _json_object
    if not items:
        return 0
    ref = await llm.resolve(repo, model)
    answered = 0
    for i in range(0, len(items), batch):
        chunk = items[i:i + batch]
        prompt = CLASSIFY_PROMPT.format(items="\n\n".join(f"{n}. {_item_text(it)}" for n, it in enumerate(chunk, 1)))
        raw = await llm._retry(lambda: llm.complete(
            ref, [{"role": "user", "content": prompt}], temperature=0, max_tokens=8000,
            usage_meta=("news_sightings", None, None)), attempts=3, base=10)
        try:
            ans = _json_object(raw) if raw and raw.strip() else {}
        except Exception:
            ans = {}
        async with repo.db.acquire() as c:
            for n, it in enumerate(chunk, 1):
                a = ans.get(str(n))
                kind = (a.get("kind") if isinstance(a, dict) else None) or ""
                kind = kind.strip().lower()
                if kind not in ("new", "retelling", "none"):
                    continue
                await c.execute("UPDATE rss_items SET sighting_kind=$2, sighting_why=$3 WHERE id=$1", it["id"], kind,
                                str(a.get("why") or "")[:300])
                answered += 1
    return answered


def _is_aggregator(link: str | None) -> bool:
    """Google News links go to a redirect page we can't read through; the article itself is elsewhere."""
    return bool(link) and "news.google.com/" in link


def _title_key(title: str, aggregated: bool) -> str:
    """Titles compared loosely: Google News appends ' - Outlet'; case, punctuation and spacing ignored."""
    import re
    t = title or ""
    if aggregated and " - " in t:
        t = t.rsplit(" - ", 1)[0]
    return re.sub(r"[^a-z0-9]+", "", t.lower())


async def resolve_aggregator(link: str) -> str | None:
    """The publisher's URL behind a Google News link, the way the Google News page itself finds it: the page
    carries the article id, a timestamp and a signature, and its script asks Google's batchexecute endpoint for
    the URL. Honest User-Agent; None when Google doesn't answer or the page has changed."""
    import json
    import re
    from urllib.parse import quote

    import httpx
    from .rss import UA
    async with httpx.AsyncClient(timeout=30, headers={"User-Agent": UA}) as client:
        # follow redirects by hand without keeping cookies: Google's consent step sends a client that holds no
        # cookies straight back to the page (as for curl); we accept nothing and store nothing
        url = link
        for _ in range(6):
            client.cookies.clear()
            r = await client.get(url)
            if r.status_code in (301, 302, 303, 307, 308) and r.headers.get("location"):
                url = str(r.url.join(r.headers["location"]))
                continue
            break
        if r.status_code != 200 or "news.google.com" not in str(r.url):
            return None
        m = {k: re.search(rf'data-n-a-{k}="([^"]+)"', r.text) for k in ("id", "ts", "sg")}
        if not all(m.values()):
            return None
        gid, ts, sg = (m[k].group(1) for k in ("id", "ts", "sg"))
        inner = (f'["garturlreq",[["X","X",["X","X"],null,null,1,1,"US:en",null,1,null,null,null,null,null,0,1],'
                 f'"X","X",1,[1,1,1],1,1,null,0,0,null,0],"{gid}",{ts},"{sg}"]')
        client.cookies.clear()
        r = await client.post("https://news.google.com/_/DotsSplashUi/data/batchexecute",
                              content="f.req=" + quote(json.dumps([[["Fbv4je", inner]]])),
                              headers={"Content-Type": "application/x-www-form-urlencoded;charset=UTF-8"})
        if r.status_code != 200:
            return None
        try:
            parts = json.loads(r.text.split("\n\n", 1)[1])[:-2]
            url = json.loads(parts[0][2])[1]
        except (IndexError, ValueError, TypeError):
            return None
    return url if isinstance(url, str) and url.startswith("http") and "news.google.com" not in url else None


async def _twin(repo, it: dict) -> dict | None:
    """The same article as carried by one of our direct feeds (same title, a link that isn't Google News)."""
    key = _title_key(it.get("title") or "", True)
    if len(key) < 20:                       # too short to match safely
        return None
    async with repo.db.acquire() as c:
        rows = await c.fetch(ITEM_COLS + "WHERE i.id <> $1 AND i.link NOT LIKE '%news.google.com/%' "
                             "AND lower(regexp_replace(i.title, '[^a-zA-Z0-9]+', '', 'g')) = $2 "
                             "ORDER BY i.id LIMIT 1", it["id"], key)
    return dict(rows[0]) if rows else None


async def _document(repo, rag, it: dict) -> tuple[int, str]:
    """The item as a library document in News reports: the article if it can be fetched, else the feed's text.
    A Google News item uses the same article from a direct feed when we have one.
    Returns (doc_id, 'article' | 'feed text' [+ ' via <feed>'])."""
    from . import rss
    from .rss import to_text
    if _is_aggregator(it.get("link")):
        twin = await _twin(repo, it)
        if twin:
            doc, how = await _document(repo, rag, twin)
            return doc, f"{how} via {twin.get('feed_title') or 'direct feed'}"
        real = it.get("resolved_link")
        if not real:
            try:
                real = await resolve_aggregator(it["link"])
            except Exception:
                real = None
            if real:
                async with repo.db.acquire() as c:
                    await c.execute("UPDATE rss_items SET resolved_link=$2 WHERE id=$1", it["id"], real)
        if real:                    # the publisher's page; if it refuses us, fall through to the feed's text
            coll = await repo.ensure_collection(COLLECTION, "records")
            try:
                doc, _, _ = await rag.ingest_target(real, ["news"], "news sightings", coll.id)
            except Exception:
                doc = None
            if doc:
                async with repo.db.acquire() as c:
                    await c.execute("UPDATE rss_items SET document_id=$2 WHERE id=$1", it["id"], doc)
                return doc, "article (publisher link behind Google News)"
    coll = await repo.ensure_collection(COLLECTION, "records", description=(
        "Sightings reported in news items the news reader found relevant: one document per article, with the "
        "sightings extracted from it. Reports, not investigations."), source_url=None)
    if it.get("document_id"):
        async with repo.db.acquire() as c:
            still = await c.fetchval("SELECT 1 FROM documents WHERE id=$1", it["document_id"])
            if still:
                await c.execute("UPDATE documents SET collection_id=$2 WHERE id=$1 AND collection_id IS NULL",
                                it["document_id"], coll.id)
                return it["document_id"], "article"
            # the saved copy was deleted from the library: forget it and fetch again
            await c.execute("UPDATE rss_items SET document_id=NULL WHERE id=$1", it["id"])
        it = {**it, "document_id": None}
    try:
        doc = await rss.save_item(repo, rag, it["id"], COLLECTION, created_by="news sightings")
        return doc, "article"
    except Exception:
        pass                      # blocked, paywalled or gone: keep to what the feed itself carried
    text = to_text(it.get("content") or it.get("summary") or "")
    if not text.strip():
        raise ValueError("the article could not be fetched and the feed carried no text")
    published = it["published"].strftime("%Y-%m-%d") if it.get("published") else "undated"
    body = (f"{it['title']}\n{it.get('feed_title') or ''} · {published}\n{it.get('link') or ''}\n"
            f"(text as carried by the feed; the article itself could not be fetched)\n\n{text}")
    doc, _ = await rag.ingest_text_id(it["title"], f"rss-item://{it['id']}", body, ["news", "feed-text"],
                                      "news sightings", kind="text")
    async with repo.db.acquire() as c:
        await c.execute("UPDATE documents SET collection_id=$2, url=$3 WHERE id=$1", doc, coll.id, it.get("link"))
        await c.execute("UPDATE rss_items SET document_id=$2 WHERE id=$1", it["id"], doc)
    return doc, "feed text"


async def process_item(repo, rag, it: dict, model: str = "small") -> dict:
    """Save the item as a document and extract its sightings (replacing any earlier ones)."""
    from .sightings import extract_document
    now = datetime.now(timezone.utc)
    try:
        doc, how = await _document(repo, rag, it)
        for attempt in range(2):            # another job writing at the same moment can deadlock us once
            try:
                rows, _, errors = await extract_document(repo, doc, model=model)
                break
            except Exception as exc:
                if attempt or "Deadlock" not in type(exc).__name__:
                    raise
        if errors and not rows:
            raise RuntimeError("; ".join(errors)[:300])
    except Exception as exc:
        async with repo.db.acquire() as c:
            await c.execute("UPDATE rss_items SET sightings_at=$2, sightings_error=$3, sightings_rows=0 WHERE id=$1",
                            it["id"], now, f"{type(exc).__name__}: {exc}"[:400])
        return {"item": it["id"], "rows": 0, "error": f"{type(exc).__name__}: {exc}"}
    async with repo.db.acquire() as c:
        await c.execute("UPDATE sightings SET source_class=$2 WHERE document_id=$1", doc,
                        SOURCE_CLASS.get(it.get("sighting_kind") or "new", "news report"))
        await c.execute("UPDATE rss_items SET sightings_doc=$2, sightings_rows=$3, sightings_text=$4, "
                        "sightings_at=$5, sightings_error=NULL WHERE id=$1", it["id"], doc, rows, how, now)
        found = [dict(r) for r in await c.fetch(
            "SELECT id, date, location, country, summary FROM sightings WHERE document_id=$1 ORDER BY id", doc)]
    return {"item": it["id"], "title": it["title"], "doc": doc, "rows": rows, "text": how, "sightings": found}


ITEM_COLS = ("SELECT i.id, i.title, i.summary, i.content, i.link, i.resolved_link, i.published, i.document_id, i.relevance, "
             "i.sighting_kind, f.title AS feed_title FROM rss_items i JOIN rss_feeds f ON f.id=i.feed_id ")


async def run(repo, rag, item_ids: list[int] | None = None, limit: int = PER_REFRESH, redo: bool = False,
              model: str = "small", min_relevance: int = 2, progress=None, place: bool = True) -> dict:
    """Classify relevant items not asked yet, then process up to `limit` sighting items not done yet (oldest
    first; the rest wait for the next run). With item_ids, only those items; with redo, process them again."""
    async def say(m):
        if progress:
            await progress(m)
    await ensure_tables(repo)
    where = "i.relevance >= $1" + (" AND i.id = ANY($2::int[])" if item_ids else "")
    args = [min_relevance] + ([item_ids] if item_ids else [])
    async with repo.db.acquire() as c:
        ask = [dict(r) for r in await c.fetch(
            ITEM_COLS + f"WHERE {where} AND (i.sighting_kind IS NULL{' OR true' if redo and item_ids else ''}) "
            "ORDER BY i.published NULLS LAST, i.id", *args)]
    if ask:
        n = await classify(repo, ask, model)
        await say(f"news sightings: {n} of {len(ask)} relevant item(s) classified")
    async with repo.db.acquire() as c:
        todo = [dict(r) for r in await c.fetch(
            ITEM_COLS + f"WHERE {where} AND i.sighting_kind IN ('new','retelling')"
            + ("" if redo else " AND i.sightings_at IS NULL") + " ORDER BY i.published NULLS LAST, i.id", *args)]
        waiting = len(todo)
    todo = todo[:limit] if limit else todo
    results = []
    for k, it in enumerate(todo, 1):
        r = await process_item(repo, rag, it, model)
        results.append(r)
        await say(f"  [{k}/{len(todo)}] {it['title'][:70]}: " + (f"{r['rows']} sighting(s) ({r['text']})"
                                                                  if not r.get("error") else f"failed: {r['error'][:120]}"))
    new_rows = sum(r["rows"] for r in results)
    placed = None
    if place and new_rows:
        placed = await place_rows(repo, progress)
    return {"classified": len(ask), "processed": len(results), "rows": new_rows,
            "queued": max(0, waiting - len(todo)), "results": results, "placed": placed}


async def place_rows(repo, progress=None) -> dict:
    """Geocode and sky-check the collection's new rows (the checks skip rows already done)."""
    from .geocode import geocode_sightings
    from .skycheck import run_sky_checks
    from .skycontext import CHECKS, run_context
    out = {}
    try:
        out["geocode"] = await geocode_sightings(repo, COLLECTION)
        out["sky"] = await run_sky_checks(repo, COLLECTION)
        out["context"] = (await run_context(repo, CHECKS, False, COLLECTION)).get("done")
        from .families import assign_new
        out["families"] = (await assign_new(repo)).get("assigned")
    except Exception as exc:              # placing is a follow-up; the rows are stored either way
        out["error"] = f"{type(exc).__name__}: {exc}"
        if progress:
            await progress(f"news sightings: placing the new rows failed: {out['error']}")
    return out


def describe(res: dict, limit: int = 10) -> str:
    """One short line per new sighting, for the chat."""
    lines = []
    for r in res.get("results", []):
        for s in r.get("sightings", [])[:3]:
            where = ", ".join(x for x in (s.get("location"), s.get("country")) if x) or "place not given"
            lines.append(f"- {s.get('date') or 'undated'} · {where} · {(s.get('summary') or '')[:90]} "
                         f"(sighting {s['id']}, from “{r['title'][:60]}”)")
    more = len(lines) - limit
    return "\n".join(lines[:limit]) + (f"\n- … and {more} more" if more > 0 else "")


async def for_item(repo, item_id: int) -> list[dict]:
    """The sightings extracted from one news item (for the News tab and the /news page)."""
    async with repo.db.acquire() as c:
        has = await c.fetchval("SELECT 1 FROM information_schema.columns WHERE table_name='rss_items' "
                               "AND column_name='sightings_doc'")
        if not has:
            return []
        doc = await c.fetchval("SELECT sightings_doc FROM rss_items WHERE id=$1", item_id)
        if not doc:
            return []
        return [dict(r) for r in await c.fetch(
            "SELECT id, date, location, country, summary FROM sightings WHERE document_id=$1 ORDER BY id", doc)]


def summary_json(res: dict) -> str:
    return json.dumps({k: v for k, v in res.items() if k != "results"}, default=str)
