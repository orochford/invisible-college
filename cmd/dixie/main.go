// Command dixie is the Go server for Dixie: `serve` runs the web UI (owning ported routes, proxying the rest to
// the Python web UI), `migrate` brings profile databases up to date, `version` prints the build.
package main

import (
	"context"
	"encoding/json"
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
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/config"
	"dixie/internal/db"
	"dixie/internal/jobs"
	"dixie/internal/news"
	"dixie/internal/parity"
	"dixie/internal/profile"
	"dixie/internal/web"
	"dixie/migrations"
)

var version = "dev" // set with -ldflags "-X main.version=..."

func usage() {
	fmt.Fprintf(os.Stderr, `dixie %s

usage:
  dixie [--profile NAME] serve [--port 8766] [--lan] [--python URL] [--worker URL] [--no-schedule] [--no-jobs]
  dixie [--profile NAME] migrate [--status] [--all-profiles NAME,NAME...]
  dixie [--profile NAME] job COMMAND [ARGS...] [--detach]   run a shell command (import, sightings, events, ...) as a job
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
	case "debug":
		err = runDebug(args[1:])
	case "job":
		err = runJob(cfg, *prof, args[1:])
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
	noSchedule := fs.Bool("no-schedule", false, "don't queue the scheduled feed, news and backup jobs")
	noJobs := fs.Bool("no-jobs", false, "don't run the Go job kinds (news.fetch, agent.run) in this process: for previews on a live database")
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
	// plan every query with its values: a cached generic plan turns the vector search into an exact scan
	pcfg.ConnConfig.RuntimeParams["plan_cache_mode"] = "force_custom_plan"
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
	srv.Profile = web.ProfileInfo{Conversation: p.Conversation, DefaultAgent: p.DefaultAgent,
		EmbeddingModel: cfg.EmbeddingModel, EmbeddingDim: cfg.EmbeddingDim, Workspace: p.Workspace}
	srv.SetChat(web.ChatOptions{DefaultModel: p.DefaultModel})

	q := jobs.Queue{Pool: pool}
	// agent.run: a trigger's headless chat turn (tools still run in Python, through the web UI's tool bridge)
	if !*noJobs {
		go q.Execute(ctx, map[string]jobs.Handler{"news.fetch": newsFetch(q, pool), "agent.run": srv.AgentRunJob})
	}
	if !*noSchedule {
		q.Run(ctx, jobs.Default)
		go web.RunTriggers(ctx, pool)
	}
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

// runDebug holds developer checks: `debug parse-feed FILE` prints the items Go parses from a saved feed, as
// JSON, for comparison with dixie/rss.py (parity tests).
func runDebug(args []string) error {
	if len(args) >= 1 && args[0] == "parity" {
		return runParity(args[1:])
	}
	if len(args) == 2 && args[0] == "parse-feed" {
		data, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		items, err := news.Parse(data)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(items)
	}
	return fmt.Errorf("usage: dixie debug parse-feed FILE")
}

// newsFetch is job news.fetch: fetch due feeds in Go, then queue news.process so the Python runner scores the
// new items, saves auto-collection items and runs a few sighting checks (as rss.refresh did after fetching).
func newsFetch(q jobs.Queue, pool *pgxpool.Pool) jobs.Handler {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		var args struct {
			FeedIDs []int64 `json:"feed_ids"`
			All     bool    `json:"all"`
		}
		json.Unmarshal(raw, &args)
		res, err := news.Refresh(ctx, pool, args.FeedIDs, !args.All, 6)
		if err != nil || res.Skipped {
			return map[string]any{"summary": "another news refresh is running", "skipped": res.Skipped}, err
		}
		var newIDs []int64
		var auto []map[string]any
		for _, r := range res.Results {
			newIDs = append(newIDs, r.NewIDs...)
			if r.Auto != nil && *r.Auto != "" && len(r.NewIDs) > 0 {
				auto = append(auto, map[string]any{"feed": r.Feed, "collection": *r.Auto, "ids": r.NewIDs})
			}
		}
		id, err := q.Enqueue(ctx, "news.process", map[string]any{"new_ids": newIDs, "auto": auto,
			"by_feed": res.ByFeed, "errors": res.Errors, "feeds": res.Feeds}, "news.fetch", false)
		summary := fmt.Sprintf("news: %d feed(s) checked, %d new item(s); scoring queued as job %d", res.Feeds, res.New, id)
		if len(res.Errors) > 0 {
			summary += fmt.Sprintf("; %d failed", len(res.Errors))
		}
		return map[string]any{"summary": summary, "fetch": res, "process_job": id}, err
	}
}

// runParity compares paths between the Python web UI and the Go server:
//
//	dixie debug parity [--py URL] [--go URL] PATH...      (exit 1 if any differ)
func runParity(args []string) error {
	fs := flag.NewFlagSet("parity", flag.ExitOnError)
	py := fs.String("py", "http://127.0.0.1:8767", "Python web UI")
	gs := fs.String("go", "http://127.0.0.1:8766", "Go server")
	prof := fs.String("profile", os.Getenv("DIXIE_PROFILE"), "profile (for the token's database)")
	fs.Parse(args)
	cfg := config.Load()
	p, err := profile.Load(cfg, *prof)
	if err != nil {
		return err
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, p.DSN(cfg))
	if err != nil {
		return err
	}
	var tok string
	conn.QueryRow(ctx, "SELECT value FROM settings WHERE key='web_token'").Scan(&tok)
	conn.Close(ctx)
	bad := 0
	for _, path := range fs.Args() {
		r := parity.Compare(ctx, *py, *gs, path, tok)
		mark := "same"
		if !r.OK {
			mark, bad = "DIFFERENT", bad+1
		}
		fmt.Printf("%-10s %-5s %s (python %d, go %d)\n", mark, r.Kind, path, r.PyStatus, r.GoStatus)
		if r.Detail != "" {
			fmt.Println("   " + strings.ReplaceAll(r.Detail, "\n", "\n   "))
		}
	}
	if bad > 0 {
		return fmt.Errorf("%d of %d paths differ", bad, len(fs.Args()))
	}
	return nil
}

// runJob queues one of the shell commands (the Python CLI's import, sightings, events, ...) as a job of kind
// cli and follows its output until it ends; Ctrl-C asks it to stop. --detach only queues it.
func runJob(cfg config.Config, name string, args []string) error {
	detach := false
	var argv []string
	for _, a := range args {
		if a == "--detach" {
			detach = true
			continue
		}
		argv = append(argv, a)
	}
	if len(argv) == 0 {
		return fmt.Errorf("usage: dixie job COMMAND [ARGS...] [--detach]  (commands: import, fetch, sightings, events, graph, news, ...)")
	}
	p, err := profile.Load(cfg, name)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	conn, err := pgx.Connect(context.Background(), p.DSN(cfg))
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	js, _ := json.Marshal(map[string]any{"argv": argv})
	var id int64
	if err := conn.QueryRow(ctx, `INSERT INTO jobs(kind, args, created_by, max_attempts) VALUES('cli', $1, 'cli', 1) RETURNING id`, js).Scan(&id); err != nil {
		return err
	}
	conn.Exec(ctx, "SELECT pg_notify('dixie_jobs', 'cli')")
	fmt.Printf("queued job %d: %s\n", id, strings.Join(argv, " "))
	if detach {
		return nil
	}
	shown := 0
	for {
		var status string
		var progress []byte
		var errText *string
		bg := context.Background()
		if err := conn.QueryRow(bg, "SELECT status, progress, error FROM jobs WHERE id=$1", id).Scan(&status, &progress, &errText); err != nil {
			return err
		}
		var pr struct{ Lines []string }
		json.Unmarshal(progress, &pr)
		if len(pr.Lines) < shown { // the runner keeps the last 200 lines
			shown = 0
		}
		for _, l := range pr.Lines[shown:] {
			fmt.Println(l)
		}
		shown = len(pr.Lines)
		switch status {
		case "done":
			return nil
		case "failed", "cancelled":
			if errText != nil {
				return fmt.Errorf("job %d %s: %s", id, status, *errText)
			}
			return fmt.Errorf("job %d %s", id, status)
		}
		select {
		case <-ctx.Done():
			conn.Exec(bg, `UPDATE jobs SET cancel_requested=true, status = CASE WHEN status='queued' THEN 'cancelled' ELSE status END WHERE id=$1`, id)
			fmt.Printf("\nasked job %d to stop; it stops at its next checkpoint (dixie job is detached now)\n", id)
			return nil
		case <-time.After(2 * time.Second):
		}
	}
}
