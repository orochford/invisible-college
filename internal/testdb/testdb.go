// Package testdb creates a throwaway database for a test (like tests/conftest.py) and skips the test when the
// development Postgres (DIXIE_TEST_ADMIN_DSN, default 127.0.0.1:5433) isn't reachable.
package testdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func adminDSN() string {
	if v := os.Getenv("DIXIE_TEST_ADMIN_DSN"); v != "" {
		return v
	}
	return "postgresql://dixie:dixie@127.0.0.1:5433/dixie"
}

// New returns the DSN of a fresh empty database, dropped when the test ends.
func New(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, adminDSN())
	if err != nil {
		t.Skipf("no test Postgres: %v", err)
	}
	b := make([]byte, 6)
	rand.Read(b)
	name := "dixie_gotest_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, `CREATE DATABASE "`+name+`"`); err != nil {
		admin.Close(ctx)
		t.Fatalf("create test db: %v", err)
	}
	admin.Close(ctx)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if a, err := pgx.Connect(ctx, adminDSN()); err == nil {
			a.Exec(ctx, `DROP DATABASE IF EXISTS "`+name+`" WITH (FORCE)`)
			a.Close(ctx)
		}
	})
	i := strings.LastIndex(adminDSN(), "/")
	return adminDSN()[:i] + "/" + name
}
