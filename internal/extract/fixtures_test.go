package extract

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// TestFixturesMatchPython reruns the Python readers' results on the fixtures in testdata (written by
// scripts/extract_parity.py --fixtures) and requires the Go readers to give the same titles, authors, dates,
// page labels, metadata and byte-identical page text.
func TestFixturesMatchPython(t *testing.T) {
	raw, err := os.ReadFile("testdata/python_expected.json")
	if err != nil {
		t.Fatal(err)
	}
	// The expected results were written on the machine that ran Python: its home folder appears where
	// "~" was expanded. Put this machine's home there instead.
	if home, err := os.UserHomeDir(); err == nil {
		raw = []byte(strings.ReplaceAll(string(raw), `"/home/orochford`, `"`+home))
	}
	var recs []record
	if err := json.Unmarshal(raw, &recs); err != nil {
		t.Fatal(err)
	}
	for _, rec := range recs {
		o := rerun(context.Background(), rec, "../..")
		if o.skipped != "" {
			t.Errorf("%s %s: %s", rec.Reader, o.name(), o.skipped)
			continue
		}
		if len(o.diffs) == 1 && knownPythonCrash(o.diffs[0]) {
			continue // Python raises where Go returns the empty text
		}
		for _, d := range o.diffs {
			t.Errorf("%s %s: %s", rec.Reader, o.name(), d)
		}
		if len(o.diffs) == 0 && !o.exact {
			t.Errorf("%s %s: page text differs (normalised equal: %v, ratio %.4f)", rec.Reader, o.name(), o.textEq, o.ratio)
		}
	}
}

// knownPythonCrash is a Python reader error that the Go reader deliberately does not reproduce.
func knownPythonCrash(diff string) bool {
	for _, s := range []string{
		"python error only: ParserError: Document is empty",                                          // lxml on an empty HTML file
		"python error only: ValueError: Unicode strings with encoding declaration are not supported", // lxml on str
	} {
		if strings.HasPrefix(diff, s) {
			return true
		}
	}
	return false
}
