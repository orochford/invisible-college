package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/analyses"
	"dixie/internal/profile"
)

func anFixture(t *testing.T, features ...string) (*Server, *pgxpool.Pool, *httptest.Server) {
	t.Helper()
	s, pool, ts := startFixture(t)
	f, err := profile.ParseFeatures(features)
	if err != nil {
		t.Fatal(err)
	}
	s.Profile.Features = f
	s.Profile.Workspace = t.TempDir()
	return s, pool, ts
}

// anPost posts a form as the browser does (Origin, the form's t); origin "" leaves Origin out. It returns the
// status and the redirect.
func anPost(t *testing.T, ts *httptest.Server, path string, form url.Values, origin bool) (int, string) {
	t.Helper()
	form.Set("t", "tok")
	req, _ := http.NewRequest("POST", ts.URL+path+"?t=tok", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin {
		req.Header.Set("Origin", ts.URL)
	}
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.QueryUnescape(resp.Header.Get("Location"))
	return resp.StatusCode, loc
}

type anJob struct {
	ID       int64
	Argv     []string
	Analysis string
	By       string
}

func anJobs(t *testing.T, pool *pgxpool.Pool) []anJob {
	t.Helper()
	rows, err := pool.Query(context.Background(), "SELECT id, args, coalesce(created_by,'') FROM jobs WHERE kind='cli' ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []anJob
	for rows.Next() {
		var j anJob
		var args []byte
		rows.Scan(&j.ID, &args, &j.By)
		var a struct {
			Argv     []string `json:"argv"`
			Analysis string   `json:"analysis"`
		}
		json.Unmarshal(args, &a)
		j.Argv, j.Analysis = a.Argv, a.Analysis
		out = append(out, j)
	}
	return out
}

// a model that can run: the "small" alias pointed at a server (assumed up, no key needed)
func anModel(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO model_aliases(alias, model, api_base) VALUES('small', 'openai/fake', 'http://127.0.0.1:9/v1')
		ON CONFLICT (alias) DO UPDATE SET model=EXCLUDED.model, api_base=EXCLUDED.api_base`); err != nil {
		t.Fatal(err)
	}
}

func anNoModel(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO model_aliases(alias, model, api_base) VALUES('small', 'anthropic/claude-test', NULL)
		ON CONFLICT (alias) DO UPDATE SET model=EXCLUDED.model, api_base=NULL`); err != nil {
		t.Fatal(err)
	}
}

func TestAnalysesPageModules(t *testing.T) {
	_, _, ts := anFixture(t, "sightings", "uap-stats", "sky")
	page := startGet(t, ts, "/system/analyses?t=tok")
	for _, id := range []string{"events", "geocode", "skycheck", "families", "resemblance", "flaps", "graph-communities", "retellings",
		"claims", "disputes", "graph-clean", "graph-audit", "refcounts", "sightings-export", "export", "graph-pending"} {
		if !strings.Contains(page, `<tr data-analysis="`+id+`"`) {
			t.Errorf("UAP: no row %s", id)
		}
	}
	for _, id := range []string{"knownanimals", "habitat", "creature-graph"} {
		if strings.Contains(page, `<tr data-analysis="`+id+`"`) {
			t.Errorf("UAP: row %s of the creatures module", id)
		}
	}
	_, _, ts2 := anFixture(t, "sightings", "creatures")
	page = startGet(t, ts2, "/system/analyses?t=tok")
	for id, want := range map[string]bool{"knownanimals": true, "habitat": true, "creature-graph": true, "families": false,
		"skycheck": false, "flaps": false, "events": true} {
		if strings.Contains(page, `<tr data-analysis="`+id+`"`) != want {
			t.Errorf("Bestiary: row %s shown %v", id, !want)
		}
	}
	// a module that is off: refused
	if code, loc := anPost(t, ts2, "/system/analyses", url.Values{"do": {"run"}, "id": {"families"}}, true); code != 303 ||
		!strings.Contains(loc, "no such analysis") {
		t.Errorf("families in the Bestiary: %d %s", code, loc)
	}
}

func TestAnalysesRun(t *testing.T) {
	_, pool, ts := anFixture(t, "sightings", "uap-stats", "sky")
	anNoModel(t, pool)
	// the guard: no Origin, no run
	if code, _ := anPost(t, ts, "/system/analyses", url.Values{"do": {"run"}, "id": {"events"}}, false); code != 403 {
		t.Errorf("without Origin: %d", code)
	}
	if len(anJobs(t, pool)) != 0 {
		t.Fatal("a job without the guard")
	}
	for id, want := range map[string]string{"events": "events", "families": "families --rebuild", "geocode": "geocode --recheck",
		"graph-communities": "graph-communities --rebuild --no-names", "disputes": "disputes --rebuild --no-summaries",
		"flaps": "flaps --rebuild --no-names", "resemblance": "resemblance --train", "skycheck": "skycheck", "export": "export"} {
		code, loc := anPost(t, ts, "/system/analyses", url.Values{"do": {"run"}, "id": {id}, "back": {"/families"}}, true)
		if code != 303 || !strings.Contains(loc, "queued (job ") {
			t.Errorf("%s: %d %s", id, code, loc)
		}
		js := anJobs(t, pool)
		j := js[len(js)-1]
		if strings.Join(j.Argv, " ") != want || j.Analysis != id || j.By != "web" {
			t.Errorf("%s: queued %+v, want %q", id, j, want)
		}
		if id == "families" && !strings.HasPrefix(loc, "/families?") {
			t.Errorf("back: %s", loc)
		}
	}
	// the CSV export gets a file in the workspace's exports folder
	anPost(t, ts, "/system/analyses", url.Values{"do": {"run"}, "id": {"sightings-export"}}, true)
	js := anJobs(t, pool)
	if j := js[len(js)-1]; len(j.Argv) != 3 || j.Argv[1] != "--export" || !strings.Contains(j.Argv[2], "exports") || !strings.HasSuffix(j.Argv[2], ".csv") {
		t.Errorf("sightings export: %v", j.Argv)
	}
	n := len(anJobs(t, pool))
	// one at a time: a second click while queued queues nothing
	if _, loc := anPost(t, ts, "/system/analyses", url.Values{"do": {"run"}, "id": {"events"}}, true); !strings.Contains(loc, "already queued or running") {
		t.Errorf("second click: %s", loc)
	}
	// a run that needs the model and has no way without: refused, pointing at the models
	if _, loc := anPost(t, ts, "/system/analyses", url.Values{"do": {"run"}, "id": {"claims"}}, true); !strings.Contains(loc, "needs a chat model") {
		t.Errorf("claims without a model: %s", loc)
	}
	if len(anJobs(t, pool)) != n {
		t.Error("queued a job it should not have")
	}
	page := startGet(t, ts, "/system/analyses?t=tok")
	if !strings.Contains(page, "No chat model is ready (System → Models). Without a model, the job names each family from its most common terms.") ||
		!strings.Contains(page, `<span class="pill dot muted">queued</span>`) {
		t.Errorf("page lacks the model note or the queued run")
	}
	// with a model: the names are asked for
	anModel(t, pool)
	anPost(t, ts, "/system/analyses", url.Values{"do": {"run"}, "id": {"claims"}}, true)
	js = anJobs(t, pool)
	if j := js[len(js)-1]; strings.Join(j.Argv, " ") != "claims --threads" {
		t.Errorf("claims with a model: %v", j.Argv)
	}
}

func TestAnalysesStaleAndNightly(t *testing.T) {
	_, pool, ts := anFixture(t, "sightings", "uap-stats", "sky")
	ctx := context.Background()
	ev := analyses.Get("events")
	if st, _ := ev.Stale(ctx, pool); st != "never run" {
		t.Errorf("before any run: %q", st)
	}
	pool.Exec(ctx, `INSERT INTO jobs(kind, args, status, created_by, finished_at) VALUES('cli', '{"argv": ["events"]}', 'done', 'cli', now() - interval '1 hour')`)
	if st, _ := ev.Stale(ctx, pool); st != "" {
		t.Errorf("nothing new: %q", st)
	}
	pool.Exec(ctx, "INSERT INTO documents(title, source, kind) VALUES('D', 'd', 'text')")
	pool.Exec(ctx, "INSERT INTO sightings(document_id, summary) SELECT id, 'a light' FROM documents")
	pool.Exec(ctx, "INSERT INTO sightings(document_id, summary) SELECT id, 'a disc' FROM documents")
	if st, n := ev.Stale(ctx, pool); st != "2 new reports since the last run" || n != 2 {
		t.Errorf("stale %q %d", st, n)
	}
	if page := startGet(t, ts, "/system/analyses?t=tok"); !strings.Contains(page, "2 new reports since the last run") {
		t.Error("the page does not say what is new")
	}
	// `events --review` is another analysis: its run does not count as events'
	pool.Exec(ctx, `INSERT INTO jobs(kind, args, status, created_by, finished_at) VALUES('cli', '{"argv": ["events", "--review"]}', 'done', 'cli', now())`)
	if st, _ := ev.Stale(ctx, pool); st != "2 new reports since the last run" {
		t.Errorf("after a review run: %q", st)
	}
	// the nightly switch (off by default); only nightly-capable analyses
	if code, loc := anPost(t, ts, "/system/analyses", url.Values{"do": {"nightly"}, "id": {"events"}, "on": {"1"}}, true); code != 303 ||
		!strings.Contains(loc, "runs nightly") {
		t.Fatalf("nightly on: %d %s", code, loc)
	}
	if _, loc := anPost(t, ts, "/system/analyses", url.Values{"do": {"nightly"}, "id": {"families"}, "on": {"1"}}, true); !strings.Contains(loc, "does not run nightly") {
		t.Errorf("families nightly: %s", loc)
	}
	if on := analyses.NightlyOn(ctx, pool); !on["events"] || len(on) != 1 {
		t.Fatalf("nightly %v", on)
	}
	f, _ := profile.ParseFeatures([]string{"sightings", "uap-stats", "sky"})
	day := time.Date(2026, 11, 30, 1, 0, 0, 0, time.Local)
	if r, _ := analyses.Nightly(ctx, pool, f, t.TempDir(), day); r["summary"] != "not due" {
		t.Errorf("at 1:00: %v", r)
	}
	// an import still running: wait
	pool.Exec(ctx, `INSERT INTO jobs(kind, args, status) VALUES('cli', '{"argv": ["import", "/x"]}', 'running')`)
	if r, _ := analyses.Nightly(ctx, pool, f, t.TempDir(), day.Add(3*time.Hour)); !strings.Contains(r["summary"].(string), "imports still running") {
		t.Errorf("with an import running: %v", r)
	}
	pool.Exec(ctx, `UPDATE jobs SET status='done' WHERE args->'argv'->>0='import'`)
	r, _ := analyses.Nightly(ctx, pool, f, t.TempDir(), day.Add(3*time.Hour))
	if q, _ := r["queued"].([]string); len(q) != 1 || !strings.HasPrefix(q[0], "events (job ") {
		t.Errorf("nightly: %v", r)
	}
	js := anJobs(t, pool)
	if j := js[len(js)-1]; j.By != "nightly" || strings.Join(j.Argv, " ") != "events" {
		t.Errorf("nightly job %+v", j)
	}
	if r, _ := analyses.Nightly(ctx, pool, f, t.TempDir(), day.Add(4*time.Hour)); r["summary"] != "not due" {
		t.Errorf("twice a night: %v", r)
	}
	anPost(t, ts, "/system/analyses", url.Values{"do": {"nightly"}, "id": {"events"}, "on": {"0"}}, true)
	if len(analyses.NightlyOn(ctx, pool)) != 0 {
		t.Error("nightly not switched off")
	}
}

// The analysis pages: an empty page explains itself and offers the run; a built one offers Rebuild (with a
// confirm); an area without the module shows neither.
func TestAnalysisPagesEmptyStates(t *testing.T) {
	_, pool, ts := anFixture(t, "sightings", "uap-stats", "sky")
	ctx := context.Background()
	anModel(t, pool)
	for path, id := range map[string]string{"/families": "families", "/flaps": "flaps", "/resemblance": "resemblance",
		"/retellings": "retellings", "/claims": "claims", "/disputes": "disputes", "/graph/communities": "graph-communities",
		"/trends": "events"} {
		page := startGet(t, ts, path+"?t=tok")
		if !strings.Contains(page, `class="card anpanel" data-analysis="`+id+`"`) || !strings.Contains(page, `name="id" value="`+id+`"`) ||
			!strings.Contains(page, "Build now") || !strings.Contains(page, "Takes ") {
			t.Errorf("%s: no empty-state panel for %s", path, id)
		}
		if strings.Contains(page, "<!--an-") {
			t.Errorf("%s: a marker left in the page", path)
		}
	}
	page := startGet(t, ts, "/families?t=tok")
	if !strings.Contains(page, "Building it now would cover 0 reports") || !strings.Contains(page, "several minutes on 100,000 reports") ||
		!strings.Contains(page, "Uses the configured model") {
		t.Errorf("families' empty state lacks coverage, time or model")
	}
	// built: the Rebuild bar with its confirm
	pool.Exec(ctx, "INSERT INTO claim_threads(title) VALUES('swamp gas')")
	page = startGet(t, ts, "/claims?t=tok")
	if strings.Contains(page, `class="card anpanel"`) || !strings.Contains(page, `class="anbar k" data-analysis="claims"`) ||
		!strings.Contains(page, "This replaces the current threads.") || !strings.Contains(page, ">Rebuild</button>") {
		t.Errorf("claims when built: no Rebuild bar")
	}
	// a Bestiary has no families page panel (the module is off)
	_, _, ts2 := anFixture(t, "sightings", "creatures")
	if page := startGet(t, ts2, "/retellings?t=tok"); !strings.Contains(page, `data-analysis="retellings"`) {
		t.Error("Bestiary retellings: no panel")
	}
}

func TestReaderDocumentActions(t *testing.T) {
	s, pool, ts := anFixture(t, "sightings", "uap-stats", "sky")
	ctx := context.Background()
	var id int64
	pool.QueryRow(ctx, `INSERT INTO documents(title, source, kind, meta) VALUES('Report', 'r', 'text', '{"graph_pending": {"reason": "no key"}}') RETURNING id`).Scan(&id)
	idS := strings.TrimSpace(N(id))
	anNoModel(t, pool)
	html := s.rdDocActions(ctx, "tok", id, "")
	if !strings.Contains(html, "Waiting for graph extraction (no key).") || !strings.Contains(html, "Choose a chat model") {
		t.Errorf("no model: %s", html)
	}
	if _, loc := anPost(t, ts, "/doc/"+idS+"/graph", url.Values{}, true); !strings.Contains(loc, "no chat model is ready") {
		t.Errorf("build graph without a model: %s", loc)
	}
	if len(anJobs(t, pool)) != 0 {
		t.Fatal("queued without a model")
	}
	anModel(t, pool)
	if !strings.Contains(s.rdDocActions(ctx, "tok", id, ""), ">Build graph</button>") {
		t.Error("no Build graph button")
	}
	if code, _ := anPost(t, ts, "/doc/"+idS+"/graph", url.Values{}, false); code != 403 {
		t.Errorf("without the guard: %d", code)
	}
	code, loc := anPost(t, ts, "/doc/"+idS+"/graph", url.Values{}, true)
	if code != 303 || !strings.Contains(loc, "graph extraction queued (job ") || !strings.HasPrefix(loc, "/doc/"+idS+"?") {
		t.Errorf("build graph: %d %s", code, loc)
	}
	js := anJobs(t, pool)
	if len(js) != 1 || strings.Join(js[0].Argv, " ") != "graph --doc "+idS {
		t.Fatalf("jobs %+v", js)
	}
	if _, loc := anPost(t, ts, "/doc/"+idS+"/graph", url.Values{}, true); !strings.Contains(loc, "already queued") {
		t.Errorf("second click: %s", loc)
	}
	if !strings.Contains(s.rdDocActions(ctx, "tok", id, ""), "Graph extraction running") {
		t.Error("the running job is not shown")
	}
	// re-extract sightings: the GLM extraction model needs its key
	t.Setenv("HF_TOKEN", "hf_test")
	anPost(t, ts, "/doc/"+idS+"/sightings", url.Values{}, true)
	js = anJobs(t, pool)
	if strings.Join(js[len(js)-1].Argv, " ") != "sightings --reprocess doc:"+idS {
		t.Errorf("re-extract: %v", js[len(js)-1].Argv)
	}
	// graphed: the counts from the document
	pool.Exec(ctx, `UPDATE documents SET meta = '{"graph": {"at": "2026-11-30T10:00:00"}}' WHERE id=$1`, id)
	pool.Exec(ctx, `UPDATE jobs SET status='done'`)
	if h := s.rdDocActions(ctx, "tok", id, ""); !strings.Contains(h, "Graphed 2026-11-30: 0 entities and 0 relations come from this document.") ||
		!strings.Contains(h, ">Rebuild graph</button>") {
		t.Errorf("graphed: %s", h)
	}
	// an area without the sightings module: no sightings action
	_, pool2, ts2 := anFixture(t)
	var id2 int64
	pool2.QueryRow(ctx, `INSERT INTO documents(title, source, kind) VALUES('R', 'r', 'text') RETURNING id`).Scan(&id2)
	if code, _ := anPost(t, ts2, "/doc/"+strings.TrimSpace(N(id2))+"/sightings", url.Values{}, true); code == 303 || len(anJobs(t, pool2)) != 0 {
		t.Errorf("sightings without the module: %d", code)
	}
}

func TestGetStartedPendingGraph(t *testing.T) {
	s, pool, ts := anFixture(t, "sightings", "uap-stats", "sky")
	ctx := context.Background()
	if strings.Contains(startGet(t, ts, "/?t=tok"), `data-item="graphpending"`) {
		t.Fatal("the item shows with nothing waiting")
	}
	pool.Exec(ctx, `INSERT INTO documents(title, source, kind, meta) VALUES('A', 'a', 'text', '{"graph_pending": {}}'), ('B', 'b', 'text', '{"graph_pending": {}}'), ('C', 'c', 'text', '{}')`)
	anNoModel(t, pool)
	homeCache.Delete(s)
	page := startGet(t, ts, "/?t=tok")
	if !strings.Contains(page, `data-item="graphpending"`) || !strings.Contains(page, "2 documents are waiting for graph extraction") ||
		!strings.Contains(page, "Choose a chat model first") {
		t.Fatalf("no model: the item does not point at the models")
	}
	if loc := startPost(t, ts, url.Values{"do": {"graph"}}); !strings.Contains(loc, "no+chat+model") {
		t.Errorf("run without a model: %s", loc)
	}
	anModel(t, pool)
	homeCache.Delete(s)
	page = startGet(t, ts, "/?t=tok")
	if !strings.Contains(page, `<input type="hidden" name="do" value="graph"><button class="btn" type="submit" title="Find the people, places and links in the waiting documents, in the background">Run now</button>`) {
		t.Error("no Run now")
	}
	if loc := startPost(t, ts, url.Values{"do": {"graph"}}); !strings.Contains(loc, "graph+extraction+queued") {
		t.Errorf("run: %s", loc)
	}
	js := anJobs(t, pool)
	if len(js) != 1 || strings.Join(js[0].Argv, " ") != "graph" || js[0].Analysis != "graph-pending" {
		t.Errorf("jobs %+v", js)
	}
}

func TestAddSources(t *testing.T) {
	_, pool, ts := anFixture(t, "sightings", "uap-stats", "sky")
	page := startGet(t, ts, "/add?t=tok")
	for _, src := range []string{"geipan", "nuforc", "bluebook", "verdicts", "books", "research"} {
		if !strings.Contains(page, `data-source="`+src+`"`) {
			t.Errorf("no source %s", src)
		}
	}
	if code, _ := anPost(t, ts, "/add/source", url.Values{"do": {"nuforc"}}, false); code != 403 {
		t.Errorf("without the guard: %d", code)
	}
	for _, c := range []struct {
		form url.Values
		want string
	}{
		{url.Values{"do": {"nuforc"}}, "catalog nuforc"},
		{url.Values{"do": {"bluebook"}}, "catalog bluebook"},
		{url.Values{"do": {"books"}, "url": {"https://www.gutenberg.org/ebooks/123"}, "collection": {"Web books"}}, "books https://www.gutenberg.org/ebooks/123 --collection Web books"},
	} {
		if code, loc := anPost(t, ts, "/add/source", c.form, true); code != 303 || !strings.Contains(loc, "queued (job ") {
			t.Errorf("%v: %d %s", c.form, code, loc)
		}
		js := anJobs(t, pool)
		if got := strings.Join(js[len(js)-1].Argv, " "); got != c.want {
			t.Errorf("%v: queued %q", c.form, got)
		}
	}
	if _, loc := anPost(t, ts, "/add/source", url.Values{"do": {"books"}, "url": {"file:///etc/passwd"}}, true); !strings.Contains(loc, "web address") {
		t.Errorf("a bad URL: %s", loc)
	}
	// research needs the model
	anNoModel(t, pool)
	if _, loc := anPost(t, ts, "/add/source", url.Values{"do": {"research"}, "question": {"what happened"}}, true); !strings.Contains(loc, "needs a model") {
		t.Errorf("research without a model: %s", loc)
	}
	anModel(t, pool)
	anPost(t, ts, "/add/source", url.Values{"do": {"research"}, "question": {"the --apply 1952 flap"}, "depth": {"quick"}, "library_only": {"1"}}, true)
	js := anJobs(t, pool)
	if got := strings.Join(js[len(js)-1].Argv, " "); got != "research --depth quick --library-only the ‐apply 1952 flap" {
		t.Errorf("research: %q", got)
	}
	// a core-only area has no catalogues
	_, _, ts2 := anFixture(t)
	page = startGet(t, ts2, "/add?t=tok")
	if strings.Contains(page, `data-source="geipan"`) || !strings.Contains(page, `data-source="books"`) {
		t.Error("core-only area: wrong sources")
	}
	if _, loc := anPost(t, ts2, "/add/source", url.Values{"do": {"nuforc"}}, true); !strings.Contains(loc, "no such source") {
		t.Errorf("nuforc without the sky module: %s", loc)
	}
}
