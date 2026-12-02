package datasets

import (
	"strings"
	"testing"
	"time"

	"dixie/internal/profile"
)

func ids(ds []*Dataset) string {
	var out []string
	for _, d := range ds {
		out = append(out, d.ID)
	}
	return strings.Join(out, ",")
}

// Each research area offers only the data sets of its modules (and the starter pack only where it exists).
func TestForAreas(t *testing.T) {
	uap, _ := profile.ParseFeatures([]string{"sightings", "uap-stats", "sky"})
	crypto, _ := profile.ParseFeatures([]string{"sightings", "creatures"})
	eso, _ := profile.ParseFeatures([]string{"texts"})
	if got := ids(For(uap, "invisible-college")); got != "bluebook,geipan,nuforc,nara-uap,skydata,refcounts,starter,starter-files" {
		t.Errorf("UAP: %s", got)
	}
	if got := ids(For(uap, "another-uap-area")); strings.Contains(got, "starter") {
		t.Errorf("starter outside its area: %s", got)
	}
	if got := ids(For(crypto, "cryptozoology")); got != "gbif" {
		t.Errorf("cryptozoology: %s", got)
	}
	if got := ids(For(eso, "esoteric")); got != "" {
		t.Errorf("esoteric: %s", got)
	}
}

// Every data set says where it comes from and under what terms; only importers that skip what has not changed
// are offered for automatic updates.
func TestEveryDatasetIsDocumented(t *testing.T) {
	for _, d := range All {
		if d.Title == "" || d.What == "" || d.Publisher == "" || d.Licence == "" || d.Size == "" || d.Takes == "" ||
			d.Upstream == "" || !strings.Contains(strings.Join(Groups, "|"), d.Group) {
			t.Errorf("%s is missing a field", d.ID)
		}
		if d.Runnable() && d.LicenceURL == "" {
			t.Errorf("%s has no terms link", d.ID)
		}
		if d.Every > 0 && d.ID != "nara-uap" && d.ID != "skydata" {
			t.Errorf("%s offers automatic updates", d.ID)
		}
		if !d.Runnable() && d.Link == "" {
			t.Errorf("%s has neither a button nor a link", d.ID)
		}
	}
}

func TestMatches(t *testing.T) {
	for id, cases := range map[string]map[string]bool{
		"bluebook": {"catalog bluebook": true, "catalog bluebook --verdicts --limit 5": false, "catalog bluebook --dry-run": false},
		"geipan":   {"catalog geipan /w/g.csv": true, "geipan /w/g.csv --apply": true, "geipan /w/g.csv": false, "catalog geipan": false},
		"nara-uap": {"catalog nara-uap": true, "catalog nara-uap --dry-run": false, "catalog nuforc": false},
		"skydata":  {"skydata": true, "skycheck": false},
	} {
		for argv, want := range cases {
			if got := Get(id).Matches(strings.Fields(argv)); got != want {
				t.Errorf("%s %q: %v", id, argv, got)
			}
		}
	}
	if EveryText(7*24*time.Hour) != "weekly" || EveryText(24*time.Hour) != "daily" || EveryText(14*24*time.Hour) != "every 2 weeks" {
		t.Error("EveryText")
	}
}
