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

// The reviewed packs in packs/ parse: the UAP area's list as Oliver gave it, an empty one for the Bestiary, none
// for the Scriptorium.
func TestBuiltinPacks(t *testing.T) {
	p := Builtin("invisible-college")
	if p == nil {
		t.Fatal("no pack for invisible-college")
	}
	if len(p.Feeds) != 11 || len(p.Watches) != 2 || p.Summary() != "11 news feeds and 2 page watches" {
		t.Fatalf("%d feeds, %d watches: %s", len(p.Feeds), len(p.Watches), p.Summary())
	}
	if p.Feeds[0].Title != "The Black Vault" || p.Feeds[3].EveryMinutes != 120 || p.Feeds[5].Folder != "Researchers" ||
		!strings.Contains(p.Feeds[3].URL, "%22unidentified+anomalous%22") {
		t.Errorf("feeds %+v", p.Feeds[:6])
	}
	if p.Watches[0].Name != "pursue" || p.Watches[0].URL != "https://www.war.gov/ufo/" || p.Watches[0].EveryHours != 24 ||
		p.Watches[1].Name != "aaro-imagery" || p.Watches[1].Collection != "AARO imagery" {
		t.Errorf("watches %+v", p.Watches)
	}
	if b := Builtin("cryptozoology"); b == nil || !b.Empty() {
		t.Errorf("the Bestiary's list should exist and be empty: %+v", b)
	}
	if Builtin("esoteric") != nil {
		t.Error("the Scriptorium has no list")
	}
	for _, a := range Areas() {
		b, _ := packs.ReadFile("packs/" + a + ".json")
		if _, err := Parse(b); err != nil {
			t.Errorf("%s: %v", a, err)
		}
	}
}

func TestValidate(t *testing.T) {
	ok := `{"format": "invisible-college/feed-pack", "format_version": 1, "id": "x", "revision": "2026-11-30", "area": "a", "title": "T",
		"feeds": [FEEDS], "watches": []}`
	for name, feeds := range map[string]string{
		"local address": `{"title": "x", "url": "http://127.0.0.1:8080/feed", "every_minutes": 60}`,
		"file":          `{"title": "x", "url": "file:///etc/passwd", "every_minutes": 60}`,
		"too often":     `{"title": "x", "url": "https://example.org/feed", "every_minutes": 1}`,
		"no title":      `{"title": "", "url": "https://example.org/feed", "every_minutes": 60}`,
		"twice":         `{"title": "x", "url": "https://example.org/feed", "every_minutes": 60}, {"title": "y", "url": "https://example.org/feed", "every_minutes": 60}`,
		"unknown field": `{"title": "x", "url": "https://example.org/feed", "every_minutes": 60, "script": "x"}`,
	} {
		if _, err := Parse([]byte(strings.Replace(ok, "FEEDS", feeds, 1))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Parse([]byte(strings.Replace(ok, "FEEDS", `{"title": "x", "url": "https://example.org/feed", "every_minutes": 60}`, 1))); err != nil {
		t.Errorf("a good pack: %v", err)
	}
	if _, err := Parse([]byte(strings.Replace(strings.Replace(ok, "FEEDS", "", 1), `"format_version": 1`, `"format_version": 9`, 1))); err == nil {
		t.Error("a newer format version was accepted")
	}
}

// Apply adds what the area lacks and keeps what the person has (an edited feed stays edited); the new watches'
// first check is a baseline.
func TestApply(t *testing.T) {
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
	p := Builtin("invisible-college")
	pool.Exec(ctx, `INSERT INTO rss_feeds(url, title, folder, every_minutes) VALUES($1, 'My Debrief', 'Mine', 30)`, "https://thedebrief.org/rss/THEDEBRIEF/full")
	res, err := Apply(ctx, pool, p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Feeds != 10 || res.Watches != 2 || res.Kept != 1 {
		t.Errorf("first apply %+v", res)
	}
	var title, folder string
	pool.QueryRow(ctx, "SELECT title, folder FROM rss_feeds WHERE url='https://thedebrief.org/rss/THEDEBRIEF/full'").Scan(&title, &folder)
	if title != "My Debrief" || folder != "Mine" {
		t.Errorf("the person's feed was changed: %q %q", title, folder)
	}
	if n, w, _ := Count(ctx, pool); n != 11 || w != 2 {
		t.Errorf("count %d %d", n, w)
	}
	if b := BaselinePending(ctx, pool); !b["pursue"] || !b["aaro-imagery"] || len(b) != 2 {
		t.Errorf("baseline pending %v", b)
	}
	var match *string
	pool.QueryRow(ctx, "SELECT match FROM feeds WHERE name='pursue'").Scan(&match)
	if match == nil || *match != `\.(zip|pdf|mp4|mov|jpe?g|png)(\?|$)` {
		t.Errorf("pursue match %v", match)
	}
	if res, err := Apply(ctx, pool, p); err != nil || res.Feeds != 0 || res.Watches != 0 || res.Kept != 13 {
		t.Errorf("second apply %+v %v", res, err)
	}
	BaselineDone(ctx, pool, "pursue")
	if b := BaselinePending(ctx, pool); b["pursue"] || !b["aaro-imagery"] {
		t.Errorf("after pursue's baseline %v", b)
	}
	var rev string
	pool.QueryRow(ctx, "SELECT value FROM settings WHERE key='feedpack:uap-news'").Scan(&rev)
	if rev != p.Revision {
		t.Errorf("recorded revision %q", rev)
	}
}
