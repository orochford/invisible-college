package profile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dixie/internal/config"
	"dixie/internal/paths"
)

func overrideHome(t *testing.T) config.Config {
	t.Helper()
	root := t.TempDir()
	paths.SetRoot(root)
	t.Cleanup(func() { paths.SetRoot("") })
	return config.Config{Repo: filepath.Join("..", ".."), DatabaseURL: "postgresql://u:p@h:1/dixie", WorkspacePath: filepath.Join(root, "workspace")}
}

func TestDependencies(t *testing.T) {
	for in, bad := range map[string]bool{"sightings,uap-stats,sky": false, "uap-stats": true, "sky": true, "texts,creatures": false,
		"sightings,sky": false, "": false} {
		var names []string
		if in != "" {
			names = strings.Split(in, ",")
		}
		f, _ := ParseFeatures(names)
		if err := CheckDeps(f); (err != nil) != bad {
			t.Errorf("%s: %v", in, err)
		}
	}
	f, _ := ParseFeatures([]string{"sky"})
	if err := CheckDeps(f); err == nil || err.Error() != "Sky needs Sightings" {
		t.Fatal(err)
	}
}

// The override file wins over profile.toml for that area only, keeps unknown keys, refuses broken
// dependencies, and a reset goes back to the profile's own features.
func TestOverrideFeatures(t *testing.T) {
	cfg := overrideHome(t)
	os.MkdirAll(paths.Config(), 0o700)
	os.WriteFile(AreasFile(), []byte(`{"note": "kept", "areas": {"esoteric": {"colour": "blue"}}}`), 0o600)

	f, _ := ParseFeatures([]string{"sightings"})
	if err := SetFeatures("invisible-college", f); err != nil {
		t.Fatal(err)
	}
	ic, _ := Load(cfg, "invisible-college")
	if got := strings.Join(ic.Features.List(), ","); got != "core,sightings" {
		t.Fatal(got)
	}
	es, _ := Load(cfg, "esoteric")
	if got := strings.Join(es.Features.List(), ","); got != "core,texts" {
		t.Fatalf("another area changed: %s", got)
	}
	if err := ic.RefuseCommand("skycheck"); err == nil {
		t.Fatal("skycheck must be refused once sky is off")
	}
	pf, _ := ProfileFeatures(cfg, "invisible-college")
	if got := strings.Join(pf.List(), ","); got != "core,sightings,uap-stats,sky" {
		t.Fatal(got)
	}
	bad, _ := ParseFeatures([]string{"uap-stats"})
	if err := SetFeatures("invisible-college", bad); err == nil {
		t.Fatal("uap-stats without sightings accepted")
	}
	// the stock area takes an override too
	cr, _ := ParseFeatures([]string{"creatures", "texts"})
	SetFeatures("flatline", cr)
	if fl, _ := Load(cfg, ""); strings.Join(fl.Features.List(), ",") != "core,texts,creatures" {
		t.Fatal(fl.Features.List())
	}

	var doc map[string]any
	raw, _ := os.ReadFile(AreasFile())
	json.Unmarshal(raw, &doc)
	if doc["note"] != "kept" || doc["areas"].(map[string]any)["esoteric"].(map[string]any)["colour"] != "blue" {
		t.Fatalf("unknown keys lost: %s", raw)
	}
	if got := strings.Join(Overridden(), ","); got != "flatline,invisible-college" {
		t.Fatal(got)
	}
	// reset
	if err := SetFeatures("invisible-college", nil); err != nil {
		t.Fatal(err)
	}
	if ic, _ = Load(cfg, "invisible-college"); strings.Join(ic.Features.List(), ",") != "core,sightings,uap-stats,sky" {
		t.Fatal(ic.Features.List())
	}
	// a broken file never breaks an area: Load falls back to the profile, OverrideFeatures says why
	os.WriteFile(AreasFile(), []byte(`{"areas": `), 0o600)
	if ic, err := Load(cfg, "invisible-college"); err != nil || len(ic.Features.List()) != 4 {
		t.Fatal(err, ic.Features)
	}
	if _, _, err := OverrideFeatures("invisible-college"); err == nil {
		t.Fatal("broken file not reported")
	}
	os.WriteFile(AreasFile(), []byte(`{"areas": {"esoteric": {"features": ["ghosts"]}}}`), 0o600)
	if es, err := Load(cfg, "esoteric"); err != nil || strings.Join(es.Features.List(), ",") != "core,texts" {
		t.Fatal(err, es.Features)
	}
}
