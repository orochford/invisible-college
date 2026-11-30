package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/config"
	"dixie/internal/testdb"
)

// A new UAP area gets its default feeds and page watches when its database is created; an area that exists
// already never gets them on a start (only on a click: internal/web's getstarted, the setup wizard).
func TestDefaultFeedsOnlyOnCreation(t *testing.T) {
	home, repo := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	os.MkdirAll(filepath.Join(repo, "profiles"), 0o755)
	db1, admin := testdb.New(t), testdb.New(t)
	b := make([]byte, 6)
	rand.Read(b)
	fresh := "dixie_gotest_" + hex.EncodeToString(b)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if c, err := pgx.Connect(ctx, admin); err == nil {
			c.Exec(ctx, `DROP DATABASE IF EXISTS "`+fresh+`" WITH (FORCE)`)
			c.Close(ctx)
		}
	})
	base := admin[:strings.LastIndex(admin, "/")]
	cfg := config.Config{Repo: repo, DatabaseURL: admin, EmbeddingDim: 1024, WorkspacePath: t.TempDir()}
	open := func(db string) int {
		t.Helper()
		writeProfile(t, home, "invisible-college", "features = [\"sightings\", \"sky\"]\n[storage]\ndatabase = \""+db+"\"\n")
		areas, err := openAreas(context.Background(), cfg, serveOpts{def: "invisible-college", only: []string{"invisible-college"}})
		if err != nil {
			t.Fatal(err)
		}
		defer areas[0].pool.Close()
		var n int
		if err := areas[0].pool.QueryRow(context.Background(), "SELECT (SELECT count(*) FROM rss_feeds) + (SELECT count(*) FROM feeds)").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// a database without a schema yet (testdb.New's) is a new area: the default list goes in on its first start
	if n := open(dbName(db1)); n != 11+2 {
		t.Fatalf("new area: %d feeds and watches, want 13", n)
	}
	// the person removes every feed; the next start adds none back
	pc, _ := pgx.Connect(context.Background(), base+"/"+dbName(db1))
	pc.Exec(context.Background(), "DELETE FROM rss_feeds; DELETE FROM feeds")
	pc.Close(context.Background())
	if n := open(dbName(db1)); n != 0 {
		t.Errorf("feeds added again on a later start: %d", n)
	}
	// a database that does not exist yet is created, with the default list
	if n := open(fresh); n != 13 {
		t.Errorf("new area: %d feeds and watches, want 13", n)
	}
}
