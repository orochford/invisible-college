package library

import (
	"context"
	"strings"
	"testing"

	"dixie/internal/dossierchat"
)

// A sighting entered by hand (dossierchat.CreateManual) is found by sighting_search and counted by sighting_stats,
// flagged as a manual entry and counted under the collection "Researcher".
func TestManualSightingInSearchAndStats(t *testing.T) {
	d := newDB(t)
	seedLibrary(t, d)
	seedSightings(t, d)
	d.exec(t, "SELECT setval('sightings_id_seq', 100)")
	m := &dossierchat.Manual{Date: "1962-05-13", Place: "Budapest", Country: "Hungary", Description: "A glowing disc seen by a tram driver.",
		Witnesses: "a tram driver", Citation: "Interview, 1990", Confidence: "medium"}
	if err := dossierchat.CreateManual(context.Background(), d.Pool, m, "", "you"); err != nil {
		t.Fatal(err)
	}
	out := goTools(t, d, []tcall{call("sighting_search", `{"text": "tram driver"}`), call("sighting_search", `{"country": "hungary"}`),
		call("sighting_stats", `{"group_by": "collection"}`)})
	for _, o := range out {
		if !o.OK {
			t.Fatalf("%q", o.Output)
		}
	}
	if !strings.Contains(out[0].Output, "A glowing disc seen by a tram driver.") ||
		!strings.Contains(out[0].Output, "[entered by hand by the researcher: a manual entry, not extracted from a document]") ||
		!strings.Contains(out[0].Output, "Researcher's own records") {
		t.Errorf("search:\n%s", out[0].Output)
	}
	if n := strings.Count(out[1].Output, "[entered by hand"); n != 1 {
		t.Errorf("only the manual row is flagged (%d):\n%s", n, out[1].Output)
	}
	if !strings.Contains(out[2].Output, "Researcher") {
		t.Errorf("stats:\n%s", out[2].Output)
	}
}
