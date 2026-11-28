package extract

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestParityWithPython reruns, in Go, every reader call recorded by scripts/extract_parity.py on the real
// library (read-only) and reports how the results compare: titles, authors, dates, page counts, labels and
// metadata exactly, page text after whitespace normalisation with a word-level difflib ratio. It runs only when
// DIXIE_EXTRACT_PARITY_PY names that JSON:
//
//	systemd-run --user --scope -q -p MemoryMax=1500M .venv/bin/python scripts/extract_parity.py \
//	    --dsn postgresql://dixie:dixie@127.0.0.1:5433/dixie --out /tmp/extract_parity_py.json
//	DIXIE_EXTRACT_PARITY_PY=/tmp/extract_parity_py.json go test ./internal/extract -run Parity -v
//
// Probing needs ffmpeg: DIXIE_FFMPEG, PATH, or imageio-ffmpeg's binary in .venv. Web extraction (go-trafilatura
// against Python trafilatura) is reported as a similarity distribution, not as mismatches; every other reader
// fails the test on a difference that is not a known Python crash.
func TestParityWithPython(t *testing.T) {
	pyPath := os.Getenv("DIXIE_EXTRACT_PARITY_PY")
	if pyPath == "" {
		t.Skip("set DIXIE_EXTRACT_PARITY_PY to the JSON written by scripts/extract_parity.py")
	}
	if os.Getenv("DIXIE_FFMPEG") == "" {
		if _, err := FFmpeg(); err != nil {
			if p := bundledFFmpeg("../../.venv"); p != "" {
				t.Setenv("DIXIE_FFMPEG", p)
			}
		}
	}
	raw, err := os.ReadFile(pyPath)
	if err != nil {
		t.Fatal(err)
	}
	var py struct {
		Counts  map[string]any `json:"counts"`
		Records []record       `json:"records"`
	}
	if err := json.Unmarshal(raw, &py); err != nil {
		t.Fatal(err)
	}
	t.Logf("library documents by kind: %v", py.Counts["library_docs"])
	type tally struct {
		n, exact, normEq, fieldOK, pyErr, goErr, bothErr int
		low                                              []string
		ratios                                           []float64
		took                                             time.Duration
	}
	by := map[string]*tally{}
	webField := map[string]int{}
	var hard []string
	for _, rec := range py.Records {
		start := time.Now()
		o := rerun(context.Background(), rec, "../..")
		tl := by[rec.Reader]
		if tl == nil {
			tl = &tally{}
			by[rec.Reader] = tl
		}
		tl.took += time.Since(start)
		tl.n++
		switch {
		case rec.Error != "" && o.goErr != "":
			tl.bothErr++
			continue
		case rec.Error != "":
			tl.pyErr++
		case o.goErr != "":
			tl.goErr++
		}
		if o.exact {
			tl.exact++
		}
		if o.textEq {
			tl.normEq++
		}
		tl.ratios = append(tl.ratios, o.ratio)
		fieldDiffs := []string{}
		for _, d := range o.diffs {
			if d != "text differs" {
				fieldDiffs = append(fieldDiffs, d)
			}
		}
		if len(fieldDiffs) == 0 {
			tl.fieldOK++
		}
		if o.ratio < 0.99 {
			tl.low = append(tl.low, fmt.Sprintf("%.4f %s", o.ratio, o.name()))
		}
		if rec.Reader == "web" {
			if os.Getenv("DIXIE_EXTRACT_PARITY_WEB_DETAIL") != "" {
				for _, d := range fieldDiffs {
					t.Logf("web %s: %s", o.name(), d)
				}
			}
			webFields(fieldDiffs, webField)
			continue
		}
		for _, d := range fieldDiffs {
			if !knownPythonCrash(d) {
				hard = append(hard, fmt.Sprintf("%s %s: %s", rec.Reader, o.name(), d))
			}
		}
		if !o.exact && o.textEq && rec.Reader != "html" {
			t.Logf("%s %s: text equal only after whitespace normalisation", rec.Reader, o.name())
		}
		if o.ratio < 0.99 && rec.Reader != "html" {
			hard = append(hard, fmt.Sprintf("%s %s: text ratio %.4f", rec.Reader, o.name(), o.ratio))
		}
	}
	var readers []string
	for r := range by {
		readers = append(readers, r)
	}
	sort.Strings(readers)
	t.Logf("%-12s %5s %6s %8s %8s %6s %6s %6s %9s %8s", "reader", "n", "exact", "ws-equal", "fieldsOK", "pyErr",
		"goErr", "bothEr", "minRatio", "go time")
	for _, r := range readers {
		tl := by[r]
		mn := 1.0
		for _, x := range tl.ratios {
			mn = min(mn, x)
		}
		t.Logf("%-12s %5d %6d %8d %8d %6d %6d %6d %9.4f %8s", r, tl.n, tl.exact, tl.normEq, tl.fieldOK, tl.pyErr,
			tl.goErr, tl.bothErr, mn, tl.took.Round(time.Millisecond))
	}
	if w := by["web"]; w != nil && len(w.ratios) > 0 {
		rs := append([]float64(nil), w.ratios...)
		sort.Float64s(rs)
		q := func(p float64) float64 { return rs[int(p*float64(len(rs)-1))] }
		ge := func(x float64) int {
			n := 0
			for _, r := range rs {
				if r >= x {
					n++
				}
			}
			return n
		}
		mean := 0.0
		for _, r := range rs {
			mean += r
		}
		mean /= float64(len(rs))
		t.Logf("web (go-trafilatura vs trafilatura) word ratio over %d pages: mean %.3f, p10 %.3f, median %.3f, "+
			"p90 %.3f; >=0.99: %d, >=0.95: %d, >=0.90: %d, <0.50: %d", len(rs), mean, q(0.1), q(0.5), q(0.9),
			ge(0.99), ge(0.95), ge(0.90), len(rs)-ge(0.5))
	}
	if len(webField) > 0 {
		t.Logf("web field differences (pages): %v", webField)
	}
	for _, r := range readers {
		if r == "web" || len(by[r].low) == 0 {
			continue
		}
		t.Logf("%s under 0.99:\n  %s", r, strings.Join(by[r].low, "\n  "))
	}
	if os.Getenv("DIXIE_EXTRACT_PARITY_WEB_DETAIL") != "" {
		t.Logf("web under 0.99:\n  %s", strings.Join(by["web"].low, "\n  "))
	}
	for _, h := range hard {
		t.Error(h)
	}
}

// webFields counts which Source fields differ, by the name before the colon.
func webFields(diffs []string, into map[string]int) {
	for _, d := range diffs {
		name, _, _ := strings.Cut(d, ":")
		if strings.HasPrefix(d, "meta: ") {
			for _, part := range strings.Split(strings.TrimPrefix(d, "meta: "), " || ") {
				k, _, _ := strings.Cut(part, " ")
				into["meta."+k]++
			}
			continue
		}
		into[name]++
	}
}

// bundledFFmpeg finds imageio-ffmpeg's binary in a Python virtualenv, for development machines that have no
// ffmpeg on PATH.
func bundledFFmpeg(venv string) string {
	m, _ := filepath.Glob(filepath.Join(venv, "lib", "python3*", "site-packages", "imageio_ffmpeg", "binaries", "ffmpeg*"))
	if len(m) > 0 {
		return m[0]
	}
	return ""
}
