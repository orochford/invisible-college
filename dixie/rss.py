"""RSS and Atom reader: subscribe to news feeds, read new items, keep the ones that matter in the library.

Feeds are checked on demand (`r` in the News tab, `/news refresh`, `dixie news refresh`) and on a schedule while
the app runs (each feed has its own interval; `dixie news refresh --due` does the same from cron). Conditional
requests (ETag / Last-Modified) keep checks cheap. Items are kept with read and starred flags; saving one fetches
the full article into the library like any other web page, tagged `news`. A feed can also save every new item
into a collection by itself (`--auto`).

Not the same as `watch` (dixie/feeds.py), which watches a release page for new files to download.
"""
from __future__ import annotations

import asyncio
import html
import re
from datetime import datetime, timedelta, timezone
from pathlib import Path
from xml.sax.saxutils import escape as xml_escape

LOCK_KEY = 0x0D1C5EE6           # pg advisory lock: one RSS refresh at a time per database
UA = "dixie-flatline/0.1 (personal research tool; RSS reader)"
FEED_TYPES = ("application/rss+xml", "application/atom+xml", "application/feed+json", "application/rdf+xml",
              "application/xml", "text/xml")


async def ensure_tables(repo) -> None:
    """Kept for callers: the tables are created by migrations (migrations/0001_baseline.sql), applied when the
    database is opened. Schema changes go in a new numbered migration, never here."""
    return None


# ------------------------------------------------------------------ text
_BLOCK = re.compile(r"(?i)<\s*(br|/p|/div|/li|/h[1-6]|/blockquote|/tr)\b[^>]*>")
_TAG = re.compile(r"<[^>]+>")
_DROP = re.compile(r"(?is)<(script|style|iframe)\b.*?</\1>")


def to_text(fragment: str | None) -> str:
    """Feed HTML to readable plain text, keeping paragraph breaks."""
    if not fragment:
        return ""
    s = _DROP.sub("", fragment)
    s = re.sub(r"(?i)<\s*li\b[^>]*>", "\n• ", s)
    s = _BLOCK.sub("\n", s)
    s = html.unescape(_TAG.sub("", s)).replace("\xa0", " ")
    lines = [" ".join(line.split()) for line in s.splitlines()]
    return re.sub(r"\n{3,}", "\n\n", "\n".join(lines)).strip()


def _when(entry) -> datetime | None:
    for key in ("published_parsed", "updated_parsed", "created_parsed"):
        t = entry.get(key)
        if t:
            try:
                return datetime(*t[:6], tzinfo=timezone.utc)
            except (TypeError, ValueError):
                continue
    return None


_IMG = re.compile(r"""(?is)<img\b[^>]*?\bsrc\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))""")


def _image_url(u) -> str | None:
    u = str(u or "").strip()
    if u.startswith("//"):
        u = "https:" + u
    return u if u.lower().startswith(("http://", "https://")) and len(u) <= 2000 else None


def item_image(entry) -> str | None:
    """The picture a feed gives for an entry (same order as internal/news/image.go): media:thumbnail, an image
    media:content, an image enclosure, the entry's own image, then the first <img src> in its content or summary
    HTML. Only absolute http(s) addresses; None when there is none (Google News items have none)."""
    cands = [t.get("url") for t in entry.get("media_thumbnail") or []]
    for m in entry.get("media_content") or []:
        typ, medium = (m.get("type") or "").lower(), (m.get("medium") or "").lower()
        if typ.startswith("image/") or medium == "image" or (not typ and not medium):
            cands.append(m.get("url"))
    cands += [e.get("href") for e in entry.get("enclosures") or [] if (e.get("type") or "").lower().startswith("image/")]
    if isinstance(entry.get("image"), dict):
        cands.append(entry["image"].get("href") or entry["image"].get("url"))
    for doc in [c.get("value", "") for c in entry.get("content") or []] + [entry.get("summary", "")]:
        m = _IMG.search(doc or "")
        if m:
            cands.append(html.unescape(m.group(1) or m.group(2) or m.group(3) or ""))
    return next((u for u in map(_image_url, cands) if u), None)


def parse_entries(parsed) -> list[dict]:
    """feedparser result -> item dicts (guid, title, link, author, published, summary, content, image)."""
    out = []
    for e in parsed.entries:
        link = e.get("link") or ""
        content = ""
        if e.get("content"):
            content = max((c.get("value", "") for c in e["content"]), key=len, default="")
        summary = to_text(e.get("summary", ""))
        content = to_text(content)
        if content and content[:200] == summary[:200] and len(content) <= len(summary):
            content = ""
        guid = e.get("id") or e.get("guid") or link or (e.get("title", "") + str(_when(e)))
        if not guid:
            continue
        out.append({"guid": guid[:2000], "title": to_text(e.get("title", ""))[:500] or "(untitled)",
                    "link": link or None, "author": (e.get("author") or None),
                    "published": _when(e), "summary": summary[:20000], "content": content[:200000],
                    "image": item_image(e)})
    return out


# --------------------------------------------------------------- fetching
async def _get(url: str, etag: str | None = None, modified: str | None = None):
    import httpx
    headers = {"User-Agent": UA, "Accept": "application/rss+xml, application/atom+xml, application/xml;q=0.9, "
                                         "text/xml;q=0.8, text/html;q=0.5, */*;q=0.1"}
    if etag:
        headers["If-None-Match"] = etag
    if modified:
        headers["If-Modified-Since"] = modified
    async with httpx.AsyncClient(follow_redirects=True, timeout=30, headers=headers) as client:
        return await client.get(url)


def _feed_links(page: str, base: str) -> list[str]:
    """<link rel="alternate" type="application/rss+xml" href=…> on an HTML page."""
    from urllib.parse import urljoin
    out = []
    for tag in re.findall(r"(?is)<link\b[^>]*>", page):
        attrs = {k.lower(): v for k, _, v in re.findall(r"""([a-zA-Z:-]+)\s*=\s*(["'])(.*?)\2""", tag)}
        if "alternate" in (attrs.get("rel") or "").lower() and (attrs.get("type") or "").lower() in FEED_TYPES \
                and attrs.get("href"):
            out.append(urljoin(base, html.unescape(attrs["href"])))
    return list(dict.fromkeys(out))


async def discover(url: str) -> tuple[str, object]:
    """A feed URL, or a web page that advertises one -> (feed URL, parsed feed)."""
    import feedparser
    r = await _get(url)
    r.raise_for_status()
    parsed = await asyncio.to_thread(feedparser.parse, r.content)
    if parsed.get("version") or (parsed.entries and parsed.feed.get("title")):
        return str(r.url), parsed
    for cand in _feed_links(r.text, str(r.url)):
        r2 = await _get(cand)
        if r2.status_code == 200:
            p2 = await asyncio.to_thread(feedparser.parse, r2.content)
            if p2.get("version") or p2.entries:
                return str(r2.url), p2
    for guess in ("feed", "rss", "feed.xml", "rss.xml", "atom.xml", "index.xml"):
        from urllib.parse import urljoin
        cand = urljoin(str(r.url).rstrip("/") + "/", guess)
        try:
            r2 = await _get(cand)
        except Exception:
            continue
        if r2.status_code == 200:
            p2 = await asyncio.to_thread(feedparser.parse, r2.content)
            if p2.get("version") and p2.entries:
                return str(r2.url), p2
    raise ValueError(f"no RSS or Atom feed found at {url}")


# ------------------------------------------------------------ feeds CRUD
async def subscribe(repo, url: str, folder: str = "", title: str | None = None, every_minutes: int = 60,
                    auto_collection: str | None = None, triage: bool = True) -> dict:
    """Subscribe to a feed (or the feed a page advertises) and store its current items."""
    await ensure_tables(repo)
    feed_url, parsed = await discover(url)
    name = title or to_text(parsed.feed.get("title", "")) or feed_url
    async with repo.db.acquire() as c:
        row = await c.fetchrow(
            "INSERT INTO rss_feeds(url,title,site,folder,every_minutes,auto_collection) VALUES($1,$2,$3,$4,$5,$6) "
            "ON CONFLICT(url) DO UPDATE SET title=EXCLUDED.title, folder=EXCLUDED.folder, "
            "every_minutes=EXCLUDED.every_minutes, auto_collection=EXCLUDED.auto_collection, enabled=true "
            "RETURNING *", feed_url, name[:300], parsed.feed.get("link"), folder.strip(), max(5, every_minutes),
            auto_collection)
    feed = dict(row)
    ids = await _store(repo, feed["id"], parse_entries(parsed))
    n = len(ids)
    feed["new_ids"] = ids
    async with repo.db.acquire() as c:
        await c.execute("UPDATE rss_feeds SET last_checked=now(), last_new=$2, last_error=NULL WHERE id=$1",
                        feed["id"], n)
    feed["new"] = n
    if triage and ids:
        from . import news_intel
        feed["triage"] = await news_intel.process_items(repo, ids)
    return feed


async def list_feeds(repo) -> list[dict]:
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        return [dict(r) for r in await c.fetch(
            "SELECT f.*, (SELECT count(*) FROM rss_items i WHERE i.feed_id=f.id AND NOT i.read) AS unread, "
            "(SELECT count(*) FROM rss_items i WHERE i.feed_id=f.id) AS items "
            "FROM rss_feeds f ORDER BY folder, lower(title)")]


async def find_feed(repo, key: str) -> dict | None:
    """A feed by id, exact title, URL, or unique title substring."""
    feeds = await list_feeds(repo)
    if key.isdigit():
        return next((f for f in feeds if f["id"] == int(key)), None)
    k = key.lower()
    exact = [f for f in feeds if f["title"].lower() == k or f["url"] == key]
    if exact:
        return exact[0]
    part = [f for f in feeds if k in f["title"].lower() or k in f["url"].lower()]
    return part[0] if len(part) == 1 else None


async def update_feed(repo, feed_id: int, **fields) -> None:
    allowed = {"title", "folder", "every_minutes", "enabled", "auto_collection"}
    sets = {k: v for k, v in fields.items() if k in allowed}
    if not sets:
        return
    cols = ", ".join(f"{k}=${i + 2}" for i, k in enumerate(sets))
    async with repo.db.acquire() as c:
        await c.execute(f"UPDATE rss_feeds SET {cols} WHERE id=$1", feed_id, *sets.values())


async def unsubscribe(repo, feed_id: int) -> bool:
    """Remove a feed and its items (saved articles stay in the library)."""
    async with repo.db.acquire() as c:
        return (await c.execute("DELETE FROM rss_feeds WHERE id=$1", feed_id)) == "DELETE 1"


def due(feed: dict, now: datetime | None = None) -> bool:
    now = now or datetime.now(timezone.utc)
    return feed["enabled"] and (feed["last_checked"] is None or
                                feed["last_checked"] + timedelta(minutes=feed["every_minutes"]) <= now)


# --------------------------------------------------------------- refresh
async def _store(repo, feed_id: int, items: list[dict]) -> list[int]:
    """Insert items not seen before; returns the new item ids."""
    if not items:
        return []
    async with repo.db.acquire() as c:
        rows = await c.fetch(
            "INSERT INTO rss_items(feed_id,guid,title,link,author,published,summary,content,image) "
            "SELECT $1, x.guid, x.title, x.link, x.author, x.published, x.summary, x.content, x.image "
            "FROM unnest($2::text[], $3::text[], $4::text[], $5::text[], $6::timestamptz[], $7::text[], $8::text[], "
            "$9::text[]) AS x(guid,title,link,author,published,summary,content,image) "
            "ON CONFLICT (feed_id, guid) DO NOTHING RETURNING id",
            feed_id, [i["guid"] for i in items], [i["title"] for i in items], [i["link"] for i in items],
            [i["author"] for i in items], [i["published"] for i in items], [i["summary"] for i in items],
            [i["content"] for i in items], [i.get("image") for i in items])
    return [r["id"] for r in rows]


async def refresh_feed(repo, feed: dict, rag=None, progress=None) -> dict:
    """Check one feed. Returns {new, saved, error}."""
    import feedparser
    try:
        r = await _get(feed["url"], feed.get("etag"), feed.get("modified"))
        if r.status_code == 304:
            async with repo.db.acquire() as c:
                await c.execute("UPDATE rss_feeds SET last_checked=now(), last_new=0, last_error=NULL WHERE id=$1",
                                feed["id"])
            return {"new": 0, "new_ids": []}
        r.raise_for_status()
        parsed = await asyncio.to_thread(feedparser.parse, r.content)
        if not parsed.get("version") and not parsed.entries:
            raise ValueError(f"not a feed any more (HTTP {r.status_code}, {r.headers.get('content-type', '?')})")
        items = parse_entries(parsed)
    except Exception as exc:
        err = f"{type(exc).__name__}: {exc}"[:500]
        async with repo.db.acquire() as c:
            await c.execute("UPDATE rss_feeds SET last_checked=now(), last_error=$2 WHERE id=$1", feed["id"], err)
        return {"new": 0, "new_ids": [], "error": err}
    ids = await _store(repo, feed["id"], items)
    n = len(ids)
    async with repo.db.acquire() as c:
        await c.execute("UPDATE rss_feeds SET last_checked=now(), last_new=$2, last_error=NULL, etag=$3, "
                        "modified=$4 WHERE id=$1", feed["id"], n, r.headers.get("etag"),
                        r.headers.get("last-modified"))
    saved = 0
    if n and feed.get("auto_collection") and rag is not None:
        async with repo.db.acquire() as c:
            ids = [x["id"] for x in await c.fetch(
                "SELECT id FROM rss_items WHERE feed_id=$1 AND document_id IS NULL "
                "ORDER BY id DESC LIMIT $2", feed["id"], n)]
        for item_id in ids:
            try:
                await save_item(repo, rag, item_id, feed["auto_collection"])
                saved += 1
            except Exception as exc:
                if progress:
                    await progress(f"[{feed['title']}] could not save item {item_id}: {type(exc).__name__}: {exc}")
    return {"new": n, "saved": saved, "new_ids": ids}


async def refresh(repo, rag=None, feed_ids: list[int] | None = None, only_due: bool = False,
                  progress=None, concurrency: int = 6, triage: bool = True) -> dict:
    """Refresh feeds (named, all enabled, or only those due), one refresher at a time per database. New items are
    scored for relevance, linked to graph entities and matched against the watchlist (news_intel) unless
    triage is off."""
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        if not await c.fetchval("SELECT pg_try_advisory_lock($1)", LOCK_KEY):
            if progress:
                await progress("another news refresh is running; skipped")
            return {"feeds": 0, "new": 0, "errors": [], "skipped": True}
        try:
            feeds = await list_feeds(repo)
            if feed_ids:
                feeds = [f for f in feeds if f["id"] in feed_ids]
            else:
                feeds = [f for f in feeds if f["enabled"] and (not only_due or due(f))]
            sem = asyncio.Semaphore(concurrency)

            async def one(f):
                async with sem:
                    return f, await refresh_feed(repo, f, rag, progress)

            results = await asyncio.gather(*(one(f) for f in feeds))
        finally:
            await c.execute("SELECT pg_advisory_unlock($1)", LOCK_KEY)
    errors = [(f["title"], r["error"]) for f, r in results if r.get("error")]
    out = {"feeds": len(feeds), "new": sum(r["new"] for _, r in results),
           "saved": sum(r.get("saved", 0) for _, r in results), "errors": errors,
           "by_feed": {f["title"]: r["new"] for f, r in results if r["new"]}, "hits": []}
    new_ids = [i for _, r in results for i in r.get("new_ids", [])]
    if new_ids and triage:
        from . import news_intel
        tri = await news_intel.process_items(repo, new_ids, progress=progress)
        out.update(scored=tri["scored"], linked=tri["linked"], hits=tri["hits"])
    if triage and rag is not None and not out.get("skipped"):
        # sightings in the relevant items: a few per refresh, the rest wait for the next one
        from . import news_sightings
        try:
            if await news_sightings.enabled(repo):
                out["sightings"] = await news_sightings.run(repo, rag, limit=news_sightings.PER_REFRESH,
                                                            progress=progress)
        except Exception as exc:
            out["sightings_error"] = f"{type(exc).__name__}: {exc}"
    if progress:
        await progress(describe_refresh(out))
    return out


def describe_refresh(res: dict) -> str:
    if res.get("skipped"):
        return "another news refresh is running"
    s = f"news: {res['feeds']} feed(s) checked, {res['new']} new item(s)"
    if res.get("saved"):
        s += f", {res['saved']} saved to the library"
    if res.get("by_feed"):
        s += " (" + ", ".join(f"{t} {n}" for t, n in sorted(res["by_feed"].items(), key=lambda x: -x[1])[:8]) + ")"
    if res.get("scored") is not None and res.get("new"):
        s += f"; {res['scored']} scored, {res.get('linked', 0)} entity link(s)"
    if res.get("hits"):
        s += f"; {len(res['hits'])} watchlist match(es)"
    sg = res.get("sightings") or {}
    if sg.get("rows"):
        s += f"; {sg['rows']} new sighting(s) from {sg['processed']} item(s)"
    if sg.get("queued"):
        s += f" ({sg['queued']} item(s) queued)"
    if res.get("sightings_error"):
        s += f"; sightings from news failed: {res['sightings_error'][:80]}"
    if res["errors"]:
        s += f"; {len(res['errors'])} failed: " + "; ".join(f"{t}: {e[:80]}" for t, e in res["errors"][:5])
    return s


# ------------------------------------------------------------------ items
async def list_items(repo, feed_id: int | None = None, folder: str | None = None, unread_only: bool = False,
                     starred: bool = False, query: str | None = None, since: datetime | None = None,
                     limit: int = 300, min_relevance: int | None = None, watched: bool = False,
                     entity_id: int | None = None) -> list[dict]:
    await ensure_tables(repo)
    where, args = [], []

    def arg(v):
        args.append(v)
        return f"${len(args)}"
    if feed_id is not None:
        where.append(f"i.feed_id={arg(feed_id)}")
    if folder is not None:
        where.append(f"f.folder={arg(folder)}")
    if unread_only:
        where.append("NOT i.read")
    if starred:
        where.append("i.starred")
    if since is not None:
        where.append(f"coalesce(i.published, i.created_at) >= {arg(since)}")
    if min_relevance is not None:
        where.append(f"coalesce(i.relevance, 3) >= {arg(min_relevance)}")      # unscored items stay visible
    if watched:
        where.append("EXISTS (SELECT 1 FROM news_watch_hits h WHERE h.item_id=i.id)")
    if entity_id is not None:
        where.append(f"EXISTS (SELECT 1 FROM rss_item_entities x WHERE x.item_id=i.id AND x.entity_id={arg(entity_id)})")
    if query:
        for w in query.split():
            p = arg(f"%{w}%")
            where.append(f"(i.title ILIKE {p} OR i.summary ILIKE {p} OR i.content ILIKE {p})")
    sql = ("SELECT i.*, f.title AS feed_title, f.folder FROM rss_items i JOIN rss_feeds f ON f.id=i.feed_id"
           + (" WHERE " + " AND ".join(where) if where else "")
           + f" ORDER BY coalesce(i.published, i.created_at) DESC, i.id DESC LIMIT {arg(limit)}")
    async with repo.db.acquire() as c:
        return [dict(r) for r in await c.fetch(sql, *args)]


async def get_item(repo, item_id: int) -> dict | None:
    async with repo.db.acquire() as c:
        r = await c.fetchrow("SELECT i.*, f.title AS feed_title, f.folder FROM rss_items i "
                             "JOIN rss_feeds f ON f.id=i.feed_id WHERE i.id=$1", item_id)
    return dict(r) if r else None


async def mark(repo, item_ids: list[int], read: bool | None = None, starred: bool | None = None) -> None:
    async with repo.db.acquire() as c:
        if read is not None:
            await c.execute("UPDATE rss_items SET read=$2 WHERE id=ANY($1::int[])", item_ids, read)
        if starred is not None:
            await c.execute("UPDATE rss_items SET starred=$2 WHERE id=ANY($1::int[])", item_ids, starred)


async def mark_all_read(repo, feed_id: int | None = None, folder: str | None = None) -> int:
    async with repo.db.acquire() as c:
        if feed_id is not None:
            res = await c.execute("UPDATE rss_items SET read=true WHERE feed_id=$1 AND NOT read", feed_id)
        elif folder is not None:
            res = await c.execute("UPDATE rss_items SET read=true WHERE NOT read AND feed_id IN "
                                  "(SELECT id FROM rss_feeds WHERE folder=$1)", folder)
        else:
            res = await c.execute("UPDATE rss_items SET read=true WHERE NOT read")
    return int(res.split()[-1])


async def save_item(repo, rag, item_id: int, collection: str | None = None, created_by: str = "you") -> int:
    """Fetch the item's full article into the library (tag `news` plus the feed's folder). Returns the doc id."""
    from .research import slugify
    item = await get_item(repo, item_id)
    if item is None:
        raise ValueError(f"no news item {item_id}")
    if item["document_id"]:
        return item["document_id"]
    if not item["link"]:
        raise ValueError("this item has no link to fetch")
    tags = ["news"] + ([slugify(item["folder"], 40)] if item["folder"] else [])
    coll_id = None
    if collection:
        coll_id = (await repo.ensure_collection(collection.strip())).id
    doc_id, _, _ = await rag.ingest_target(item["link"], tags, created_by, coll_id)
    if not doc_id:
        raise ValueError(f"nothing could be read from {item['link']}")
    async with repo.db.acquire() as c:
        await c.execute("UPDATE rss_items SET document_id=$2, read=true WHERE id=$1", item_id, doc_id)
    return doc_id


def item_text(item: dict, width: int | None = None) -> str:
    """The item as plain text for the preview pane and for agents."""
    when = item["published"].strftime("%Y-%m-%d %H:%M") if item.get("published") else "undated"
    head = [item["title"], f"{item['feed_title']} · {when}" + (f" · {item['author']}" if item.get("author") else "")]
    if item.get("link"):
        head.append(item["link"])
    if item.get("document_id"):
        head.append(f"saved as library doc {item['document_id']}")
    if item.get("relevance") is not None:
        head.append(f"relevance {item['relevance']}/3" + (f": {item['relevance_why']}" if item.get("relevance_why") else ""))
    body = item.get("content") or item.get("summary") or "(no text in the feed; save it to fetch the article)"
    return "\n".join(head) + "\n\n" + body


# ------------------------------------------------------------------- OPML
def read_opml(text: str) -> list[dict]:
    """OPML outlines -> [{url, title, folder}]. Nested outlines become folders."""
    import xml.etree.ElementTree as ET
    root = ET.fromstring(text)
    out: list[dict] = []

    def walk(node, folder: str) -> None:
        for o in node.findall("outline"):
            url = o.get("xmlUrl") or o.get("xmlurl")
            title = o.get("title") or o.get("text") or ""
            if url:
                out.append({"url": url, "title": title or None, "folder": folder})
            else:
                walk(o, title or folder)
    body = root.find("body")
    walk(body if body is not None else root, "")
    return out


async def import_opml(repo, path: Path, progress=None) -> dict:
    entries = read_opml(Path(path).expanduser().read_text(encoding="utf-8", errors="replace"))
    ok, failed = 0, []
    for e in entries:
        try:
            await subscribe(repo, e["url"], e["folder"], e["title"])
            ok += 1
        except Exception as exc:
            failed.append((e["url"], f"{type(exc).__name__}: {exc}"[:120]))
        if progress and (ok + len(failed)) % 10 == 0:
            await progress(f"OPML: {ok + len(failed)}/{len(entries)}")
    return {"subscribed": ok, "failed": failed, "total": len(entries)}


async def export_opml(repo) -> str:
    feeds = await list_feeds(repo)
    lines = ['<?xml version="1.0" encoding="UTF-8"?>', '<opml version="2.0">',
             f"<head><title>Dixie news feeds</title><dateCreated>{datetime.now(timezone.utc):%a, %d %b %Y %H:%M:%S} "
             "GMT</dateCreated></head>", "<body>"]
    by_folder: dict[str, list[dict]] = {}
    for f in feeds:
        by_folder.setdefault(f["folder"], []).append(f)

    def outline(f) -> str:
        t = xml_escape(f["title"], {'"': "&quot;"})
        return (f'<outline type="rss" text="{t}" title="{t}" xmlUrl="{xml_escape(f["url"], {chr(34): "&quot;"})}"'
                + (f' htmlUrl="{xml_escape(f["site"], {chr(34): "&quot;"})}"' if f.get("site") else "") + "/>")
    for folder, fs in sorted(by_folder.items()):
        if folder:
            fq = xml_escape(folder, {'"': "&quot;"})
            lines.append(f'<outline text="{fq}" title="{fq}">')
            lines += ["  " + outline(f) for f in fs]
            lines.append("</outline>")
        else:
            lines += [outline(f) for f in fs]
    lines += ["</body>", "</opml>"]
    return "\n".join(lines) + "\n"


def describe(feeds: list[dict]) -> str:
    if not feeds:
        return "no news feeds yet: `/news add <feed or site URL> [--folder NAME]`"
    lines, folder = [], None
    for f in feeds:
        if f["folder"] != folder:
            folder = f["folder"]
            lines.append(f"**{folder or 'no folder'}**")
        last = f["last_checked"].strftime("%m-%d %H:%M") if f["last_checked"] else "never"
        lines.append(f"- [{f['id']}] {f['title']} · {f['unread']} unread of {f['items']} · every "
                     f"{f['every_minutes']} min · checked {last}" + ("" if f["enabled"] else " · off")
                     + (f" · auto-saves to {f['auto_collection']}" if f.get("auto_collection") else "")
                     + (f"\n  error: {f['last_error']}" if f.get("last_error") else ""))
    return "\n".join(lines)
