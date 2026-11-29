package sourcecheck

// Python and Go side by side on two throwaway databases with the same seed: library documents with stored text,
// and a local test server serving the saved fixture pages (no real fetching). Both run check_citations twice (the
// second run reuses captures and checks), and the results, printed summaries and rows are compared.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func fixtureServer(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	serve := func(path, file string, status int) {
		body := page(t, file)
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(status)
			w.Write([]byte(body))
		})
	}
	serve("/oviva", "article_with_sidebar.html", 200)
	serve("/gone", "soft_404.html", 404)
	serve("/soft", "soft_404.html", 200)
	serve("/exclusive", "paywall.html", 200)
	serve("/blocked", "bot_wall.html", 403)
	serve("/consent", "consent_wall.html", 200)
	serve("/clinics", "indian_units.html", 200)
	serve("/rewritten", "rewritten_headline.html", 200)
	serve("/health/oviva-secures-60m", "rewritten_headline.html", 200)
	serve("/{$}", "rewritten_headline.html", 200)
	mux.HandleFunc("/old-path", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/", http.StatusFound) })
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/health/oviva-secures-60m", http.StatusMovedPermanently)
	})
	mux.HandleFunc("/report.pdf", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		w.Write([]byte("%PDF-1.4"))
	})
	mux.HandleFunc("/busy", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

type parityCit struct {
	Ref   string `json:"ref"`
	URL   string `json:"url"`
	Claim string `json:"claim"`
	Title string `json:"title,omitempty"`
	Quote string `json:"quote,omitempty"`
}

const pyParity = `
import dixie.sourcecheck_host as sch
from dixie.sourcecheck import fetchers as _f
_orig = sch.DirectFetcher
sch.DirectFetcher = lambda **kw: _orig(guard=lambda u: (True, ""))
cits = json.loads(sys.stdin.read())
dsn = os.environ["DATABASE_URL"]
out = []
for i in range(2):
    res = asyncio.run(sch.check_citations(dsn, "parity", cits, document_ref="parity", triggered_by="test"))
    out.append({"result": res, "summary": json.dumps(sch.summarize(res), ensure_ascii=False, indent=1, default=str),
                "markdown": sch.render_markdown(res)})
print(json.dumps(out, default=str))
`

// norm drops what legitimately differs between two runs (ids, times, cost) from a result.
func normResult(v any) any {
	drop := setOf("run_id", "capture_id", "id", "captures_searched", "checked_at", "fetched_at", "cost_ms", "started_at",
		"finished_at", "budget_used", "extractor_version", "seconds")
	var walk func(any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			out := map[string]any{}
			for k, val := range x {
				if !drop[k] {
					out[k] = walk(val)
				}
			}
			if pages, ok := out["pages"].([]any); ok {
				sort.SliceStable(pages, func(i, j int) bool {
					return fmt.Sprint(pages[i].(map[string]any)["url"]) < fmt.Sprint(pages[j].(map[string]any)["url"])
				})
			}
			return out
		case []any:
			out := make([]any, len(x))
			for i, e := range x {
				out[i] = walk(e)
			}
			return out
		}
		return v
	}
	return walk(v)
}

func jsonOf(v any) any {
	var out any
	json.Unmarshal([]byte(PyJSON(v)), &out)
	return out
}

// diffJSON lists differing paths.
func diffJSON(path string, a, b any, out *[]string) {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			*out = append(*out, fmt.Sprintf("%s: %v vs %v", path, a, b))
			return
		}
		keys := map[string]bool{}
		for k := range x {
			keys[k] = true
		}
		for k := range y {
			keys[k] = true
		}
		var ks []string
		for k := range keys {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks {
			diffJSON(path+"."+k, x[k], y[k], out)
		}
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			*out = append(*out, fmt.Sprintf("%s: %s vs %s", path, short(a), short(b)))
			return
		}
		for i := range x {
			diffJSON(fmt.Sprintf("%s[%d]", path, i), x[i], y[i], out)
		}
	default:
		if fmt.Sprint(a) != fmt.Sprint(b) {
			*out = append(*out, fmt.Sprintf("%s: %s vs %s", path, short(a), short(b)))
		}
	}
}

func short(v any) string {
	b, _ := json.Marshal(v)
	s := string(b)
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

func parityCitations(base string) []parityCit {
	return []parityCit{
		{"P1", base + "/oviva?utm_source=x", "Oviva raised 60 million euros.", "Oviva raises funding for GLP-1 programme", "it had raised 60 million euros to extend its GLP-1 programme"},
		{"P2", base + "/oviva", "Oviva raised 90 million euros and treated 300,000 patients.", "Oviva raises funding for GLP-1 programme", ""},
		{"P3", base + "/oviva", "Oviva raised 60 million euros in a round led by Sofina and Blackstone.", "Health Wire", ""},
		{"P4", base + "/oviva", "The programme has a 95 percent success rate.", "", "95 percent success rate"},
		{"P5", base + "/oviva", "NSF renewed CIQC with about $30 million.", "", "(UC Berkeley) | _Renewed (~$30M)_"},
		{"P6", base + "/gone", "Anything at all about the page.", "", ""},
		{"P7", base + "/soft", "Anything at all about the page.", "", ""},
		{"P8", base + "/exclusive", "The ledger reported record profits this quarter.", "", ""},
		{"P9", base + "/blocked", "The story says something important.", "", ""},
		{"P10", base + "/consent", "The story says something important.", "", ""},
		{"P11", base + "/clinics", "The state allotted 900,000 rupees for clinics serving 120,000 residents.", "", ""},
		{"P12", base + "/clinics", "Rs 9 lakh was allotted for rural clinics.", "", "allotted Rs 9 lakh for ten rural clinics"},
		{"P13", base + "/rewritten", "Oviva raised 60 million euros in March 2026.", "Oviva raises funding for GLP-1 programme", ""},
		{"P14", base + "/old-path", "Oviva raised 60 million euros.", "", ""},
		{"P15", base + "/moved", "Oviva raised 60 million euros.", "", ""},
		{"P16", base + "/report.pdf", "The report says something.", "", ""},
		{"P17", base + "/busy", "The page says something else entirely.", "", ""},
		{"P18", "https://www.google.com/url?q=" + base + "/health/oviva-secures-60m&sa=D", "Oviva raised 60 million euros to expand its programme.", "", ""},
	}
}

const parityStored = "Oviva raises funding for GLP-1 programme\n\n" + markdownPage + "\n" + ciqcRow + "\n"

func TestCheckCitationsParity(t *testing.T) {
	srv := fixtureServer(t)
	base := srv.URL
	cits := parityCitations(base)
	in, _ := json.Marshal(cits)
	seedDB := func(pool *pgxpool.Pool) {
		mustExec(t, pool, "INSERT INTO documents (id, title, source, url, published) VALUES (1, 'Oviva raises funding for GLP-1 programme', 'web', $1, '2026-03-12')", base+"/oviva")
		mustExec(t, pool, "INSERT INTO doc_pages (document_id, idx, label, text) VALUES (1, 0, '1', $1)", parityStored)
		mustExec(t, pool, "INSERT INTO documents (id, title, source, url, published) VALUES (2, 'Oviva secures €60m as investors back digital obesity care', $1, NULL, '2026-03-12 09:00:00')", base+"/rewritten")
		mustExec(t, pool, "INSERT INTO documents (id, title, source, url) VALUES (3, 'Clinics', 'web', $1)", "http://"+strings.TrimPrefix(base, "http://")+"/clinics/")
	}
	pyDSN, pyPool := newPool(t, true)
	_, goPool := newPool(t, true)
	seedDB(pyPool)
	seedDB(goPool)
	var pyOut []map[string]any
	if err := json.Unmarshal([]byte(runPy(t, pyDSN, pyParity, in)), &pyOut); err != nil {
		t.Fatal(err)
	}
	host := NewDixieHost(goPool, "parity")
	host.Guard = func(ctx context.Context, u string) (bool, string) { return true, "" }
	var goIn []CitationIn
	for _, c := range cits {
		goIn = append(goIn, CitationIn{Ref: c.Ref, URL: c.URL, Claim: c.Claim, Title: c.Title, Quote: c.Quote})
	}
	for i := 0; i < 2; i++ {
		res, err := CheckCitations(bg, goPool, "parity", goIn, CheckOpts{DocumentRef: "parity", TriggeredBy: "test", Host: host})
		if err != nil {
			t.Fatal(err)
		}
		var diffs []string
		pyRes := normResult(pyOut[i]["result"])
		goRes := normResult(jsonOf(res))
		diffJSON(fmt.Sprintf("run%d", i+1), pyRes, goRes, &diffs)
		tolerated := 0
		for _, d := range diffs {
			if textDiff.MatchString(d) {
				tolerated++
				continue
			}
			t.Error(d)
		}
		t.Logf("run %d: %d differences in extracted text fields (trafilatura)", i+1, tolerated)
		var pySum, goSum any
		json.Unmarshal([]byte(pyOut[i]["summary"].(string)), &pySum)
		json.Unmarshal([]byte(PyJSON(Summarize(res))), &goSum)
		diffs = nil
		diffJSON(fmt.Sprintf("summary%d", i+1), normResult(pySum), normResult(goSum), &diffs)
		for _, d := range diffs {
			t.Error(d)
		}
		pm := strings.Split(pyOut[i]["markdown"].(string), "\n")
		gm := strings.Split(RenderMarkdown(res), "\n")
		for k := range pm {
			if strings.HasPrefix(pm[k], "Pages: ") && k < len(gm) { // pages in completion order: compare as sets
				a, b := strings.Split(pm[k], "; "), strings.Split(gm[k], "; ")
				a[0], b[0] = strings.TrimPrefix(a[0], "Pages: "), strings.TrimPrefix(b[0], "Pages: ")
				sort.Strings(a)
				sort.Strings(b)
				pm[k], gm[k] = strings.Join(a, "; "), strings.Join(b, "; ")
			}
			if k > 0 && k < len(gm) && pm[k] != gm[k] {
				t.Errorf("markdown line %d:\n py %q\n go %q", k, pm[k], gm[k])
			}
		}
	}
	compareRows(t, pyPool, goPool)
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(bg, sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// textRows reads rows as text columns.
func textRows(t *testing.T, pool *pgxpool.Pool, sql string) []map[string]string {
	t.Helper()
	rows, err := pool.Query(bg, sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	defer rows.Close()
	var out []map[string]string
	fields := rows.FieldDescriptions()
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for i, f := range fields {
			if vals[i] == nil {
				m[string(f.Name)] = "<nil>"
			} else {
				m[string(f.Name)] = fmt.Sprint(vals[i])
			}
		}
		out = append(out, m)
	}
	return out
}

var textDiff = regexp.MustCompile(`\.(attempts\[\d+\]|capture)\.(body_text|full_text|body_hash|chars|regions\.\w+): `)

var idsInJSON = regexp.MustCompile(`"(capture_id|captures_searched)": (\d+|\[[\d, ]*\]|null)`)

func compareRows(t *testing.T, pyPool, goPool *pgxpool.Pool) {
	t.Helper()
	capSQL := `SELECT url, canonical_url, final_url, host, method, status, page_title, body_hash, html_hash, chars, quality,
		extractor, error, retryable, regions::text AS regions, body_text, full_text,
		row_number() OVER (PARTITION BY canonical_url, method, run_id IS NULL ORDER BY id) AS n,
		dense_rank() OVER (ORDER BY run_id) AS run FROM page_captures ORDER BY canonical_url, method, id`
	key := func(r map[string]string) string {
		return r["run"] + "|" + r["canonical_url"] + "|" + r["method"] + "|" + r["n"]
	}
	index := func(rs []map[string]string) map[string]map[string]string {
		m := map[string]map[string]string{}
		for _, r := range rs {
			m[key(r)] = r
		}
		return m
	}
	py, gor := index(textRows(t, pyPool, capSQL)), index(textRows(t, goPool, capSQL))
	if len(py) != len(gor) {
		t.Errorf("page_captures: %d rows from Python, %d from Go", len(py), len(gor))
	}
	textDiffs := 0
	for k, a := range py {
		b, ok := gor[k]
		if !ok {
			t.Errorf("page_captures %s: missing in Go", k)
			continue
		}
		html := a["extractor"] == "trafilatura"
		for col, av := range a {
			bv := b[col]
			if av == bv {
				continue
			}
			if html && (col == "body_text" || col == "full_text" || col == "body_hash" || col == "chars" || col == "regions") {
				textDiffs++ // go-trafilatura's text is close to, not the same as, Python trafilatura's
				continue
			}
			t.Errorf("page_captures %s.%s:\n py %s\n go %s", k, col, short(av), short(bv))
		}
	}
	t.Logf("page_captures: %d rows; %d extracted-text columns differ (trafilatura)", len(py), textDiffs)
	chkSQL := `SELECT ref, url, canonical_url, article_id, claim_hash, claim_text, printed_title, quote, verdict, findings::text AS findings,
		versions_hash, dense_rank() OVER (ORDER BY run_id) AS run FROM source_checks ORDER BY run_id, id`
	pc, gc := textRows(t, pyPool, chkSQL), textRows(t, goPool, chkSQL)
	if len(pc) != len(gc) {
		t.Fatalf("source_checks: %d vs %d rows", len(pc), len(gc))
	}
	for i := range pc {
		for col, av := range pc[i] {
			bv := gc[i][col]
			if col == "findings" {
				av, bv = idsInJSON.ReplaceAllString(av, `"$1": X`), idsInJSON.ReplaceAllString(bv, `"$1": X`)
			}
			if av != bv {
				t.Errorf("source_checks %s.%s:\n py %s\n go %s", pc[i]["ref"], col, short(av), short(bv))
			}
		}
	}
	runSQL := `SELECT site, caller, document_ref, document_hash, triggered_by, trigger_kind, policy::text AS policy,
		budget::text AS budget, counts::text AS counts, verdict, versions::text AS versions, skipped::text AS skipped,
		config_hash, schema_version FROM source_check_runs ORDER BY id`
	pr, gr := textRows(t, pyPool, runSQL), textRows(t, goPool, runSQL)
	if len(pr) != len(gr) {
		t.Fatalf("source_check_runs: %d vs %d rows", len(pr), len(gr))
	}
	for i := range pr {
		for col, av := range pr[i] {
			if av != gr[i][col] {
				t.Errorf("source_check_runs[%d].%s:\n py %s\n go %s", i, col, av, gr[i][col])
			}
		}
	}
	polSQL := `SELECT name, definition::text AS d, created_by FROM source_check_policies ORDER BY id`
	pp, gp := textRows(t, pyPool, polSQL), textRows(t, goPool, polSQL)
	if fmt.Sprint(pp) != fmt.Sprint(gp) {
		t.Errorf("policies:\n py %v\n go %v", pp, gp)
	}
}
