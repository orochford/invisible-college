package clijobs

import (
	"context"
	"testing"
)

// A new area gets the official report counts without anyone running the job, once per version of the list.
func TestSeedRefcounts(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	n, err := SeedRefcounts(ctx, d.Pool)
	if err != nil || n < 30 {
		t.Fatalf("first start: %d, %v", n, err)
	}
	var rows int
	d.Pool.QueryRow(ctx, "SELECT count(*) FROM reference_counts").Scan(&rows)
	if rows != n {
		t.Fatalf("%d rows, %d loaded", rows, n)
	}
	if n, err := SeedRefcounts(ctx, d.Pool); err != nil || n != 0 {
		t.Fatalf("second start reloaded: %d, %v", n, err)
	}
	// an update that changes the list loads it again
	d.exec(t, "UPDATE settings SET value='old' WHERE key='"+refcountsKey+"'")
	d.exec(t, "DELETE FROM reference_counts")
	if n, err := SeedRefcounts(ctx, d.Pool); err != nil || n < 30 {
		t.Fatalf("after an update: %d, %v", n, err)
	}
	// the job needs no checkout: it works with no Repo at all (the installed app)
	if err := RunInline(ctx, Setup{Pool: d.Pool, Workspace: d.WS, DSN: d.DSN}, []string{"refcounts"}); err != nil {
		t.Fatalf("job without a checkout: %v", err)
	}
}
