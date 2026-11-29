package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"path/filepath"

	"github.com/jackc/pgx/v5"

	"dixie/internal/config"
	"dixie/internal/paths"
	"dixie/internal/pgembed"
	"dixie/internal/profile"
)

// runPaths is `paths` (print the layout) and `paths backfill [--from DIR] [--dry-run] [--all-profiles A,B]`: add
// meta.library_path / meta.library_frames to documents whose original_path (frames) lie under the library root
// (or under --from, the folder the library was in when they were imported). Only adds JSON keys; idempotent;
// --dry-run opens a read-only transaction and only counts.
func runPaths(cfg config.Config, name string, args []string) error {
	if len(args) == 0 || args[0] == "show" {
		fmt.Printf("layout     %s\n", map[bool]string{true: "app (" + paths.Root() + ")", false: "XDG"}[paths.AppLayout()])
		for _, l := range [][2]string{{"config", paths.Config()}, {"env file", paths.EnvFile()}, {"profiles", paths.Profiles()},
			{"workspace", paths.Workspace()}, {"library", paths.Library()}, {"cache", paths.Cache()}, {"bin", paths.Bin()},
			{"postgres", paths.PGData()}, {"logs", paths.Logs()}, {"run", paths.Run()}, {"resources", paths.Resources()},
			{"pg binaries", pgembed.BinDir()}} {
			fmt.Printf("%-10s %s\n", l[0], l[1])
		}
		return nil
	}
	if args[0] != "backfill" {
		return fmt.Errorf("usage: dixie paths [show | backfill [--from DIR] [--dry-run] [--all-profiles A,B]]")
	}
	fs := flag.NewFlagSet("paths backfill", flag.ExitOnError)
	from := fs.String("from", "", "the library root the stored absolute paths start with (default: the current one)")
	dry := fs.Bool("dry-run", false, "count only, in a read-only transaction")
	all := fs.String("all-profiles", "", "comma-separated profiles (default: just --profile)")
	fs.Parse(args[1:])
	root := paths.Library()
	if *from != "" {
		root = filepath.Clean(paths.ExpandHome(*from))
	}
	names := []string{name}
	if *all != "" {
		names = splitComma(*all)
	}
	ctx := context.Background()
	for _, n := range names {
		p, err := profile.Load(cfg, n)
		if err != nil {
			return err
		}
		res, err := backfillLibraryPaths(ctx, p.DSN(cfg), root, *dry)
		if err != nil {
			return fmt.Errorf("%s: %w", n, err)
		}
		verb := "updated"
		if *dry {
			verb = "would update"
		}
		fmt.Printf("%s (%s): %d document(s) with a file path, %d already relative, %s %d, %d outside %s\n",
			n, p.Database, res.withPath, res.already, verb, res.updated, res.outside, root)
	}
	return nil
}

type backfillResult struct{ withPath, already, updated, outside int }

func backfillLibraryPaths(ctx context.Context, dsn, root string, dry bool) (backfillResult, error) {
	var r backfillResult
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return r, err
	}
	defer conn.Close(ctx)
	mode := pgx.ReadWrite
	if dry {
		mode = pgx.ReadOnly
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: mode})
	if err != nil {
		return r, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `SELECT id, meta->>'original_path', meta->'frames', meta ? 'library_path'
		FROM documents WHERE meta ? 'original_path' OR jsonb_typeof(meta->'frames') = 'array' ORDER BY id`)
	if err != nil {
		return r, err
	}
	type upd struct {
		id    int64
		patch map[string]any
	}
	var todo []upd
	for rows.Next() {
		var id int64
		var orig *string
		var framesRaw []byte
		var has bool
		if err := rows.Scan(&id, &orig, &framesRaw, &has); err != nil {
			rows.Close()
			return r, err
		}
		r.withPath++
		if has {
			r.already++
			continue
		}
		patch := map[string]any{}
		if orig != nil {
			if rel := paths.LibraryRelFrom(root, *orig); rel != "" {
				patch["library_path"] = rel
			}
		}
		var frames []string
		if json.Unmarshal(framesRaw, &frames) == nil && len(frames) > 0 {
			rel := make([]string, len(frames))
			ok := false
			for i, f := range frames {
				rel[i] = paths.LibraryRelFrom(root, f)
				ok = ok || rel[i] != ""
			}
			if ok {
				patch["library_frames"] = rel
			}
		}
		if len(patch) == 0 {
			r.outside++
			continue
		}
		todo = append(todo, upd{id, patch})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return r, err
	}
	r.updated = len(todo)
	if dry {
		return r, nil
	}
	for _, u := range todo {
		js, _ := json.Marshal(u.patch)
		if _, err := tx.Exec(ctx, `UPDATE documents SET meta = meta || $2::jsonb WHERE id=$1 AND NOT meta ? 'library_path'`, u.id, js); err != nil {
			return r, err
		}
	}
	return r, tx.Commit(ctx)
}
