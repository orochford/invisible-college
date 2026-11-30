package feedpack

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func autoDBFor(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	c, _ := pool.Acquire(ctx)
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	c.Release()
	return pool
}

func autoSetting(t *testing.T, pool *pgxpool.Pool, key string) string {
	var v string
	pool.QueryRow(context.Background(), "SELECT value FROM settings WHERE key=$1", key).Scan(&v)
	return v
}

// Auto-subscribe adds the pack to an area with nothing, once: deleting every feed afterwards does not bring them
// back; the outcome is in settings; the log line names what was added.
func TestAutoSubscribeOnlyWhenEmptyAndOnce(t *testing.T) {
	ctx := context.Background()
	pool := autoDBFor(t)
	p := Builtin("invisible-college")
	dk := []string{"getstarted_dismissed:college"}
	out, err := AutoSubscribe(ctx, pool, p, dk, false)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Added || out.Result.Feeds != 11 || out.Result.Watches != 2 {
		t.Fatalf("empty area: %+v", out)
	}
	if got := out.Log(p); got != "added the default UAP feeds: 11 feeds, 2 watches" {
		t.Errorf("log line %q", got)
	}
	if v := autoSetting(t, pool, AutoKey(p)); !strings.HasPrefix(v, "added ") {
		t.Errorf("recorded %q", v)
	}
	if b := BaselinePending(ctx, pool); !b["pursue"] || !b["aaro-imagery"] {
		t.Errorf("the pack's watches start with a baseline: %v", b)
	}
	// the person removes everything: the next start leaves it empty
	pool.Exec(ctx, "DELETE FROM rss_feeds")
	pool.Exec(ctx, "DELETE FROM feeds")
	out, err = AutoSubscribe(ctx, pool, p, dk, false)
	if err != nil || out.Added || !strings.HasPrefix(out.Why, "decided before") {
		t.Errorf("second start: %+v %v", out, err)
	}
	if n, w, _ := Count(ctx, pool); n != 0 || w != 0 {
		t.Errorf("feeds came back: %d %d", n, w)
	}
	// no pack (the Bestiary's is empty): nothing, nothing recorded
	if out, err := AutoSubscribe(ctx, pool, Builtin("cryptozoology"), dk, false); err != nil || out.Added {
		t.Errorf("empty pack: %+v %v", out, err)
	}
}

// An area with feeds or watches of its own is never touched, now or after it deletes them; nor one where the
// pack was applied by hand before.
func TestAutoSubscribeLeavesExistingAreasAlone(t *testing.T) {
	ctx := context.Background()
	p := Builtin("invisible-college")
	pool := autoDBFor(t)
	pool.Exec(ctx, "INSERT INTO rss_feeds(url, title) VALUES('https://example.org/feed', 'Mine')")
	out, err := AutoSubscribe(ctx, pool, p, nil, false)
	if err != nil || out.Added || !strings.Contains(out.Why, "1 feed(s) and 0 page watch(es) of its own") {
		t.Fatalf("own feed: %+v %v", out, err)
	}
	if v := autoSetting(t, pool, AutoKey(p)); v != "had its own feeds" {
		t.Errorf("recorded %q", v)
	}
	pool.Exec(ctx, "DELETE FROM rss_feeds")
	if out, _ := AutoSubscribe(ctx, pool, p, nil, false); out.Added {
		t.Error("added after the person deleted their own feeds")
	}
	// a watch alone counts too
	pool2 := autoDBFor(t)
	pool2.Exec(ctx, "INSERT INTO feeds(name, url, collection) VALUES('mine', 'https://example.org/', 'Mine')")
	if out, _ := AutoSubscribe(ctx, pool2, p, nil, false); out.Added {
		t.Error("added beside a page watch")
	}
	// applied by hand (the wizard, "Get started") and since emptied
	pool3 := autoDBFor(t)
	pool3.Exec(ctx, "INSERT INTO settings(key, value) VALUES('feedpack:uap-news', '2026-11-30')")
	if out, _ := AutoSubscribe(ctx, pool3, p, nil, false); out.Added || out.Why != "applied before" {
		t.Errorf("applied before: %+v", out)
	}
}

// A dismissal (the dashboard's "Get started" item, all of the card, the wizard's news step) is respected and
// recorded.
func TestAutoSubscribeRespectsDismissal(t *testing.T) {
	ctx := context.Background()
	p := Builtin("invisible-college")
	for name, c := range map[string]struct {
		value  string
		wizard bool
	}{"item": {"import,feeds", false}, "card": {"all", false}, "wizard": {"", true}} {
		pool := autoDBFor(t)
		if c.value != "" {
			pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('getstarted_dismissed:college', $1)", c.value)
		}
		out, err := AutoSubscribe(ctx, pool, p, []string{"getstarted_dismissed:college"}, c.wizard)
		if err != nil || out.Added {
			t.Errorf("%s: %+v %v", name, out, err)
		}
		if v := autoSetting(t, pool, AutoKey(p)); v != "dismissed" {
			t.Errorf("%s: recorded %q", name, v)
		}
		if n, w, _ := Count(ctx, pool); n+w != 0 {
			t.Errorf("%s: %d feeds", name, n+w)
		}
	}
	// another area's dismissal (another conversation key) is not this one's
	pool := autoDBFor(t)
	pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('getstarted_dismissed', 'feeds')")
	if out, _ := AutoSubscribe(ctx, pool, p, []string{"getstarted_dismissed:college"}, false); !out.Added {
		t.Errorf("another area's dismissal stopped it: %+v", out)
	}
	// "Not now" on the News page
	pool = autoDBFor(t)
	if err := Dismiss(ctx, pool, p); err != nil {
		t.Fatal(err)
	}
	if out, _ := AutoSubscribe(ctx, pool, p, nil, false); out.Added {
		t.Error("added after Dismiss")
	}
}

// The parts the News page adds: only the watches, or only the feeds, without recording the pack as applied.
func TestApplyParts(t *testing.T) {
	ctx := context.Background()
	p := Builtin("invisible-college")
	pool := autoDBFor(t)
	res, err := ApplyWatches(ctx, pool, p)
	if err != nil || res.Watches != 2 || res.Feeds != 0 {
		t.Fatalf("watches %+v %v", res, err)
	}
	if n, w, _ := Count(ctx, pool); n != 0 || w != 2 {
		t.Errorf("count %d %d", n, w)
	}
	if v := autoSetting(t, pool, "feedpack:uap-news"); v != "" {
		t.Errorf("the part recorded the pack: %q", v)
	}
	if res, err := ApplyFeeds(ctx, pool, p); err != nil || res.Feeds != 11 || res.Watches != 0 {
		t.Errorf("feeds %+v %v", res, err)
	}
	if err := MarkBaseline(ctx, pool, "mine"); err != nil || !BaselinePending(ctx, pool)["mine"] {
		t.Errorf("MarkBaseline %v", err)
	}
}
