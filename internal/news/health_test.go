package news

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func healthPool(t *testing.T) *pgxpool.Pool {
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

func q1[T any](t *testing.T, pool *pgxpool.Pool, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

// site is a local test site: handlers by path, with a hit count per path.
type site struct {
	mu     sync.Mutex
	routes map[string]http.HandlerFunc
	hits   map[string]int
	srv    *httptest.Server
}

func newSite(t *testing.T) *site {
	s := &site{routes: map[string]http.HandlerFunc{}, hits: map[string]int{}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits[r.URL.Path]++
		h := s.routes[r.URL.Path]
		s.mu.Unlock()
		if r.Header.Get("User-Agent") != UA {
			t.Errorf("user agent %q", r.Header.Get("User-Agent"))
		}
		if h == nil {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *site) set(path string, h http.HandlerFunc) { s.mu.Lock(); s.routes[path] = h; s.mu.Unlock() }
func (s *site) status(path string, code int) {
	s.set(path, func(w http.ResponseWriter, r *http.Request) { http.Error(w, http.StatusText(code), code) })
}
func (s *site) body(path, ctype, body string) {
	s.set(path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ctype)
		w.Write([]byte(body))
	})
}
func (s *site) hit(path string) int { s.mu.Lock(); defer s.mu.Unlock(); return s.hits[path] }

func rssDoc(items ...string) string {
	return `<?xml version="1.0"?><rss version="2.0"><channel><title>Site</title><link>https://site.test/</link>` +
		strings.Join(items, "") + `</channel></rss>`
}

func item(title, link, guid, date string) string {
	return fmt.Sprintf(`<item><title>%s</title><link>%s</link><guid isPermaLink="false">%s</guid><pubDate>%s</pubDate></item>`,
		title, link, guid, date)
}

func atom(entries ...[3]string) string {
	s := `<?xml version="1.0"?><feed xmlns="http://www.w3.org/2005/Atom"><title>Site</title>`
	for _, e := range entries {
		s += fmt.Sprintf(`<entry><id>%s</id><title>%s</title><link rel="alternate" href="%s"/><updated>2026-11-30T10:00:00Z</updated></entry>`,
			e[2], e[0], e[1])
	}
	return s + `</feed>`
}

func addFeed(t *testing.T, pool *pgxpool.Pool, u, title string) int64 {
	return q1[int64](t, pool, "INSERT INTO rss_feeds(url, title) VALUES($1, $2) RETURNING id", u, title)
}

// A 301/308 to a feed that parses: the stored address becomes the new one, with a note in its history. A
// temporary redirect changes nothing.
func TestPermanentRedirectUpdatesFeedURL(t *testing.T) {
	ctx := context.Background()
	pool := healthPool(t)
	s := newSite(t)
	s.set("/old", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/new", http.StatusMovedPermanently) })
	s.set("/temp", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/new", http.StatusFound) })
	s.body("/new", "application/rss+xml", rssDoc(item("One", "https://site.test/1", "g1", "Mon, 30 Nov 2026 10:00:00 GMT")))
	moved := addFeed(t, pool, s.srv.URL+"/old", "Moved")
	temp := addFeed(t, pool, s.srv.URL+"/temp", "Temp")

	res, err := Refresh(ctx, pool, []int64{moved, temp}, false, 1)
	if err != nil || res.New != 2 || len(res.Errors) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if u := q1[string](t, pool, "SELECT url FROM rss_feeds WHERE id=$1", moved); u != s.srv.URL+"/new" {
		t.Fatalf("permanent redirect: url %s", u)
	}
	if u := q1[string](t, pool, "SELECT url FROM rss_feeds WHERE id=$1", temp); u != s.srv.URL+"/temp" {
		t.Fatalf("temporary redirect: url %s", u)
	}
	if n := q1[string](t, pool, "SELECT notice FROM rss_feeds WHERE id=$1", moved); n != NoteRedirected {
		t.Fatalf("notice %q", n)
	}
	if old := q1[string](t, pool, "SELECT old_url FROM rss_feed_events WHERE feed_id=$1 AND kind='moved'", moved); old != s.srv.URL+"/old" {
		t.Fatalf("history keeps the old address: %q", old)
	}
	if MovedTo(ctx, pool, s.srv.URL+"/old") != s.srv.URL+"/new" {
		t.Fatal("MovedTo follows the move")
	}
}

// The Debrief case: the old feed answers 410; the home page advertises the new feed in RSS and Atom (and a
// comments feed). The app switches to the RSS one, says so, keeps the old address in the history, and the story
// the old feed already gave (same title and date, new guid and link) does not come in twice.
func TestGoneFeedIsRediscoveredAndSwitched(t *testing.T) {
	ctx := context.Background()
	pool := healthPool(t)
	s := newSite(t)
	base := s.srv.URL
	s.status("/feed/", http.StatusGone)
	s.body("/", "text/html", `<html><head>
		<link rel="alternate" type="application/rss+xml" title="Comments" href="/comments/feed/">
		<link rel="alternate" type="application/rss+xml" title="Site RSS" href="/rss/SITE/full">
		<link rel="alternate" type="application/atom+xml" title="Site Atom" href="`+base+`/feed/SITE/full.xml">
		</head><body>hi</body></html>`)
	s.body("/comments/feed/", "application/rss+xml", rssDoc(item("Comment", base+"/c1", "c1", "Mon, 30 Nov 2026 10:00:00 GMT")))
	s.body("/rss/SITE/full", "application/rss+xml", rssDoc(
		item("Old story", base+"/SITE/science/old-story", "x9AbC", "Fri, 13 Nov 2026 13:19:10 GMT"),
		item("New story", base+"/SITE/science/new-story", "k2LmN", "Mon, 30 Nov 2026 10:00:00 GMT")))
	s.body("/feed/SITE/full.xml", "application/atom+xml", atom(
		[3]string{"Old story", base + "/SITE/science/old-story", "x9AbC"},
		[3]string{"New story", base + "/SITE/science/new-story", "k2LmN"}))
	id := addFeed(t, pool, base+"/feed/", "The Site")
	pool.Exec(ctx, "UPDATE rss_feeds SET site=$2 WHERE id=$1", id, base+"/")
	if _, err := Store(ctx, pool, id, []Item{{GUID: base + "/?p=1", Title: "Old story", Link: ptr(base + "/old-story/"),
		Published: mustTime(t, "2026-11-13T13:19:10Z")}}); err != nil {
		t.Fatal(err)
	}

	res, err := Refresh(ctx, pool, []int64{id}, false, 1)
	if err != nil || len(res.Errors) != 0 || res.New != 1 || res.Results[0].Notice != NoteSwitched {
		t.Fatalf("%+v %v", res, err)
	}
	if u := q1[string](t, pool, "SELECT url FROM rss_feeds WHERE id=$1", id); u != base+"/rss/SITE/full" {
		t.Fatalf("switched to %s", u)
	}
	if st := q1[string](t, pool, "SELECT status FROM rss_feeds WHERE id=$1", id); st != "" {
		t.Fatalf("status %q", st)
	}
	if n := q1[string](t, pool, "SELECT notice FROM rss_feeds WHERE id=$1", id); n != "The old feed address is gone. The app found the site's new feed and switched to it." {
		t.Fatalf("notice %q", n)
	}
	if old := q1[string](t, pool, "SELECT old_url FROM rss_feed_events WHERE feed_id=$1 AND kind='moved'", id); old != base+"/feed/" {
		t.Fatalf("old address in history: %q", old)
	}
	if n := q1[int64](t, pool, "SELECT count(*) FROM rss_items WHERE feed_id=$1 AND title='Old story'", id); n != 1 {
		t.Fatalf("the old story is there %d times", n)
	}
	if s.hit("/comments/feed/") != 0 {
		t.Fatal("comment feeds are not candidates")
	}
	// the next check reads the new address; nothing comes in twice
	res, _ = Refresh(ctx, pool, []int64{id}, false, 1)
	if res.New != 0 || q1[int64](t, pool, "SELECT count(*) FROM rss_items WHERE feed_id=$1", id) != 2 || s.hit("/feed/") != 1 {
		t.Fatalf("second check: %+v", res)
	}
}

// The new feed is already subscribed (the person added it, or the recommended list did): the old subscription is
// merged into it. One feed remains, with the old items, and nothing doubled.
func TestRediscoveredFeedAlreadySubscribedIsMerged(t *testing.T) {
	ctx := context.Background()
	pool := healthPool(t)
	s := newSite(t)
	base := s.srv.URL
	s.status("/feed/", http.StatusGone)
	s.body("/", "text/html", `<link rel="alternate" type="application/rss+xml" href="/rss">`)
	s.body("/rss", "application/rss+xml", rssDoc(item("Shared", base+"/new/shared", "n1", "Mon, 30 Nov 2026 10:00:00 GMT")))
	old := addFeed(t, pool, base+"/feed/", "Old sub")
	cur := addFeed(t, pool, base+"/rss", "New sub")
	Store(ctx, pool, old, []Item{{GUID: "o1", Title: "Only old", Link: ptr(base + "/o1")},
		{GUID: "o2", Title: "Shared", Link: ptr(base + "/old/shared"), Published: mustTime(t, "2026-11-30T09:00:00Z")}})
	pool.Exec(ctx, "UPDATE rss_items SET starred=true WHERE guid='o2'")
	Store(ctx, pool, cur, []Item{{GUID: "n1", Title: "Shared", Link: ptr(base + "/new/shared"), Published: mustTime(t, "2026-11-30T10:00:00Z")}})

	res, err := Refresh(ctx, pool, []int64{old}, false, 1)
	if err != nil || len(res.Errors) != 0 || res.Results[0].FeedID != cur || res.Results[0].Notice != NoteMerged {
		t.Fatalf("%+v %v", res, err)
	}
	if n := q1[int64](t, pool, "SELECT count(*) FROM rss_feeds"); n != 1 {
		t.Fatalf("%d feeds", n)
	}
	if n := q1[int64](t, pool, "SELECT count(*) FROM rss_items WHERE feed_id=$1", cur); n != 2 {
		t.Fatalf("%d items after the merge", n)
	}
	if !q1[bool](t, pool, "SELECT starred FROM rss_items WHERE title='Shared'") {
		t.Fatal("the kept story keeps its star")
	}
	if q1[string](t, pool, "SELECT old_url FROM rss_feed_events WHERE feed_id=$1 AND kind='moved'", cur) != base+"/feed/" {
		t.Fatal("history of the merge")
	}
}

// No new feed on the site: the feed is marked gone (a plain message, the detail kept) and checked weekly; the
// "Find the new feed" button switches it once the site advertises one.
func TestGoneFeedWithoutReplacementNeedsAttention(t *testing.T) {
	ctx := context.Background()
	pool := healthPool(t)
	s := newSite(t)
	base := s.srv.URL
	s.status("/feed/", http.StatusGone)
	s.body("/", "text/html", `<html>no feeds here</html>`)
	id := addFeed(t, pool, base+"/feed/", "Gone")

	res, _ := Refresh(ctx, pool, nil, true, 1)
	if len(res.Errors) != 1 || res.Errors[0][1] != "The feed no longer exists at this address (the site says it is gone)." ||
		res.Results[0].Status != StatusGone {
		t.Fatalf("%+v", res)
	}
	if d := q1[string](t, pool, "SELECT last_error_detail FROM rss_feeds WHERE id=$1", id); d != "HTTP 410 Gone from "+base+"/feed/" {
		t.Fatalf("detail %q", d)
	}
	// an hour later it would be due (every 60 minutes), but a gone feed waits a week
	pool.Exec(ctx, "UPDATE rss_feeds SET last_checked=now() - interval '2 hours' WHERE id=$1", id)
	if res, _ = Refresh(ctx, pool, nil, true, 1); res.Feeds != 0 {
		t.Fatalf("checked again within the week: %+v", res)
	}
	pool.Exec(ctx, "UPDATE rss_feeds SET last_checked=now() - interval '8 days' WHERE id=$1", id)
	if res, _ = Refresh(ctx, pool, nil, true, 1); res.Feeds != 1 {
		t.Fatalf("not checked after a week: %+v", res)
	}
	if n := q1[int64](t, pool, "SELECT count(*) FROM rss_feed_events WHERE feed_id=$1 AND kind='gone'", id); n != 1 {
		t.Fatalf("the history says gone once, not every week: %d", n)
	}

	r, err := FindFor(ctx, pool, id)
	if err != nil || r.Switched || !strings.Contains(r.Message, "doesn't advertise a feed") {
		t.Fatalf("%+v %v", r, err)
	}
	s.body("/", "text/html", `<link rel="alternate" type="application/rss+xml" href="/new.xml">`)
	s.body("/new.xml", "application/rss+xml", rssDoc(item("Hello", base+"/hello", "h", "Mon, 30 Nov 2026 10:00:00 GMT")))
	r, err = FindFor(ctx, pool, id)
	if err != nil || !r.Switched || r.New != 1 || r.Message != NoteSwitched {
		t.Fatalf("%+v %v", r, err)
	}
	if st := q1[string](t, pool, "SELECT status || '|' || url FROM rss_feeds WHERE id=$1", id); st != "|"+base+"/new.xml" {
		t.Fatalf("after the switch %q", st)
	}
}

// Two different feeds on the site: the app doesn't choose.
func TestTwoDifferentFeedsAreNotChosen(t *testing.T) {
	s := newSite(t)
	base := s.srv.URL
	s.body("/", "text/html", `<link rel="alternate" type="application/rss+xml" href="/news.xml">
		<link rel="alternate" type="application/rss+xml" href="/podcast.xml">`)
	s.body("/news.xml", "application/rss+xml", rssDoc(item("News", base+"/n", "n", "Mon, 30 Nov 2026 10:00:00 GMT")))
	s.body("/podcast.xml", "application/rss+xml", rssDoc(item("Episode", base+"/e", "e", "Mon, 30 Nov 2026 10:00:00 GMT")))
	f, err := FindNewFeed(context.Background(), base+"/feed/", "")
	if err != nil || f.Feed != nil || len(f.Candidates) != 2 {
		t.Fatalf("%+v %v", f, err)
	}
}

// 403: the feed is blocked (never worked around) and tried weekly; when the site lets it in again it is fine.
func TestBlockedFeedBacksOffWeekly(t *testing.T) {
	ctx := context.Background()
	pool := healthPool(t)
	s := newSite(t)
	s.status("/feed", http.StatusForbidden)
	id := addFeed(t, pool, s.srv.URL+"/feed", "Closed")
	res, _ := Refresh(ctx, pool, nil, true, 1)
	if len(res.Errors) != 1 || res.Errors[0][1] != "The site refuses automated access to this feed." || res.Results[0].Status != StatusBlocked {
		t.Fatalf("%+v", res)
	}
	if s.hit("/feed") != 1 || s.hit("/") != 0 {
		t.Fatal("one request, no rediscovery, no retry")
	}
	pool.Exec(ctx, "UPDATE rss_feeds SET last_checked=now() - interval '3 days' WHERE id=$1", id)
	if res, _ = Refresh(ctx, pool, nil, true, 1); res.Feeds != 0 {
		t.Fatal("a blocked feed waits a week")
	}
	s.body("/feed", "application/rss+xml", rssDoc(item("Open", "https://x.test/o", "o", "Mon, 30 Nov 2026 10:00:00 GMT")))
	if res, _ = Refresh(ctx, pool, []int64{id}, false, 1); res.New != 1 {
		t.Fatalf("%+v", res)
	}
	if st := q1[string](t, pool, "SELECT status || '|' || coalesce(last_error, '') FROM rss_feeds WHERE id=$1", id); st != "|" {
		t.Fatalf("cleared: %q", st)
	}
}

func ptr(s string) *string { return &s }

func mustTime(t *testing.T, s string) *time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return &v
}
