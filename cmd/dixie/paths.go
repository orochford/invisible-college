package main

import (
	"context"
	"flag"
	"fmt"
	"path/filepath"

	"dixie/internal/backup"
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
		res, err := backup.BackfillLibraryPaths(ctx, p.DSN(cfg), root, *dry)
		if err != nil {
			return fmt.Errorf("%s: %w", n, err)
		}
		verb := "updated"
		if *dry {
			verb = "would update"
		}
		fmt.Printf("%s (%s): %d document(s) with a file path, %d already relative, %s %d, %d outside %s\n",
			n, p.Database, res.WithPath, res.Already, verb, res.Updated, res.Outside, root)
	}
	return nil
}
