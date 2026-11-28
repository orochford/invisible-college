package clijobs

import (
	"fmt"
	"strings"
	"testing"
)

// pyCLI is the Python code that runs `dixie ARGV...` (after pyGuard and the fake model).
func pyCLI(argv ...string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = PyRepr(a)
	}
	return fmt.Sprintf("sys.argv = ['dixie', %s]\nrunpy.run_module('dixie', run_name='__main__')\n", strings.Join(q, ", "))
}

func TestEventsReviewParity(t *testing.T) {
	py, gd := newDB(t), newDB(t)
	venvPython(t)
	replies := []canned{{Needle: "Each numbered item is a pair", Reply: "<think>hmm {not this}</think>\n" +
		`Sure: {"same": [1, "3", 4.0]}`}}
	for _, d := range []*tdb{py, gd} {
		seedSightings(t, d)
		runGo(t, d, "events") // the events to review (the Go build is the parity-tested one)
	}
	newFakeModel(t, py, replies)
	fm := newFakeModel(t, gd, replies)
	pout := runPythonScript(t, py, replies, pyCLI("events", "--review", "--max-pairs", "40"))
	var lines []string
	env := fm.env(gd, &lines)
	res, err := Run(t.Context(), env, []string{"events", "--review", "--max-pairs", "40"})
	if err != nil {
		t.Fatal(err)
	}
	gout := strings.Join(lines, "\n") + "\n"
	sameLines(t, "events --review", pout, gout)
	pair := func(r map[string]any) string { return fmt.Sprint(r["a"], "-", r["b"]) }
	q := "SELECT a, b, same, model FROM event_reviews"
	sameRows(t, "event_reviews", rows(t, py, q), rows(t, gd, q), pair)
	q = "SELECT es.sighting_id AS a, e.date AS b, e.n_reports, e.match_basis FROM events e JOIN event_sightings es ON es.event_id=e.id"
	sameRows(t, "events", rows(t, py, q), rows(t, gd, q), pair)
	sameRows(t, "llm_usage", usageRows(t, py), usageRows(t, gd), usageKey)
	if !strings.Contains(gout, "pairs were the same incident") || res["result"].(map[string]any)["pairs"].(int) == 0 {
		t.Errorf("nothing reviewed: %s", gout)
	}
	// a second run has nothing left to review
	lines = nil
	if _, err := Run(t.Context(), env, []string{"events", "--review"}); err != nil {
		t.Fatal(err)
	}
	if lines[0] != "no near-miss pairs left to review" {
		t.Errorf("second run: %v", lines)
	}
	t.Logf("%s", gout)
}
