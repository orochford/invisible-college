package feedpack

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func version(t *testing.T, v int, edit func(p *Pack)) *Pack {
	t.Helper()
	p, err := Parse(listJSON(t, v, edit))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func count(t *testing.T, pool *pgxpool.Pool, q string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func mustExec(t *testing.T, pool *pgxpool.Pool, q string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// An area that took the pack gets a newer list's new feeds and watches; what the person removed is remembered
// and never re-added (until they ask with "Add the missing ones"); entries dropped from the list stay.
func TestSyncAddsNewKeepsRemovedAndDropped(t *testing.T) {
	ctx := context.Background()
	pool := autoDBFor(t)
	v1 := version(t, 1, nil)
	if _, err := Apply(ctx, pool, v1); err != nil {
		t.Fatal(err)
	}
	// the person removes a feed and a watch
	mustExec(t, pool, "DELETE FROM rss_feeds WHERE title='The UFO Trail'")
	mustExec(t, pool, "DELETE FROM feeds WHERE name='aaro-imagery'")

	v2 := version(t, 2, func(p *Pack) {
		p.Feeds = append(p.Feeds, Feed{Title: "New researcher", URL: "https://example.org/new.xml", EveryMinutes: 60, Folder: "Researchers"})
		p.Watches = append(p.Watches, Watch{Name: "nara-uap", URL: "https://www.archives.gov/research/topics/uaps",
			Collection: "NARA UAP", EveryHours: 24})
	})
	res, taken, err := Sync(ctx, pool, v2)
	if err != nil || !taken {
		t.Fatal(taken, err)
	}
	if res.Feeds != 1 || res.Watches != 1 || res.Removed != 2 {
		t.Fatalf("v2: %+v", res)
	}
	if !strings.Contains(res.String(), "feed New researcher added") || !strings.Contains(res.String(), "page watch nara-uap added") {
		t.Errorf("changes %q", res)
	}
	if count(t, pool, "SELECT count(*) FROM rss_feeds WHERE title='The UFO Trail'") != 0 || count(t, pool, "SELECT count(*) FROM feeds WHERE name='aaro-imagery'") != 0 {
		t.Fatal("a removed entry was re-added")
	}
	if !BaselinePending(ctx, pool)["nara-uap"] {
		t.Error("a new watch starts with a baseline")
	}
	st, _ := LoadState(ctx, pool, v2.ID)
	if st.Version != 2 || !has(st.RemovedFeeds, "The UFO Trail") || !has(st.RemovedWatches, "aaro-imagery") {
		t.Errorf("state %+v", st)
	}
	// again: nothing to do
	if res, _, _ := Sync(ctx, pool, v2); len(res.Changes) != 0 || res.Feeds+res.Watches != 0 {
		t.Errorf("second sync: %+v", res)
	}

	// v3 drops The Debrief and the pursue watch: they stay subscribed, and are named as dropped
	v3 := version(t, 3, func(p *Pack) {
		var fs []Feed
		for _, f := range v2.Feeds {
			if f.Title != "The Debrief" {
				fs = append(fs, f)
			}
		}
		p.Feeds = fs
		p.Watches = []Watch{v2.Watches[2]}
	})
	if _, _, err := Sync(ctx, pool, v3); err != nil {
		t.Fatal(err)
	}
	if count(t, pool, "SELECT count(*) FROM rss_feeds WHERE title='The Debrief'") != 1 || count(t, pool, "SELECT count(*) FROM feeds WHERE name='pursue'") != 1 {
		t.Fatal("an entry dropped from the list was removed")
	}
	d := Dropped(ctx, pool, v3)
	if len(d) != 2 || d[0].Name != "The Debrief" || d[1].Name != "pursue" {
		t.Errorf("dropped %+v", d)
	}

	// "Add the missing ones" brings a removed feed back on request
	if res, err := ApplyFeeds(ctx, pool, v3); err != nil || res.Feeds != 1 {
		t.Fatalf("add the missing: %+v %v", res, err)
	}
	if count(t, pool, "SELECT count(*) FROM rss_feeds WHERE title='The UFO Trail'") != 1 {
		t.Error("not re-added on request")
	}
	if st, _ := LoadState(ctx, pool, v3.ID); has(st.RemovedFeeds, "The UFO Trail") || !has(st.RemovedWatches, "aaro-imagery") {
		t.Errorf("state after the request %+v", st)
	}
}

// A changed address for the same entry is applied only when the person has not edited the entry.
func TestSyncURLChangeRule(t *testing.T) {
	ctx := context.Background()
	pool := autoDBFor(t)
	v1 := version(t, 1, nil)
	if _, err := Apply(ctx, pool, v1); err != nil {
		t.Fatal(err)
	}
	BaselineDone(ctx, pool, "pursue")
	// the person edits one feed (its folder) and one watch (its interval)
	mustExec(t, pool, "UPDATE rss_feeds SET folder='Mine' WHERE title='Liberation Times'")
	mustExec(t, pool, "UPDATE feeds SET every_hours=6 WHERE name='aaro-imagery'")
	v2 := version(t, 2, func(p *Pack) {
		for i := range p.Feeds {
			switch p.Feeds[i].Title {
			case "The Debrief":
				p.Feeds[i].URL = "https://thedebrief.org/feed/rss2/"
			case "Liberation Times":
				p.Feeds[i].URL = "https://www.liberationtimes.com/new.rss"
			}
		}
		p.Watches[0].URL = "https://www.war.gov/UFO/releases/"
		p.Watches[1].URL = "https://www.aaro.mil/UAP-Cases/Imagery/"
	})
	res, _, err := Sync(ctx, pool, v2)
	if err != nil {
		t.Fatal(err)
	}
	if res.Updated != 2 || res.Edited != 2 || res.Feeds+res.Watches != 0 {
		t.Fatalf("%+v", res)
	}
	if count(t, pool, "SELECT count(*) FROM rss_feeds WHERE url='https://thedebrief.org/feed/rss2/' AND title='The Debrief'") != 1 ||
		count(t, pool, "SELECT count(*) FROM rss_feeds WHERE url='https://thedebrief.org/feed/'") != 0 {
		t.Error("the unedited feed did not move")
	}
	if count(t, pool, "SELECT count(*) FROM rss_feeds WHERE url='https://www.liberationtimes.com/home?format=rss' AND folder='Mine'") != 1 ||
		count(t, pool, "SELECT count(*) FROM rss_feeds WHERE url='https://www.liberationtimes.com/new.rss'") != 0 {
		t.Error("the edited feed was changed")
	}
	if count(t, pool, "SELECT count(*) FROM feeds WHERE name='pursue' AND url='https://www.war.gov/UFO/releases/'") != 1 {
		t.Error("the unedited watch did not move")
	}
	if !BaselinePending(ctx, pool)["pursue"] {
		t.Error("a moved watch's next check is a baseline")
	}
	if count(t, pool, "SELECT count(*) FROM feeds WHERE name='aaro-imagery' AND url='https://www.aaro.mil/UAP-Cases/Official-UAP-Imagery/' AND every_hours=6") != 1 {
		t.Error("the edited watch was changed")
	}
	// the edited ones stay the person's on later syncs too
	if res, _, _ := Sync(ctx, pool, v2); res.Updated != 0 || res.Edited != 2 {
		t.Errorf("again: %+v", res)
	}
}

// An area that never took the pack is left alone; one that took it before states were recorded (feedpack:<id>
// only) gets new entries, and the compiled-in entries it lacks count as removed.
func TestSyncNotTakenAndLegacy(t *testing.T) {
	ctx := context.Background()
	pool := autoDBFor(t)
	v2 := version(t, 2, func(p *Pack) {
		p.Feeds = append(p.Feeds, Feed{Title: "New researcher", URL: "https://example.org/new.xml", EveryMinutes: 60})
	})
	if res, taken, err := Sync(ctx, pool, v2); err != nil || taken || res.Feeds != 0 {
		t.Fatalf("not taken: %+v %v %v", res, taken, err)
	}
	if n, _, _ := Count(ctx, pool); n != 0 {
		t.Fatal("an area that never took the pack got feeds")
	}
	// legacy: the pack was applied by an older version (no state), then one feed removed
	v1 := Builtin("invisible-college")
	for _, f := range v1.Feeds[1:] {
		mustExec(t, pool, "INSERT INTO rss_feeds(url, title, folder, every_minutes) VALUES($1,$2,$3,$4)", f.URL, f.Title, f.Folder, f.EveryMinutes)
	}
	for _, w := range v1.Watches {
		mustExec(t, pool, "INSERT INTO feeds(name, url, collection, match, every_hours) VALUES($1,$2,$3,nullif($4,''),$5)", w.Name, w.URL, w.Collection, w.Match, w.EveryHours)
	}
	mustExec(t, pool, "INSERT INTO settings(key, value) VALUES('feedpack:uap-news', '2026-11-30')")
	res, taken, err := Sync(ctx, pool, v2)
	if err != nil || !taken || res.Feeds != 1 || res.Removed != 1 {
		t.Fatalf("legacy: %+v %v %v", res, taken, err)
	}
	if count(t, pool, "SELECT count(*) FROM rss_feeds WHERE url=$1", v1.Feeds[0].URL) != 0 {
		t.Error("the feed removed before was re-added")
	}
}
