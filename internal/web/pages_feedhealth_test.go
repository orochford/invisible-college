package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dixie/internal/news"
	"dixie/webassets"
)

// The reader's notice for a document without page images, and its siblings, read as plain English.
func TestReaderNoticeWording(t *testing.T) {
	reader, review := webassets.Get("reader.html"), webassets.Get("review.html")
	for _, want := range []string{"This document has no page images.", "It was imported as text. The text is on the right.",
		"EPUB books contain text, not pages. The chapter is on the right."} {
		if !strings.Contains(reader, want) {
			t.Errorf("reader.html lacks %q", want)
		}
	}
	if !strings.Contains(review, "This document has no page images. Its text is on the right.") {
		t.Error("review.html: the no-page-image notice")
	}
	for name, page := range map[string]string{"reader.html": reader, "review.html": review} {
		for _, old := range []string{"No page image for this document", "the stored text is on the right", "what is on the right is"} {
			if strings.Contains(page, old) {
				t.Errorf("%s still says %q", name, old)
			}
		}
	}
	nw := webassets.Get("news.html")
	for _, want := range []string{"Blocked: this site refuses automated access, so the app can't check it.", "Find the new feed",
		"Open the page</a>", "It tries again once a week."} {
		if !strings.Contains(nw, want) {
			t.Errorf("news.html lacks %q", want)
		}
	}
}

// News → Sources shows a blocked watch's state and its weekly next check; the technical line is there for the
// tooltip and the history. News → Feeds: "Find the new feed" switches a gone feed, and its history lists the move.
func TestFeedAndSourceHealthRoutes(t *testing.T) {
	f := newSrcFix(t)
	ctx := context.Background()
	last := time.Now().Add(-time.Hour)
	f.exec(`INSERT INTO feeds(name, url, collection, every_hours, last_checked, last_error, last_error_detail, status)
		VALUES('pursue', 'https://www.war.gov/ufo/', 'PURSUE releases', 24, $1, 'The site refuses automated access to this page.',
		'HTTP 403 Forbidden from https://www.war.gov/ufo/', 'blocked')`, last)
	l := f.ok("GET", "/news/sources", nil)
	src := l["sources"].([]any)[0].(map[string]any)
	next, _ := time.Parse(time.RFC3339, src["next_check"].(string))
	if src["status"] != "blocked" || src["last_error_detail"] != "HTTP 403 Forbidden from https://www.war.gov/ufo/" ||
		next.Sub(last) < 6*24*time.Hour {
		t.Fatalf("blocked source %v", src)
	}

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Write([]byte(`<link rel="alternate" type="application/rss+xml" href="/rss/full">`))
		case "/rss/full":
			w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>S</title>
				<item><title>Hello</title><link>https://s.test/h</link><guid>h</guid></item></channel></rss>`))
		default:
			http.Error(w, "Gone", http.StatusGone)
		}
	}))
	defer site.Close()
	var id int64
	f.pool.QueryRow(ctx, `INSERT INTO rss_feeds(url, title, status, last_error) VALUES($1, 'Site', 'gone',
		'The feed no longer exists at this address (the site says it is gone).') RETURNING id`, site.URL+"/feed/").Scan(&id)
	m := f.ok("POST", "/news/feed/"+itoa64(id)+"/find", map[string]any{})
	if m["switched"] != true || m["message"] != news.NoteSwitched || m["url"] != site.URL+"/rss/full" || m["new"] != 1.0 {
		t.Fatalf("find: %v", m)
	}
	h := f.ok("GET", "/news/feed/"+itoa64(id)+"/history", nil)
	ev := h["events"].([]any)
	if len(ev) != 1 || ev[0].(map[string]any)["old_url"] != site.URL+"/feed/" || ev[0].(map[string]any)["note"] != news.NoteSwitched {
		t.Fatalf("history %v", h)
	}
	var status string
	f.pool.QueryRow(ctx, "SELECT status FROM rss_feeds WHERE id=$1", id).Scan(&status)
	if status != "" {
		t.Errorf("status after the switch %q", status)
	}
}
