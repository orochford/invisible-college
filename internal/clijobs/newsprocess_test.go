package clijobs

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"dixie/internal/jobs"
)

// seedNews: a feed, 25 new items (two score batches), entities to link, watch terms, an older relevant item
// waiting for its sighting classification. Ids are explicit so both databases match.
func seedNews(t *testing.T, d *tdb) []int64 {
	d.exec(t, `INSERT INTO rss_feeds(id, url, title) VALUES (1, 'https://feed.example/rss', 'Feed One'), (2, 'https://g.example/rss', 'Other Feed')`)
	d.exec(t, `INSERT INTO entities(id, name, type, aliases) VALUES
		(1, 'Luis Elizondo', 'person', '{"Lue Elizondo","Elizondo"}'),
		(2, 'AARO', 'org', '{"All-domain Anomaly Resolution Office"}'),
		(3, 'Roswell', 'place', '{}'),
		(4, 'Rendlesham', 'place', '{}'),
		(5, 'the object', 'concept', '{}'),
		(6, 'Bob Lazar', 'person', '{}'),
		(7, 'Director', 'person', '{}'),
		(8, 'United States', 'place', '{"the us"}'),
		(9, 'Hub', 'concept', '{}'),
		(10, 'Skinwalker Ranch', 'place', '{"SKINWALKER"}')`)
	rel := 0
	for _, e := range []int{1, 2, 3, 4, 5, 6, 7, 8, 10} {
		for _, r := range []string{"a", "b", "c"} {
			rel++
			d.exec(t, `INSERT INTO relations(id, src_id, rel, dst_id) VALUES ($1, 9, $2, $3)`, rel, r, e)
		}
	}
	d.exec(t, `INSERT INTO news_watch(id, term, entity_id, created_at) SELECT x.*, '2026-11-01T12:00:00Z' FROM (VALUES (1, 'Bob Lazar', NULL::int), (2, 'aaro', 2), (3, 'drone', NULL)) x`)
	texts := []string{
		"Lue Elizondo says AARO is hiding things",
		"A drones swarm over the base",
		"Roswell anniversary: what was found",
		"Hikers near rendlesham forest",
		"Rendlesham Forest incident revisited",
		"Bob-Lazar interview about Area 51",
		"The Director of the agency resigned",
		"New bill in the United States Congress",
		"Strange lights over Skinwalker Ranch; SKINWALKER team responds",
		"Weather report for today",
	}
	var ids []int64
	for i := 1; i <= 25; i++ {
		title := fmt.Sprintf("Story %02d: %s", i, texts[(i-1)%len(texts)])
		summary := fmt.Sprintf("<p>Summary %d of the story.</p> More   text here.", i)
		content := ""
		if i%3 == 0 {
			summary, content = "", fmt.Sprintf("<div>Content only for %d, a drone was seen</div>", i)
		}
		d.exec(t, `INSERT INTO rss_items(id, feed_id, guid, title, link, summary, content, published) VALUES
			($1, 1, $2, $3, $4, $5, $6, '2026-11-20T10:00:00Z'::timestamptz + make_interval(hours => $1))`,
			i, fmt.Sprint("g", i), title, fmt.Sprint("https://news.example/", i), summary, content)
		ids = append(ids, int64(i))
	}
	// an older relevant item, not classified yet, and an old hit that is not new
	d.exec(t, `INSERT INTO rss_items(id, feed_id, guid, title, summary, relevance) VALUES
		(40, 2, 'old', 'Older sighting report from Ohio', 'Witnesses saw a disc over Dayton in 1952.', 3)`)
	d.exec(t, `INSERT INTO news_watch_hits(watch_id, item_id) VALUES (1, 6)`)
	return ids
}

func newsReplies() []canned {
	return []canned{
		{Needle: "For each numbered news item", Reply: "```json\n" + `{"1": {"kind": "Retelling ", "why": "old case"},
			"2": {"kind": "none", "why": "policy"}, "3": "nope", "4": {"kind": "maybe"}, "5": {"kind": "new", "why": 12}}` + "\n```"},
		{Needle: "1. [Feed One] Story 01", Reply: `<think>scoring…</think>{"scores": [{"n": 1, "score": 3, "why": "AARO claims"},
			{"n": "2", "score": 1, "why": "drones"}, {"n": 3, "score": 2.0, "why": "Roswell"}, {"n": 4, "score": 5, "why": "bad"},
			{"n": 5, "score": 2}, {"n": 6, "score": 3, "why": "Lazar"}, {"n": 7, "score": 0, "why": null},
			{"n": 8, "score": "x"}, {"n": 21, "score": 2, "why": "out of range"}, {"n": 9, "score": 3, "why": "Skinwalker"}]}`},
		{Needle: "1. [Feed One] Story 21", Reply: `Here you go: {"scores": [{"n": 1, "score": 0, "why": "nothing"},
			{"n": 5, "score": 2, "why": "a later one"}]} thanks`},
	}
}

func TestNewsProcessParity(t *testing.T) {
	py, gd := newDB(t), newDB(t)
	venvPython(t)
	ids := seedNews(t, py)
	seedNews(t, gd)
	replies := newsReplies()
	newFakeModel(t, py, replies)
	fm := newFakeModel(t, gd, replies)
	args := map[string]any{"new_ids": ids, "auto": []any{}, "by_feed": map[string]any{"Feed One": 25, "Other Feed": 0},
		"errors": [][]string{{"Broken Feed", "HTTPStatusError: 404 Not Found"}}, "feeds": 3}
	ajs, _ := json.Marshal(args)

	out := runPythonScript(t, py, replies, fmt.Sprintf(`
import asyncio, json
from dixie import jobs_runner, news_sightings
from dixie.cli import _env
async def _stub(repo, rag, it, model="small"):
    return {"item": it["id"], "rows": 0, "error": "stub"}
news_sightings.process_item = _stub
async def main():
    db, repo, rag, ws = await _env(None)
    try:
        res = await jobs_runner.run_news_process(repo, rag, ws, json.loads(%q))
        print(json.dumps(res, default=str))
    finally:
        await db.close()
asyncio.run(main())
`, string(ajs)))
	var pres map[string]any
	if err := json.Unmarshal([]byte(out[strings.LastIndex(strings.TrimSpace(out), "\n")+1:]), &pres); err != nil {
		t.Fatalf("python result: %v\n%s", err, out)
	}
	gres, err := NewsProcess(context.Background(), fm.env(gd, nil), ajs, jobs.Queue{Pool: gd.Pool})
	if err != nil {
		t.Fatal(err)
	}
	g := goJobResult(t, gd, gres)
	p := goJobResult(t, py, pres)

	key := func(r map[string]any) string { return fmt.Sprint(r["id"]) }
	sameRows(t, "rss_items", rows(t, py, "SELECT id, relevance, relevance_why, sighting_kind, sighting_why FROM rss_items"),
		rows(t, gd, "SELECT id, relevance, relevance_why, sighting_kind, sighting_why FROM rss_items"), key)
	pair := func(r map[string]any) string { return fmt.Sprint(r["a"], "-", r["b"]) }
	sameRows(t, "rss_item_entities", rows(t, py, "SELECT item_id AS a, entity_id AS b FROM rss_item_entities"),
		rows(t, gd, "SELECT item_id AS a, entity_id AS b FROM rss_item_entities"), pair)
	sameRows(t, "news_watch_hits", rows(t, py, "SELECT watch_id AS a, item_id AS b FROM news_watch_hits"),
		rows(t, gd, "SELECT watch_id AS a, item_id AS b FROM news_watch_hits"), pair)
	sameRows(t, "llm_usage", usageRows(t, py), usageRows(t, gd), usageKey)

	// the result: the same summary up to the sightings part, the same watchlist text, the same raw counts and hits
	ps, gs := p["summary"].(string), g["summary"].(string)
	cut := func(s string) string {
		if i := strings.Index(s, "; saving and sighting"); i >= 0 {
			j := strings.Index(s[i+2:], "; ")
			if j < 0 {
				return s[:i]
			}
			return s[:i] + s[i+2+j:]
		}
		return s
	}
	if cut(gs) != ps {
		t.Errorf("summary:\n py: %s\n go: %s", ps, gs)
	}
	if p["watchlist"] != g["watchlist"] {
		t.Errorf("watchlist:\n py: %v\n go: %v", p["watchlist"], g["watchlist"])
	}
	praw, graw := p["raw"].(map[string]any), g["raw"].(map[string]any)
	delete(praw, "sightings")
	delete(graw, "sightings")
	pj, _ := json.Marshal(praw)
	gj, _ := json.Marshal(graw)
	if string(pj) != string(gj) {
		t.Errorf("raw:\n py: %s\n go: %s", pj, gj)
	}
	if !strings.Contains(gs, "saving and sighting checks queued as job") {
		t.Errorf("go summary should name the news.sightings job: %s", gs)
	}
	var n int
	gd.Pool.QueryRow(context.Background(), `SELECT count(*) FROM jobs WHERE kind='news.sightings' AND status='queued'`).Scan(&n)
	if n != 1 {
		t.Errorf("news.sightings jobs queued: %d", n)
	}
	// the calls' options: news_score at temperature 0 with 3000 tokens, news_sightings with 8000
	for _, r := range fm.requests() {
		want := 3000
		if strings.Contains(r.Prompt, "For each numbered news item") {
			want = 8000
		}
		if r.Temperature == nil || *r.Temperature != 0 || r.MaxTokens != want || r.Model != "fake-small" {
			t.Errorf("request options: model %s temperature %v max_tokens %d", r.Model, r.Temperature, r.MaxTokens)
		}
	}
	t.Logf("go summary: %s", gs)
}

// A batch whose call fails stays unscored, as in Python, but the job says so; a failed classification call is
// the job's sightings_error, as in Python. A second run does not queue a second news.sightings job.
func TestNewsProcessFailuresAreReported(t *testing.T) {
	d := newDB(t)
	ids := seedNews(t, d)
	fm := newFakeModel(t, d, []canned{
		{Needle: "For each numbered news item", Reply: "upstream down", Status: 503},
		{Needle: "1. [Feed One] Story 01", Reply: `{"scores": [{"n": 1, "score": 3, "why": "x"}]}`},
		{Needle: "1. [Feed One] Story 21", Reply: "bad gateway", Status: 502},
	})
	args, _ := json.Marshal(map[string]any{"new_ids": ids, "feeds": 1})
	res, err := NewsProcess(context.Background(), fm.env(d, nil), args, jobs.Queue{Pool: d.Pool})
	if err != nil {
		t.Fatal(err)
	}
	s := res["summary"].(string)
	for _, want := range []string{"; 1 scored,", "scoring failed for 1 batch(es)", "sightings from news failed:"} {
		if !strings.Contains(s, want) {
			t.Errorf("summary lacks %q: %s", want, s)
		}
	}
	var failed, retried int
	d.Pool.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE NOT ok), count(*) FILTER (WHERE kind='news_sightings')
		FROM llm_usage`).Scan(&failed, &retried)
	if failed != 6 || retried != 3 { // three attempts for each failing call, each recorded
		t.Errorf("usage: %d failed rows, %d news_sightings rows", failed, retried)
	}
	// no fallback model was tried: every request went to the configured alias
	for _, r := range fm.requests() {
		if r.Model != "fake-small" {
			t.Errorf("request to %s", r.Model)
		}
	}
}

func TestNewsTextRules(t *testing.T) {
	ord := map[string]bool{}
	ordinaryWords("the roswell crash, near.dayton xyzA ab Ünder café élan rendlesham", ord)
	for _, w := range []string{"the", "roswell", "crash", "near", "rendlesham"} {
		if !ord[w] {
			t.Errorf("%q should be ordinary", w)
		}
	}
	for _, w := range []string{"dayton", "xyz", "ab", "caf", "lan", "nder"} {
		if ord[w] {
			t.Errorf("%q should not be ordinary", w)
		}
	}
	got := capWords("NASA and AAROé, the Pentagon_ X1 Roswell's ABC12 éABC")
	want := []string{"NASA", "Roswell", "ABC12"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("capWords: %v, want %v", got, want)
	}
	re := termRe("Bob Lazar")
	for text, want := range map[string]bool{"bob-lazar said": true, "Bob_Lazar": true, "xBob Lazar": false,
		"Bob Lazars": false, "a Bob Lazar.": true, "Bob  Lazar Bob Lazar": true, "BobLazar": false} {
		if termMatch(re, text) != want {
			t.Errorf("termMatch(%q) = %v", text, !want)
		}
	}
	if !termMatch(termRe("drone"), "drones and a drone") || termMatch(termRe("drone"), "drones") {
		t.Error("drone")
	}
}

// Items whose scoring failed are retried by later runs, even a run that brought nothing new (the list of new
// ids is then NULL in SQL, which once made the retry match nothing).
func TestNewsProcessRetriesUnscored(t *testing.T) {
	d := newDB(t)
	ids := seedNews(t, d)
	d.exec(t, "UPDATE rss_items SET relevance=NULL, created_at=now() - interval '1 hour'")
	var scores []string
	for n := 1; n <= 40; n++ {
		scores = append(scores, fmt.Sprintf(`{"n": %d, "score": 2, "why": "on topic"}`, n))
	}
	fm := newFakeModel(t, d, []canned{{Needle: "You triage news items", Reply: `{"scores": [` + strings.Join(scores, ",") + `]}`},
		{Needle: "For each numbered news item", Reply: `{"items": []}`}})
	args, _ := json.Marshal(map[string]any{"feeds": 1}) // no new_ids
	_ = ids
	if _, err := NewsProcess(context.Background(), fm.env(d, nil), args, jobs.Queue{Pool: d.Pool}); err != nil {
		t.Fatal(err)
	}
	var left, scored int
	d.Pool.QueryRow(context.Background(), "SELECT count(*) FILTER (WHERE relevance IS NULL), count(*) FILTER (WHERE relevance IS NOT NULL) FROM rss_items").Scan(&left, &scored)
	if scored == 0 || scored > 40 {
		t.Errorf("after the retry: %d scored, %d left", scored, left)
	}
}
