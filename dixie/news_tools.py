"""Agent tools for the RSS reader: search news items, subscribe to feeds, save an item into the library."""
from __future__ import annotations

from datetime import datetime, timedelta, timezone

from . import rss
from .tools import ToolContext, ToolError, tool, truncate


@tool("news_search", "Search the news items from subscribed RSS/Atom feeds (newest first). Filter by words, "
      "feed, folder, unread, or the last N days. With no filters, lists the newest items. Use news_save to pull "
      "an item's full article into the library before quoting it.",
      {"query": {"type": "string", "description": "Words in the title or text"},
       "feed": {"type": "string", "description": "Feed id or title"},
       "folder": {"type": "string"}, "unread_only": {"type": "boolean"},
       "days": {"type": "integer", "description": "Only items from the last N days"},
       "limit": {"type": "integer", "description": "Default 20, max 100"},
       "full": {"type": "boolean", "description": "Include each item's text from the feed (default: titles and "
                                                  "the first lines)"},
       "min_relevance": {"type": "integer", "description": "UAP relevance 0-3 scored on arrival (3 central, 2 "
                                                           "relevant, 1 tangential); 2 skips off-topic items"},
       "entity_id": {"type": "integer", "description": "Only items that name this graph entity"},
       "watchlist": {"type": "boolean", "description": "Only items matching the watchlist"}},
      summary_keys=("query", "feed", "days", "min_relevance"))
async def news_search(ctx: ToolContext, query: str | None = None, feed: str | None = None, folder: str | None = None,
                      unread_only: bool = False, days: int | None = None, limit: int = 20, full: bool = False,
                      min_relevance: int | None = None, entity_id: int | None = None, watchlist: bool = False) -> str:
    feed_id = None
    if feed:
        f = await rss.find_feed(ctx.repo, feed)
        if not f:
            raise ToolError(f"no feed '{feed}' (news_feeds lists them)")
        feed_id = f["id"]
    since = datetime.now(timezone.utc) - timedelta(days=days) if days else None
    items = await rss.list_items(ctx.repo, feed_id=feed_id, folder=folder, unread_only=unread_only, query=query,
                                 since=since, limit=min(max(1, limit), 100), min_relevance=min_relevance,
                                 entity_id=entity_id, watched=watchlist)
    if not items:
        return "no news items match" + ("" if await rss.list_feeds(ctx.repo) else " (no feeds subscribed yet)")
    out = []
    for i in items:
        when = (i["published"] or i["created_at"]).strftime("%Y-%m-%d %H:%M")
        text = i["content"] or i["summary"]
        body = text if full else " ".join(text.split())[:280]
        rel = "" if i.get("relevance") is None else f" · relevance {i['relevance']}/3"
        out.append(f"[item {i['id']}] {i['title']}\n  {i['feed_title']} · {when}{rel}"
                   + (f" · {i['link']}" if i["link"] else "")
                   + (f" · library doc {i['document_id']}" if i["document_id"] else "")
                   + (f"\n  {body}" if body else ""))
    return truncate(f"{len(items)} item(s):\n\n" + "\n\n".join(out))


@tool("news_feeds", "List the subscribed RSS/Atom news feeds with unread counts and errors.", {})
async def news_feeds(ctx: ToolContext) -> str:
    return rss.describe(await rss.list_feeds(ctx.repo))


@tool("news_subscribe", "Subscribe to an RSS/Atom feed. Give the feed URL or a site's page; the feed the page "
      "advertises is found. Stores the current items.",
      {"url": {"type": "string"}, "folder": {"type": "string", "description": "Folder to file it under"},
       "every_minutes": {"type": "integer", "description": "Minutes between checks (default 60)"}},
      ["url"], summary_keys=("url", "folder"))
async def news_subscribe(ctx: ToolContext, url: str, folder: str = "", every_minutes: int = 60) -> str:
    if not url.startswith(("http://", "https://")):
        raise ToolError("only http(s) URLs")
    try:
        f = await rss.subscribe(ctx.repo, url, folder, every_minutes=every_minutes)
    except Exception as exc:
        raise ToolError(f"{type(exc).__name__}: {exc}")
    return f"subscribed to [{f['id']}] {f['title']} ({f['url']}): {f['new']} item(s) stored"


@tool("news_refresh", "Check subscribed news feeds for new items now (all, or one feed).",
      {"feed": {"type": "string", "description": "Feed id or title (default all)"}}, summary_keys=("feed",))
async def news_refresh(ctx: ToolContext, feed: str | None = None) -> str:
    ids = None
    if feed:
        f = await rss.find_feed(ctx.repo, feed)
        if not f:
            raise ToolError(f"no feed '{feed}'")
        ids = [f["id"]]
    return rss.describe_refresh(await rss.refresh(ctx.repo, ctx.rag, ids))


@tool("news_save", "Fetch a news item's full article into the library (tagged news), so it can be read with "
      "read_pages, searched and cited. Returns the document id.",
      {"item_id": {"type": "integer"}, "collection": {"type": "string", "description": "Collection to put it in"}},
      ["item_id"], summary_keys=("item_id", "collection"))
async def news_save(ctx: ToolContext, item_id: int, collection: str | None = None) -> str:
    if ctx.rag is None:
        raise ToolError("knowledge base unavailable")
    try:
        doc_id = await rss.save_item(ctx.repo, ctx.rag, item_id, collection, ctx.agent.name)
    except ValueError as exc:
        raise ToolError(str(exc))
    return f"item {item_id} saved as library doc {doc_id}; read_pages(document_id={doc_id}) reads it"


@tool("news_watch", "The news watchlist: terms (words, phrases, names) whose new matches are announced in chat. "
      "action list (default), add or remove.",
      {"action": {"type": "string", "enum": ["list", "add", "remove"]},
       "term": {"type": "string", "description": "add: the term · remove: the term or its id"}},
      summary_keys=("action", "term"))
async def news_watch(ctx: ToolContext, action: str = "list", term: str | None = None) -> str:
    from . import news_intel
    if action == "add":
        if not term:
            raise ToolError("give a term")
        w = await news_intel.add_watch(ctx.repo, term)
        note = f" (linked to graph entity {w['entity_id']})" if w.get("entity_id") else ""
        head = f"watching '{w['term']}'{note}\n"
    elif action == "remove":
        if not term or not await news_intel.remove_watch(ctx.repo, term):
            raise ToolError(f"no watch '{term}'")
        head = f"removed '{term}'\n"
    else:
        head = ""
    ws = await news_intel.list_watch(ctx.repo)
    return head + ("\n".join(f"- [{w['id']}] {w['term']} · {w['hits']} match(es)" for w in ws) or "watchlist empty")
