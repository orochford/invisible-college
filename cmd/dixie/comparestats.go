package main

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/clijobs"
	"dixie/internal/config"
	"dixie/internal/profile"
)

// runCompareStats is `debug compare-stats JOB REF.json [OUTDIR]`: run the Go version of a statistics job
// (graph-communities, flaps, resemblance) on the profile's database over a read-only connection and compare it
// with a Python reference dump (see docs/stats-comparison.md). Results go to OUTDIR as JSON; nothing is written
// to the database and no model is called.
func runCompareStats(cfg config.Config, name string, args []string) error {
	if len(args) < 2 || len(args) > 3 {
		return fmt.Errorf("usage: dixie debug compare-stats graph-communities|flaps|resemblance REF.json [OUTDIR]")
	}
	out := "/tmp/claude-1000/stats"
	if len(args) == 3 {
		out = args[2]
	}
	p, err := profile.Load(cfg, name)
	if err != nil {
		return err
	}
	pcfg, err := pgxpool.ParseConfig(p.DSN(cfg))
	if err != nil {
		return err
	}
	pcfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	pcfg.MaxConns = 2
	ctx := context.Background()
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	return clijobs.CompareStats(ctx, pool, args[0], args[1], out, func(m string) { fmt.Println(m) })
}
