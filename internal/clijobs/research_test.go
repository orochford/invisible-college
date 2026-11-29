package clijobs

// `research` in Go against Python on throwaway databases: canned model replies, canned web search results
// pointing at an httptest site (the pages are imported by both), a fake worker for embeddings. Compared: the
// printed lines, the report file, the library (documents, pages, chunks), the highlights, the board task,
// llm_usage, the graph built from the highlights, and the job's error when nothing is quotable.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	rsQ1 = "Who reported the lights over Lubbock and when?"
	rsQ2 = "What did the pilots see over the lake?"
)

func rsSite(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// the pages are imported three at a time: these delays make them finish (and get their ids) in order
		switch r.URL.Path {
		case "/pilots":
			time.Sleep(400 * time.Millisecond)
		case "/third":
			time.Sleep(800 * time.Millisecond)
		}
		switch r.URL.Path {
		case "/lights":
			fmt.Fprint(w, nsArticle("Lights over Lubbock", "ALPHA: On a June evening in 2025 several residents of Lubbock, Texas saw three "+
				"bright lights hovering in a line over the city for about ten minutes before they faded one by one."))
		case "/pilots":
			fmt.Fprint(w, nsArticle("Pilots report glowing object over the lake", "BRAVO: Two airline pilots reported a glowing "+
				"object pacing their aircraft over the lake near Lubbock, Texas in June 2025, the airline confirmed."))
		case "/third":
			fmt.Fprint(w, nsArticle("A third report", "CHARLIE: A third witness saw nothing of note."))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// rsSearch is the canned web_search text per query (DuckDuckGo's numbered blocks).
func rsSearch(site string) map[string]string {
	block := func(n int, title, u, snippet string) string {
		return fmt.Sprintf("%d. %s\n   %s\n   %s", n, title, u, snippet)
	}
	return map[string]string{
		"lubbock lights 2025": strings.Join([]string{block(1, "Lights over Lubbock", site+"/lights#top", "Residents saw lights."),
			block(2, "Video", "https://www.youtube.com/watch?v=x", "a video"), block(3, "Clip", site+"/clip.mp4", ""),
			block(4, "Pilots", site+"/pilots", "Pilots saw a glow.")}, "\n"),
		"pilots lake glowing object": block(1, "Pilots again", site+"/pilots", "same page") + "\n" + block(2, "Third", site+"/third", "x"),
		"gap query one":              block(1, "Third", site+"/third", "the third page"),
	}
}

func rsReplies() []canned {
	plan := map[string]any{"title": "Lights over Lubbock, 2025", "questions": []string{rsQ1, rsQ2},
		"queries": []string{"lubbock lights 2025", "pilots lake glowing object", "FAIL this query"}}
	pj, _ := json.Marshal(plan)
	return []canned{
		{Needle: "You are planning a research report.", Reply: "<think>plan</think>```json\n" + string(pj) + "\n```"},
		{Needle: "Write a research report in Markdown", Reply: rsReportReply},
		{Needle: "List what is missing", Reply: `{"queries": ["gap query one"]}`},
		{Needle: "Extract a knowledge graph", Reply: `{"entities": [{"name": "Lubbock", "type": "place"}], "relations": []}`},
		{Needle: "ALPHA:", Reply: `{"notes": [{"q": 1, "claim": "Residents saw three lights in June 2025.", "quote": "several residents of Lubbock, Texas saw three  bright lights hovering in a line", "page": "1"},
			{"q": "2", "claim": "dup", "quote": "several residents of Lubbock, Texas saw three bright lights hovering in a line"},
			{"q": "x", "claim": "They faded one by one.", "quote": "before they faded one by one"},
			{"claim": "too short", "quote": "lights"}, {"claim": "not there", "quote": "this sentence is not in the article at all"}]}`},
		{Needle: "BRAVO:", Reply: `{"notes": [{"q": 2, "claim": "Two pilots saw a glowing object.", "quote": "Two airline pilots reported a glowing object pacing their aircraft"}]}`},
		{Needle: "CHARLIE:", Reply: `not json at all`},
		{Needle: "LIBRARYPAGE", Reply: `{"notes": [{"q": 1, "claim": "The library holds a memo.", "quote": "The memo of LIBRARYPAGE records the lights over the city."}]}`},
	}
}

const rsReportReply = "<think>w</think>\n# Lights over Lubbock, 2025\n\n## Summary\n" +
	"- Residents of Lubbock saw three bright lights hovering over the city in June 2025 [2]. [FACT]\n" +
	"- Two airline pilots reported a glowing object pacing their aircraft near Lubbock [3, 1]. [FACT]\n" +
	"- A memo in the library records the lights [4](already linked) and [9]. [FACT]\n"

const rsPyPatch = `
from trafilatura.settings import DEFAULT_CONFIG as _TC
_TC["DEFAULT"]["SSRF_PROTECTION"] = "false"   # the pages are on an httptest server
import json as _rj
from dixie import tools as _tools
_RS = _rj.loads(%q)
async def _web_search(ctx, query, max_results=8):
    if "FAIL" in query:
        raise RuntimeError("search is down")
    return _RS.get(query, "No results.")
_tools.web_search = _web_search
`

func rsSeed(t *testing.T, d *tdb) {
	d.exec(t, `INSERT INTO collections(id, name, slug, kind) VALUES (1, 'Lib', 'lib', 'records')`)
	d.exec(t, `INSERT INTO documents(id, title, source, tags, kind, url, collection_id) VALUES (1, 'Library memo', 'memo', '{memo}', 'text', NULL, 1)`)
	// page i is the first question word for word, so the library search finds it (cosine 1 with the fake vectors)
	memo := "The memo of LIBRARYPAGE records the lights over the city. It was filed in June."
	d.exec(t, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES (1, 0, 'i', $1), (1, 1, '2', $2)`, rsQ1, memo)
	d.exec(t, `INSERT INTO chunks(document_id, idx, content, embedding, page_idx) VALUES (1, 0, $1, $2::vector, 0),
		(1, 1, $3, $4::vector, 1)`, rsQ1, vecLiteral(fakeVector(rsQ1)), memo, vecLiteral(fakeVector(memo)))
	fixSequences(t, d, "documents", "collections")
}

func vecLiteral(v []float32) string {
	parts := make([]string, len(v))
	for i, x := range v {
		parts[i] = fmt.Sprint(x)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

var rsStamp = regexp.MustCompile(`-\d{8}-\d{4}\.md`)

func rsNorm(s string, d *tdb) string {
	return rsStamp.ReplaceAllString(strings.ReplaceAll(s, d.WS, "<ws>"), "-STAMP.md")
}

func rsReport(t *testing.T, d *tdb) string {
	fs, _ := filepath.Glob(filepath.Join(d.WS, "reports", "*.md"))
	if len(fs) != 1 {
		t.Fatalf("reports: %v", fs)
	}
	b, _ := os.ReadFile(fs[0])
	return rsNorm(string(b), d)
}

func TestResearchParity(t *testing.T) {
	venvPython(t)
	py, gd := newDB(t), newDB(t)
	site := rsSite(t)
	webFetchPublicOnly = false
	t.Cleanup(func() { webFetchPublicOnly = true })
	oldDelay := researchSearchDelay
	researchSearchDelay = 0
	t.Cleanup(func() { researchSearchDelay = oldDelay })
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	t.Setenv("DIXIE_CHUNK_SIZE", "1200")
	t.Setenv("DIXIE_CHUNK_OVERLAP", "150")
	for _, d := range []*tdb{py, gd} {
		rsSeed(t, d)
	}
	replies := rsReplies()
	newFakeModel(t, py, replies, "small", "big")
	fm := newFakeModel(t, gd, replies, "small", "big")
	fw := newFakeWorker(t)
	results := rsSearch(site.URL)
	rj, _ := json.Marshal(results)
	oldWS := WebSearch
	WebSearch = func(ctx context.Context, q string, n int) (string, error) {
		if strings.Contains(q, "FAIL") {
			return "", &PyError{"RuntimeError", "search is down"}
		}
		if r, ok := results[q]; ok {
			return r, nil
		}
		return "No results.", nil
	}
	t.Cleanup(func() { WebSearch = oldWS })
	pyEnv := []string{"DIXIE_WORKER_URL=" + fw.srv.URL, "DIXIE_EMBEDDING_MODEL=fastembed/BAAI/bge-m3",
		"DIXIE_CHUNK_SIZE=1200", "DIXIE_CHUNK_OVERLAP=150"}
	argv := []string{"research", "Lights", "over", "Lubbock", "--depth", "deep", "-c", "Lib"}
	pyOut := runPyCapped(t, py, pyFakeModel(replies)+fmt.Sprintf(rsPyPatch, string(rj))+pyCLI(argv...), pyEnv...)
	var lines []string
	env := fm.env(gd, &lines)
	env.WorkerURL = fw.srv.URL
	res, err := Run(context.Background(), env, argv)
	if err != nil {
		t.Fatal(err)
	}
	// Python's shell prints the report's path after the lines
	pl := strings.Split(strings.TrimRight(pyOut, "\n"), "\n")
	if len(pl) < 2 || pl[len(pl)-2] != "" {
		t.Fatalf("python output: %q", pyOut)
	}
	pyLines := strings.Join(pl[:len(pl)-2], "\n") + "\n"
	sameLines(t, "research", rsNorm(pyLines, py), rsNorm(strings.Join(lines, "\n")+"\n", gd))
	t.Logf("go research:\n%s", strings.Join(lines, "\n"))
	if res["result"] != nil || !strings.HasPrefix(res["summary"].(string), "report saved: ") {
		t.Errorf("result %v", res)
	}
	pr, gr := rsReport(t, py), rsReport(t, gd)
	if pr != gr {
		t.Errorf("report:\n py: %s\n go: %s", pr, gr)
	}
	for _, want := range []string{"[[2]](" + site.URL + "/lights)", "[4](already linked)", "## Sources\n", "## Verification\n",
		"tag #research-lights-over-lubbock)", "[[3]](" + site.URL + "/pilots) [1]"} {
		if !strings.Contains(gr, want) {
			t.Errorf("report lacks %q:\n%s", want, gr)
		}
	}
	for _, d := range []*tdb{py, gd} { // the report's file name has the minute it was written
		d.exec(t, `UPDATE documents SET source = regexp_replace(source, '-\d{8}-\d{4}\.md', '-STAMP.md'),
			meta = regexp_replace(meta::text, '-\d{8}-\d{4}\.md', '-STAMP.md')::jsonb WHERE kind = 'report'`)
	}
	compareLibrary(t, py, gd)
	q := `SELECT d.source, a.page_idx, a.start_offset, a.end_offset, a.quote, a.note, a.kind, a.tags, a.created_by
		FROM annotations a JOIN documents d ON d.id = a.document_id`
	key := func(r map[string]any) string { return fmt.Sprint(r["source"], r["quote"]) }
	pa, ga := rows(t, py, q), rows(t, gd, q)
	sameRows(t, "annotations", pa, ga, key)
	if len(ga) < 4 {
		t.Errorf("only %d highlights: %v", len(ga), ga)
	}
	norm := func(d *tdb, rs []map[string]any) []map[string]any {
		for _, r := range rs {
			if s, ok := r["result"].(string); ok {
				r["result"] = rsNorm(s, d)
			}
		}
		return rs
	}
	q = "SELECT title, description, agent_id, status, result, position FROM tasks"
	sameRows(t, "tasks", norm(py, rows(t, py, q)), norm(gd, rows(t, gd, q)), func(r map[string]any) string { return fmt.Sprint(r["title"]) })
	q = "SELECT name, type, created_by FROM entities"
	sameRows(t, "entities", rows(t, py, q), rows(t, gd, q), func(r map[string]any) string { return fmt.Sprint(r["name"]) })
	sameRows(t, "llm_usage", usageRows(t, py), usageRows(t, gd), usageKey)
	q = "SELECT name, slug, kind, description FROM collections"
	sameRows(t, "collections", rows(t, py, q), rows(t, gd, q), func(r map[string]any) string { return fmt.Sprint(r["name"]) })
	q = "SELECT kind, agent, task_id IS NOT NULL AS task FROM llm_usage GROUP BY 1, 2, 3"
	sameRows(t, "usage meta", rows(t, py, q), rows(t, gd, q), func(r map[string]any) string { return fmt.Sprint(r) })

	// nothing quotable: the job fails, the task says so
	argv = []string{"research", "Nothing", "--library-only", "-t", "no-such-tag", "--no-graph"}
	cmd := pyCmd(context.Background(), t, py, pyFakeModel(replies)+fmt.Sprintf(rsPyPatch, string(rj))+pyCLI(argv...))
	cmd.Env = append(cmd.Env, pyEnv...)
	capPython(cmd)
	out, perr := cmd.CombinedOutput()
	_, gerr := Run(context.Background(), env, argv)
	if perr == nil || gerr == nil || !strings.Contains(string(out), "failed: "+gerr.Error()) {
		t.Errorf("failure: python %v %s; go %v", perr, out, gerr)
	}
	q = "SELECT title, status, result FROM tasks WHERE title = 'Research: Nothing'"
	sameRows(t, "failed task", rows(t, py, q), rows(t, gd, q), func(r map[string]any) string { return fmt.Sprint(r["title"]) })
	_ = time.Second
}

func TestResearchHelpers(t *testing.T) {
	got := researchRankURLs([][3]string{{"a", "https://www.example.com/1#x", ""}, {"b", "https://example.com/2", ""},
		{"c", "https://example.com/3", ""}, {"d", "https://www.nasa.gov/x", ""}, {"e", "https://m.youtube.com/v", ""},
		{"f", "https://example.org/a.ZIP", ""}, {"g", "https://www.example.com/1", ""}}, 10, 2)
	var urls []string
	for _, g := range got {
		urls = append(urls, g[1])
	}
	if strings.Join(urls, " ") != "https://www.nasa.gov/x https://www.example.com/1 https://example.com/2" {
		t.Errorf("rank: %v", urls)
	}
	ps := researchParseSearch("1. One\n   https://a.example/x\n   snip one\n2. Two 3. x\n   not a url\n10. Ten\n   http://b.example\n")
	if len(ps) != 2 || ps[0] != [3]string{"One", "https://a.example/x", "snip one"} || ps[1] != [3]string{"Ten", "http://b.example", ""} {
		t.Errorf("parse: %q", ps)
	}
	if s := researchLinkCitations("a [1] b [2, 3] c [1](x) d [[1]] e [٣]", map[int]string{1: "u1", 3: "u3"}); s !=
		"a [[1]](u1) b [2] [[3]](u3) c [1](x) d [[[1]](u1)] e [[3]](u3)" {
		t.Errorf("links: %s", s)
	}
}
