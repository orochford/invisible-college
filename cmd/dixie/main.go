// Command dixie is the Go server for Dixie: `serve` runs the web UI (owning ported routes, proxying the rest to
// the Python web UI), `migrate` brings profile databases up to date, `version` prints the build.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/config"
	"dixie/internal/db"
	"dixie/internal/profile"
	"dixie/internal/web"
	"dixie/migrations"
)

var version = "dev" // set with -ldflags "-X main.version=..."

func usage() {
	fmt.Fprintf(os.Stderr, `dixie %s

usage:
  dixie [--profile NAME] serve [--port 8766] [--lan] [--python URL] [--worker URL]
  dixie [--profile NAME] migrate [--status] [--all-profiles NAME,NAME...]
  dixie version
`, version)
}

func main() {
	log.SetFlags(log.LstdFlags)
	global := flag.NewFlagSet("dixie", flag.ExitOnError)
	prof := global.String("profile", os.Getenv("DIXIE_PROFILE"), "profile name (profiles/NAME/profile.toml)")
	global.StringVar(prof, "p", *prof, "short for --profile")
	global.Usage = usage
	global.Parse(os.Args[1:])
	args := global.Args()
	if len(args) == 0 {
		usage()
		os.Exit(2)
	}
	cfg := config.Load()
	var err error
	switch args[0] {
	case "version":
		fmt.Println("dixie", version)
	case "migrate":
		err = runMigrate(cfg, *prof, args[1:])
	case "serve":
		err = runServe(cfg, *prof, args[1:])
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "dixie:", err)
		os.Exit(1)
	}
}

func migrateOne(ctx context.Context, cfg config.Config, p profile.Profile, statusOnly bool) error {
	conn, err := pgx.Connect(ctx, p.DSN(cfg))
	if err != nil {
		return fmt.Errorf("%s: %w", p.Name, err)
	}
	defer conn.Close(ctx)
	if statusOnly {
		latest, applied, pending, err := db.Status(ctx, conn, migrations.FS)
		if err != nil {
			return err
		}
		fmt.Printf("%s (%s): latest %04d, applied %v, pending %v\n", p.Name, p.Database, latest, applied, pending)
		return nil
	}
	done, err := db.Apply(ctx, conn, migrations.FS, cfg.EmbeddingDim, "30s")
	for _, l := range done {
		fmt.Printf("%s: applied %s\n", p.Name, l)
	}
	if err == nil && len(done) == 0 {
		fmt.Printf("%s: up to date\n", p.Name)
	}
	return err
}

func runMigrate(cfg config.Config, name string, args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ExitOnError)
	status := fs.Bool("status", false, "show applied and pending migrations, change nothing")
	all := fs.String("all-profiles", "", "comma-separated profile names to migrate (\"\" = just --profile)")
	fs.Parse(args)
	ctx := context.Background()
	names := []string{name}
	if *all != "" {
		names = splitComma(*all)
	}
	var errs []error
	for _, n := range names {
		p, err := profile.Load(cfg, n)
		if err == nil {
			err = migrateOne(ctx, cfg, p, *status)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func runServe(cfg config.Config, name string, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	port := fs.Int("port", envInt("DIXIE_WEB_PORT", 8766), "port")
	lan := fs.Bool("lan", false, "listen on every interface, not just this machine")
	py := fs.String("python", envStr("DIXIE_PY_WEB", "http://127.0.0.1:8767"), "Python web UI for routes not yet in Go (\"\" = none)")
	worker := fs.String("worker", envStr("DIXIE_WORKER_URL", "http://127.0.0.1:8770"), "Python worker URL")
	fs.Parse(args)

	p, err := profile.Load(cfg, name)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := migrateOne(ctx, cfg, p, false); err != nil {
		return err
	}
	pcfg, err := pgxpool.ParseConfig(p.DSN(cfg))
	if err != nil {
		return err
	}
	pcfg.MaxConns = 10
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return err
	}
	defer pool.Close()

	var upstream *url.URL
	if *py != "" {
		if upstream, err = url.Parse(*py); err != nil {
			return fmt.Errorf("--python: %w", err)
		}
	}
	srv := web.New(pool, p.WebTitle(), upstream, version, *worker)
	host := "127.0.0.1"
	if *lan {
		host = "0.0.0.0"
	}
	addr := net.JoinHostPort(host, strconv.Itoa(*port))
	hs := &http.Server{Addr: addr, Handler: srv, ReadHeaderTimeout: 15 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		hs.Shutdown(sctx)
	}()
	tok := srv.Token(ctx)
	log.Printf("dixie %s (%s) serving on http://%s/?t=%s… (proxying to %s)", version, p.Name, addr, safePrefix(tok), *py)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func safePrefix(tok string) string { // never print the whole token
	if len(tok) > 4 {
		return tok[:4]
	}
	return ""
}

func splitComma(s string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == ',' {
			if i > start {
				out = append(out, s[start:i])
			}
			start = i + 1
		}
	}
	return out
}

func envStr(k, def string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil && n > 0 {
		return n
	}
	return def
}
