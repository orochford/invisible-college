package profile

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dixie/internal/config"
)

var update = flag.Bool("update", false, "rewrite dixie/modules.json from modules.go")

// The Python side reads the module map from dixie/modules.json: it must be what modules.go says.
func TestModulesJSONIsCurrent(t *testing.T) {
	path := filepath.Join("..", "..", "dixie", "modules.json")
	if *update {
		if err := os.WriteFile(path, ModulesJSON(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, ModulesJSON()) {
		t.Fatal("dixie/modules.json is out of date: go test ./internal/profile -run TestModulesJSONIsCurrent -update")
	}
}

func TestEveryMapNamesAKnownModule(t *testing.T) {
	for what, m := range map[string]map[string]string{"routes": Routes, "nav": NavSlugs, "commands": Commands,
		"job kinds": JobKinds, "schedules": Schedules, "presets": Presets, "tools": Tools} {
		for k, v := range m {
			if ModuleLabel(v) == "" {
				t.Errorf("%s: %s -> unknown module %q", what, k, v)
			}
		}
	}
}

func TestFeatures(t *testing.T) {
	f, err := ParseFeatures([]string{"sightings"})
	if err != nil || !f.Has(Core) || !f.Has(Sightings) || f.Has(Sky) || f.Has(Texts) {
		t.Fatalf("%v %v", f, err)
	}
	if got := strings.Join(f.List(), ","); got != "core,sightings" {
		t.Fatal(got)
	}
	if _, err := ParseFeatures([]string{"ghosts"}); err == nil || !strings.Contains(err.Error(), "unknown feature module") {
		t.Fatal(err)
	}
	var none Features // a server that was never told its features has them all
	if !none.Has(Sky) {
		t.Fatal("nil Features")
	}
}

func TestShippedProfilesFeatures(t *testing.T) {
	home := t.TempDir() // no user profiles
	t.Setenv("HOME", home)
	cfg := config.Config{Repo: filepath.Join("..", ".."), DatabaseURL: "postgresql://u:p@h:1/dixie_osint"}
	want := map[string]string{"invisible-college": "core,sightings,sky", "esoteric": "core,texts", "flatline": "core"}
	names := Names(cfg)
	if names[0] != "flatline" {
		t.Fatal(names)
	}
	for n, w := range want {
		p, err := Load(cfg, n)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(p.Features.List(), ","); got != w {
			t.Errorf("%s: features %s, want %s", n, got, w)
		}
	}
	ic, _ := Load(cfg, "invisible-college")
	if ic.Accent != "#ff9e64" || ic.Subtitle != "UAP research" {
		t.Errorf("accent %q subtitle %q", ic.Accent, ic.Subtitle)
	}
	es, _ := Load(cfg, "esoteric")
	if err := es.RefuseCommand("geocode"); err == nil || !strings.Contains(err.Error(), "Sightings module") {
		t.Errorf("refuse geocode: %v", err)
	}
	if err := es.RefuseCommand("import"); err != nil {
		t.Error(err)
	}
	if err := ic.RefuseCommand("skycheck"); err != nil {
		t.Error(err)
	}
}

// A profile in ~/.config/dixie/profiles hides a shipped one of the same name and is listed once.
func TestUserProfilesAreListed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	d := filepath.Join(home, ".config", "dixie", "profiles", "crypto")
	os.MkdirAll(d, 0o755)
	os.WriteFile(filepath.Join(d, "profile.toml"), []byte("features = [\"creatures\"]\n[app]\ntitle = \"BESTIARY\"\naccent = \"#123456\"\n"), 0o644)
	cfg := config.Config{Repo: filepath.Join("..", ".."), DatabaseURL: "postgresql://u:p@h:1/x"}
	got := strings.Join(Names(cfg), ",")
	if got != "flatline,crypto,esoteric,invisible-college" {
		t.Fatal(got)
	}
	p, err := Load(cfg, "crypto")
	if err != nil || !p.Features.Has(Creatures) || p.Accent != "#123456" || p.Database != "dixie_crypto" {
		t.Fatalf("%+v %v", p, err)
	}
}
