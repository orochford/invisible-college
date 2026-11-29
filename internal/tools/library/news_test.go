package library

import "testing"

func seedNews(t *testing.T, d *tdb) {
	t.Helper()
	d.exec(t, `INSERT INTO rss_feeds(id, url, title, site, folder, every_minutes, enabled, auto_collection, last_checked, last_error) VALUES
		(1, 'https://ex.org/uap.xml', 'UAP News', 'https://ex.org', 'UFO', 30, true, 'News shelf', '2026-11-20 08:05:00+00', NULL),
		(2, 'https://ex.net/feed', 'Skeptic Weekly', NULL, '', 60, false, NULL, NULL, 'HTTP 500'),
		(3, 'https://ex.com/rss', 'UAP Digest', NULL, 'UFO', 120, true, NULL, NULL, NULL)`)
	d.exec(t, `INSERT INTO rss_items(id, feed_id, guid, title, link, published, summary, content, read, document_id, relevance, created_at) VALUES
		(1, 1, 'a', 'Grusch hearing announced', 'https://ex.org/1', now() - interval '1 day', 'The House Oversight   Committee will hear Grusch.', '', false, NULL, 3, now()),
		(2, 1, 'b', 'Budapest disc revisited', NULL, NULL, 'short', 'A long article about the bright disc over Budapest in 1962. ' || repeat('More text. ', 40), true, 2, 2, now() - interval '30 days'),
		(3, 2, 'c', 'Balloon explains it', 'https://ex.net/3', '2026-01-01 10:00:00+00', 'Skeptics say balloon.', '', false, NULL, NULL, now()),
		(4, 3, 'd', 'Off topic: cats', 'https://ex.com/4', now() - interval '2 hours', '', '', false, NULL, 0, now())`)
	d.exec(t, `INSERT INTO rss_item_entities(item_id, entity_id) VALUES (2, 5)`)
	d.exec(t, `INSERT INTO news_watch(id, term, entity_id) VALUES (1, 'Grusch', NULL)`)
	d.exec(t, `SELECT setval('news_watch_id_seq', 10)`)
	d.exec(t, `INSERT INTO news_watch_hits(watch_id, item_id) VALUES (1, 1)`)
}

func TestNewsParity(t *testing.T) {
	seed := func(d *tdb) {
		seedLibrary(t, d)
		seedGraph(t, d)
		seedNews(t, d)
	}
	reads := []tcall{
		call("news_feeds", ""),
		call("news_search", ""),
		call("news_search", `{"query": "disc budapest", "full": true}`),
		call("news_search", `{"feed": "uap news", "limit": 1}`),
		call("news_search", `{"feed": "UAP"}`),
		call("news_search", `{"feed": "3"}`),
		call("news_search", `{"folder": "", "unread_only": true}`),
		call("news_search", `{"days": 7, "min_relevance": 2}`),
		call("news_search", `{"entity_id": 5}`),
		call("news_search", `{"watchlist": true}`),
		call("news_search", `{"query": "nothing matches this"}`),
	}
	d := newDB(t) // one database: the items' times are relative to now()
	seed(d)
	gr := goTools(t, d, reads)
	same(t, reads, pyTools(t, d, reads, ""), gr)
	calls := []tcall{
		call("news_watch", ""),
		call("news_watch", `{"action": "add", "term": "  Budapest "}`),
		call("news_watch", `{"action": "add", "term": "balloon"}`),
		call("news_watch", `{"action": "add"}`),
		call("news_watch", `{"action": "add", "term": "   "}`),
		call("news_watch", `{"action": "remove", "term": "1"}`),
		call("news_watch", `{"action": "remove", "term": "BALLOON"}`),
		call("news_watch", `{"action": "remove", "term": "zzz"}`),
		call("news_watch", `{"action": "remove"}`),
		call("news_watch", `{"action": "other"}`),
	}
	dp, dg := newDB(t), newDB(t)
	seed(dp)
	seed(dg)
	py := pyTools(t, dp, calls, "")
	gol := goTools(t, dg, calls)
	same(t, calls, py, gol)
	sameRows(t, "SELECT id, term, entity_id FROM news_watch ORDER BY id", dp, dg)
	sameRows(t, "SELECT watch_id, item_id FROM news_watch_hits ORDER BY 1, 2", dp, dg)
}
