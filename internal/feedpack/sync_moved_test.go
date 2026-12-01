package feedpack

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/news"
)

const (
	debriefOld = "https://thedebrief.org/feed/"
	debriefNew = "https://thedebrief.org/rss/THEDEBRIEF/full"
)

// withDebrief is the pack at version v with The Debrief at address u.
func withDebrief(t *testing.T, v int, u string) *Pack {
	return version(t, v, func(p *Pack) {
		for i := range p.Feeds {
			if p.Feeds[i].Title == "The Debrief" {
				p.Feeds[i].URL = u
			}
		}
	})
}

func debriefRows(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), "SELECT url FROM rss_feeds WHERE url LIKE 'https://thedebrief.org/%' ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var u string
		rows.Scan(&u)
		out = append(out, u)
	}
	return out
}

func feedID(t *testing.T, pool *pgxpool.Pool, u string) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(context.Background(), "SELECT id FROM rss_feeds WHERE url=$1", u).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// The feed switched itself to the new address (rediscovery) before the list changed: the new list adds nothing,
// the old list does not bring the dead address back, nor does "Add the missing ones".
func TestSyncAfterFeedSwitchedAddsNoDuplicate(t *testing.T) {
	ctx := context.Background()
	pool := autoDBFor(t)
	if _, err := Apply(ctx, pool, withDebrief(t, 1, debriefOld)); err != nil {
		t.Fatal(err)
	}
	id := feedID(t, pool, debriefOld)
	if _, _, err := news.Relocate(ctx, pool, news.Feed{ID: id, URL: debriefOld}, debriefNew, news.NoteSwitched, "HTTP 410 Gone"); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name string
		run  func() (SyncResult, error)
	}{
		{"new list", func() (SyncResult, error) { r, _, err := Sync(ctx, pool, withDebrief(t, 2, debriefNew)); return r, err }},
		{"old list again", func() (SyncResult, error) { r, _, err := Sync(ctx, pool, withDebrief(t, 2, debriefOld)); return r, err }},
		{"add the missing ones", func() (SyncResult, error) {
			r, err := ApplyFeeds(ctx, pool, withDebrief(t, 2, debriefOld))
			return SyncResult{Result: r}, err
		}},
	} {
		res, err := step.run()
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := debriefRows(t, pool); len(got) != 1 || got[0] != debriefNew || res.Feeds != 0 {
			t.Fatalf("%s: Debrief rows %v, %+v", step.name, got, res)
		}
	}
	if feedID(t, pool, debriefNew) != id {
		t.Fatal("the switched feed keeps its id and items")
	}
	st, _ := LoadState(ctx, pool, "uap-news")
	if has(st.RemovedFeeds, "The Debrief") {
		t.Error("the switched feed was taken for one the person removed")
	}
}

// The list moves the feed while the person already follows the new address separately: the old subscription is
// merged into the new one (its items carried over), never two subscriptions.
func TestSyncMergesOldSubscriptionIntoExistingNewOne(t *testing.T) {
	ctx := context.Background()
	pool := autoDBFor(t)
	if _, err := Apply(ctx, pool, withDebrief(t, 1, debriefOld)); err != nil {
		t.Fatal(err)
	}
	old := feedID(t, pool, debriefOld)
	mustExec(t, pool, "INSERT INTO rss_feeds(url, title, folder) VALUES($1, 'Debrief (mine)', 'Mine')", debriefNew)
	cur := feedID(t, pool, debriefNew)
	news.Store(ctx, pool, old, []news.Item{{GUID: "https://thedebrief.org/?p=1", Title: "An old story"}})

	res, _, err := Sync(ctx, pool, withDebrief(t, 2, debriefNew))
	if err != nil {
		t.Fatal(err)
	}
	if got := debriefRows(t, pool); len(got) != 1 || got[0] != debriefNew || !strings.Contains(res.String(), "merged") {
		t.Fatalf("rows %v, %q", got, res)
	}
	if count(t, pool, "SELECT count(*) FROM rss_items WHERE feed_id=$1 AND title='An old story'", cur) != 1 {
		t.Error("the old feed's items were not carried over")
	}
	if count(t, pool, "SELECT count(*) FROM rss_feed_events WHERE feed_id=$1 AND kind='moved' AND old_url=$2", cur, debriefOld) != 1 {
		t.Error("the merge is not in the history")
	}
	// the next sync changes nothing
	if res, _, _ := Sync(ctx, pool, withDebrief(t, 2, debriefNew)); len(res.Changes) != 0 {
		t.Errorf("again: %q", res)
	}
}

// The list moves a feed the person left alone: its address changes, with a note in its history.
func TestSyncMoveIsRecorded(t *testing.T) {
	ctx := context.Background()
	pool := autoDBFor(t)
	if _, err := Apply(ctx, pool, withDebrief(t, 1, debriefOld)); err != nil {
		t.Fatal(err)
	}
	id := feedID(t, pool, debriefOld)
	if _, _, err := Sync(ctx, pool, withDebrief(t, 2, debriefNew)); err != nil {
		t.Fatal(err)
	}
	if got := debriefRows(t, pool); len(got) != 1 || got[0] != debriefNew || feedID(t, pool, debriefNew) != id {
		t.Fatalf("rows %v", got)
	}
	if count(t, pool, "SELECT count(*) FROM rss_feed_events WHERE feed_id=$1 AND kind='moved' AND note=$2", id, news.NoteList) != 1 {
		t.Error("the move is not in the history")
	}
}
