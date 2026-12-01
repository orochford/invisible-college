package chronicle

import (
	"context"
	"io/fs"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

// fakeModel answers each prompt with the first reply whose needle the prompt contains (no real model is called).
type fakeModel struct {
	mu      sync.Mutex
	replies [][2]string
	prompts []string
}

func (f *fakeModel) Ask(_ context.Context, prompt string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prompts = append(f.prompts, prompt)
	for _, r := range f.replies {
		if strings.Contains(prompt, r[0]) {
			return r[1], nil
		}
	}
	return "[]", nil
}

func (f *fakeModel) Label() string { return "extraction→fake/model" }

func (f *fakeModel) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.prompts)
}

func newPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	c, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	return pool
}

func exec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func area(t *testing.T, pool *pgxpool.Pool) *Scope {
	t.Helper()
	s, err := AreaScope(context.Background(), pool)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func eventsOf(t *testing.T, pool *pgxpool.Pool, scope int64, f Filter) []*Event {
	t.Helper()
	f.IncludeStale = true
	if f.Limit == 0 {
		f.Limit = 500
	}
	es, _, err := Events(context.Background(), pool, scope, f)
	if err != nil {
		t.Fatal(err)
	}
	return es
}

func byType(es []*Event, typ string) []*Event {
	var out []*Event
	for _, e := range es {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

var day = time.Date(2026, 11, 20, 12, 0, 0, 0, time.Local)

// 0020: the tables, the whole area's scope, and the chronicle tool granted to the agents that read the news.
func TestMigration(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	c, _ := pool.Acquire(ctx)
	defer c.Release()
	before := fstest.MapFS{}
	entries, _ := fs.ReadDir(migrations.FS, ".")
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sql") && e.Name() < "0020" {
			b, _ := fs.ReadFile(migrations.FS, e.Name())
			before[e.Name()] = &fstest.MapFile{Data: b}
		}
	}
	if _, err := db.Apply(ctx, c.Conn(), before, 1024, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, `INSERT INTO agents(name, model, system_prompt, tools) VALUES
		('reader', 'm', 'x', ARRAY['search_knowledge','news_search']), ('coder', 'm', 'x', ARRAY['run_python'])`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	var v int
	if err := c.QueryRow(ctx, "SELECT version FROM schema_migrations WHERE name='chronicle'").Scan(&v); err != nil || v != 20 {
		t.Fatalf("0020_chronicle not applied: %d %v", v, err)
	}
	var tools string
	c.QueryRow(ctx, "SELECT array_to_string(tools, ',') FROM agents WHERE name='reader'").Scan(&tools)
	if tools != "search_knowledge,news_search,chronicle" {
		t.Errorf("reader's tools: %s", tools)
	}
	c.QueryRow(ctx, "SELECT array_to_string(tools, ',') FROM agents WHERE name='coder'").Scan(&tools)
	if tools != "run_python" {
		t.Errorf("coder's tools: %s", tools)
	}
	scopes, err := Scopes(ctx, pool)
	if err != nil || len(scopes) != 1 || !scopes[0].All() {
		t.Fatalf("scopes: %v %v", scopes, err)
	}
	// deleting a scope deletes its chronicle; the whole area cannot be deleted
	id, err := AddScope(ctx, pool, "", "keywords", "", "", SplitTerms("Skinwalker Ranch, ab, skinwalker ranch"), "")
	if err != nil {
		t.Fatal(err)
	}
	s, _ := GetScope(ctx, pool, id)
	if s == nil || s.Label != "Skinwalker Ranch" || len(s.Terms) != 1 {
		t.Fatalf("keyword scope: %+v", s)
	}
	if _, err := Upsert(ctx, pool, id, &Event{Type: "development", Title: "x", Source: "model"}, day); err != nil {
		t.Fatal(err)
	}
	if err := DeleteScope(ctx, pool, scopes[0].ID); err == nil {
		t.Error("deleted the whole area")
	}
	if err := DeleteScope(ctx, pool, id); err != nil {
		t.Fatal(err)
	}
	var n int
	pool.QueryRow(ctx, "SELECT count(*) FROM chronicle_events").Scan(&n)
	if n != 0 {
		t.Errorf("events left after deleting the scope: %d", n)
	}
}

// seedDay: news, documents (one from a watched page), reports, a flap, claim threads, around the day.
func seedDay(t *testing.T, pool *pgxpool.Pool) {
	d := day.Format(time.DateOnly)
	for _, q := range []string{
		"INSERT INTO rss_feeds(id, url, title) VALUES (1, 'https://example.org/feed', 'UFO Wire')",
		"INSERT INTO collections(id, name, slug) VALUES (1, 'PURSUE releases', 'pursue-releases'), (2, 'Books', 'books')",
		"INSERT INTO feeds(id, name, url, collection) VALUES (1, 'pursue', 'https://www.war.gov/ufo/', 'PURSUE releases')",
		// one news item on each of the 14 days before, then 12 on the day
		`INSERT INTO rss_items(feed_id, guid, title, summary, link, relevance, created_at, published)
		 SELECT 1, 'old'||g, 'Older item '||g, 'nothing much', 'https://example.org/o'||g, 3,
		        '` + d + ` 10:00'::timestamptz - make_interval(days => g), '` + d + ` 09:00'::timestamptz - make_interval(days => g)
		 FROM generate_series(1, 14) g`,
		`INSERT INTO rss_items(feed_id, guid, title, summary, link, relevance, created_at, published)
		 SELECT 1, 'new'||g, CASE g WHEN 1 THEN 'AARO releases 12 new case files on Skinwalker Ranch' ELSE 'Day item '||g END,
		        CASE g WHEN 1 THEN '<p>The All-domain Anomaly Resolution Office published <b>12</b> case files.</p>' ELSE 'more' END,
		        'https://example.org/n'||g, 4, '` + d + ` 08:00'::timestamptz + make_interval(mins => g), '` + d + ` 07:00'
		 FROM generate_series(1, 12) g`,
		`INSERT INTO rss_items(feed_id, guid, title, link, relevance, created_at) VALUES
		 (1, 'offtopic', 'Celebrity gossip', 'https://example.org/x', 0, '` + d + ` 11:00')`,
		// a feed's backlog: published weeks before it arrived, so not news of the day
		`INSERT INTO rss_items(feed_id, guid, title, link, relevance, created_at, published) VALUES
		 (1, 'backlog', 'Old article from October', 'https://example.org/old', 3, '` + d + ` 11:30', '2026-10-01')`,
		`INSERT INTO documents(id, title, source, collection_id, created_at, meta) VALUES
		 (1, 'Memo on flying discs 1948', 'pursue/memo.pdf', 1, '` + d + ` 06:00', '{"release": "https://www.war.gov/ufo/"}'),
		 (2, 'A history of saucers', 'book.pdf', 2, '` + d + ` 06:30', '{}'),
		 (3, 'Old book', 'old.pdf', 2, '2026-10-01', '{}')`,
		// 8 fresh reports (dated this year) on the day, and two a week before: a spike
		`INSERT INTO sightings(document_id, page_idx, date, year, location, summary, created_at)
		 SELECT 2, g, '2026-11-1'||(g % 9), 2026, 'Phoenix', 'Bright orb seen over the city '||g, '` + d + ` 07:00'
		 FROM generate_series(1, 8) g`,
		`INSERT INTO sightings(document_id, page_idx, year, location, summary, created_at) VALUES
		 (3, 1, 2026, 'Tucson', 'A light', '` + d + `'::date - 7), (3, 2, 1952, 'Washington', 'Old report', '` + d + ` 07:00')`,
		`INSERT INTO flap_runs(id, params, n_points, n_flaps) VALUES (1, '{}', 10, 1)`,
		`INSERT INTO flaps(run_id, name, start_date, end_date, days, lat, lon, place, country, n_reports, n_incidents, n_documents,
			n_sources, kind, expected, ratio, p) VALUES
		 (1, 'Phoenix November 2026', '2026-11-10', '2026-11-18', 9, 33.4, -112.0, 'Phoenix', 'United States', 8, 8, 1, 1,
		  'one document', 0.5, 16, 0.0000001),
		 (1, 'Washington 1952', '1952-07-19', '1952-07-27', 9, 38.9, -77.0, 'Washington', 'United States', 5, 5, 1, 1, 'one document', 0.2, 25, 0.00001)`,
		`INSERT INTO claim_threads(title, method, n_claims, n_sources, n_asserts, n_disputes) VALUES ('Roswell debris was a balloon', 'x', 2, 2, 2, 0)`,
	} {
		exec(t, pool, q)
	}
}

func TestDetectorsWithoutModel(t *testing.T) {
	ctx := context.Background()
	pool := newPool(t)
	seedDay(t, pool)
	s := area(t, pool)
	o := Options{Sightings: true, Flaps: true}
	res, err := Daily(ctx, pool, s, o, day, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Note != NoModelNote || res.Model != "" {
		t.Errorf("no-model note: %+v", res)
	}
	es := eventsOf(t, pool, s.ID, Filter{})
	types := map[string]int{}
	for _, e := range es {
		types[e.Type]++
		if e.Model != "" || e.Source != "detector" {
			t.Errorf("a detector row with a model: %+v", e)
		}
	}
	if types["news_spike"] != 1 || types["report_spike"] != 1 || types["flap"] != 1 || types["release"] != 1 ||
		types["library"] != 1 || types["development"] != 0 {
		t.Fatalf("event types: %v", types)
	}
	// the claim threads seen first are a baseline, not news
	if types["claims"] != 0 {
		t.Error("baseline claim threads written as events")
	}
	spike := byType(es, "news_spike")[0]
	if !strings.Contains(spike.Title, "12 (usual 1.0 a day)") || len(spike.Evidence) != 10 || spike.Evidence[0].Kind != "news" {
		t.Errorf("news spike: %+v", spike)
	}
	rel := byType(es, "release")[0]
	if rel.Significance != "high" || len(rel.Evidence) != 1 || rel.Evidence[0].ID != 1 || !strings.Contains(rel.Title, "PURSUE releases") {
		t.Errorf("release: %+v", rel)
	}
	fl := byType(es, "flap")[0]
	if !strings.Contains(fl.Title, "Phoenix November 2026") || fl.Evidence[0].Kind != "flap" {
		t.Errorf("flap: %+v", fl)
	}
	rs := byType(es, "report_spike")[0]
	if !strings.Contains(rs.Title, "8 (usual 0.0 a day)") || rs.Evidence[0].Kind != "report" || rs.Evidence[0].Doc != 2 {
		t.Errorf("report spike: %+v", rs)
	}
	var run Run
	pool.QueryRow(ctx, "SELECT status, coalesce(note,'') FROM chronicle_runs WHERE run_type='daily'").Scan(&run.Status, &run.Note)
	if run.Status != "no_model" || run.Note != NoModelNote {
		t.Errorf("run: %+v", run)
	}
	// a new claim thread the next day is news; the run of a day already done does nothing
	exec(t, pool, `INSERT INTO claim_threads(title, method, n_claims, n_sources, n_asserts, n_disputes) VALUES ('The Phoenix lights were flares', 'x', 3, 3, 3, 1)`)
	if _, err := Daily(ctx, pool, s, o, day.AddDate(0, 0, 1), nil, true); err != nil {
		t.Fatal(err)
	}
	cl := byType(eventsOf(t, pool, s.ID, Filter{}), "claims")
	if len(cl) != 1 || cl[0].Title != "New claim thread: The Phoenix lights were flares" {
		t.Fatalf("new claim thread: %+v", cl)
	}
	if r, _ := Daily(ctx, pool, s, o, day.AddDate(0, 0, 1), nil, true); !r.Skipped {
		t.Error("a done day ran again")
	}
	// a keyword scope sees only its own items
	id, err := AddScope(ctx, pool, "", "keywords", "", "", []string{"Skinwalker Ranch"}, "")
	if err != nil {
		t.Fatal(err)
	}
	ks, _ := GetScope(ctx, pool, id)
	if _, err := Daily(ctx, pool, ks, o, day, nil, true); err != nil {
		t.Fatal(err)
	}
	kes := eventsOf(t, pool, id, Filter{})
	for _, e := range kes {
		if e.Type == "news_spike" || e.Type == "flap" || e.Type == "release" {
			t.Errorf("keyword scope got %s", e.Type)
		}
	}
}

const devReplyJSON = `[{"title": "AARO publishes 12 case files on Skinwalker Ranch",
 "description": "The All-domain Anomaly Resolution Office published 12 case files.", "significance": "high",
 "entities": ["All-domain Anomaly Resolution Office", "Bob Lazar"], "items": [1]},
 {"title": "Congress holds hearing with 40 witnesses", "description": "A hearing had 40 witnesses.", "items": [2]},
 {"title": "Uncited development", "description": "Nothing.", "items": []}]`

func TestDedupAndOccurrences(t *testing.T) {
	ctx := context.Background()
	pool := newPool(t)
	seedDay(t, pool)
	s := area(t, pool)
	m := &fakeModel{replies: [][2]string{{"keep a dated chronicle", devReplyJSON}}}
	o := Options{Sightings: true}
	if _, err := Daily(ctx, pool, s, o, day, m, true); err != nil {
		t.Fatal(err)
	}
	if m.calls() != 1 || !strings.Contains(m.prompts[0], "[1] AARO releases 12 new case files on Skinwalker Ranch — The All-domain") {
		t.Fatalf("prompt: %d %q", m.calls(), m.prompts)
	}
	devs := byType(eventsOf(t, pool, s.ID, Filter{}), "development")
	// the invented hearing (no "40" in its item) and the uncited one are dropped
	if len(devs) != 1 {
		t.Fatalf("developments: %+v", devs)
	}
	d := devs[0]
	if d.Model != m.Label() || d.Source != "model" || len(d.Evidence) != 1 || d.Evidence[0].Kind != "news" ||
		d.Evidence[0].URL != "https://example.org/n1" || strings.Join(d.Entities, "|") != "All-domain Anomaly Resolution Office" {
		t.Errorf("development: %+v", d)
	}
	// the next day the model sees the title and reuses it: one row, two occurrences
	exec(t, pool, `INSERT INTO rss_items(feed_id, guid, title, summary, link, relevance, created_at) VALUES
		(1, 'n2a', 'More on AARO case files on Skinwalker Ranch', 'AARO published 12 case files; the All-domain Anomaly Resolution Office adds notes.', 'https://example.org/m1', 4, $1),
		(1, 'n2b', 'Second item', 'x', 'https://example.org/m2', 4, $1)`, day.AddDate(0, 0, 1))
	if _, err := Daily(ctx, pool, s, o, day.AddDate(0, 0, 1), m, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m.prompts[1], "- AARO publishes 12 case files on Skinwalker Ranch") {
		t.Errorf("known titles not shown:\n%s", m.prompts[1])
	}
	devs = byType(eventsOf(t, pool, s.ID, Filter{}), "development")
	if len(devs) != 1 || devs[0].Occurrences != 2 || devs[0].LastSeen != day.AddDate(0, 0, 1).Format(time.DateOnly) ||
		len(devs[0].Evidence) != 2 {
		t.Fatalf("bumped: %+v", devs)
	}
	// a deleted row stays deleted
	if err := Hide(ctx, pool, devs[0].ID); err != nil {
		t.Fatal(err)
	}
	e := &Event{Type: "development", Title: devs[0].Title, Source: "model"}
	if out, _ := Upsert(ctx, pool, s.ID, e, day.AddDate(0, 0, 5)); out != "dup" {
		t.Errorf("a deleted row came back: %s", out)
	}
	if len(byType(eventsOf(t, pool, s.ID, Filter{}), "development")) != 0 {
		t.Error("hidden row listed")
	}
	// a dated detector row on another day is another row; on the same day a duplicate
	sp := func() *Event { return &Event{Type: "news_spike", Title: "News spike", Source: "detector", dated: true} }
	a, _ := Upsert(ctx, pool, s.ID, sp(), day)
	b, _ := Upsert(ctx, pool, s.ID, sp(), day)
	c, _ := Upsert(ctx, pool, s.ID, sp(), day.AddDate(0, 0, 1))
	if a != "created" || b != "dup" || c != "created" {
		t.Errorf("dated hashes: %s %s %s", a, b, c)
	}
}

// a line without its description (the context block's latest days) on a row that has one
func TestFormatEventWithoutDescription(t *testing.T) {
	e := &Event{Date: "2026-11-20", Type: "library", Title: "Added", Description: "Something long enough to cut."}
	if got := FormatEvent(e, 0); got != "- [2026-11-20 library] Added" {
		t.Errorf("%q", got)
	}
	if cut("abc", 0) != "" || cut("abcdef", 4) != "abc…" {
		t.Error("cut")
	}
}

func TestGrounded(t *testing.T) {
	src := strings.ToLower("AARO published 12 case files on Skinwalker Ranch. The office said the hearings continue.")
	for _, c := range []struct {
		text string
		ok   bool
	}{
		{"AARO publishes 12 case files on Skinwalker Ranch", true},
		{"AARO publishes 13 case files", false},
		{"Pentagon whistleblower confirms alien bodies recovered", false},
		{"Hearing continues on 2026-11-20", true}, // the day's own date
	} {
		if got := grounded(c.text, src, day); got != c.ok {
			t.Errorf("grounded(%q) = %v", c.text, got)
		}
	}
}

func TestRollups(t *testing.T) {
	ctx := context.Background()
	pool := newPool(t)
	s := area(t, pool)
	week := WeekStart(day)
	for i, title := range []string{"Hearing announced on UAP records", "AARO releases case files", "Navy confirms video", "Late entry"} {
		d := week.AddDate(0, 0, i*2)
		if i == 3 {
			d = week.AddDate(0, 0, 8) // the next week
		}
		if _, err := Upsert(ctx, pool, s.ID, &Event{Type: "development", Title: title, Description: title + ".", Source: "model",
			Entities: []string{"AARO"}, Evidence: []Evidence{{Kind: "news", ID: int64(i + 1)}}}, d); err != nil {
			t.Fatal(err)
		}
	}
	// no model: the week waits for one
	if ok, err := Weekly(ctx, pool, s, nil, week); ok || err != nil {
		t.Fatalf("weekly without a model: %v %v", ok, err)
	}
	m := &fakeModel{replies: [][2]string{
		{"in the week", `{"title": "AARO releases case files and a hearing is announced", "description": "A hearing on UAP records was announced. AARO releases case files. The Navy confirms a video.", "key_developments": ["Hearing announced"], "entities_in_focus": ["AARO"], "overall_trend": "steady"}`},
		{"in November 2026", `{"title": "November: AARO releases case files", "description": "AARO releases case files and a hearing was announced.", "overall_trend": "steady"}`},
		{"current state", `{"summary": "AARO releases case files; a hearing on UAP records was announced.", "key_entities": ["AARO"], "trend": "steady"}`},
	}}
	ok, err := Weekly(ctx, pool, s, m, week)
	if !ok || err != nil {
		t.Fatalf("weekly: %v %v", ok, err)
	}
	weeks := eventsOf(t, pool, s.ID, Filter{Granularity: "weekly"})
	if len(weeks) != 1 || weeks[0].Model != m.Label() || weeks[0].Date != week.Format(time.DateOnly) || len(weeks[0].Evidence) != 3 {
		t.Fatalf("weekly row: %+v", weeks)
	}
	dailies := eventsOf(t, pool, s.ID, Filter{Granularity: "daily"})
	absorbed := 0
	for _, d := range dailies {
		if d.SupersededBy != nil && *d.SupersededBy == weeks[0].ID {
			absorbed++
		} else if d.Title != "Late entry" {
			t.Errorf("not absorbed: %s", d.Title)
		}
	}
	if absorbed != 3 {
		t.Errorf("absorbed %d", absorbed)
	}
	if current := eventsOf(t, pool, s.ID, Filter{Granularity: "daily", OnlyCurrent: true}); len(current) != 1 {
		t.Errorf("current dailies: %d", len(current))
	}
	// one-shot: the same week again does nothing
	if ok, _ := Weekly(ctx, pool, s, m, week); ok {
		t.Error("weekly ran twice")
	}
	// a second week, then the month absorbs both weeks
	if _, err := pool.Exec(ctx, "UPDATE chronicle_events SET event_date = event_date - 14 WHERE granularity='daily' AND title='Late entry'"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		Upsert(ctx, pool, s.ID, &Event{Type: "development", Title: "Week two item " + string(rune('a'+i)), Source: "model",
			Evidence: []Evidence{{Kind: "doc", ID: 9}}}, week.AddDate(0, 0, -7+i))
	}
	m.replies = append([][2]string{{"in the week", `{"title": "Week two item a, b and c", "description": "Week two item a, item b and item c."}`}}, m.replies...)
	if ok, err := Weekly(ctx, pool, s, m, week.AddDate(0, 0, -7)); !ok || err != nil {
		t.Fatalf("second week: %v %v", ok, err)
	}
	m.replies = m.replies[1:]
	ok, err = Monthly(ctx, pool, s, m, MonthStart(day))
	if !ok || err != nil {
		t.Fatalf("monthly: %v %v", ok, err)
	}
	months := eventsOf(t, pool, s.ID, Filter{Granularity: "monthly"})
	if len(months) != 1 || months[0].Data["absorbed"] != float64(2) {
		t.Fatalf("monthly: %+v", months)
	}
	for _, w := range eventsOf(t, pool, s.ID, Filter{Granularity: "weekly"}) {
		if w.SupersededBy == nil || *w.SupersededBy != months[0].ID {
			t.Errorf("week not absorbed by the month: %+v", w)
		}
	}
	// a summary with a fact not in the entries is refused
	m.replies = [][2]string{{"in the week", `{"title": "Pentagon admits 500 craft recovered", "description": "x"}`}}
	Upsert(ctx, pool, s.ID, &Event{Type: "development", Title: "a1", Source: "model"}, week.AddDate(0, 0, 14))
	Upsert(ctx, pool, s.ID, &Event{Type: "development", Title: "a2", Source: "model"}, week.AddDate(0, 0, 15))
	Upsert(ctx, pool, s.ID, &Event{Type: "development", Title: "a3", Source: "model"}, week.AddDate(0, 0, 16))
	if ok, _ := Weekly(ctx, pool, s, m, week.AddDate(0, 0, 14)); ok {
		t.Error("an ungrounded rollup was stored")
	}
	// the state paragraph and the context block
	m.replies = [][2]string{{"current state", `{"summary": "AARO releases case files; a hearing on UAP records was announced.", "key_entities": ["AARO"], "trend": "steady"}`}}
	if ok, err := RefreshState(ctx, pool, s, m); !ok || err != nil {
		t.Fatalf("state: %v %v", ok, err)
	}
	cb, err := Context(ctx, pool, s, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[CHRONICLE: Whole research area]", "(trend: steady): AARO releases case files", "Latest month:",
		"November: AARO releases case files", "Latest weeks:", "{news 3, news 2, news 1}", "[END CHRONICLE]"} {
		if !strings.Contains(cb, want) {
			t.Errorf("context block lacks %q:\n%s", want, cb)
		}
	}
}

func TestCycleRunsEachUnitOnce(t *testing.T) {
	ctx := context.Background()
	pool := newPool(t)
	seedDay(t, pool)
	// two items the day before: a catch-up day with enough for a model pass, built without it
	exec(t, pool, `INSERT INTO rss_items(feed_id, guid, title, link, relevance, created_at) VALUES
		(1, 'b1', 'Before one', 'https://example.org/b1', 3, $1), (1, 'b2', 'Before two', 'https://example.org/b2', 3, $1)`, day.AddDate(0, 0, -1))
	m := &fakeModel{replies: [][2]string{{"keep a dated chronicle", devReplyJSON},
		{"current state", `{"summary": "AARO publishes 12 case files on Skinwalker Ranch.", "key_entities": ["AARO"], "trend": "new"}`}}}
	now := day.AddDate(0, 0, 1) // 12:00 the day after: "yesterday" is the seeded day
	r, err := Cycle(ctx, pool, Options{Sightings: true, Flaps: true}, m, now)
	if err != nil {
		t.Fatal(err)
	}
	if r.Days != 3 || r.ModelCalls < 1 {
		t.Fatalf("first pass: %+v", r)
	}
	calls := m.calls()
	daily := 0
	for _, p := range m.prompts {
		if strings.Contains(p, "keep a dated chronicle") {
			daily++
		}
	}
	if daily != 1 {
		t.Errorf("model passes on days: %d (only yesterday has one)", daily)
	}
	r2, err := Cycle(ctx, pool, Options{Sightings: true, Flaps: true}, m, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if r2.Days != 0 || r2.Weeks != 0 || r2.Months != 0 || m.calls() != calls {
		t.Errorf("second pass did work: %+v, %d calls", r2, m.calls()-calls)
	}
	var runs int
	pool.QueryRow(ctx, "SELECT count(*) FROM chronicle_runs WHERE run_type='daily'").Scan(&runs)
	if runs != 3 {
		t.Errorf("daily runs: %d", runs)
	}
	// before 01:00 no day is built
	r3, _ := Cycle(ctx, pool, Options{}, nil, time.Date(2026, 11, 30, 0, 30, 0, 0, time.Local))
	if r3.Days != 0 || !strings.Contains(r3.Summary(), NoModelNote) {
		t.Errorf("early pass: %+v", r3)
	}
	// Generate redoes the days that had no model pass, oldest first
	s := area(t, pool)
	if n := GenerateEstimate(ctx, pool, s, 3, now); n != 2 { // the catch-up day with items, and the state paragraph
		t.Errorf("estimate: %d", n)
	}
	var lines []string
	g, err := Generate(ctx, pool, s, Options{Sightings: true}, m, 3, now, func(l string) { lines = append(lines, l) })
	if err != nil || g.Days != 1 || len(lines) != 1 || !strings.Contains(lines[0], day.AddDate(0, 0, -1).Format(time.DateOnly)) {
		t.Errorf("generate: %+v %v %q", g, err, lines)
	}
}

func TestBackfill(t *testing.T) {
	backfillPace = 0
	ctx := context.Background()
	pool := newPool(t)
	for _, q := range []string{
		"INSERT INTO documents(id, title, source, published) VALUES (1, 'Project Blue Book status report', 'bb.pdf', '1952-08')",
		// 1952: a spike against 1947-1951, three incidents; 1950: a few reports
		`INSERT INTO sightings(document_id, year, date, location, summary) SELECT 1, 1952, '1952-07-19', 'Washington', 'Lights over the capital' FROM generate_series(1, 60)`,
		`INSERT INTO sightings(document_id, year, location, summary) SELECT 1, 1950, 'Farmington', 'Saucers' FROM generate_series(1, 10)`,
		`INSERT INTO events(id, date, year, place, country, n_reports, n_documents, n_collections, summary) VALUES
			(1, '1952-07-19', 1952, 'Washington', 'United States', 40, 6, 1, 'Radar returns and lights over Washington National Airport'),
			(2, '1952-07-26', 1952, 'Washington', 'United States', 20, 4, 1, 'A second weekend of radar returns'),
			(3, '1950-03-17', 1950, 'Farmington', 'United States', 10, 1, 1, 'Many saucers seen over the town')`,
		"INSERT INTO event_sightings(event_id, sighting_id) VALUES (1, 1), (2, 2), (3, 61)",
		`INSERT INTO flap_runs(id, params, n_points, n_flaps) VALUES (1, '{}', 10, 1)`,
		`INSERT INTO flaps(run_id, name, start_date, end_date, days, lat, lon, place, country, n_reports, n_incidents, n_documents,
			n_sources, kind, expected, ratio, p) VALUES (1, 'Washington 1952', '1952-07-19', '1952-07-27', 9, 38.9, -77.0, 'Washington',
			'United States', 60, 2, 1, 1, 'one document', 0.2, 25, 0.00001)`,
	} {
		exec(t, pool, q)
	}
	s := area(t, pool)
	o := Options{Sightings: true, Flaps: true}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local)
	bo := BackfillOptions{From: 1940, Max: 1}
	plan, err := Estimate(ctx, pool, s, o, bo, now)
	if err != nil {
		t.Fatal(err)
	}
	// two years hold something; only 1952 has three items (two incidents, one document) for a model call
	if plan.Periods != 2 || plan.ModelCalls != 1 || plan.ThisRun != 1 || plan.From != "1950" || plan.To != "1952" {
		t.Fatalf("plan: %+v", plan)
	}
	m := &fakeModel{replies: [][2]string{{"for 1952", `{"title": "Radar returns and lights over Washington", "summary": "Radar returns and lights over Washington National Airport, then a second weekend of radar returns.", "items": [1, 2],
		"developments": [{"title": "Radar returns over Washington National Airport", "description": "Radar returns and lights over Washington National Airport.", "date": "1952-07-19", "significance": "high", "items": [1]},
		{"title": "Air Force recovers wreckage", "description": "Wreckage recovered.", "items": [1]}]}`}}}
	// without a model: counts, the spike and the flap
	r, err := Backfill(ctx, pool, s, o, BackfillOptions{From: 1940, NoModel: true}, m, now, nil)
	if err != nil || r.Periods != 2 || m.calls() != 0 {
		t.Fatalf("no-model backfill: %+v %v", r, err)
	}
	es := eventsOf(t, pool, s.ID, Filter{})
	if len(byType(es, "period")) != 2 || len(byType(es, "report_spike")) != 1 || len(byType(es, "flap")) != 1 {
		t.Fatalf("no-model rows: %v", es)
	}
	if f := byType(es, "flap"); f[0].Date != "1952-07-19" || f[0].Granularity != "yearly" {
		t.Errorf("a past flap sits on its first day: %+v", f[0])
	}
	if sp := byType(es, "report_spike"); len(sp[0].Evidence) != 2 || sp[0].Evidence[0].Kind != "incident" || sp[0].Evidence[0].Doc != 1 {
		t.Errorf("spike evidence (the year's main incidents): %+v", sp[0].Evidence)
	}
	if p := byType(es, "period"); p[0].Model != "" || !strings.Contains(p[0].Title, "60 reports dated then") {
		t.Errorf("period row: %+v", p[0])
	}
	// a cut-off answer (a reasoning model out of tokens): counted as failed, said so, and retried next run
	broken := &fakeModel{replies: [][2]string{{"for 1952", `{"title": "Radar returns", "summary": "Radar ret`}}}
	var lines []string
	r, err = Backfill(ctx, pool, s, o, bo, broken, now, func(l string) { lines = append(lines, l) })
	if err != nil || r.ModelCalls != 1 || r.ModelFailed != 1 {
		t.Fatalf("broken answer: %+v %v", r, err)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "1952: 1 row(s), counts only: the model call failed (the model's answer is not the JSON object asked for)") {
		t.Errorf("progress hides the failure: %q", lines)
	}
	// with the model: 1952 is redone (its last call failed), 1950 (two items) is not
	r, err = Backfill(ctx, pool, s, o, bo, m, now, nil)
	if err != nil || r.ModelCalls != 1 || r.Periods != 1 {
		t.Fatalf("backfill: %+v %v", r, err)
	}
	es = eventsOf(t, pool, s.ID, Filter{})
	var y1952 *Event
	for _, e := range byType(es, "period") {
		if e.Date == "1952-01-01" {
			y1952 = e
		}
	}
	if y1952 == nil || y1952.Model != m.Label() || y1952.Title != "1952: Radar returns and lights over Washington" ||
		len(y1952.Evidence) != 2 || y1952.Evidence[0].Kind != "incident" || y1952.Granularity != "yearly" || y1952.EndDate != "1952-12-31" {
		t.Fatalf("1952 row: %+v", y1952)
	}
	devs := byType(es, "development")
	if len(devs) != 1 || devs[0].Date != "1952-07-19" || devs[0].Granularity != "yearly" {
		t.Fatalf("developments (the invented wreckage dropped): %+v", devs)
	}
	// resumable: nothing left, no more calls
	if plan, _ = Estimate(ctx, pool, s, o, bo, now); plan.Periods != 0 || plan.ModelCalls != 0 {
		t.Errorf("plan after: %+v", plan)
	}
	if r, _ = Backfill(ctx, pool, s, o, bo, m, now, nil); r.Periods != 0 || m.calls() != 1 {
		t.Errorf("second run: %+v, %d calls", r, m.calls())
	}
}

func TestPeriods(t *testing.T) {
	now := time.Date(2026, 3, 15, 0, 0, 0, 0, time.Local)
	ps := Periods(BackfillOptions{From: 2024}, now)
	var labels []string
	for _, p := range ps {
		labels = append(labels, p.Label)
	}
	if strings.Join(labels, ",") != "February 2026,January 2026,2025,2024" {
		t.Errorf("periods: %v", labels)
	}
	if ps := Periods(BackfillOptions{By: "month", From: 2025}, now); len(ps) != 14 || ps[0].Label != "February 2026" {
		t.Errorf("months: %d %v", len(ps), ps[0].Label)
	}
}
