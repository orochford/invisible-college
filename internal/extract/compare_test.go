package extract

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
)

// record is one Python reader run written by scripts/extract_parity.py.
type record struct {
	Reader  string          `json:"reader"`
	Path    string          `json:"path"`
	Input   *string         `json:"input"`
	URL     string          `json:"url"`
	Doc     *int            `json:"doc"`
	Fixture bool            `json:"fixture"`
	Result  json.RawMessage `json:"result"`
	Error   string          `json:"error"`
}

// outcome of rerunning one record in Go.
type outcome struct {
	rec     record
	diffs   []string // exact-field differences
	ratio   float64  // word-level difflib ratio of the whitespace-normalised text (1 when equal)
	textEq  bool     // text equal after whitespace normalisation
	exact   bool     // text byte-identical
	goErr   string
	skipped string
}

func (o outcome) name() string {
	switch {
	case o.rec.Path != "":
		return o.rec.Path
	case o.rec.URL != "":
		return o.rec.URL
	case o.rec.Input != nil:
		s := *o.rec.Input
		if len(s) > 60 {
			s = s[:60] + "…"
		}
		return fmt.Sprintf("%q", s)
	}
	return "?"
}

type pySource struct {
	Title     *string        `json:"title"`
	Kind      string         `json:"kind"`
	Pages     []Page         `json:"pages"`
	Author    *string        `json:"author"`
	Published *string        `json:"published"`
	URL       *string        `json:"url"`
	Path      *string        `json:"path"`
	Meta      map[string]any `json:"meta"`
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func normWS(s string) string { return strings.Join(pyFields(s), " ") }

// jsonish round-trips a Go value through JSON so it compares with what Python wrote.
func jsonish(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// rerun runs the Go reader for rec (paths relative to root when they are not absolute) and compares.
func rerun(ctx context.Context, rec record, root string) outcome {
	o := outcome{rec: rec, ratio: 1, textEq: true, exact: true}
	path := rec.Path
	if path != "" && !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	in := ""
	if rec.Input != nil {
		in = *rec.Input
	}
	var got any
	var src *Source
	var err error
	switch rec.Reader {
	case "epub":
		src, err = ReadEPUB(path)
	case "docx":
		src, err = ReadDOCX(path)
	case "pptx":
		src, err = ReadPPTX(path)
	case "xlsx":
		src, err = ReadXLSX(path, DefaultMaxRows)
	case "text":
		src, err = ReadText(path)
	case "web":
		if rec.Input == nil && path != "" {
			b, rerr := os.ReadFile(path)
			if rerr != nil {
				o.skipped = rerr.Error()
				return o
			}
			in = string(b)
		}
		src, err = ReadWebHTML(rec.URL, in)
	case "html":
		h, t := HTMLToText(in)
		var hv any
		if h != "" {
			hv = h
		}
		got = []any{hv, t}
	case "image":
		got, err = ImageMetadata(path)
	case "sha256":
		got, err = SHA256File(path)
	case "probe":
		got, err = Probe(ctx, path)
	case "clean":
		got = Clean(in)
	case "year":
		if y := Year(in); y != "" {
			got = y
		}
	case "targets":
		t, tags := ParseTargets(in)
		if t == nil {
			t = []string{}
		}
		if tags == nil {
			tags = []string{}
		}
		got = map[string]any{"targets": t, "tags": tags}
	case "missing_hint":
		got = MissingHint(in)
	case "is_media":
		got = IsMedia(in)
	default:
		o.skipped = "unknown reader " + rec.Reader
		return o
	}
	if err != nil {
		o.goErr = err.Error()
	}
	switch {
	case rec.Error != "" && o.goErr != "":
		return o // both refuse the file
	case rec.Error != "":
		o.diffs = append(o.diffs, "python error only: "+rec.Error)
		return o
	case o.goErr != "":
		o.diffs = append(o.diffs, "go error only: "+o.goErr)
		o.ratio, o.textEq, o.exact = 0, false, false
		return o
	}
	if src != nil {
		compareSource(&o, rec, src, path)
		return o
	}
	var want any
	_ = json.Unmarshal(rec.Result, &want)
	if g := jsonish(got); !reflect.DeepEqual(g, want) {
		o.diffs = append(o.diffs, fmt.Sprintf("result: go %s, python %s", short(g), short(want)))
		if rec.Reader == "html" {
			wt, gt := pick(want, 1), pick(g, 1)
			o.exact = wt == gt
			o.textEq = normWS(wt) == normWS(gt)
			o.ratio = Ratio(pyFields(gt), pyFields(wt))
			if pick(want, 0) == pick(g, 0) {
				o.diffs = o.diffs[:0]
				if !o.exact {
					o.diffs = append(o.diffs, "text differs")
				}
			}
		} else {
			o.ratio, o.textEq, o.exact = 0, false, false
		}
	}
	return o
}

func pick(v any, i int) string {
	if a, ok := v.([]any); ok && len(a) > i {
		if s, ok := a[i].(string); ok {
			return s
		}
	}
	return ""
}

func short(v any) string {
	b, _ := json.Marshal(v)
	s := string(b)
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

func compareSource(o *outcome, rec record, got *Source, path string) {
	var want pySource
	if err := json.Unmarshal(rec.Result, &want); err != nil {
		o.diffs = append(o.diffs, "bad python result: "+err.Error())
		return
	}
	field := func(name, g, w string) {
		if g != w {
			o.diffs = append(o.diffs, fmt.Sprintf("%s: go %q, python %q", name, g, w))
		}
	}
	field("title", got.Title, deref(want.Title))
	field("kind", got.Kind, want.Kind)
	field("author", got.Author, deref(want.Author))
	field("published", got.Published, deref(want.Published))
	field("url", got.URL, deref(want.URL))
	if want.Path != nil && filepath.IsAbs(*want.Path) {
		field("path", got.Path, *want.Path)
	} else if want.Path != nil {
		field("path", got.Path, path)
	}
	if len(got.Pages) != len(want.Pages) {
		o.diffs = append(o.diffs, fmt.Sprintf("pages: go %d, python %d", len(got.Pages), len(want.Pages)))
	}
	for i := 0; i < len(got.Pages) && i < len(want.Pages); i++ {
		if got.Pages[i].Label != want.Pages[i].Label {
			o.diffs = append(o.diffs, fmt.Sprintf("page %d label: go %q, python %q", i+1, got.Pages[i].Label, want.Pages[i].Label))
			break
		}
	}
	gm, wm := jsonish(got.Meta), jsonish(want.Meta)
	if gm == nil {
		gm = map[string]any{}
	}
	if wm == nil {
		wm = map[string]any{}
	}
	if !reflect.DeepEqual(gm, wm) {
		o.diffs = append(o.diffs, "meta: "+metaDiff(gm, wm))
	}
	gt, wt := got.Text(), ""
	wp := make([]string, len(want.Pages))
	for i, p := range want.Pages {
		wp[i] = p.Text
	}
	wt = strings.Join(wp, "\n\n")
	o.exact = gt == wt
	for i := 0; o.exact && i < len(got.Pages) && i < len(want.Pages); i++ {
		o.exact = got.Pages[i].Text == want.Pages[i].Text
	}
	if !o.exact {
		o.textEq = normWS(gt) == normWS(wt)
		if !o.textEq {
			o.ratio = Ratio(pyFields(gt), pyFields(wt))
		}
	}
}

func metaDiff(g, w any) string {
	gm, ok1 := g.(map[string]any)
	wm, ok2 := w.(map[string]any)
	if !ok1 || !ok2 {
		return fmt.Sprintf("go %s, python %s", short(g), short(w))
	}
	keys := map[string]bool{}
	for k := range gm {
		keys[k] = true
	}
	for k := range wm {
		keys[k] = true
	}
	var ks []string
	for k := range keys {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	var parts []string
	for _, k := range ks {
		if !reflect.DeepEqual(gm[k], wm[k]) {
			parts = append(parts, fmt.Sprintf("%s go %s python %s", k, short(gm[k]), short(wm[k])))
		}
	}
	return strings.Join(parts, " || ")
}
