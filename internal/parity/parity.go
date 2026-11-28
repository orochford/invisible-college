// Package parity compares a page or endpoint served by the Python web UI with the same path served by Go, so a
// route moves to Go only when the two agree. HTML is compared after normalising away formatting (whitespace,
// JSON escaping styles, the token); JSON is compared as data (numbers with a small tolerance).
package parity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Result struct {
	Path     string
	OK       bool
	Kind     string // html | json | other
	PyStatus int
	GoStatus int
	Detail   string // first differences, human readable
}

var client = &http.Client{Timeout: 120 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}}

func fetch(ctx context.Context, base, path, token string) (int, string, []byte, error) {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+path+sep+"t="+token, nil)
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Content-Type"), b, err
}

// Compare fetches path from both servers and compares them.
func Compare(ctx context.Context, pyBase, goBase, path, token string) Result {
	r := Result{Path: path}
	ps, pct, pb, perr := fetch(ctx, pyBase, path, token)
	gs, _, gb, gerr := fetch(ctx, goBase, path, token)
	r.PyStatus, r.GoStatus = ps, gs
	if perr != nil || gerr != nil {
		r.Detail = fmt.Sprintf("fetch: python %v, go %v", perr, gerr)
		return r
	}
	if ps != gs {
		r.Detail = fmt.Sprintf("status python %d, go %d", ps, gs)
		return r
	}
	switch {
	case strings.Contains(pct, "json"):
		r.Kind = "json"
		r.OK, r.Detail = CompareJSON(pb, gb, token)
	case strings.Contains(pct, "html"):
		r.Kind = "html"
		r.OK, r.Detail = CompareHTML(string(pb), string(gb), token)
	default:
		r.Kind = "other"
		r.OK = bytes.Equal(pb, gb)
		if !r.OK {
			r.Detail = fmt.Sprintf("bytes differ (%d vs %d)", len(pb), len(gb))
		}
	}
	return r
}

var (
	uEsc  = regexp.MustCompile(`\\u([0-9a-fA-F]{4})`)
	space = regexp.MustCompile(`\s+`)
)

// NormalizeHTML removes formatting that doesn't change what a page shows or does.
func NormalizeHTML(s, token string) string {
	if token != "" {
		s = strings.ReplaceAll(s, token, "TOKEN")
	}
	s = uEsc.ReplaceAllStringFunc(s, func(m string) string {
		n, _ := strconv.ParseUint(m[2:], 16, 32)
		return string(rune(n))
	})
	s = strings.ReplaceAll(s, `\/`, "/")
	for _, e := range [][2]string{{"&#x27;", "'"}, {"&#39;", "'"}, {"&quot;", `"`}, {"&#34;", `"`}} {
		s = strings.ReplaceAll(s, e[0], e[1])
	}
	return space.ReplaceAllString(s, "")
}

func CompareHTML(py, gs, token string) (bool, string) {
	a, b := NormalizeHTML(py, token), NormalizeHTML(gs, token)
	if a == b {
		return true, ""
	}
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	ctx := func(s string) string {
		lo, hi := i-80, i+160
		if lo < 0 {
			lo = 0
		}
		if hi > len(s) {
			hi = len(s)
		}
		return s[lo:hi]
	}
	return false, fmt.Sprintf("first difference at %d of %d/%d (whitespace removed)\n  python: …%s…\n  go:     …%s…", i, len(a), len(b), ctx(a), ctx(b))
}

func CompareJSON(py, gs []byte, token string) (bool, string) {
	var a, b any
	if err := json.Unmarshal(py, &a); err != nil {
		return false, "python body isn't JSON: " + err.Error()
	}
	if err := json.Unmarshal(gs, &b); err != nil {
		return false, "go body isn't JSON: " + err.Error()
	}
	var diffs []string
	diff("$", a, b, token, &diffs)
	if len(diffs) == 0 {
		return true, ""
	}
	n := len(diffs)
	if n > 12 {
		diffs = append(diffs[:12], fmt.Sprintf("… %d more", n-12))
	}
	return false, strings.Join(diffs, "\n")
}

func diff(path string, a, b any, token string, out *[]string) {
	if len(*out) > 50 {
		return
	}
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			*out = append(*out, fmt.Sprintf("%s: object vs %T", path, b))
			return
		}
		keys := map[string]bool{}
		for k := range x {
			keys[k] = true
		}
		for k := range y {
			keys[k] = true
		}
		ks := make([]string, 0, len(keys))
		for k := range keys {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks {
			av, aok := x[k]
			bv, bok := y[k]
			switch {
			case !aok:
				*out = append(*out, fmt.Sprintf("%s.%s: only in go", path, k))
			case !bok:
				*out = append(*out, fmt.Sprintf("%s.%s: only in python", path, k))
			default:
				diff(path+"."+k, av, bv, token, out)
			}
		}
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			*out = append(*out, fmt.Sprintf("%s: list of %d vs %s", path, len(x), describeLen(b)))
			if !ok {
				return
			}
		}
		for i := 0; i < len(x) && i < len(y); i++ {
			diff(fmt.Sprintf("%s[%d]", path, i), x[i], y[i], token, out)
		}
	case float64:
		y, ok := b.(float64)
		if !ok || math.Abs(x-y) > 1e-9*math.Max(1, math.Abs(x)) {
			*out = append(*out, fmt.Sprintf("%s: %v vs %v", path, x, b))
		}
	case string:
		y, ok := b.(string)
		if !ok || strings.ReplaceAll(x, token, "TOKEN") != strings.ReplaceAll(y, token, "TOKEN") {
			*out = append(*out, fmt.Sprintf("%s: %q vs %v", path, clip(x), b))
		}
	default:
		if fmt.Sprint(a) != fmt.Sprint(b) {
			*out = append(*out, fmt.Sprintf("%s: %v vs %v", path, a, b))
		}
	}
}

func describeLen(b any) string {
	if y, ok := b.([]any); ok {
		return fmt.Sprintf("list of %d", len(y))
	}
	return fmt.Sprintf("%T", b)
}

func clip(s string) string {
	if len(s) > 120 {
		return s[:120] + "…"
	}
	return s
}
