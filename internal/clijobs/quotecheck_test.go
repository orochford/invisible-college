package clijobs

// The sighting quote re-check (quotecheck.go) against a throwaway database: what it finds in the stored text,
// what it finds only by reading the page image again (a fake OCR), what it leaves alone, and that a second run
// changes nothing.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	rcPage0 = "Report 1. On 4 May the patrolman saw a “silver disc” hovering over the water tower for ten min-\nutes."
	rcPage1 = "The object was described as consistingofdarkgraystationarytopand a rotating lower part."
	rcPage2 = "Witnesses said the craft rose slowly above the trees and then"
	rcPage3 = "shot away to the north at great speed.\nUnrelated text about the county budget."
	// a scan whose stored text is OCR debris; the fake OCR reads it cleanly
	rcScan0    = "sudden dis 3 appearance i page 20 tbe 0bj ct w s s en ov r tbe h1lls ; . 7"
	rcScan1    = "lorem ipsum 4 . , ii"
	rcScanOCR0 = "The object was seen over the hills by two farmers, who said it glowed orange and made no sound."
)

// rcSeed makes a book (doc 1, stored text good enough) and a scanned PDF (doc 2, debris; its file in the
// workspace), and the sightings to re-check.
func rcSeed(t *testing.T, d *tdb) {
	t.Helper()
	pdf := filepath.Join(d.WS, "scan.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4 fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(map[string]any{"original_path": pdf, "sha256": "abc123"})
	d.exec(t, `INSERT INTO documents(id, title, source, tags, kind, meta) VALUES
		(1, 'A book', 'book', '{}', 'pdf', '{}'), (2, 'A scan', 'scan', '{}', 'pdf', $1), (3, 'A web page', 'web', '{}', 'web', '{}')`, string(meta))
	d.exec(t, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES (1, 0, '1', $1), (1, 1, '2', $2), (1, 2, '3', $3),
		(1, 3, '4', $4), (2, 0, '1', $5), (2, 1, '2', $6), (3, 0, '1', 'Nothing about any disc.')`,
		rcPage0, rcPage1, rcPage2, rcPage3, rcScan0, rcScan1)
	ins := func(id, doc int, page any, quote string, located bool, review any) {
		d.exec(t, `INSERT INTO sightings(id, document_id, page_idx, summary, quote, quote_located, review, sensors)
			VALUES ($1, $2, $3, 'a sighting', $4, $5, $6, '{}')`, id, doc, page, quote, located, review)
	}
	ins(1, 1, 0, `the patrolman saw a "silver disc" hovering over the water tower for ten minutes`, false, nil) // normalised
	ins(2, 1, nil, "consisting of dark gray stationary top and a rotating lower part", false, nil)              // squashed
	ins(3, 1, 2, "the craft rose slowly above the trees and then shot away to the north", false, nil)           // page break
	ins(4, 2, 0, "The object was seen over the hills by two farmers, who said it glowed orange", false, nil)    // OCR
	ins(5, 2, nil, "a green triangle crossed the highway at noon while the traffic stopped", false, nil)        // nowhere
	ins(6, 1, 0, `the patrolman saw a "silver disc" hovering over the water tower`, false, "ok")                // reviewed
	ins(7, 1, 0, "Report 1.", true, nil)                                                                        // already found
	ins(8, 3, 0, "a large silver disc hovered over the town hall for an hour", false, nil)                      // no images
	ins(9, 1, 0, "", false, nil)                                                                                // no quote
}

type rcFakeOCR struct {
	reads []string
	fail  bool
}

func (f *rcFakeOCR) install(t *testing.T) {
	t.Helper()
	oldOCR, oldCheck, oldImg := LocalOCR, LocalOCRCheck, recheckPageImage
	t.Cleanup(func() { LocalOCR, LocalOCRCheck, recheckPageImage = oldOCR, oldCheck, oldImg })
	recheckPageImage = func(ctx context.Context, path string, idx int) ([]byte, error) {
		if !strings.HasSuffix(path, "scan.pdf") {
			t.Errorf("rendered %s", path)
		}
		return []byte("page:" + string(rune('0'+idx))), nil
	}
	LocalOCR = func(ctx context.Context, img []byte) (string, error) {
		if f.fail {
			return "", errors.New("tesseract crashed")
		}
		f.reads = append(f.reads, string(img))
		if string(img) == "page:0" {
			return rcScanOCR0, nil
		}
		return "a page about something else entirely", nil
	}
	LocalOCRCheck = func() error { return nil }
}

type rcRow struct {
	Located bool
	Page    *int
	Quote   string
	Check   map[string]any
}

func rcRows(t *testing.T, d *tdb) map[int]rcRow {
	t.Helper()
	rows, err := d.Pool.Query(context.Background(), "SELECT id, quote_located, page_idx, quote, coalesce(quote_check::text, 'null') FROM sightings")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int]rcRow{}
	for rows.Next() {
		var id int
		var r rcRow
		var qc string
		if err := rows.Scan(&id, &r.Located, &r.Page, &r.Quote, &qc); err != nil {
			t.Fatal(err)
		}
		json.Unmarshal([]byte(qc), &r.Check)
		out[id] = r
	}
	return out
}

func TestRecheckQuotesStoredTextOnly(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	rcSeed(t, d)
	(&rcFakeOCR{}).install(t)
	env := &Env{Pool: d.Pool, Workspace: d.WS}
	before := rcRows(t, d)
	res, err := env.RecheckQuotes(ctx, false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Checked != 6 || res.Stored != 3 || res.OCR != 0 || res.NotFound != 3 || res.Waiting != 0 {
		t.Fatalf("result %+v", res)
	}
	if got, want := res.Summary(false), "Re-checked 6 quotes: 3 found in the stored text, 3 still not found."; got != want {
		t.Errorf("summary %q, want %q", got, want)
	}
	rows := rcRows(t, d)
	for id, want := range map[int]struct {
		stage, via string
		page       int
	}{1: {"normalised", "", 0}, 2: {"squashed", "", 1}, 3: {"pagebreak", "normalised", 2}} {
		r := rows[id]
		if !r.Located || r.Page == nil || *r.Page != want.page || r.Check["stage"] != want.stage || r.Check["by"] != "re-check" ||
			(want.via != "" && r.Check["via"] != want.via) || r.Check["at"] == nil || r.Check["page"] != float64(want.page) {
			t.Errorf("sighting %d: %+v (page %v), want %+v", id, r, r.Page, want)
		}
		if r.Quote != before[id].Quote {
			t.Errorf("sighting %d: the quote changed to %q", id, r.Quote)
		}
	}
	if _, ok := rows[2].Check["was_page"]; !ok {
		t.Errorf("sighting 2 had no page: was_page should record that: %v", rows[2].Check)
	}
	// not found: recorded as re-checked, nothing else changed
	for _, id := range []int{4, 5, 8} {
		r := rows[id]
		if r.Located || r.Check["stage"] != "none" || r.Check["by"] != "re-check" {
			t.Errorf("sighting %d: %+v", id, r)
		}
	}
	// reviewed, already located and quote-less sightings are left exactly as they were
	for _, id := range []int{6, 7, 9} {
		if r := rows[id]; r.Check != nil || r.Located != before[id].Located {
			t.Errorf("sighting %d was touched: %+v", id, r)
		}
	}
	// idempotent: a second run finds nothing more and changes nothing it found
	res2, err := env.RecheckQuotes(ctx, false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Checked != 3 || res2.Stored != 0 || res2.NotFound != 3 {
		t.Errorf("second run %+v", res2)
	}
	again := rcRows(t, d)
	for _, id := range []int{1, 2, 3} {
		if again[id].Check["at"] != rows[id].Check["at"] {
			t.Errorf("sighting %d was re-written by the second run", id)
		}
	}
}

func TestRecheckQuotesOCR(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	rcSeed(t, d)
	f := &rcFakeOCR{}
	f.install(t)
	env := &Env{Pool: d.Pool, Workspace: d.WS}
	res, err := env.RecheckQuotes(ctx, true, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Checked != 6 || res.Stored != 3 || res.OCR != 1 || res.NotFound != 2 || res.Waiting != 0 {
		t.Fatalf("result %+v", res)
	}
	want := "Re-checked 6 quotes: 3 found in the stored text, 1 found by reading the page again, 2 still not found."
	if got := res.Summary(true); got != want {
		t.Errorf("summary %q, want %q", got, want)
	}
	rows := rcRows(t, d)
	r := rows[4]
	if !r.Located || *r.Page != 0 || r.Check["stage"] != "ocr" || r.Check["via"] != "exact" || r.Check["by"] != "re-check" {
		t.Errorf("sighting 4: %+v", r)
	}
	// sighting 5 has no page: the scan is short, so both its pages were read; the web page has no images
	ocr5, _ := rows[5].Check["ocr"].(map[string]any)
	if rows[5].Located || ocr5["read"] != float64(2) {
		t.Errorf("sighting 5: %+v", rows[5])
	}
	ocr8, _ := rows[8].Check["ocr"].(map[string]any)
	if rows[8].Located || ocr8["why"] != "no page images" {
		t.Errorf("sighting 8: %+v", rows[8])
	}
	// every page read once, then cached: a second run reads nothing again
	if res.OCRPages != 2 || len(f.reads) != 2 {
		t.Errorf("pages read %d (%v)", res.OCRPages, f.reads)
	}
	if _, err := os.Stat(filepath.Join(d.WS, "cache", "page-ocr", "abc123", "0.txt")); err != nil {
		t.Errorf("no cached reading: %v", err)
	}
	res2, err := env.RecheckQuotes(ctx, true, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res2.OCRPages != 0 || len(f.reads) != 2 || res2.Checked != 2 || res2.NotFound != 2 {
		t.Errorf("second run %+v, reads %v", res2, f.reads)
	}
	// the stored page text is not changed by the reading
	var text string
	d.Pool.QueryRow(ctx, "SELECT text FROM doc_pages WHERE document_id=2 AND idx=0").Scan(&text)
	if text != rcScan0 {
		t.Errorf("stored text changed: %q", text)
	}
}

func TestRecheckQuotesPageCapResumes(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	rcSeed(t, d)
	f := &rcFakeOCR{}
	f.install(t)
	env := &Env{Pool: d.Pool, Workspace: d.WS}
	// one page per run: sighting 4 (page 0, then 1) needs one, sighting 5 then waits
	res, err := env.RecheckQuotes(ctx, true, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.OCR != 1 || res.Waiting != 1 || res.OCRPages != 1 {
		t.Fatalf("first run %+v", res)
	}
	if s := res.Summary(true); !strings.Contains(s, "1 quote was not read again yet; run it again to continue.") {
		t.Errorf("summary %q", s)
	}
	if r := rcRows(t, d)[5]; r.Check != nil {
		t.Errorf("a waiting sighting was marked: %+v", r)
	}
	res, err = env.RecheckQuotes(ctx, true, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Waiting != 0 || res.OCRPages != 1 || len(f.reads) != 2 {
		t.Errorf("second run %+v, reads %v", res, f.reads)
	}
}

func TestRecheckQuotesOCRFailureOrMissing(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	rcSeed(t, d)
	f := &rcFakeOCR{fail: true}
	f.install(t)
	LocalOCRCheck = func() error { return errors.New("no tesseract") }
	env := &Env{Pool: d.Pool, Workspace: d.WS}
	res, err := env.RecheckQuotes(ctx, true, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.OCR != 0 || res.NotFound != 3 || !strings.Contains(res.Summary(true), "local OCR (Tesseract) is not installed") ||
		strings.Contains(res.Summary(true), "by reading the page again") {
		t.Errorf("OCR missing: %+v %q", res, res.Summary(true))
	}
	// OCR present but failing on the pages: each page is tried once per run, not cached, and recorded as failed
	LocalOCRCheck = func() error { return nil }
	res, err = env.RecheckQuotes(ctx, true, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.OCR != 0 || res.Waiting != 0 || res.NotFound != 3 || res.OCRFailed != 2 ||
		!strings.HasSuffix(res.Summary(true), "found by reading the page again, 3 still not found. 2 pages could not be read again (see the job's log).") {
		t.Errorf("OCR failing: %+v %q", res, res.Summary(true))
	}
	if ocr, _ := rcRows(t, d)[5].Check["ocr"].(map[string]any); ocr["read"] != float64(0) || len(ocr["failed"].([]any)) != 2 {
		t.Errorf("sighting 5: %v", ocr)
	}
	// once OCR works again, the next run reads those pages
	f.fail = false
	res, err = env.RecheckQuotes(ctx, true, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.OCR != 1 || res.OCRFailed != 0 {
		t.Errorf("after OCR recovers: %+v", res)
	}
}

func TestRecheckQuotesCommand(t *testing.T) {
	d := newDB(t)
	rcSeed(t, d)
	(&rcFakeOCR{}).install(t)
	env := &Env{Pool: d.Pool, Workspace: d.WS}
	out, err := Run(context.Background(), env, []string{"sightings", "--recheck-quotes", "--limit", "2"})
	if err != nil {
		t.Fatal(err)
	}
	if out["summary"] != "Re-checked 2 quotes: 2 found in the stored text, 0 still not found." {
		t.Errorf("summary %v", out["summary"])
	}
}

// The extraction records how it found each quote, and keeps a loosely matched quote as the model wrote it.
func TestExtractionRecordsQuoteCheck(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	d.exec(t, `INSERT INTO documents(id, title, source, tags, kind, meta) VALUES (1, 'Memo', 'm', '{}', 'pdf', '{}')`)
	d.exec(t, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES (1, 0, '1', $1)`,
		"On 2 July 1947 the rancher found debris consistingofrubberstripstinfoilandtoughpaper scattered over a wide area of the pasture, "+
			"and the sheriff was told the next morning about it.")
	reply, _ := json.Marshal(map[string]any{"sightings": []any{
		map[string]any{"date": "1947-07-02", "location": "the ranch", "summary": "A rancher found debris.", "page": "1",
			"quote": "found debris consisting of rubber strips, tinfoil and tough paper"},
		map[string]any{"date": "1947-07-03", "location": "the sheriff's office", "summary": "The sheriff was told.", "page": "1",
			"quote": "the sheriff was told the next morning"},
	}})
	fm := newFakeModel(t, d, []canned{{Needle: "rancher", Reply: string(reply)}})
	env := fm.env(d, nil)
	if _, _, _, err := env.extractDocument(ctx, 1, "small", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	rows, err := d.Pool.Query(ctx, "SELECT quote, quote_located, quote_check->>'stage', quote_check->>'by' FROM sightings ORDER BY date")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got [][4]any
	for rows.Next() {
		var q, stage, by string
		var loc bool
		rows.Scan(&q, &loc, &stage, &by)
		got = append(got, [4]any{q, loc, stage, by})
	}
	want := [][4]any{
		{"found debris consisting of rubber strips, tinfoil and tough paper", true, "squashed", "extraction"},
		{"the sheriff was told the next morning", true, "exact", "extraction"},
	}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("rows %v, want %v", got, want)
	}
}

// --ocr-all reads every page of a long document whose likely pages don't hold the quote; without it a long
// document is read only on its likely pages.
func TestRecheckQuotesOCRAll(t *testing.T) {
	ctx := context.Background()
	old := recheckSmallDoc
	recheckSmallDoc = 1 // the 2-page scan now counts as long
	t.Cleanup(func() { recheckSmallDoc = old })
	read := func(all bool) float64 {
		d := newDB(t)
		rcSeed(t, d)
		f := &rcFakeOCR{}
		f.install(t)
		env := &Env{Pool: d.Pool, Workspace: d.WS, recheckAllPages: all}
		if _, err := env.RecheckQuotes(ctx, true, 0, 0); err != nil {
			t.Fatal(err)
		}
		ocr5, _ := rcRows(t, d)[5].Check["ocr"].(map[string]any)
		n, _ := ocr5["read"].(float64)
		return n
	}
	if n := read(false); n >= 2 {
		t.Errorf("without --ocr-all a long document was read in full: %v pages", n)
	}
	if n := read(true); n != 2 {
		t.Errorf("with --ocr-all: %v pages read, want 2", n)
	}
}

func TestRecheckQuotesCachedOnly(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	rcSeed(t, d)
	// a table row the model read across, on the scan's second page; the cached reading has it column by column
	d.exec(t, `INSERT INTO sightings(id, document_id, page_idx, summary, quote, quote_located, review, sensors)
		VALUES (10, 2, NULL, 'a sighting', 'Observer''s Name D. A. Houser Occupation Railroad Employee Observed from Ground', false, NULL, '{}')`)
	dir := filepath.Join(d.WS, "cache", "page-ocr", "abc123")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	table := "Observer's Name\nF. Jo Smith\nL. D. Jamison\nD. A. Houser\nR. K. Moore\nJ. P. Wells\nC. E. Dunn\nOccupation\n" +
		"Farmer\nHousewife\nPolice Officer\nRailroad Employee\nPilot\nStudent\nObserved from\nAir\nGround\nGround\nAutomobile\n"
	if err := os.WriteFile(filepath.Join(dir, "1.txt"), []byte(table), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &rcFakeOCR{}
	f.install(t)
	env := &Env{Pool: d.Pool, Workspace: d.WS, recheckCachedOnly: true}
	res, err := env.RecheckQuotes(ctx, true, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.reads) != 0 || res.OCRPages != 0 {
		t.Fatalf("pages were read by OCR with cached readings only: %v", f.reads)
	}
	rows := rcRows(t, d)
	if r := rows[10]; !r.Located || *r.Page != 1 || r.Check["stage"] != "ocr" || r.Check["via"] != "words" {
		t.Errorf("sighting 10: %+v", r)
	}
	// sighting 4's page 0 has no cached reading: not found, not read
	if r := rows[4]; r.Located {
		t.Errorf("sighting 4: %+v", r)
	}
	if res.OCR != 1 || res.Waiting != 0 {
		t.Errorf("result %+v", res)
	}
}
