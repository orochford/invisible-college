package setup

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"dixie/internal/paths"
)

func ids(steps []Step) string {
	var out []string
	for _, s := range steps {
		out = append(out, s.ID)
	}
	return strings.Join(out, ",")
}

func writeState(t *testing.T, raw string) {
	t.Helper()
	os.MkdirAll(paths.Config(), 0o700)
	if err := os.WriteFile(stateFile(), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

// An upgrade from a wizard without step versions (done=true, no steps) offers only the steps added since; what
// an install already has (satisfied) is recorded as done and not offered; "Do it later" ends the redirects.
func TestVersionedStepsAfterUpgrade(t *testing.T) {
	paths.SetRoot(t.TempDir())
	defer paths.SetRoot("")
	writeState(t, `{"done": true, "areas": ["invisible-college"], "done_at": "2026-10-01T10:00:00Z"}`)
	st := Load()
	if got := ids(st.Pending(nil)); got != "chatmodel,roles,starter,feeds" {
		t.Fatalf("pending after the upgrade %q", got)
	}
	if !NeedsWizard(nil) {
		t.Fatal("an upgrade with new steps does not send the browser to the wizard")
	}
	// the feeds are there already: not offered, and recorded
	sat := func(id string) bool { return id == "feeds" }
	if _, p := Refresh(sat); ids(p) != "chatmodel,roles,starter" {
		t.Fatalf("pending with feeds present %q", ids(p))
	}
	if st := Load(); st.Steps["feeds"] != 1 || st.Steps["areas"] != 1 || st.Steps["chatmodel"] != 0 {
		t.Errorf("state %+v", st)
	}
	// the wizard's state says which steps to show
	ts, post := wizardServer(t, Deps{})
	v := state(t, ts)
	if v["upgrade"] != true || strings.Join(toStrings(v["pending"]), ",") != "chatmodel,roles,starter" {
		t.Fatalf("state: upgrade %v pending %v", v["upgrade"], v["pending"])
	}
	if code, body := post("/setup/api/later", nil); code != 200 {
		t.Fatalf("later: %d %s", code, body)
	}
	if NeedsWizard(nil) {
		t.Error("still sent to the wizard after Do it later")
	}
	if st := Load(); st.Skipped["chatmodel"] != 1 || st.Skipped["starter"] != 1 || !st.Done {
		t.Errorf("after later %+v", st)
	}
	// a later version of a step is offered again
	for i := range Steps {
		if Steps[i].ID == "starter" {
			Steps[i].Version = 2
			defer func(i int) { Steps[i].Version = 1 }(i)
		}
	}
	if _, p := Refresh(nil); ids(p) != "starter" {
		t.Errorf("after starter v2: %q", ids(p))
	}
}

// A legacy state whose starter step was installed or skipped does not offer it again.
func TestLegacyStarterState(t *testing.T) {
	paths.SetRoot(t.TempDir())
	defer paths.SetRoot("")
	writeState(t, `{"done": true, "areas": ["invisible-college"], "starter_pack": "skipped 2026-10-01T10:00:00Z"}`)
	if got := ids(Load().Pending(nil)); got != "chatmodel,roles,feeds" {
		t.Errorf("pending %q", got)
	}
}

// A first run: the whole wizard; finishing records every step (the ones not done as skipped), so the front page
// opens from then on.
func TestFreshInstallSteps(t *testing.T) {
	paths.SetRoot(t.TempDir())
	defer paths.SetRoot("")
	if !NeedsWizard(func(string) bool { return true }) {
		t.Fatal("a fresh install must show the wizard")
	}
	areas := func() []Area { return []Area{{Name: "invisible-college"}} }
	ts, post := wizardServer(t, Deps{Areas: areas, Apply: nil})
	if v := state(t, ts); v["upgrade"] != false || len(toStrings(v["pending"])) != 0 {
		t.Fatalf("fresh state: %v %v", v["upgrade"], v["pending"])
	}
	Update(func(s *State) { s.Areas = []string{"invisible-college"}; s.Mark("areas") })
	if code, body := post("/setup/api/finish", nil); code != 200 {
		t.Fatalf("finish %d %s", code, body)
	}
	st := Load()
	if !st.Done || st.Steps["areas"] != 1 || st.Skipped["feeds"] != 1 || st.Skipped["areas"] != 0 {
		t.Errorf("after finish %+v", st)
	}
	if NeedsWizard(nil) {
		t.Error("sent to the wizard after finishing")
	}
	b, _ := os.ReadFile(stateFile())
	var raw map[string]any
	json.Unmarshal(b, &raw)
	if raw["steps"] == nil || raw["skipped"] == nil {
		t.Errorf("setup.json %s", b)
	}
}

// The news step: an area's list is added only on its click, and the step is then done.
func TestWizardFeedsStep(t *testing.T) {
	paths.SetRoot(t.TempDir())
	defer paths.SetRoot("")
	have := 0
	var added []string
	ts, post := wizardServer(t, Deps{
		Feeds: func(context.Context) []AreaFeeds {
			return []AreaFeeds{{Area: "invisible-college", Title: "Invisible College", Pack: "UAP news", Summary: "11 news feeds", Have: have}}
		},
		AddFeeds: func(_ context.Context, area string) (string, error) {
			added = append(added, area)
			have = 11
			return "11 news feeds added", nil
		},
	})
	f := state(t, ts)["feeds"].([]any)
	if len(f) != 1 || f[0].(map[string]any)["have"].(float64) != 0 || len(added) != 0 {
		t.Fatalf("feeds before the click %v (added %v)", f, added)
	}
	if code, body := post("/setup/api/feeds", map[string]string{"area": "invisible-college"}); code != 200 || !strings.Contains(body, "11 news feeds added") {
		t.Fatalf("%d %s", code, body)
	}
	if strings.Join(added, ",") != "invisible-college" || Load().Steps["feeds"] != 1 {
		t.Errorf("added %v, state %+v", added, Load())
	}
}

func toStrings(v any) []string {
	var out []string
	l, _ := v.([]any)
	for _, x := range l {
		out = append(out, x.(string))
	}
	return out
}

var _ = http.MethodPost

// An area whose profile says offer_in_setup = false is not offered to create, is still created when asked for
// by name, and is listed (as created) once it exists.
func TestWizardHiddenAreas(t *testing.T) {
	paths.SetRoot(t.TempDir())
	defer paths.SetRoot("")
	var applied []string
	areas := func() []Area {
		return []Area{{Name: "invisible-college"}, {Name: "esoteric", Hidden: true}, {Name: "cryptozoology", Hidden: true}}
	}
	ts, post := wizardServer(t, Deps{Areas: areas, Apply: func(_ context.Context, names []string) error {
		applied = names
		return nil
	}})
	names := func() string {
		var out []string
		for _, a := range state(t, ts)["areas"].([]any) {
			out = append(out, a.(map[string]any)["name"].(string))
		}
		return strings.Join(out, ",")
	}
	if got := names(); got != "invisible-college" {
		t.Fatalf("offered %q, want only the UAP area", got)
	}
	if code, body := post("/setup/api/areas", map[string]any{"areas": []string{"invisible-college", "cryptozoology"}}); code != 200 {
		t.Fatalf("areas: %d %s", code, body)
	}
	if strings.Join(applied, ",") != "invisible-college,cryptozoology" {
		t.Errorf("applied %v", applied)
	}
	if got := names(); got != "invisible-college,cryptozoology" {
		t.Errorf("listed after creating %q", got)
	}
	if code, _ := post("/setup/api/areas", map[string]any{"areas": []string{"nope"}}); code != 400 {
		t.Errorf("unknown area: %d", code)
	}
}

// The roles step shows System → Models' chooser (RolesHTML): the page runs its script after inserting it, does
// not redraw it while a row is being changed, and has no picker dialog left.
func TestRolesStepRunsTheChooser(t *testing.T) {
	for _, want := range []string{"box.querySelectorAll('script:not([type])')", "document.createElement('script')", "box.querySelector('[data-dirty]')"} {
		if !strings.Contains(pageHTML, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	for _, no := range []string{"showModal", "data-pick", "dialog"} {
		if strings.Contains(pageHTML, no) {
			t.Errorf("the page still has %q", no)
		}
	}
}
