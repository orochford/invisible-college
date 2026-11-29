package clijobs

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func seedWatch(t *testing.T, d *tdb) {
	seedNews(t, d)
	d.exec(t, `UPDATE rss_feeds SET folder='UAP', site='https://feed.example/', last_checked='2026-11-27T08:15:00Z' WHERE id=1`)
	d.exec(t, `INSERT INTO rss_feeds(id, url, title, folder, enabled, auto_collection, last_error) VALUES
		(3, 'https://z.example/a?x=1&y="2"', 'Zeta <News>', 'Other & More', false, 'News reports', 'HTTPStatusError: 500')`)
	d.exec(t, `UPDATE rss_items SET read=true WHERE id % 4 = 0`)
	d.exec(t, `UPDATE rss_items SET relevance = id % 4 WHERE id < 20`)
	d.exec(t, `UPDATE rss_items SET document_id = 77 WHERE id = 3`)
	d.exec(t, `INSERT INTO feeds(id, name, url, collection, match, every_hours, enabled, last_checked, last_report, last_error) VALUES
		(1, 'Pursue', 'https://www.war.gov/UFO/', 'PURSUE', '\.pdf$', 24, true, '2026-11-01T10:00:00Z', '3 new file(s)', NULL),
		(2, 'Old', 'https://old.example/', 'Old', NULL, 0.5, false, NULL, NULL, 'gone'),
		(3, 'Soon', 'https://soon.example/', 'S', NULL, 100000, true, now() - interval '1 hour', NULL, NULL)`)
	d.exec(t, `INSERT INTO feed_links(feed_id, url, status) VALUES (1, 'https://www.war.gov/a.pdf', 'imported'), (1, 'https://www.war.gov/b.pdf', 'seen')`)
	d.exec(t, "SELECT setval('feeds_id_seq', 10), setval('rss_feeds_id_seq', 10), setval('news_watch_id_seq', 10)")
}

func TestWatchNewsParity(t *testing.T) {
	py, gd := newDB(t), newDB(t)
	venvPython(t)
	seedWatch(t, py)
	seedWatch(t, gd)
	cmds := []string{"watch", "watch list", "watch add Pursue2 https://x.example/p -c UAP --match \\.pdf$ --every 12.5",
		"watch add Tiny https://t.example -c C --every 0.1", "watch disable Pursue", "watch enable nope", "watch remove Old",
		"watch list",
		"news", "news list", "news schedule", "news schedule off", "news schedule maybe", "news sightings off",
		"news watch", "news watch add Rendlesham Forest", "news watch add AARO", "news watch add Lue Elizondo",
		"news watch remove 1", "news watch remove nothing", "news watch remove", "news watch list",
		"news items", "news items --unread --limit 3", "news items --search drone   --relevant 2", "news items --search STORY\u00a003",
		"news items --feed 2", "news items --feed 9", "news remove 2", "news remove Feed", "news remove zzz", "news list",
		"news export-opml feeds.opml"}
	// a seed time that differs between the two databases (Soon's last check) shows as its next-check time
	clock := regexp.MustCompile(`next \d{4}-\d\d-\d\d \d\d:\d\d`)
	for _, c := range cmds {
		argv := strings.Split(c, " ")
		var clean []string
		for _, x := range argv {
			if x != "" {
				clean = append(clean, x)
			}
		}
		if !Route(clean) {
			t.Fatalf("%s should run in Go", c)
		}
		pout := runPython(t, py, clean...)
		gout, _ := runGo(t, gd, clean...)
		pout = strings.ReplaceAll(clock.ReplaceAllString(pout, "next T"), py.WS, "WS")
		gout = strings.ReplaceAll(clock.ReplaceAllString(gout, "next T"), gd.WS, "WS")
		sameLines(t, c, pout, gout)
	}
	pair := func(r map[string]any) string { return fmt.Sprint(r["a"], "|", r["b"]) }
	for _, q := range []string{
		"SELECT name AS a, '' AS b, url, collection, match, follow, every_hours, enabled FROM feeds",
		"SELECT key AS a, '' AS b, value FROM settings WHERE key LIKE 'news%'",
		"SELECT term AS a, entity_id AS b FROM news_watch",
		"SELECT watch_id AS a, item_id AS b FROM news_watch_hits",
		"SELECT id AS a, title AS b FROM rss_feeds"} {
		sameRows(t, q, rows(t, py, q), rows(t, gd, q), pair)
	}
	opml := func(d *tdb) string {
		b, err := os.ReadFile(filepath.Join(d.WS, "feeds.opml"))
		if err != nil {
			t.Fatal(err)
		}
		return regexp.MustCompile(`<dateCreated>[^<]*`).ReplaceAllString(string(b), "")
	}
	if p, g := opml(py), opml(gd); p != g {
		t.Errorf("opml:\n py %s\n go %s", p, g)
	}
	// stored results
	// both sides write the same path, so the stored results (which name it) compare equal
	opmlOut := filepath.Join(t.TempDir(), "x.opml")
	for _, c := range []string{"news items --limit 5", "watch list", "news export-opml " + opmlOut, "news sightings on"} {
		argv := strings.Fields(c)
		pr := pyJobResult(t, py, argv...)
		_, g := runGo(t, gd, argv...)
		if pj, gj := mustJSON(t, pr["result"]), mustJSON(t, goJobResult(t, gd, g)["result"]); pj != gj {
			t.Errorf("%s result: py %s go %s", c, pj, gj)
		}
	}
	// usage errors, as Python raises them
	for c, want := range map[string]string{"watch add X": "ValueError: usage: watch add NAME URL -c COLLECTION [--match RE] [--every HOURS] [--baseline]",
		"watch remove": "ValueError: usage: watch remove NAME", "news remove": "ValueError: usage: news remove FEED_ID",
		"news export-opml": "ValueError: usage: news export-opml FILE",
		"watch nope":       "ValueError: dixie watch: argument action: invalid choice: 'nope' (choose from 'list', 'check', 'add', 'remove', 'enable', 'disable')"} {
		_, err := Run(t.Context(), &Env{Pool: gd.Pool, Workspace: gd.WS}, strings.Fields(c))
		if err == nil || err.Error() != want {
			t.Errorf("%s: %v", c, err)
		}
	}
	for argv, goes := range map[string]bool{"watch check": true, "watch": true, "watch add A u -c C --baseline": true,
		"news refresh": false, "news add http://x": false, "news save 3": false, "news score": false, "news import-opml f": false,
		"news sightings": false, "news sightings 3 4": false, "news sightings on": true, "news items": true, "news": true} {
		if Route(strings.Fields(argv)) != goes {
			t.Errorf("Route(%s) != %v", argv, goes)
		}
	}
}
