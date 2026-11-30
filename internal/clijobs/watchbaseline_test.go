package clijobs

import (
	"context"
	"strings"
	"testing"

	"dixie/internal/feedpack"
)

// A page watch a feed pack added: its first check records the links the page has without downloading them;
// later checks download what is new.
func TestWatchFirstCheckBaseline(t *testing.T) {
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	old := fetchDelay
	fetchDelay = 0
	t.Cleanup(func() { fetchDelay = old })
	gd := newDB(t)
	fm := newFakeModel(t, gd, importReplies(), "small", "vision")
	var lines []string
	env := importEnv(t, gd, fm, newFakeWorker(t), &lines)
	site, more := feedSite(t)
	ctx := context.Background()
	gd.exec(t, "INSERT INTO feeds(name, url, collection, every_hours) VALUES('rel', $1, 'Releases', 24)", site.URL+"/rel/index.html")
	gd.exec(t, "INSERT INTO settings(key, value) VALUES($1, '[\"rel\"]')", feedpack.BaselineKey)
	if _, err := Run(t.Context(), env, []string{"watch", "check", "--due"}); err != nil {
		t.Fatal(err)
	}
	var docs, seen int
	gd.Pool.QueryRow(ctx, "SELECT count(*) FROM documents").Scan(&docs)
	gd.Pool.QueryRow(ctx, "SELECT count(*) FROM feed_links WHERE status='baseline'").Scan(&seen)
	if docs != 0 || seen != 2 || !strings.Contains(strings.Join(lines, "\n"), "baseline: 2 link(s) recorded") {
		t.Fatalf("first check: %d documents, %d baseline links\n%s", docs, seen, strings.Join(lines, "\n"))
	}
	if b := feedpack.BaselinePending(ctx, gd.Pool); b["rel"] {
		t.Error("still pending after its baseline")
	}
	more()
	lines = nil
	if _, err := Run(t.Context(), env, []string{"watch", "check", "rel"}); err != nil {
		t.Fatal(err)
	}
	gd.Pool.QueryRow(ctx, "SELECT count(*) FROM documents").Scan(&docs)
	if docs != 1 {
		t.Errorf("second check imported %d documents, want the 1 new one\n%s", docs, strings.Join(lines, "\n"))
	}
}
