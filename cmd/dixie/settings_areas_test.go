package main

import (
	"context"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"dixie/internal/jobs"
	"dixie/internal/mcp"
	"dixie/internal/profile"
	"dixie/internal/setup"
	"dixie/internal/web"
)

func page(t *testing.T, s *web.Server, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Accept", "text/html")
	s.ServeHTTP(rec, req)
	b, _ := io.ReadAll(rec.Body)
	return rec.Code, string(b)
}

// The override file changes one area's modules, and everything that follows Features follows: the menu, the
// routes, the tools offered, the job kinds, the commands and the import chain's switches. The other areas keep
// their profile's modules.
func TestModuleOverridesPerArea(t *testing.T) {
	cfg, _ := testInstall(t)
	mcp.ConfigDir = t.TempDir() // no MCP servers
	ctx := context.Background()
	// uap's profile: sightings, sky. Here: sightings and creatures, no sky.
	f, _ := profile.ParseFeatures([]string{"sightings", "creatures"})
	if err := profile.SetFeatures("uap", f); err != nil {
		t.Fatal(err)
	}
	areas, err := openAreas(ctx, cfg, serveOpts{def: "uap", only: []string{"eso"}})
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
	by := map[string]*area{}
	for _, a := range areas {
		by[a.p.Name] = a
		a.pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('web_token', 'tok') ON CONFLICT (key) DO UPDATE SET value='tok'")
	}
	uap, eso := by["uap"], by["eso"]
	if got := strings.Join(uap.srv.Profile.Features.List(), ","); got != "core,sightings,creatures" {
		t.Fatalf("uap features %s", got)
	}
	if got := strings.Join(eso.srv.Profile.Features.List(), ","); got != "core,texts" {
		t.Fatalf("eso features %s", got)
	}
	// menu
	nu, ne := uap.srv.Nav("tok", "", "", ""), eso.srv.Nav("tok", "", "", "")
	if !strings.Contains(nu, `data-slug="creatures"`) || strings.Contains(ne, `data-slug="creatures"`) || !strings.Contains(nu, `data-slug="atlas"`) {
		t.Error("nav")
	}
	// routes: the sky chart is off in uap now, the creature register on; eso has neither
	if code, body := page(t, uap.srv, "/atlas/sky/1?t=tok"); code != 404 || !strings.Contains(body, "<b>Sky</b> module") {
		t.Errorf("uap sky chart: %d", code)
	}
	if code, _ := page(t, uap.srv, "/creatures?t=tok"); code != 200 {
		t.Errorf("uap creatures: %d", code)
	}
	if code, body := page(t, eso.srv, "/creatures?t=tok"); code != 404 || !strings.Contains(body, "<b>Creatures</b> module") {
		t.Errorf("eso creatures: %d", code)
	}
	// tools offered to agents
	_, tu := page(t, uap.srv, "/system/tools?t=tok")
	_, te := page(t, eso.srv, "/system/tools?t=tok")
	if !strings.Contains(tu, "creature_search") || strings.Contains(tu, "sky_check") || strings.Contains(te, "creature_search") || !strings.Contains(te, "gematria") {
		t.Error("tools")
	}
	// commands and the import chain
	if uap.p.RefuseCommand("skycheck") == nil || uap.p.RefuseCommand("knownanimals") != nil || eso.p.RefuseCommand("knownanimals") == nil {
		t.Error("commands")
	}
	// job kinds: a kind of a module that is off stays unclaimed (the stock kinds are all core: use a test map)
	old := profile.JobKinds["news.process"]
	profile.JobKinds["news.process"] = profile.Sky
	defer func() { profile.JobKinds["news.process"] = old }()
	if _, ok := areaHandlers(uap.p.Features, map[string]jobs.Handler{"news.process": nil})["news.process"]; ok {
		t.Error("uap claims a sky job kind")
	}
	ic, _ := profile.ParseFeatures([]string{"sightings", "sky"})
	if _, ok := areaHandlers(ic, map[string]jobs.Handler{"news.process": nil})["news.process"]; !ok {
		t.Error("the profile's own modules lost the kind")
	}
	// the creature register was seeded for uap now that it has the module
	var n int
	uap.pool.QueryRow(ctx, "SELECT count(*) FROM creatures").Scan(&n)
	if n == 0 {
		t.Error("creature register not seeded")
	}
}

// "Create a research area" on System → Research areas: the wizard's step, served at once; a module change
// reopens the served areas with the new modules.
func TestCreateAreaAndReload(t *testing.T) {
	cfg, fresh := testInstall(t)
	mcp.ConfigDir = t.TempDir()
	writeProfile(t, os.Getenv("HOME"), "crypt", "[app]\noffer_in_setup = false\n[storage]\ndatabase = \""+fresh+"_x\"\n")
	ctx := context.Background()
	var cur atomic.Pointer[generation]
	g, err := openGeneration(ctx, cfg, serveOpts{def: "uap", only: []string{}}, false, false, "tok")
	if err != nil {
		t.Fatal(err)
	}
	cur.Store(g)
	defer func() { cur.Load().close() }()
	ctl := &areaControl{cfg: cfg, served: func() []string { return servedNames(cur.Load()) },
		apply: func(actx context.Context, names []string) error {
			ng, err := openGeneration(actx, cfg, serveOpts{def: names[0], only: names}, false, false, "tok")
			if err != nil {
				return err
			}
			cur.Swap(ng).close()
			return nil
		}}
	ps := map[string]web.AreaProfile{}
	for _, p := range ctl.Profiles() {
		ps[p.Name] = p
	}
	if !ps["uap"].Served || ps["fresh"].Served || ps["fresh"].Database != fresh || ps["eso"].Experimental || !ps["crypt"].Experimental || ps["crypt"].Served {
		t.Fatalf("%+v", ps)
	}
	if err := ctl.Create(ctx, "fresh"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(servedNames(cur.Load()), ","); got != "uap,fresh" {
		t.Fatal(got)
	}
	if got := strings.Join(setup.Load().Areas, ","); got != "uap,fresh" || !setup.Load().Has("areas") {
		t.Fatalf("setup.json areas %s", got)
	}
	var k int
	if err := cur.Load().site.Area("fresh").Server.Pool.QueryRow(ctx, "SELECT count(*) FROM settings").Scan(&k); err != nil {
		t.Fatalf("fresh not migrated: %v", err)
	}
	if err := ctl.Create(ctx, "fresh"); err == nil {
		t.Fatal("created twice")
	}
	if err := ctl.Create(ctx, "nosuch"); err == nil {
		t.Fatal("an unknown profile")
	}
	// a module change applies by reopening
	f, _ := profile.ParseFeatures([]string{"texts"})
	profile.SetFeatures("fresh", f)
	if err := ctl.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if !cur.Load().site.Area("fresh").Server.Profile.Features.Has(profile.Texts) || cur.Load().site.Area("uap").Server.Profile.Features.Has(profile.Texts) {
		t.Fatal("reload did not apply the modules")
	}
	for _, p := range ctl.Profiles() {
		if p.Name == "fresh" && (!p.Served || !p.Overridden || p.ProfileFeatures.Has(profile.Texts)) {
			t.Fatalf("%+v", p)
		}
	}
}
