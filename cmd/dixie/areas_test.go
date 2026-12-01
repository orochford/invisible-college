package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/clijobs"
	"dixie/internal/config"
	"dixie/internal/jobs"
	"dixie/internal/profile"
	"dixie/internal/testdb"
	"dixie/internal/web"
)

func dbName(dsn string) string { return dsn[strings.LastIndex(dsn, "/")+1:] }

// writeProfile puts profile NAME in ~/.config/dixie/profiles (HOME is the test's).
func writeProfile(t *testing.T, home, name, toml string) {
	t.Helper()
	d := filepath.Join(home, ".config", "dixie", "profiles", name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "profile.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
}

// testInstall is an install with research areas uap (default; sightings, sky), eso (core, texts), twin (uap's
// database) and fresh (a database that doesn't exist yet), every database a throwaway one.
func testInstall(t *testing.T) (config.Config, string) {
	t.Helper()
	home, repo := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	os.MkdirAll(filepath.Join(repo, "profiles"), 0o755)
	dsnA, dsnB, dsnF := testdb.New(t), testdb.New(t), testdb.New(t)
	b := make([]byte, 6)
	rand.Read(b)
	fresh := "dixie_gotest_" + hex.EncodeToString(b)
	base := dsnA[:strings.LastIndex(dsnA, "/")]
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if c, err := pgx.Connect(ctx, dsnB); err == nil {
			c.Exec(ctx, `DROP DATABASE IF EXISTS "`+fresh+`" WITH (FORCE)`)
			c.Close(ctx)
		}
	})
	writeProfile(t, home, "uap", "features = [\"sightings\", \"sky\"]\n[app]\ntitle = \"INVISIBLE COLLEGE\"\ntheme = \"tokyo-night\"\n[storage]\ndatabase = \""+dbName(dsnA)+"\"\n")
	writeProfile(t, home, "eso", "features = [\"texts\"]\n[app]\ntitle = \"SCRIPTORIUM\"\n[storage]\ndatabase = \""+dbName(dsnB)+"\"\n")
	writeProfile(t, home, "twin", "[app]\nconversation = \"twin\"\n[storage]\ndatabase = \""+dbName(dsnA)+"\"\n")
	writeProfile(t, home, "fresh", "[storage]\ndatabase = \""+fresh+"\"\n")
	// DATABASE_URL (the stock flatline profile's database) is a throwaway one too, never the real one
	return config.Config{Repo: repo, DatabaseURL: base + "/" + dbName(dsnF), EmbeddingDim: 1024, WorkspacePath: t.TempDir()}, fresh
}

func TestServeOpensEveryArea(t *testing.T) {
	cfg, fresh := testInstall(t)
	ctx := context.Background()
	areas, err := openAreas(ctx, cfg, serveOpts{def: "uap"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, a := range areas {
			if a.pool != nil && a.runner {
				a.pool.Close()
			}
		}
	}()
	var names []string
	by := map[string]*area{}
	for _, a := range areas {
		names = append(names, a.p.Name)
		by[a.p.Name] = a
		if a.err != nil {
			t.Errorf("%s: %v", a.p.Name, a.err)
		}
	}
	if strings.Join(names, ",") != "uap,flatline,eso,fresh,twin" {
		t.Fatalf("areas %v", names)
	}
	// the default runs its database's jobs; twin shares its database (and pool) and runs none
	if !by["uap"].runner || by["twin"].runner || by["twin"].pool != by["uap"].pool || !by["eso"].runner || !by["fresh"].runner {
		t.Errorf("runners: uap %v twin %v eso %v", by["uap"].runner, by["twin"].runner, by["eso"].runner)
	}
	// every database migrated (flatline's is DATABASE_URL's), the missing one created
	for _, n := range []string{"uap", "eso", "fresh", "flatline"} {
		var v int
		if err := by[n].pool.QueryRow(ctx, "SELECT count(*) FROM settings").Scan(&v); err != nil {
			t.Errorf("%s not migrated: %v", n, err)
		}
	}
	var got string
	by["fresh"].pool.QueryRow(ctx, "SELECT current_database()").Scan(&got)
	if got != fresh {
		t.Errorf("fresh database %q", got)
	}
	if !by["uap"].srv.Profile.Features.Has(profile.Sky) || by["eso"].srv.Profile.Features.Has(profile.Sightings) {
		t.Error("server features")
	}

	// the whole site: the shared token is the default area's
	by["uap"].pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('web_token', 'tokU')")
	by["eso"].pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('web_token', 'tokE')")
	var was []*web.Area
	for _, a := range areas {
		was = append(was, &web.Area{Name: a.p.Name, Title: a.p.WebTitle(), Accent: a.p.Accent, Features: a.p.Features, Server: a.srv})
	}
	ts := httptest.NewServer(web.NewSite("uap", was))
	defer ts.Close()
	for tok, want := range map[string]int{"tokU": 200, "tokE": 403} {
		req, _ := http.NewRequest("GET", ts.URL+"/system/jobs?t="+tok, nil)
		req.AddCookie(&http.Cookie{Name: "dixie_profile", Value: "eso"})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("token %s in eso: %d", tok, resp.StatusCode)
		}
	}
}

// --read-only: no migrations, no new databases, read-only sessions; a missing database is that area's error.
func TestServeReadOnly(t *testing.T) {
	cfg, fresh := testInstall(t)
	ctx := context.Background()
	areas, err := openAreas(ctx, cfg, serveOpts{def: "uap", only: []string{"fresh", "eso"}, readOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]*area{}
	for _, a := range areas {
		by[a.p.Name] = a
		if a.pool != nil {
			defer a.pool.Close()
		}
	}
	if len(areas) != 3 || by["fresh"].err == nil || by["fresh"].srv != nil || !strings.Contains(by["fresh"].err.Error(), fresh) {
		t.Fatalf("fresh: %v", by["fresh"].err)
	}
	var ro string
	by["uap"].pool.QueryRow(ctx, "SHOW default_transaction_read_only").Scan(&ro)
	if ro != "on" {
		t.Errorf("read-only session: %q", ro)
	}
	var n int
	if err := by["uap"].pool.QueryRow(ctx, "SELECT count(*) FROM pg_tables WHERE tablename='settings'").Scan(&n); err != nil || n != 0 {
		t.Errorf("read-only ran migrations: %d %v", n, err)
	}
	// the default area's database must open
	if _, err := openAreas(ctx, cfg, serveOpts{def: "fresh", readOnly: true}); err == nil {
		t.Error("a missing default database should be fatal")
	}
}

// Disabled modules: their job kinds aren't claimed, their schedules don't run, their commands refuse.
func TestModuleGatingOfJobsSchedulesAndCommands(t *testing.T) {
	core := profile.Features{profile.Core: true}
	all, _ := profile.ParseFeatures([]string{"sightings", "sky", "texts", "creatures"})
	old := profile.Schedules["news.fetch"]
	oldK := profile.JobKinds["news.process"]
	profile.Schedules["news.fetch"], profile.JobKinds["news.process"] = profile.Sightings, profile.Sightings
	defer func() { profile.Schedules["news.fetch"], profile.JobKinds["news.process"] = old, oldK }()
	kinds := func(s []jobs.Schedule) string {
		var k []string
		for _, x := range s {
			k = append(k, x.Kind)
		}
		return strings.Join(k, ",")
	}
	if got := kinds(areaSchedules(core, jobs.Default)); got != "feeds.check,backup.graph,analyses.nightly,chronicle.cycle" {
		t.Errorf("core schedules %s", got)
	}
	if got := kinds(areaSchedules(all, jobs.Default)); got != "feeds.check,news.fetch,backup.graph,analyses.nightly,chronicle.cycle" {
		t.Errorf("all schedules %s", got)
	}
	h := areaHandlers(core, map[string]jobs.Handler{"news.process": nil, "cli": nil})
	if _, ok := h["news.process"]; ok || len(h) != 1 {
		t.Errorf("handlers %v", h)
	}

	// commands: `dixie job geocode` in an area without sightings, inline and queued for the executor
	cfg, _ := testInstall(t)
	ctx := context.Background()
	areas, err := openAreas(ctx, cfg, serveOpts{def: "eso", only: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	eso := areas[0]
	defer eso.pool.Close()
	err = runJob(cfg, "eso", []string{"geocode", "--limit", "1"})
	if err == nil || !strings.Contains(err.Error(), "Sightings module, which is not enabled") {
		t.Fatalf("dixie job geocode: %v", err)
	}
	cs := clijobs.Setup{Pool: eso.pool, Workspace: t.TempDir(), Refuse: eso.p.RefuseCommand}
	if err := clijobs.RunInline(ctx, cs, []string{"skycheck"}); err == nil || !strings.Contains(err.Error(), "Sky module") {
		t.Errorf("inline skycheck: %v", err)
	}
	var rows int
	eso.pool.QueryRow(ctx, "SELECT count(*) FROM jobs").Scan(&rows)
	if rows != 0 {
		t.Errorf("a refused command left %d job row(s)", rows)
	}
	raw, _ := json.Marshal(map[string]any{"argv": []string{"events"}, "runner": "go"})
	if _, err := clijobs.Handler(cs)(ctx, raw); err == nil || !strings.Contains(err.Error(), "not enabled for the research area \"eso\"") {
		t.Errorf("executor events: %v", err)
	}
	// a core command still runs
	if err := clijobs.RunInline(ctx, cs, []string{"timeline", "Nobody"}); err != nil && strings.Contains(err.Error(), "not enabled") {
		t.Errorf("timeline: %v", err)
	}
}
