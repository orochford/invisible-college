// Package db opens the profile database and applies the shared migrations (same contract as dixie/migrate.py:
// NNNN_slug.sql files, schema_migrations(version, name, sha256), pg_advisory_lock(865201), one transaction per
// file with a lock timeout, @EMBEDDING_DIM@ filled from DIXIE_EMBEDDING_DIM, edited files refused).
package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"log"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

const LockKey = 865201

var nameRE = regexp.MustCompile(`^(\d{4})_([a-z0-9_]+)\.sql$`)

type Migration struct {
	Version int
	Name    string
	SQL     string
	SHA256  string
}

func (m Migration) Label() string { return fmt.Sprintf("%04d_%s", m.Version, m.Name) }

func Load(fsys fs.FS) ([]Migration, error) {
	names, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	var out []Migration
	seen := map[int]bool{}
	for _, n := range names {
		m := nameRE.FindStringSubmatch(n)
		if m == nil {
			return nil, fmt.Errorf("badly named migration file %s (want NNNN_slug.sql)", n)
		}
		raw, err := fs.ReadFile(fsys, n)
		if err != nil {
			return nil, err
		}
		v, _ := strconv.Atoi(m[1])
		if seen[v] {
			return nil, fmt.Errorf("duplicate migration version %04d", v)
		}
		seen[v] = true
		sum := sha256.Sum256(raw)
		out = append(out, Migration{Version: v, Name: m[2], SQL: string(raw), SHA256: hex.EncodeToString(sum[:])})
	}
	return out, nil
}

func applied(ctx context.Context, c *pgx.Conn) (map[int]string, error) {
	var exists bool
	if err := c.QueryRow(ctx, "SELECT to_regclass('schema_migrations') IS NOT NULL").Scan(&exists); err != nil {
		return nil, err
	}
	out := map[int]string{}
	if !exists {
		return out, nil
	}
	rows, err := c.Query(ctx, "SELECT version, sha256 FROM schema_migrations")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var v int
		var s string
		if err := rows.Scan(&v, &s); err != nil {
			return nil, err
		}
		out[v] = s
	}
	return out, rows.Err()
}

func pending(ms []Migration, done map[int]string) ([]Migration, error) {
	known := map[int]Migration{}
	for _, m := range ms {
		known[m.Version] = m
	}
	for v, sha := range done {
		m, ok := known[v]
		if !ok { // a newer program applied it (migrations only add): carry on, but say so
			log.Printf("warning: database has migration %04d, which this program doesn't know; update it", v)
			continue
		}
		if m.SHA256 != sha {
			return nil, fmt.Errorf("migration %s.sql was edited after it was applied (sha256 differs); "+
				"put the change in a new migration instead", m.Label())
		}
	}
	var out []Migration
	for _, m := range ms {
		if _, ok := done[m.Version]; !ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// Apply brings the database up to date; it returns the labels applied (none when already current).
func Apply(ctx context.Context, c *pgx.Conn, fsys fs.FS, embeddingDim int, lockTimeout string) ([]string, error) {
	ms, err := Load(fsys)
	if err != nil {
		return nil, err
	}
	done, err := applied(ctx, c)
	if err != nil {
		return nil, err
	}
	todo, err := pending(ms, done)
	if err != nil || len(todo) == 0 {
		return nil, err
	}
	if _, err := c.Exec(ctx, "SELECT pg_advisory_lock($1)", LockKey); err != nil {
		return nil, err
	}
	defer c.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", LockKey)
	if _, err := c.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY,
		name TEXT NOT NULL, sha256 TEXT NOT NULL, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		return nil, err
	}
	if done, err = applied(ctx, c); err != nil { // re-read under the lock
		return nil, err
	}
	if todo, err = pending(ms, done); err != nil {
		return nil, err
	}
	if lockTimeout == "" {
		lockTimeout = "30s"
	}
	var labels []string
	for _, m := range todo {
		sql := strings.ReplaceAll(m.SQL, "@EMBEDDING_DIM@", strconv.Itoa(embeddingDim))
		err := pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '"+strings.ReplaceAll(lockTimeout, "'", "")+"'"); err != nil {
				return err
			}
			// simple protocol: a migration file may hold many statements
			if _, err := tx.Exec(ctx, sql, pgx.QueryExecModeSimpleProtocol); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "INSERT INTO schema_migrations(version, name, sha256) VALUES($1, $2, $3)",
				m.Version, m.Name, m.SHA256)
			return err
		})
		if err != nil {
			return labels, fmt.Errorf("migration %s: %w", m.Label(), err)
		}
		labels = append(labels, m.Label())
	}
	return labels, nil
}

// Status reports the latest known version and what is applied or pending.
func Status(ctx context.Context, c *pgx.Conn, fsys fs.FS) (latest int, appliedVersions []int, pendingLabels []string, err error) {
	ms, err := Load(fsys)
	if err != nil {
		return 0, nil, nil, err
	}
	done, err := applied(ctx, c)
	if err != nil {
		return 0, nil, nil, err
	}
	for v := range done {
		appliedVersions = append(appliedVersions, v)
	}
	sort.Ints(appliedVersions)
	for _, m := range ms {
		if _, ok := done[m.Version]; !ok {
			pendingLabels = append(pendingLabels, m.Label())
		}
		latest = m.Version
	}
	return latest, appliedVersions, pendingLabels, nil
}
