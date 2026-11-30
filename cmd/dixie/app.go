package main

// The packaged app's side of `dixie serve`: the bundled Postgres (internal/pgembed), the data folders
// (internal/paths), the first-run wizard (internal/setup), run/serve.json for the tray and `dixie stop`, and
// research areas created while the server runs (the wizard), served without a restart.

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/backup"
	"dixie/internal/config"
	"dixie/internal/feedpack"
	"dixie/internal/llm"
	"dixie/internal/localmodels"
	"dixie/internal/mcp"
	"dixie/internal/paths"
	"dixie/internal/pgembed"
	"dixie/internal/profile"
	"dixie/internal/setup"
	"dixie/internal/starter"
	"dixie/internal/web"
)

// embedded is the bundled Postgres this process uses (nil = DATABASE_URL's server).
var embedded *pgembed.Server

// withDB runs f with the bundled Postgres when the install uses one (pgembed.Wanted), started if needed and
// stopped afterwards if this process started it. need=false skips it (a command that may not touch the database).
func withDB(cfg *config.Config, f func() error, need ...bool) error {
	if len(need) > 0 && !need[0] {
		return f()
	}
	if err := startEmbedded(context.Background(), cfg); err != nil {
		return err
	}
	defer embedded.Stop()
	return f()
}

func startEmbedded(ctx context.Context, cfg *config.Config) error {
	if embedded != nil || !pgembed.Wanted() {
		return nil
	}
	s, err := pgembed.Start(ctx, func(s string) { log.Print(s) })
	if err != nil {
		return err
	}
	embedded = s
	cfg.DatabaseURL = s.DSN("dixie")
	os.Setenv("DATABASE_URL", cfg.DatabaseURL) // for code that reads it (and child processes)
	return nil
}

// serveState is run/serve.json (mode 600): how the tray and `dixie stop` find the running server.
type serveState struct {
	PID     int    `json:"pid"`
	Port    int    `json:"port"`
	URL     string `json:"url"` // with the web token
	Control string `json:"control"`
	Version string `json:"version"`
	Started string `json:"started"`
}

func serveStateFile() string { return filepath.Join(paths.Run(), "serve.json") }

func readServeState() (serveState, error) {
	var s serveState
	b, err := os.ReadFile(serveStateFile())
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// appToken is the packaged app's web token (config/web_token, mode 600): one token for every research area,
// whichever areas exist, so the tray's link keeps working when the wizard adds or removes areas.
func appToken() (string, error) {
	f := filepath.Join(paths.Config(), "web_token")
	if b, err := os.ReadFile(f); err == nil && len(strings.TrimSpace(string(b))) >= 32 {
		return strings.TrimSpace(string(b)), nil
	}
	if _, err := paths.Ensure(paths.Config()); err != nil {
		return "", err
	}
	t := randomHex(24)
	return t, os.WriteFile(f, []byte(t+"\n"), 0o600)
}

// generation is one set of open research areas and their site; the wizard replaces it.
type generation struct {
	areas  []*area
	site   *web.Site
	cancel context.CancelFunc
}

func (g *generation) close() {
	g.cancel()
	for _, a := range g.areas {
		if a.pool != nil {
			a.pool.Close()
		}
	}
}

func openGeneration(ctx context.Context, cfg config.Config, o serveOpts, runJobs, schedule bool, token string) (*generation, error) {
	gctx, cancel := context.WithCancel(ctx)
	areas, err := openAreas(gctx, cfg, o)
	if err != nil {
		cancel()
		return nil, err
	}
	if paths.AppLayout() {
		var ps []*pgxpool.Pool
		for _, a := range areas {
			if a.pool != nil && a.err == nil {
				ps = append(ps, a.pool)
			}
		}
		reconcileEmbedding(gctx, &cfg, ps, o.readOnly)
		for _, a := range areas {
			if a.srv != nil {
				a.srv.Profile.EmbeddingModel = cfg.EmbeddingModel
			}
		}
	}
	var webAreas []*web.Area
	pools := map[*pgxpool.Pool]bool{}
	g := &generation{cancel: cancel}
	for _, a := range areas {
		wa := &web.Area{Name: a.p.Name, Title: a.p.WebTitle(), Subtitle: a.p.Subtitle, Accent: a.p.Accent,
			Features: a.p.Features, Server: a.srv}
		if a.err != nil {
			wa.Err = a.err.Error()
		}
		webAreas = append(webAreas, wa)
		if a.pool != nil && !pools[a.pool] {
			pools[a.pool] = true
			g.areas = append(g.areas, a)
		}
		if a.srv != nil && a.runner {
			startJobs(gctx, cfg, a, runJobs, schedule)
		}
	}
	g.site = web.NewSite(areas[0].p.Name, webAreas)
	if token != "" {
		tok := func(context.Context) string { return token }
		for _, a := range webAreas {
			if a.Server != nil {
				a.Server.TokenSource = tok
			}
		}
	}
	return g, nil
}

func runServe(cfg config.Config, name string, args []string) error {
	app := paths.AppLayout()
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	port := fs.Int("port", envInt("DIXIE_WEB_PORT", 8766), "port (the app takes a free one when this is busy)")
	lan := fs.Bool("lan", false, "listen on every interface, not just this machine")
	defWorker := envStr("DIXIE_WORKER_URL", "http://127.0.0.1:8770")
	if app && os.Getenv("DIXIE_WORKER_URL") == "" {
		defWorker = "" // the packaged app has no Python worker
	}
	worker := fs.String("worker", defWorker, "model worker URL (only with DIXIE_MODELS_BACKEND=worker; \"\" = none)")
	noSchedule := fs.Bool("no-schedule", false, "don't queue the scheduled feed, news and backup jobs")
	noJobs := fs.Bool("no-jobs", false, "don't run the Go job kinds in this process: for previews on a live database")
	only := fs.String("profiles", "", "serve only these research areas (comma-separated; default: every profile of the install, or the wizard's choice in the app)")
	readOnly := fs.Bool("read-only", false, "open every database read-only, run no migrations and create no database: for previews on the live databases")
	open := fs.Bool("open", false, "open the app in the browser once it listens")
	fs.Parse(args)
	if !*readOnly { // providers' account problems (credit used up…) survive a restart
		llm.Failures.File = filepath.Join(paths.Run(), "provider_problems.json")
		llm.Failures.Load()
	}
	portSet := false
	fs.Visit(func(f *flag.Flag) { portSet = portSet || f.Name == "port" })

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := startEmbedded(ctx, &cfg); err != nil {
		return err
	}
	defer embedded.Stop()

	st := setup.Load()
	token := ""
	if app {
		var err error
		if token, err = appToken(); err != nil {
			return err
		}
		if name == "" {
			name = "invisible-college"
			if len(st.Areas) > 0 {
				name = st.Areas[0]
			}
			if profile.FindDir(cfg.Repo, name) == "" {
				name = ""
			}
		}
		if *only == "" {
			if len(st.Areas) > 0 {
				*only = strings.Join(st.Areas, ",")
			} else if name != "" {
				*only = name // before the wizard: just the first area, which holds nothing yet
			}
		}
	}
	o := serveOpts{def: name, readOnly: *readOnly, worker: *worker}
	if *only != "" {
		o.only = splitComma(*only)
	}
	g, err := openGeneration(ctx, cfg, o, !*noJobs, !*noSchedule, token)
	if err != nil {
		return err
	}
	var cur atomic.Pointer[generation]
	cur.Store(g)
	defer func() { cur.Load().close() }()
	if token == "" {
		token = g.areas[0].srv.Token(ctx)
	}
	if !*readOnly {
		go watchRoles(ctx, func() []*web.Server { return servedServers(cur.Load()) }, 2*time.Minute)
		// the recommended feed lists from GitHub: on start (after a delay) and once a day
		go watchFeedList(ctx, func() []*web.Server { return servedServers(cur.Load()) }, 90*time.Second, 24*time.Hour)
	}

	host := "127.0.0.1"
	if *lan {
		host = "0.0.0.0"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(*port)))
	if err != nil && app && !portSet {
		ln, err = net.Listen("tcp", net.JoinHostPort(host, "0"))
	}
	if err != nil {
		return err
	}
	addr := ln.Addr().(*net.TCPAddr)
	link := fmt.Sprintf("http://127.0.0.1:%d/?t=%s", addr.Port, url.QueryEscape(token))

	// the wizard: the install's profiles, and areas created and served now
	var applyMu sync.Mutex
	// applyAreas serves names from now on: a new generation of areas is swapped in (the wizard, a restore)
	applyAreas := func(actx context.Context, names []string) error {
		applyMu.Lock()
		defer applyMu.Unlock()
		if len(names) == 0 {
			return errors.New("no research area to serve")
		}
		no := o
		no.def, no.only = names[0], names
		ng, err := openGeneration(ctx, cfg, no, !*noJobs, !*noSchedule, token)
		if err != nil {
			return err
		}
		for _, a := range ng.areas {
			if a.err != nil {
				ng.close()
				return fmt.Errorf("%s: %w", a.p.Name, a.err)
			}
		}
		old := cur.Swap(ng)
		go func() { time.Sleep(5 * time.Second); old.close() }() // let requests in flight finish
		return nil
	}
	// System → Research areas: module switches applied by reopening the served areas, and "Create"
	web.AreaCtl = &areaControl{cfg: cfg, app: app, apply: applyAreas, served: func() []string { return servedNames(cur.Load()) }}
	// backups: the System page's runner, and the daily backup when its setting is on (on in the app, off on a
	// dev box by default)
	if !*readOnly {
		runner := &backupRunner{ctx: ctx, cfg: cfg, reopen: applyAreas, areas: func() []backup.Area {
			var names []string
			for _, a := range cur.Load().site.Areas {
				if a.Server != nil {
					names = append(names, a.Name)
				}
			}
			return installAreas(cfg, names)
		}}
		web.Backups = runner
		go runner.schedule(ctx)
	}
	authorized := func(r *http.Request) bool {
		return subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("t")), []byte(token)) == 1
	}
	wizard := setup.Handler(setup.Deps{
		Authorized: authorized,
		Areas: func() []setup.Area {
			var out []setup.Area
			for _, n := range profile.Names(cfg) {
				if n == "flatline" && app {
					continue // the stock harness is not a research area of the app
				}
				p, err := profile.Load(cfg, n)
				if err != nil {
					continue
				}
				out = append(out, setup.Area{Name: n, Title: p.WebTitle(), Subtitle: p.Subtitle, Features: p.Features.List(),
					Hidden: !p.OfferInSetup})
			}
			return out
		},
		Apply:       applyAreas,
		StarterPack: bundledStarterPack,
		StarterFeed: starter.FeedURL,
		UseModel: func(uctx context.Context, alias, model, apiBase, toolMode string) error {
			name := model
			for _, a := range cur.Load().site.Areas {
				if a.Server == nil {
					continue
				}
				if alias != "" {
					var base any
					if apiBase != "" {
						base = apiBase
					}
					if _, err := a.Server.Pool.Exec(uctx, `INSERT INTO model_aliases(alias, model, api_base, tool_mode, description)
						VALUES($1,$2,$3,$4,$5) ON CONFLICT (alias) DO UPDATE SET model=EXCLUDED.model, api_base=EXCLUDED.api_base,
						tool_mode=EXCLUDED.tool_mode, description=EXCLUDED.description`, alias, model, base, toolMode,
						"Found on this computer (setup wizard)"); err != nil {
						return err
					}
					name = alias
				}
				if _, err := a.Server.Pool.Exec(uctx, `INSERT INTO settings(key, value) VALUES('default_model', $1)
					ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, name); err != nil {
					return err
				}
			}
			return nil
		},
		DefaultModel: func() string {
			var v string
			for _, a := range cur.Load().site.Areas {
				if a.Server != nil {
					a.Server.Pool.QueryRow(context.Background(), "SELECT value FROM settings WHERE key='default_model'").Scan(&v)
					break
				}
			}
			return v
		},
		AdoptModel: func(actx context.Context, m localmodels.ChatModel) (string, error) {
			return web.AdoptLocalModel(actx, servedServers(cur.Load()), m)
		},
		Roles: func(rctx context.Context) map[string]any {
			if s := servedServers(cur.Load()); len(s) > 0 {
				return s[0].RolesSummary(rctx)
			}
			return map[string]any{}
		},
		RolesHTML: func(rctx context.Context, t string) string {
			if s := servedServers(cur.Load()); len(s) > 0 {
				return s[0].RolesPanelHTML(rctx, t)
			}
			return ""
		},
		RoleAction: func(rctx context.Context, do, role, id, provider, hash string) error {
			s := servedServers(cur.Load())
			if len(s) == 0 {
				return fmt.Errorf("create a research area first")
			}
			return s[0].RoleAction(rctx, do, role, id, provider, hash)
		},
		KeysChanged: func(kctx context.Context) {
			web.Roles.Forget()
			// a new key is only suggested (roles with nothing usable are filled, with an Undo); a key removed
			// or rejected moves the roles that used it to what still works
			if changes, err := web.ApplyRoles(kctx, servedServers(cur.Load())); err != nil {
				log.Printf("model roles: %v", err)
			} else if len(changes) > 0 {
				log.Printf("model roles after the keys changed: %s", strings.Join(changes, ", "))
			}
		},
		Satisfied: func(sctx context.Context, step string) bool { return stepSatisfied(sctx, cur.Load(), step) },
		Feeds: func(fctx context.Context) []setup.AreaFeeds {
			var out []setup.AreaFeeds
			for _, a := range cur.Load().site.Areas {
				p := feedpack.For(a.Name)
				if a.Server == nil || p.Empty() {
					continue
				}
				n, _, _ := feedpack.Count(fctx, a.Server.Pool)
				var src []string
				for _, f := range p.Feeds {
					src = append(src, f.Title)
				}
				for _, w := range p.Watches {
					src = append(src, "page watch: "+w.Collection)
				}
				out = append(out, setup.AreaFeeds{Area: a.Name, Title: a.Title, Pack: p.Title, Summary: p.Summary(),
					Sources: src, Have: n})
			}
			return out
		},
		AddFeeds: func(fctx context.Context, name string) (string, error) {
			a := cur.Load().site.Area(name)
			p := feedpack.For(name)
			if a == nil || a.Server == nil || p.Empty() {
				return "", fmt.Errorf("no default feeds for %q", name)
			}
			res, err := feedpack.Apply(fctx, a.Server.Pool, p)
			if err != nil {
				return "", err
			}
			return a.Title + ": " + res.String(), nil
		},
		InstallStarter: func(sctx context.Context, path string, say func(string)) error {
			m, err := starter.ReadManifest(path)
			if err != nil {
				return err
			}
			target := m.Area
			if target == "" {
				target = "invisible-college"
			}
			p, err := profile.Load(cfg, target)
			if err != nil {
				return err
			}
			if cur.Load().site.Area(target) == nil {
				return fmt.Errorf("create the research area %q first (step 1)", p.WebTitle())
			}
			_, err = starter.Install(sctx, path, p.DSN(cfg), p.Database, p.Workspace, say)
			return err
		},
	})

	control := randomHex(24)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/_go/health" && !authorized(r):
			// a liveness answer for the tray, the smoke test and `dixie status`, without the token (the full
			// health, with memory and the worker, still needs it)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"server":"dixie-go","ok":true,"version":%q}`+"\n", version)
			return
		case r.URL.Path == "/_go/shutdown":
			if r.Method != http.MethodPost || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Dixie-Control")), []byte(control)) != 1 {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			w.Write([]byte("stopping\n"))
			go stop()
			return
		case app && (r.URL.Path == "/setup" || strings.HasPrefix(r.URL.Path, "/setup/")):
			wizard.ServeHTTP(w, r)
			return
		case app && r.URL.Path == "/" && r.Method == http.MethodGet && authorized(r) &&
			setup.NeedsWizard(func(step string) bool { return stepSatisfied(r.Context(), cur.Load(), step) }):
			// the first run, or steps an upgrade added (only those show)
			http.Redirect(w, r, "/setup?"+r.URL.RawQuery, http.StatusSeeOther)
			return
		}
		web.MCPCallback(cur.Load().site).ServeHTTP(w, r)
	})
	defer mcp.Default.Close() // stops the MCP servers' processes
	hs := &http.Server{Handler: handler, ReadHeaderTimeout: 15 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		hs.Shutdown(sctx)
	}()

	if _, err := paths.Ensure(paths.Run()); err == nil {
		b, _ := json.MarshalIndent(serveState{PID: os.Getpid(), Port: addr.Port, URL: link, Control: control,
			Version: version, Started: time.Now().Format(time.RFC3339)}, "", "  ")
		if err := os.WriteFile(serveStateFile(), b, 0o600); err == nil {
			defer os.Remove(serveStateFile())
		}
	}
	var served []string
	for _, a := range cur.Load().site.Areas {
		if a.Server != nil {
			served = append(served, a.Name)
		}
	}
	log.Printf("dixie %s serving %s (default %s) on http://%s/?t=%s… (worker %q, models %s, database %s)", version,
		strings.Join(served, ", "), cur.Load().site.Default, addr, safePrefix(token), *worker, localmodels.Backend(),
		map[bool]string{true: "bundled", false: "DATABASE_URL"}[embedded != nil])
	if *open {
		go openBrowser(link)
	}
	if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	log.Printf("dixie: stopped")
	return nil
}

// servedServers are the servers of the areas g serves.
func servedServers(g *generation) []*web.Server {
	var out []*web.Server
	for _, a := range g.site.Areas {
		if a.Server != nil {
			out = append(out, a.Server)
		}
	}
	return out
}

// stepSatisfied: what a setup step sets up is there already, so an upgrade need not show it (setup.Deps.Satisfied).
func stepSatisfied(ctx context.Context, g *generation, step string) bool {
	switch step {
	case "areas":
		return len(setup.Load().Areas) > 0
	case "keys":
		for _, k := range setup.Keys {
			if os.Getenv(k.Env) != "" {
				return true
			}
		}
		return false
	case "models":
		for _, m := range setup.Models() {
			if m.Needed && !m.Present {
				return false
			}
		}
		return true
	case "roles": // the chat role can run in every area, and no key's suggestions wait for an answer
		for _, s := range servedServers(g) {
			if !s.DefaultModelState(ctx).OK() {
				return false
			}
			if n, _ := s.RolesSummary(ctx)["pending"].(int); n > 0 {
				return false
			}
		}
		return true
	case "chatmodel": // every area's default chat model can run (a key for its provider, or a local model)
		for _, s := range servedServers(g) {
			if !s.DefaultModelState(ctx).OK() {
				return false
			}
		}
		return true
	case "starter": // the UAP area has documents, or is not served
		a := g.site.Area("invisible-college")
		if a == nil || a.Server == nil {
			return true
		}
		var n int64
		a.Server.Pool.QueryRow(ctx, "SELECT count(*) FROM documents").Scan(&n)
		return n > 0
	case "feeds": // every area with a default list has feeds
		for _, a := range g.site.Areas {
			if a.Server == nil || feedpack.For(a.Name).Empty() {
				continue
			}
			if n, _, err := feedpack.Count(ctx, a.Server.Pool); err != nil || n == 0 {
				return false
			}
		}
		return true
	}
	return false
}

// bundledStarterPack is the starter pack shipped with the app (Resources/starter/*.zip), or one the user put in
// config/starter/; "" when there is none.
func bundledStarterPack() string {
	for _, d := range []string{filepath.Join(paths.Resources(), "starter"), filepath.Join(paths.Config(), "starter")} {
		if d == "starter" {
			continue
		}
		if m, _ := filepath.Glob(filepath.Join(d, "*.zip")); len(m) > 0 {
			return m[0]
		}
	}
	return ""
}

// runStop asks the running server to stop (run/serve.json) and waits for it.
func runStop() error {
	st, err := readServeState()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Println("not running")
			return nil
		}
		return err
	}
	req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/_go/shutdown", st.Port), nil)
	req.Header.Set("X-Dixie-Control", st.Control)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		os.Remove(serveStateFile()) // nothing answers: a stale file
		fmt.Println("not running")
		return nil
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("the server refused to stop: HTTP %d", resp.StatusCode)
	}
	for i := 0; i < 120; i++ {
		if _, err := os.Stat(serveStateFile()); errors.Is(err, os.ErrNotExist) {
			fmt.Println("stopped")
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("the server (pid %d) is still running after 60 s", st.PID)
}

// runStatus prints whether the server runs, and where.
func runStatus() error {
	st, err := readServeState()
	if err != nil {
		fmt.Println("not running")
		return nil
	}
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/_go/health", st.Port))
	if err != nil {
		fmt.Println("not running (stale run/serve.json)")
		return nil
	}
	resp.Body.Close()
	fmt.Printf("running: pid %d, port %d, version %s, since %s\n", st.PID, st.Port, st.Version, st.Started)
	return nil
}

// openBrowser opens u in the default browser.
func openBrowser(u string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	if err := cmd.Start(); err == nil {
		go cmd.Wait()
	}
}

var _ = pgx.Identifier{}

// servedNames are the research areas a generation serves, its default first.
func servedNames(g *generation) []string {
	var names []string
	for _, a := range g.site.Areas {
		if a.Server == nil {
			continue
		}
		if a.Name == g.site.Default {
			names = append([]string{a.Name}, names...)
		} else {
			names = append(names, a.Name)
		}
	}
	return names
}
