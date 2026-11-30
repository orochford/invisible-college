package profile

// Per-install module choices: <config>/areas.json (~/.config/dixie/areas.json, or config/areas.json in the app
// folder) says which optional modules each research area has, chosen on System → Research areas. It wins over
// the profile's own `features` (profile.toml, shipped with the app, is never edited). Turning a module off hides
// it (menu, routes, tools, job kinds, commands); its data stays in the database.
//
//	{"areas": {"invisible-college": {"features": ["core", "sightings", "sky"]}}}
//
// Keys this code does not know (top level and per area) are kept when the file is written.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"dixie/internal/config"
	"dixie/internal/paths"
)

// Requires lists the modules each module needs besides core.
var Requires = map[string][]string{
	UAPStats: {Sightings},
	Sky:      {Sightings},
}

// AreasFile is the override file.
func AreasFile() string { return filepath.Join(paths.Config(), "areas.json") }

// CheckDeps says which module lacks a module it needs, or nil.
func CheckDeps(f Features) error {
	for _, m := range Modules {
		if !f[m.Name] {
			continue
		}
		for _, need := range Requires[m.Name] {
			if !f.Has(need) {
				return fmt.Errorf("%s needs %s", m.Label, ModuleLabel(need))
			}
		}
	}
	return nil
}

type areasDoc struct {
	doc   map[string]json.RawMessage
	areas map[string]map[string]json.RawMessage
}

func readAreas() (areasDoc, error) {
	d := areasDoc{doc: map[string]json.RawMessage{}, areas: map[string]map[string]json.RawMessage{}}
	raw, err := os.ReadFile(AreasFile())
	if os.IsNotExist(err) || (err == nil && strings.TrimSpace(string(raw)) == "") {
		return d, nil
	}
	if err != nil {
		return d, err
	}
	if err := json.Unmarshal(raw, &d.doc); err != nil {
		return d, fmt.Errorf("%s: %w", AreasFile(), err)
	}
	if a, ok := d.doc["areas"]; ok && string(a) != "null" {
		if err := json.Unmarshal(a, &d.areas); err != nil {
			return d, fmt.Errorf("%s: areas: %w", AreasFile(), err)
		}
	}
	return d, nil
}

// OverrideFeatures is the area's module list from the override file: ok=false when the file says nothing
// about it. A broken file is an error here (the Research areas page shows it); Load ignores it.
func OverrideFeatures(name string) (Features, bool, error) {
	d, err := readAreas()
	if err != nil {
		return nil, false, err
	}
	raw, ok := d.areas[name]["features"]
	if !ok || string(raw) == "null" {
		return nil, false, nil
	}
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		return nil, false, fmt.Errorf("%s: %s: features: %w", AreasFile(), name, err)
	}
	f, err := ParseFeatures(names)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %s: %w", AreasFile(), name, err)
	}
	return f, true, nil
}

// SetFeatures stores the area's modules in the override file (nil: forget the override, back to the profile's
// own features). The modules are checked first, dependencies included.
func SetFeatures(name string, f Features) error {
	if name == "" || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("bad research area name %q", name)
	}
	if f != nil {
		if _, err := ParseFeatures(f.List()); err != nil {
			return err
		}
		if err := CheckDeps(f); err != nil {
			return err
		}
	}
	d, err := readAreas()
	if err != nil {
		return err
	}
	a := d.areas[name]
	if a == nil {
		a = map[string]json.RawMessage{}
	}
	if f == nil {
		delete(a, "features")
	} else {
		b, _ := json.Marshal(f.List())
		a["features"] = b
	}
	if len(a) == 0 {
		delete(d.areas, name)
	} else {
		d.areas[name] = a
	}
	b, _ := json.Marshal(d.areas)
	d.doc["areas"] = b
	out, err := json.MarshalIndent(d.doc, "", "  ")
	if err != nil {
		return err
	}
	if _, err := paths.Ensure(paths.Config()); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(paths.Config(), ".areas.json.*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(out, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), AreasFile())
}

// ProfileFeatures is the area's features as its profile (or DIXIE_FEATURES for the stock one) gives them,
// without the override: what "Reset" goes back to.
func ProfileFeatures(cfg config.Config, name string) (Features, error) {
	p, err := load(cfg, name)
	return p.Features, err
}

// Load returns the named profile; "" or "flatline" without a profile dir is the stock profile. The install's
// override file (AreasFile) wins over the profile's features; a broken override file is ignored here.
func Load(cfg config.Config, name string) (Profile, error) {
	p, err := load(cfg, name)
	if err != nil {
		return p, err
	}
	if f, ok, oerr := OverrideFeatures(p.Name); oerr == nil && ok {
		p.Features = f
	}
	return p, nil
}

// Overridden lists the areas the override file sets modules for.
func Overridden() []string {
	d, _ := readAreas()
	var out []string
	for n, a := range d.areas {
		if _, ok := a["features"]; ok {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}
