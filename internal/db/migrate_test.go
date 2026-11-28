package db

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"

	"dixie/internal/testdb"
	"dixie/migrations"
)

func TestApplyOnceRefuseEditsRollBackFailures(t *testing.T) {
	ctx := context.Background()
	c, err := pgx.Connect(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	fsys := fstest.MapFS{
		"0001_a.sql": {Data: []byte("CREATE EXTENSION IF NOT EXISTS vector; CREATE TABLE IF NOT EXISTS mig_a (v vector(@EMBEDDING_DIM@));")},
		"0002_b.sql": {Data: []byte("CREATE TABLE IF NOT EXISTS mig_b (x int); CREATE TABLE IF NOT EXISTS mig_c (y int);")},
	}
	got, err := Apply(ctx, c, fsys, 8, "")
	if err != nil || strings.Join(got, ",") != "0001_a,0002_b" {
		t.Fatalf("first apply: %v %v", got, err)
	}
	if got, err = Apply(ctx, c, fsys, 8, ""); err != nil || len(got) != 0 {
		t.Fatalf("second apply should do nothing: %v %v", got, err)
	}
	var dim int
	c.QueryRow(ctx, "SELECT atttypmod FROM pg_attribute WHERE attrelid='mig_a'::regclass AND attname='v'").Scan(&dim)
	if dim != 8 {
		t.Fatalf("placeholder not filled: dim %d", dim)
	}
	fsys["0002_b.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE IF NOT EXISTS mig_b (x int, y int);")}
	if _, err = Apply(ctx, c, fsys, 8, ""); err == nil || !strings.Contains(err.Error(), "edited") {
		t.Fatalf("edited migration should be refused, got %v", err)
	}
	fsys["0002_b.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE IF NOT EXISTS mig_b (x int); CREATE TABLE IF NOT EXISTS mig_c (y int);")}
	fsys["0003_bad.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE mig_d (x int); CREATE TABLE mig_a (x int);")}
	if _, err = Apply(ctx, c, fsys, 8, ""); err == nil {
		t.Fatal("failing migration should error")
	}
	var exists bool
	c.QueryRow(ctx, "SELECT to_regclass('mig_d') IS NOT NULL").Scan(&exists)
	if exists {
		t.Fatal("failed migration was not rolled back")
	}
	_, _, pending, _ := Status(ctx, c, fsys)
	if strings.Join(pending, ",") != "0003_bad" {
		t.Fatalf("pending = %v", pending)
	}
}

func TestRealMigrationsApply(t *testing.T) {
	ctx := context.Background()
	c, err := pgx.Connect(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := Apply(ctx, c, migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"documents", "chunks", "jobs", "rss_items", "report_families", "import_claims"} {
		var ok bool
		c.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", tbl).Scan(&ok)
		if !ok {
			t.Errorf("table %s missing", tbl)
		}
	}
}
