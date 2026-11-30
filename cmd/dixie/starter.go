package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/clijobs"
	"dixie/internal/config"
	"dixie/internal/paths"
	"dixie/internal/profile"
	"dixie/internal/starter"
	"dixie/internal/web"
)

// runStarter is `starter flags | flag SLUG ... | export ... | install FILE`.
func runStarter(cfg config.Config, name string, args []string) error {
	usage := fmt.Errorf("usage: dixie starter flags [--licences FILE] | flag SLUG --shippable|--not-shippable [--licence T] [--attribution T] [--source URL]" +
		" | export --out FILE.zip [--licences FILE] [--admin DSN] [--keep] [--no-families] [--lib-root DIR] [--dry-run] | install FILE.zip" +
		" | index --zip FILE.zip --url URL --key KEYFILE [--out starter.json] | verify [--feed URL]")
	if len(args) == 0 {
		return usage
	}
	if args[0] == "index" { // the signed starter.json for a published pack (no database)
		fs := flag.NewFlagSet("starter index", flag.ExitOnError)
		zipf := fs.String("zip", "", "the pack (dixie starter export)")
		u := fs.String("url", "", "where the pack is published (https)")
		key := fs.String("key", "", "the signing key file (dixie update keygen)")
		lic := fs.String("licence", "", "licence summary (default: each collection's from the manifest)")
		out := fs.String("out", "starter.json", "the index to write")
		fs.Parse(args[1:])
		if *zipf == "" || *u == "" || *key == "" {
			return fmt.Errorf("usage: dixie starter index --zip FILE.zip --url URL --key KEYFILE [--licence TEXT] [--out starter.json]")
		}
		b, err := starter.SignIndex(*zipf, *u, *key, *lic)
		if err != nil {
			return err
		}
		if err := os.WriteFile(*out, b, 0o644); err != nil {
			return err
		}
		fmt.Printf("wrote %s for %s\n", *out, *u)
		return nil
	}
	if args[0] == "verify" { // fetch a starter.json and check it against this build's keys (no database)
		fs := flag.NewFlagSet("starter verify", flag.ExitOnError)
		feed := fs.String("feed", starter.FeedURL(), "the index (DIXIE_STARTER_FEED, config/starter.json)")
		fs.Parse(args[1:])
		ix, err := starter.FetchIndex(context.Background(), *feed, nil)
		if err != nil {
			return err
		}
		fmt.Printf("ok: %s verifies against this build's keys\n  %s (%s)\n  %s\n  %d bytes, sha256 %s\n",
			*feed, ix.Summary(), ix.Date, ix.URL, ix.Size, ix.SHA256)
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	p, err := profile.Load(cfg, name)
	if err != nil {
		return err
	}
	switch args[0] {
	case "flags":
		fs := flag.NewFlagSet("starter flags", flag.ExitOnError)
		lic := fs.String("licences", "", "licence file (packaging/starter-licences.toml) to apply over the database's flags")
		fs.Parse(args[1:])
		lf, err := starter.LoadLicences(*lic)
		if err != nil {
			return err
		}
		ccfg, err := pgx.ParseConfig(p.DSN(cfg))
		if err != nil {
			return err
		}
		ccfg.RuntimeParams["default_transaction_read_only"] = "on"
		conn, err := pgx.ConnectConfig(ctx, ccfg)
		if err != nil {
			return err
		}
		defer conn.Close(ctx)
		cs, err := starter.Flags(ctx, conn, lf)
		if err != nil {
			return err
		}
		for _, c := range cs {
			mark := "no "
			if c.Licence.Shippable {
				mark = "YES"
			}
			fmt.Printf("%s  %-28s %5d docs  (%s)  %s\n", mark, c.Slug, c.Documents, c.FlagFrom, c.Licence.Licence)
		}
		return nil
	case "flag":
		if len(args) < 2 {
			return usage
		}
		fs := flag.NewFlagSet("starter flag", flag.ExitOnError)
		ship := fs.Bool("shippable", false, "the licence allows redistribution")
		fs.Bool("not-shippable", false, "the default")
		lic := fs.String("licence", "", "licence text")
		attr := fs.String("attribution", "", "attribution line")
		src := fs.String("source", "", "source URL")
		fs.Parse(args[2:])
		conn, err := pgx.Connect(ctx, p.DSN(cfg))
		if err != nil {
			return err
		}
		defer conn.Close(ctx)
		return starter.SetFlag(ctx, conn, args[1], starter.Licence{Shippable: *ship, Licence: *lic, Attribution: *attr, Source: *src})
	case "export":
		fs := flag.NewFlagSet("starter export", flag.ExitOnError)
		out := fs.String("out", "", "the pack to write (FILE.zip; a FILE.manifest.json is written beside it)")
		lic := fs.String("licences", "", "licence file; wins over the database's flags")
		admin := fs.String("admin", "", "a Postgres server where the export database is made (default: DATABASE_URL's)")
		keep := fs.Bool("keep", false, "keep the export database")
		noFam := fs.Bool("no-families", false, "skip families --rebuild (it names families with the model)")
		root := fs.String("lib-root", paths.Library(), "the library root the stored file paths start with")
		dry := fs.Bool("dry-run", false, "build and check, report the sizes, write no file")
		dropLeaks := fs.Bool("drop-leaks", false, "leave out the sightings and evidence whose quote is found only in unflagged documents, then check again")
		fs.Parse(args[1:])
		if *out == "" && !*dry {
			return usage
		}
		if *dry {
			*out = ""
		}
		lf, err := starter.LoadLicences(*lic)
		if err != nil {
			return err
		}
		if *admin == "" {
			*admin = cfg.DatabaseURL
		}
		steps := starter.DefaultSteps
		if *noFam {
			steps = nil
			for _, s := range starter.DefaultSteps {
				if s[0] != "families" {
					steps = append(steps, s)
				}
			}
		}
		m, err := starter.Export(ctx, starter.Options{SourceDSN: p.DSN(cfg), AdminDSN: *admin, Keep: *keep, DropLeaks: *dropLeaks, Licences: lf,
			LibRoot: *root, Out: *out, Dim: cfg.EmbeddingDim, Steps: steps, AreaName: p.Name, AppVersion: version,
			Say: func(s string) { fmt.Println(s) },
			Recompute: func(ctx context.Context, dsn, ws string, pool *pgxpool.Pool, argv []string) error {
				return clijobs.RunInline(ctx, clijobs.Setup{Pool: pool, Workspace: ws, Repo: cfg.Repo, DSN: dsn,
					Graph: web.NewGraphFix(pool, nil), Worker: envStr("DIXIE_WORKER_URL", "")}, argv)
			}})
		if m != nil {
			b, _ := json.MarshalIndent(struct {
				Tables []starter.TableInfo `json:"tables"`
				Checks starter.Checks      `json:"checks"`
				Re     any                 `json:"recomputed"`
			}{m.Tables, m.Checks, m.Recomputed}, "", "  ")
			fmt.Println(string(b))
			var raw, packed int64
			for _, t := range m.Tables {
				raw += t.Bytes
				packed += t.Packed
			}
			fmt.Printf("total: %d table(s), %.1f MB uncompressed", len(m.Tables), float64(raw)/1e6)
			if *out != "" {
				if st, err := os.Stat(*out); err == nil {
					fmt.Printf(", pack %s %.1f MB", *out, float64(st.Size())/1e6)
				}
			}
			fmt.Println()
		}
		return err
	case "install":
		if len(args) != 2 {
			return usage
		}
		res, err := starter.Install(ctx, args[1], p.DSN(cfg), p.Database, p.Workspace, func(s string) { fmt.Println(s) })
		if err != nil {
			return err
		}
		fmt.Printf("installed into %s: %d table(s)%s\n", p.Name, len(res.Tables), strings.Repeat("", 0))
		return nil
	}
	return usage
}
