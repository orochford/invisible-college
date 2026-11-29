package pgembed

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"

	"dixie/internal/paths"
)

// TestStartStop runs the bundled Postgres from DIXIE_PG_BIN (the packaging workflow sets it; skipped elsewhere):
// initdb, start on a free port, the vector extension, a second Start that shares the server, a clean stop and
// a restart on the same cluster.
func TestStartStop(t *testing.T) {
	if os.Getenv("DIXIE_PG_BIN") == "" {
		t.Skip("DIXIE_PG_BIN not set")
	}
	paths.SetRoot(t.TempDir())
	defer paths.SetRoot("")
	ctx := context.Background()
	s, err := Start(ctx, func(s string) { t.Log(s) })
	if err != nil {
		t.Fatal(err)
	}
	if !s.Owned() {
		t.Fatal("first start not owned")
	}
	c, err := pgx.Connect(ctx, s.DSN(""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS vector"); err != nil {
		t.Fatal(err)
	}
	var d float64
	c.QueryRow(ctx, "SELECT '[1,2,3]'::vector <-> '[3,2,1]'").Scan(&d)
	c.Close(ctx)
	if d < 2.8 || d > 2.9 {
		t.Errorf("distance %v", d)
	}
	s2, err := Start(ctx, func(s string) { t.Log(s) })
	if err != nil || s2.Owned() || s2.Port != s.Port {
		t.Fatalf("second start: %v owned=%v port %d/%d", err, s2.Owned(), s2.Port, s.Port)
	}
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths.PGData() + "/postmaster.pid"); err == nil {
		t.Fatal("still running after Stop")
	}
	s3, err := Start(ctx, func(s string) { t.Log(s) })
	if err != nil || !s3.Owned() {
		t.Fatalf("restart: %v", err)
	}
	s3.Stop()
}
