package clijobs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// A watched page whose site refuses automated access (403, as war.gov and aaro.mil answer): the watch shows a
// plain blocked state from the first failure (the technical line kept apart), is tried weekly instead of daily,
// is never retried or worked around, and comes back to normal when the site lets the app in again.
func TestWatchBlockedBacksOffWeekly(t *testing.T) {
	d := newDB(t)
	var hits atomic.Int32
	var open atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ufo/" {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		hits.Add(1)
		if !open.Load() {
			http.Error(w, "Access Denied", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html><body>No files yet</body></html>`))
	}))
	defer srv.Close()
	ctx := context.Background()
	env := &Env{Pool: d.Pool, Workspace: d.WS}
	d.exec(t, "INSERT INTO feeds(name, url, collection, every_hours) VALUES('pursue', $1, 'PURSUE releases', 24)", srv.URL+"/ufo/")
	state := func() (status, lastErr, detail string) {
		d.Pool.QueryRow(ctx, "SELECT status, coalesce(last_error, ''), coalesce(last_error_detail, '') FROM feeds WHERE name='pursue'").
			Scan(&status, &lastErr, &detail)
		return
	}

	if _, err := Run(t.Context(), env, []string{"watch", "check", "--due"}); err != nil {
		t.Fatal(err)
	}
	status, lastErr, detail := state()
	if status != "blocked" || lastErr != "The site refuses automated access to this page." ||
		detail != "HTTP 403 Forbidden from "+srv.URL+"/ufo/" || hits.Load() != 1 {
		t.Fatalf("after the first 403: %q %q %q, %d request(s)", status, lastErr, detail, hits.Load())
	}
	var cerr, cdetail string
	d.Pool.QueryRow(ctx, "SELECT error, error_detail FROM feed_checks ORDER BY id DESC LIMIT 1").Scan(&cerr, &cdetail)
	if cerr != lastErr || cdetail != detail {
		t.Fatalf("history: %q %q", cerr, cdetail)
	}
	// two days later a daily watch would be due; a blocked one waits a week
	d.exec(t, "UPDATE feeds SET last_checked=now() - interval '2 days'")
	Run(t.Context(), env, []string{"watch", "check", "--due"})
	if hits.Load() != 1 {
		t.Fatal("a blocked watch was checked again within the week")
	}
	d.exec(t, "UPDATE feeds SET last_checked=now() - interval '8 days'")
	Run(t.Context(), env, []string{"watch", "check", "--due"})
	if hits.Load() != 2 {
		t.Fatalf("not tried after a week: %d", hits.Load())
	}
	// the site lets the app in again: back to normal
	open.Store(true)
	Run(t.Context(), env, []string{"watch", "check", "pursue"})
	if status, lastErr, _ := state(); status != "" || lastErr != "" {
		t.Fatalf("after the site opened: %q %q", status, lastErr)
	}
}
