"""One-off: fill rss_items.image (migrations/0003_news_images.sql) for items stored before feeds kept pictures.

Re-fetches each subscribed feed once (the reader's honest user agent, no conditional headers, no retries or ways
round a refusal), reads each entry's picture with rss.item_image, and sets `image` on the stored item with the same
feed and guid where it is still empty. Nothing else is written: no new items, no feed bookkeeping, no scoring.

    .venv/bin/python scripts/backfill_news_images.py --profile invisible-college [--dry-run]
"""
import argparse
import asyncio
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from dixie import rss  # noqa: E402
from dixie.db import Database  # noqa: E402
from dixie.profile import load_profile  # noqa: E402


async def backfill(db, dry_run: bool = False, progress=print) -> dict:
    import feedparser
    async with db.acquire() as c:
        feeds = [dict(r) for r in await c.fetch("SELECT id, title, url FROM rss_feeds ORDER BY id")]
    totals = {"feeds": len(feeds), "with_image": 0, "updated": 0, "failed": 0}
    for f in feeds:
        try:
            r = await rss._get(f["url"])
            r.raise_for_status()
            parsed = await asyncio.to_thread(feedparser.parse, r.content)
        except Exception as exc:
            totals["failed"] += 1
            progress(f"[{f['id']}] {f['title']}: fetch failed: {type(exc).__name__}: {str(exc)[:120]}")
            continue
        pics = {i["guid"]: i["image"] for i in rss.parse_entries(parsed) if i.get("image")}
        totals["with_image"] += len(pics)
        n = 0
        if pics and not dry_run:
            async with db.acquire() as c:
                res = await c.execute(
                    "UPDATE rss_items i SET image = x.image FROM unnest($2::text[], $3::text[]) AS x(guid, image) "
                    "WHERE i.feed_id = $1 AND i.guid = x.guid AND i.image IS NULL",
                    f["id"], list(pics), list(pics.values()))
            n = int(res.split()[-1])
        totals["updated"] += n
        progress(f"[{f['id']}] {f['title']}: {len(parsed.entries)} in the feed, {len(pics)} with a picture, "
                 f"{n} stored item(s) updated")
    return totals


async def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--profile", "-p")
    ap.add_argument("--dry-run", action="store_true", help="fetch and count, write nothing")
    a = ap.parse_args()
    db = Database(load_profile(a.profile).dsn)
    await db.connect()          # applies pending migrations, so the image column exists
    try:
        print(await backfill(db, a.dry_run))
    finally:
        await db.close()


if __name__ == "__main__":
    asyncio.run(main())
