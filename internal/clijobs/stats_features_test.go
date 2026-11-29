package clijobs

import (
	"math"
	"strings"
	"testing"
)

// Expected values are dixie/facets.py, families.py and resemblance.py's answers for the same inputs.

func TestFacetNormalisersMatchPython(t *testing.T) {
	dur := map[string]float64{"about five minutes": 300, "two or three minutes": 150, "15 min": 900, "half an hour": 1800,
		"1.5 hrs": 5400, "brief": math.NaN(), "10-15 seconds": 12.5, "a few seconds": 3}
	for in, want := range dur {
		got := fcDurationSeconds(in)
		if !(got == want || math.IsNaN(got) && math.IsNaN(want)) {
			t.Errorf("duration_seconds(%q) = %v, want %v", in, got, want)
		}
	}
	part := map[string]string{"10:30 pm": "night", "2130 hrs": "night", "dusk": "evening", "around 9 p.m.": "night",
		"late night": "night", "12:15 am": "night", "daytime": "daytime (no hour)", "unknown": ""}
	for in, want := range part {
		if got, _ := fcPartOfDay(in); got != want {
			t.Errorf("part_of_day(%q) = %q, want %q", in, got, want)
		}
	}
	obj := map[string]string{"3": "3", "several": "several (not counted)", "two or three": "2", "12 objects": "10 or more",
		"0": "", "one": "1"}
	for in, want := range obj {
		s := in
		if got := fcObjectsBucket(&s); got != want {
			t.Errorf("objects_bucket(%q) = %q, want %q", in, got, want)
		}
	}
	shape := map[string]string{"Triangular": "triangle", "fireball": "sphere / orb", "Saucer-like": "disc", "unknown": "",
		"Tic Tac": "other"}
	for in, want := range shape {
		if got := fcShapeFamily(in); got != want {
			t.Errorf("shape_family(%q) = %q, want %q", in, got, want)
		}
	}
}

func sPtr(s string) *string { return &s }

func TestResemblanceDocumentMatchesPython(t *testing.T) {
	year := int64(1997)
	en := &ftRow{Summary: sPtr("Three bright orange lights hovered silently over Phoenix, Arizona near the air force base, " +
		"then turned out to be balloons."), Location: sPtr("Phoenix"), Country: sPtr("USA"), Coll: "NUFORC", Shape: sPtr("light"),
		TimeOfDay: sPtr("20:30"), Duration: sPtr("about 5 minutes"), ObjectCount: sPtr("3"),
		Sensors: []string{"video camera", "naked eye"}, Year: &year, Outcome: sPtr("resolved"), Explanation: sPtr("Sky lanterns")}
	if got := strings.Join(famTextTokens(en), " "); got != "bright orange lights hovered silently turned balloons" {
		t.Errorf("text_tokens = %q", got)
	}
	w, f, ok := rsDocument(en)
	if !ok || w != "bright orange lights hovered silently turned" ||
		f != "shape_light part_evening dur_515min obj_3 sensor_video_infrared country_united_states dec_1990s src_nuforc_self_reported" {
		t.Errorf("document = %q / %q / %v", w, f, ok)
	}
	if l := rsLabel(en); l != "balloon / lantern" {
		t.Errorf("label = %q", l)
	}
	y2 := int64(2010)
	fr := &ftRow{Summary: sPtr("Une boule lumineuse orange, sans bruit, immobile. Le GEIPAN classe le cas en A: ballon."),
		Coll: "GEIPAN", Outcome: sPtr("resolved"), Explanation: sPtr("Lanterne thaïlandaise"), Country: sPtr("France"), Year: &y2}
	w, f, ok = rsDocument(fr)
	if !ok || w != "ball luminous orange silent stationary" || f != "country_france dec_2010s src_geipan" {
		t.Errorf("French document = %q / %q / %v", w, f, ok)
	}
	if l := rsLabel(fr); l != "balloon / lantern" {
		t.Errorf("French label = %q", l)
	}
}

func TestGraphExclusionRule(t *testing.T) {
	for name, want := range map[string]string{
		"U.S. Navy F/A-18F pilot": "known catch-all",
		"the pilot":               "a description, not a name",
		"Unnamed Witness":         "a description, not a name",
		"Bob":                     "single short name (ambiguous)",
		"NICAP":                   "",
		"J. Allen Hynek":          "",
	} {
		if got := gaExclusion(name, "person", nil); got != want {
			t.Errorf("exclusion_reason(%q) = %q, want %q", name, got, want)
		}
	}
}
