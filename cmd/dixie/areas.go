package main

// `dixie serve` serves every research area (profile) of the install in one process: one *web.Server and one
// lazily connecting pgx pool per profile database, migrations for each at start, and the job executors and
// schedules run once per database (internal/web/areas.go picks the area of each request).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	"dixie/internal/analyses"
	"dixie/internal/clijobs"
	"dixie/internal/config"
	"dixie/internal/creatures"
	"dixie/internal/datasets"
	"dixie/internal/feedpack"
	"dixie/internal/jobs"
	"dixie/internal/paths"
	"dixie/internal/profile"
	"dixie/internal/setup"
	"dixie/internal/web"
)

type area struct {
	p      profile.Profile
	pool   *pgxpool.Pool
	srv    *web.Server
	err    error
	runner bool // runs the database's jobs and schedules (the first area on each database)
}

type serveOpts struct {
	def      string   // the default area (-p NAME): first visit, and the web token
	only     []string // serve just these profiles (nil = all)
	readOnly bool     // no migrations, no new databases, read-only sessions: previews on the live databases
	worker   string
}

// openAreas loads every profile, makes sure its database exists and is migrated (not with readOnly), and builds
// its server. A profile that fails to load or open is kept with its error (its pages say so), except the default,
// whose failure is fatal: it holds the web token.
func openAreas(ctx context.Context, cfg config.Config, o serveOpts) ([]*area, error) {
	names := profile.Names(cfg)
	def, err := profile.Load(cfg, o.def)
	if err != nil {
		return nil, err
	}
	if o.only != nil {
		names = append([]string{def.Name}, o.only...)
	}
	var out []*area
	seen := map[string]bool{}
	pools := map[string]*pgxpool.Pool{} // by DSN: profiles that share a database share its pool and its jobs
	created := map[string]bool{}        // by DSN: databases this start created (first migration)
	for _, n := range names {
		if seen[n] {
			continue
		}
		seen[n] = true
		a := &area{}
		if a.p, a.err = profile.Load(cfg, n); a.err != nil {
			a.p = profile.Profile{Name: n, Title: strings.ToUpper(n)}
		} else {
			dsn := a.p.DSN(cfg)
			if pool := pools[dsn]; pool != nil {
				a.pool = pool
			} else if a.pool, created[dsn], a.err = openArea(ctx, cfg, a.p, o.readOnly); a.err == nil {
				pools[dsn] = a.pool
			}
		}
		if a.err == nil && !o.readOnly {
			// its agents and model aliases, and the versioned upgrades (Repo.seed_defaults, which every Python
			// job ran on its database)
			if err := agent.SeedDefaults(ctx, a.pool, a.p.Agents, a.p.Aliases, a.p.Name, a.p.DefaultAgent); err != nil {
				log.Printf("research area %s: seeding agents and aliases: %v", n, err)
			}
			// a new area starts with its default news feeds and page watches; an existing one gets them only on
			// a click (the setup wizard, the dashboard's "Get started")
			if created[a.p.DSN(cfg)] {
				if p := feedpack.For(a.p.Name); !p.Empty() {
					if res, err := feedpack.Apply(ctx, a.pool, p); err != nil {
						log.Printf("research area %s: adding its default feeds: %v", n, err)
					} else {
						log.Printf("research area %s: new, %s (%s)", n, res, p.ID)
					}
				}
			} else if p := feedpack.For(a.p.Name); !p.Empty() {
				// an existing area with no feeds and no page watches gets its default pack once, unless the
				// person dismissed it (feedpack.AutoSubscribe records the outcome so it is never redone)
				dismissed := "getstarted_dismissed"
				if c := a.p.Conversation; c != "" && c != "console" {
					dismissed += ":" + c
				}
				if out, err := feedpack.AutoSubscribe(ctx, a.pool, p, []string{dismissed}, setup.Load().Skipped["feeds"] > 0); err != nil {
					log.Printf("research area %s: adding its default feeds: %v", n, err)
				} else if out.Added {
					log.Printf("research area %s: %s (%s)", n, out.Log(p), p.ID)
				}
			}
			// the drop desk's trigger on new files from watched pages, once (web.SeedDropTrigger)
			if msg, err := web.SeedDropTrigger(ctx, a.pool); err != nil {
				log.Printf("research area %s: the drop desk's trigger: %v", n, err)
			} else if msg != "" {
				log.Printf("research area %s: %s", n, msg)
			}
			if a.p.Features.Has(profile.Sky) { // the official report counts, once per version of the built-in list
				if k, err := clijobs.SeedRefcounts(ctx, a.pool); err != nil {
					log.Printf("research area %s: loading the official report counts: %v", n, err)
				} else if k > 0 {
					log.Printf("research area %s: %d official report count(s) loaded", n, k)
				}
			}
			if a.p.Features.Has(profile.Creatures) { // the starter creature register, once per seed version
				if k, err := creatures.Seed(ctx, a.pool); err != nil {
					log.Printf("research area %s: seeding the creature register: %v", n, err)
				} else if k > 0 {
					log.Printf("research area %s: %d creature(s) added to the register", n, k)
				}
				// the rediscoveries reference and the starter traditions, and the phase-3 tools for agents seeded before
				if k, err := creatures.SeedReference(ctx, a.pool); err != nil {
					log.Printf("research area %s: seeding the rediscoveries and traditions: %v", n, err)
				} else if k > 0 {
					log.Printf("research area %s: %d rediscovery and tradition row(s) added", n, k)
				}
				want := map[string][]string{}
				for _, pa := range agent.ProfileAgents(a.p.Agents) {
					want[pa.Name] = pa.Tools
				}
				if k, err := creatures.UpgradeAgentTools(ctx, a.pool, want); err != nil {
					log.Printf("research area %s: giving agents the evidence and folklore tools: %v", n, err)
				} else if k > 0 {
					log.Printf("research area %s: %d agent(s) given the evidence and folklore tools", n, k)
				}
			}
			// an installed app's agents are its area's own; the shipped agents' trimmed tools; the current agent
			if err := agent.Tidy(ctx, a.pool, a.p.Agents, a.p.Name, a.p.DefaultAgent, a.p.Conversation, paths.AppLayout()); err != nil {
				log.Printf("research area %s: tidying its agents: %v", n, err)
			}
		}
		if a.err != nil {
			if n == def.Name {
				return nil, a.err
			}
			log.Printf("research area %s: %v", n, a.err)
		} else {
			a.srv = web.New(a.pool, a.p.WebTitle(), version, o.worker)
			a.srv.Profile = web.ProfileInfo{Name: a.p.Name, Features: a.p.Features, Conversation: a.p.Conversation,
				DefaultAgent: a.p.DefaultAgent, EmbeddingModel: cfg.EmbeddingModel, EmbeddingDim: cfg.EmbeddingDim,
				Workspace: a.p.Workspace, Agents: a.p.Agents}
			a.srv.SetChat(web.ChatOptions{DefaultModel: a.p.DefaultModel})
		}
		if n == def.Name {
			out = append([]*area{a}, out...) // the default first: it runs its database's jobs if another shares it
		} else {
			out = append(out, a)
		}
	}
	// the runner of a shared database is the first area on it (the default comes first)
	runs := map[*pgxpool.Pool]bool{}
	for _, a := range out {
		a.runner = a.pool != nil && !runs[a.pool]
		if a.pool != nil {
			runs[a.pool] = true
		}
	}
	return out, nil
}

// openArea makes sure the area's database exists and is migrated, and opens its pool. created: the database had
// no schema before (a new research area).
func openArea(ctx context.Context, cfg config.Config, p profile.Profile, readOnly bool) (pool *pgxpool.Pool, created bool, err error) {
	if !readOnly {
		if err := ensureDatabase(ctx, cfg, p); err != nil {
			return nil, false, err
		}
		if created, err = areaIsNew(ctx, cfg, p); err != nil {
			return nil, false, err
		}
		if err := migrateOne(ctx, cfg, p, false); err != nil {
			return nil, false, err
		}
	}
	pool, err = openPool(ctx, cfg, p, readOnly)
	return pool, created, err
}

// areaIsNew: the database has neither migrations nor the library's tables yet.
func areaIsNew(ctx context.Context, cfg config.Config, p profile.Profile) (bool, error) {
	conn, err := pgx.Connect(ctx, p.DSN(cfg))
	if err != nil {
		return false, fmt.Errorf("%s: %w", p.Name, err)
	}
	defer conn.Close(ctx)
	var fresh bool
	err = conn.QueryRow(ctx, "SELECT to_regclass('schema_migrations') IS NULL AND to_regclass('documents') IS NULL").Scan(&fresh)
	return fresh, err
}

func openPool(ctx context.Context, cfg config.Config, p profile.Profile, readOnly bool) (*pgxpool.Pool, error) {
	pcfg, err := pgxpool.ParseConfig(p.DSN(cfg))
	if err != nil {
		return nil, err
	}
	// Eight job lanes, each holding a connection for its job and one for its heartbeat, the schedules and the pages
	// share this pool; 10 left too little headroom. Three areas at 20 stay well under Postgres's 100.
	pcfg.MaxConns = 20
	// plan every query with its values: a cached generic plan turns the vector search into an exact scan
	pcfg.ConnConfig.RuntimeParams["plan_cache_mode"] = "force_custom_plan"
	if readOnly {
		pcfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	}
	pool, err := pgxpool.NewWithConfig(ctx, pcfg) // connects on first use
	if err != nil {
		return nil, err
	}
	if readOnly { // nothing created it: say now if it isn't there
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := pool.Ping(pctx); err != nil {
			pool.Close()
			return nil, fmt.Errorf("database %s: %w", p.Database, err)
		}
	}
	return pool, nil
}

// ensureDatabase creates the profile's database on the server of DATABASE_URL if it isn't there yet
// (dixie/profile.py ensure_database).
func ensureDatabase(ctx context.Context, cfg config.Config, p profile.Profile) error {
	if p.Database == "" {
		return nil
	}
	admin, err := pgx.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer admin.Close(ctx)
	var one int
	err = admin.QueryRow(ctx, "SELECT 1 FROM pg_database WHERE datname=$1", p.Database).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		log.Printf("research area %s: creating database %s", p.Name, p.Database)
		_, err = admin.Exec(ctx, `CREATE DATABASE `+pgx.Identifier{p.Database}.Sanitize())
	}
	return err
}

// startJobs runs an area's job executors and schedules, keeping to the kinds and schedules of its modules.
func startJobs(ctx context.Context, cfg config.Config, a *area, runJobs, schedule bool) {
	q := jobs.Queue{Pool: a.pool, Label: a.p.Name}
	f := a.p.Features
	execute := func(h map[string]jobs.Handler) {
		if h = areaHandlers(f, h); len(h) > 0 {
			go q.Execute(ctx, h)
		}
	}
	if runJobs {
		cs := clijobs.Setup{Pool: a.pool, Workspace: a.p.Workspace, Repo: cfg.Repo, DSN: a.p.DSN(cfg),
			Graph: web.NewGraphFix(a.pool, nil), Refuse: a.p.RefuseCommand, NoSightings: !f.Has(profile.Sightings),
			NoSky: !f.Has(profile.Sky), Creatures: f.Has(profile.Creatures), Worker: a.srv.Worker}
		// agent.run: a trigger's headless chat turn (on the Go tool catalog)
		execute(map[string]jobs.Handler{"news.fetch": newsFetch(q, a.pool), "agent.run": a.srv.AgentRunJob})
		// news.process: scoring, entity links, watchlist and sighting classification of new items, then
		// news.sightings (queued by it): the auto-collection saves and the sighting items turned into documents
		// with their sightings; model calls take minutes, so in a lane of their own, apart from news fetches and
		// trigger turns
		execute(map[string]jobs.Handler{"news.process": clijobs.NewsProcessJob(cs), "news.sightings": clijobs.NewsSightingsJob(cs)})
		// news.save: the news page's "Save to library" (one article fetched and embedded), never behind the above
		execute(map[string]jobs.Handler{"news.save": clijobs.NewsSaveJob(cs)})
		// news.images: card pictures from the article pages of items whose feed gives none (a few seconds per
		// item at a polite pace), in a lane of its own so it never holds up scoring or saves
		execute(map[string]jobs.Handler{"news.images": clijobs.NewsImagesJob(cs)})
		// feeds.check: the due feeds' new files downloaded, imported and processed (scheduled every 10 minutes)
		execute(map[string]jobs.Handler{"feeds.check": clijobs.FeedsCheckJob(cs)})
		// the ported shell commands (kind cli queued for Go) and the graph backup: long jobs, in their own lane so
		// they never hold up news fetches or trigger turns
		execute(map[string]jobs.Handler{"cli": clijobs.Handler(cs), "backup.graph": clijobs.BackupGraphJob(cs),
			"dossier.build": clijobs.DossierBuildJob(cs)})
		// analyses.nightly: the stale analyses switched on for the night queued as cli jobs (System → Analyses),
		// then the data sets set to keep up to date that are due (System → Data sets)
		execute(map[string]jobs.Handler{"analyses.nightly": func(jctx context.Context, _ json.RawMessage) (any, error) {
			now := time.Now()
			res, err := analyses.Nightly(jctx, a.pool, f, a.p.Workspace, now)
			if err != nil {
				return nil, err
			}
			ds, err := datasets.Auto(jctx, a.pool, f, a.p.Name, now)
			if err != nil {
				return nil, err
			}
			if ds != "" {
				res["datasets"] = ds
				res["summary"] = fmt.Sprint(res["summary"]) + "; data sets: " + ds
			}
			return res, nil
		}})
		// chronicle.cycle: the Chronicle's scheduled pass (internal/chronicle), in a lane of its own (model calls)
		execute(map[string]jobs.Handler{"chronicle.cycle": clijobs.ChronicleCycleJob(cs)})
	}
	if schedule {
		q.Run(ctx, areaSchedules(f, jobs.Default))
		if f.Has(profile.Schedules["triggers"]) {
			go web.RunTriggers(ctx, a.pool)
		}
	}
}

// areaHandlers keeps the job kinds of the area's modules (the others stay queued, unclaimed).
func areaHandlers(f profile.Features, h map[string]jobs.Handler) map[string]jobs.Handler {
	for k := range h {
		if !f.Has(profile.JobKindModule(k)) {
			delete(h, k)
		}
	}
	return h
}

// areaSchedules keeps the schedules of the area's modules.
func areaSchedules(f profile.Features, all []jobs.Schedule) []jobs.Schedule {
	var out []jobs.Schedule
	for _, s := range all {
		if f.Has(profile.Schedules[s.Kind]) {
			out = append(out, s)
		}
	}
	return out
}
