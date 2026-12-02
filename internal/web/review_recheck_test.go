package web

// Review → "Re-check quotes": the button (with its tooltip) queues the sightings-recheck analysis, the page shows
// the run while it is queued and its result when it is done, and a sighting's quote_check reaches the page.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestReviewRecheckQuotes(t *testing.T) {
	_, pool, ts := anFixture(t, "sightings", "uap-stats", "sky")
	ctx := context.Background()
	page := startGet(t, ts, "/review?t=tok")
	if !strings.Contains(page, `data-analysis="sightings-recheck"`) || !strings.Contains(page, `>Re-check quotes</button>`) ||
		!strings.Contains(page, `title="Look for each waiting sighting&#x27;s quote again`) ||
		!strings.Contains(page, "No sighting&#x27;s details are changed, and sightings you have reviewed are skipped.") {
		t.Fatalf("no Re-check quotes button with its tooltip:\n%s", reviewRecheckLine(page))
	}
	for _, tag := range untipped(reviewRecheckLine(page)) {
		t.Errorf("control without a tooltip: %s", tag)
	}
	code, loc := anPost(t, ts, "/system/analyses", url.Values{"do": {"run"}, "id": {"sightings-recheck"}, "back": {"/review"}}, true)
	if code != 303 || !strings.HasPrefix(loc, "/review?") || !strings.Contains(loc, "Re-check sighting quotes queued (job ") {
		t.Fatalf("run: %d %s", code, loc)
	}
	js := anJobs(t, pool)
	if len(js) != 1 || strings.Join(js[0].Argv, " ") != "sightings --recheck-quotes --ocr" || js[0].Analysis != "sightings-recheck" {
		t.Fatalf("queued %+v", js)
	}
	page = startGet(t, ts, "/review?t=tok&flash="+url.QueryEscape(loc[strings.Index(loc, "flash=")+6:]))
	if line := reviewRecheckLine(page); !strings.Contains(line, "Running…") || !strings.Contains(line, "queued") {
		t.Errorf("while queued: %s", line)
	}
	if !strings.Contains(page, `class="flash" role="status">Re-check sighting quotes queued`) {
		t.Errorf("no flash after queuing")
	}
	sum := "Re-checked 446 quotes: 224 found in the stored text, 150 found by reading the page again, 72 still not found."
	res, _ := json.Marshal(map[string]any{"summary": sum})
	if _, err := pool.Exec(ctx, "UPDATE jobs SET status='done', started_at=now(), finished_at=now(), result=$1::jsonb", string(res)); err != nil {
		t.Fatal(err)
	}
	line := reviewRecheckLine(startGet(t, ts, "/review?t=tok"))
	if !strings.Contains(line, sum) || !strings.Contains(line, `>Re-check quotes</button>`) {
		t.Errorf("after the run: %s", line)
	}
}

// reviewRecheckLine is the Re-check quotes line of the Review page.
func reviewRecheckLine(page string) string {
	i := strings.Index(page, `<div class="anbar k" id="recheck"`)
	if i < 0 {
		return ""
	}
	j := strings.Index(page[i:], "</div>")
	return page[i : i+j]
}

func TestReviewSightingQuoteCheck(t *testing.T) {
	_, pool, ts := anFixture(t, "sightings")
	ctx := context.Background()
	for _, q := range []string{
		"INSERT INTO documents(id, title, source, tags, kind, meta) VALUES (900, 'A scan', 'scan', '{}', 'pdf', '{}')",
		"INSERT INTO doc_pages(document_id, idx, label, text) VALUES (900, 0, '1', 'debris')",
		`INSERT INTO sightings(id, document_id, page_idx, summary, quote, quote_located, quote_check, sensors) VALUES
			(901, 900, 0, 'x', 'a light', false, '{"stage": "none", "by": "re-check", "ocr": {"read": 3}}', '{}')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	resp, err := http.Get(ts.URL + "/review/s/901?t=tok")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got struct {
		QuoteCheck struct {
			Stage, By string
			OCR       struct{ Read int } `json:"ocr"`
		} `json:"quote_check"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.QuoteCheck.Stage != "none" || got.QuoteCheck.By != "re-check" || got.QuoteCheck.OCR.Read != 3 {
		t.Errorf("quote_check %+v", got.QuoteCheck)
	}
	page := startGet(t, ts, "/review?t=tok")
	if !strings.Contains(page, "The quote was not found in the stored text or by reading the page again.") {
		t.Error("the page lacks the note for a quote the re-check did not find")
	}
}
