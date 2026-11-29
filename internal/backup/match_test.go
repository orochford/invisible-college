package backup

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"dixie/internal/testdb"
)

// fakeTools writes a pg_dump/pg_restore pair into dir that report the given major version.
func fakeTools(t *testing.T, dir, major string) {
	t.Helper()
	os.MkdirAll(dir, 0o755)
	for _, n := range []string{"pg_dump", "pg_restore"} {
		script := "#!/bin/sh\necho '" + n + " (PostgreSQL) " + major + ".2'\n"
		if err := os.WriteFile(filepath.Join(dir, n), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// TestMatchServer: tools newer than the server are swapped for the server version's own client tools when they
// are installed where packages put them, and refused with a clear message when they aren't (a PostgreSQL 17 dump
// sets transaction_timeout, which a 16 server rejects on restore).
func TestMatchServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fakes")
	}
	ctx := context.Background()
	dsn := testdb.New(t)
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Skip(err)
	}
	var num int
	c.QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&num)
	c.Close(ctx)
	server := num / 10000
	newer := "99" // newer than any server
	base := t.TempDir()
	fakeTools(t, filepath.Join(base, "path"), newer)
	own := filepath.Join(base, "own")
	fakeTools(t, own, strconv.Itoa(server))
	old := serverToolDirs
	t.Cleanup(func() { serverToolDirs = old })

	// no matching client tools installed: refused, saying what to install
	serverToolDirs = func(int) []string { return []string{filepath.Join(base, "missing")} }
	tl := Tools{Dump: filepath.Join(base, "path", "pg_dump"), Restore: filepath.Join(base, "path", "pg_restore")}
	err = tl.MatchServer(ctx, dsn)
	if err == nil || !strings.Contains(err.Error(), "newer than the server") || !strings.Contains(err.Error(), "client tools") {
		t.Fatalf("want a refusal, got %v", err)
	}

	// the server version's own tools installed: used instead
	serverToolDirs = func(m int) []string {
		if m != server {
			t.Errorf("looked for version %d, server is %d", m, server)
		}
		return []string{filepath.Join(base, "missing"), own}
	}
	tl = Tools{Dump: filepath.Join(base, "path", "pg_dump"), Restore: filepath.Join(base, "path", "pg_restore")}
	if err := tl.MatchServer(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	if tl.Dump != filepath.Join(own, "pg_dump") || tl.Restore != filepath.Join(own, "pg_restore") {
		t.Fatalf("tools not switched: %+v", tl)
	}

	// already matching: left alone
	tl2 := Tools{Dump: filepath.Join(own, "pg_dump"), Restore: filepath.Join(own, "pg_restore")}
	if err := tl2.MatchServer(ctx, dsn); err != nil || tl2.Dump != filepath.Join(own, "pg_dump") {
		t.Fatalf("matching tools changed: %v %+v", err, tl2)
	}
}
