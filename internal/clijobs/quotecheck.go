package clijobs

// Re-checking sighting quotes (`sightings --recheck-quotes [--ocr] [--ocr-all] [--ocr-cached-only] [--docs ids]
// [--limit N] [--ocr-pages N]`, the "Re-check
// sighting quotes" analysis, Review → "Re-check quotes"). A sighting whose quote was not found on its page waits
// in the review queue; most of them are not the model's fault but the locator's or the stored text's: curly
// quotes, hyphenated line breaks, a book whose text lost its word spaces, a passage over a page break, or a scan
// whose stored OCR is debris while the model's quote reads cleanly. The re-check looks again with the better
// locator (internal/quoteloc) in the stored text; with --ocr it then reads the likely pages again with the local
// OCR (Tesseract) and looks in that reading. A quote found there sets quote_located and page_idx and records how
// it was found in quote_check (by: "re-check"); the quote and every other field stay as they are, the stored page
// text and its embeddings too. Sightings a person has reviewed are never touched.
//
// The OCR readings are cached in <workspace>/cache/page-ocr, so a run that stops at its page cap (--ocr-pages)
// continues where it stopped the next time without reading any page twice (--ocr-pages 0: no cap). Every cached
// reading of a sighting's document is consulted too once its likely pages have not held the quote: it costs
// nothing. --ocr-cached-only uses the cached readings alone and reads no page again.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"dixie/internal/docfile"
	"dixie/internal/extract"
	"dixie/internal/quoteloc"
)

// LocalOCRCheck reports whether LocalOCR can run (internal/localocr.Check), set by cmd/dixie with LocalOCR.
var LocalOCRCheck func() error

// recheckDPI is the resolution pages are rendered at for the OCR re-read (Tesseract reads typewriter scans best
// at about 300 dpi).
const recheckDPI = 300

// recheckSmallDoc: a document with at most this many pages is read whole when the quote's page is unknown and
// no page looks like a likely place.
var recheckSmallDoc = 40 // a var so tests can make a short document count as long

// recheckPageImage renders one page of a document's file for OCR (tests replace it).
var recheckPageImage = func(ctx context.Context, path string, idx int) ([]byte, error) {
	if strings.EqualFold(filepath.Ext(path), ".pdf") {
		return pdfPool().RenderPNG(ctx, path, idx, recheckDPI)
	}
	if idx != 0 {
		return nil, fmt.Errorf("an image has one page")
	}
	return os.ReadFile(path)
}

// qlPages is pages as internal/quoteloc takes them.
func qlPages(pages []docPage) []quoteloc.Page {
	out := make([]quoteloc.Page, len(pages))
	for i, p := range pages {
		out[i] = quoteloc.Page{Idx: p.Idx, Text: p.Text}
	}
	return out
}

func round2(f float64) float64 { return math.Round(f*100) / 100 }

// quoteCheck is the quote_check value (jsonb text) for a locate result: {stage, via, score, page, at, by} plus
// extra keys.
func quoteCheck(m quoteloc.Match, found bool, by string, extra map[string]any) *string {
	v := map[string]any{"stage": "none", "at": time.Now().UTC().Format(time.RFC3339), "by": by}
	if found {
		v["stage"], v["score"], v["page"] = m.Stage, round2(m.Score), m.Page
		if m.Via != "" {
			v["via"] = m.Via
		}
	}
	for k, x := range extra {
		v[k] = x
	}
	b, _ := json.Marshal(v)
	s := string(b)
	return &s
}

// RecheckResult is what a re-check found.
type RecheckResult struct {
	Checked  int `json:"checked"`   // unreviewed sightings whose quote was not located, with a quote
	Stored   int `json:"stored"`    // found in the stored text
	OCR      int `json:"ocr"`       // found by reading the page again
	NotFound int `json:"not_found"` // still not found
	Waiting  int `json:"waiting"`   // not read again yet: the run's page cap was reached
	// OCRPages is the pages read by OCR in this run (not from the cache); OCRNote why OCR did not run, if it didn't.
	OCRPages int    `json:"ocr_pages"`
	OCRNote  string `json:"ocr_note,omitempty"`
	// OCRFailed is the pages OCR could not read (an error or a timeout); a later run tries them again.
	OCRFailed int            `json:"ocr_failed"`
	Stages    map[string]int `json:"stages"`
	Samples   []RecheckFound `json:"samples,omitempty"`
}

// RecheckFound is one recovered quote (the first few are kept as samples for the log).
type RecheckFound struct {
	ID    int64   `json:"id"`
	Doc   int64   `json:"doc"`
	Page  int     `json:"page"`
	Stage string  `json:"stage"`
	Score float64 `json:"score"`
	Quote string  `json:"quote"`
}

// Summary is the result in one sentence, as the Review page shows it.
func (r *RecheckResult) Summary(ocr bool) string {
	if r.Checked == 0 {
		return "There were no quotes to re-check: every unreviewed sighting's quote is already found on its page."
	}
	s := fmt.Sprintf("Re-checked %s: %s found in the stored text", plural(r.Checked, "quote"), commaInt(r.Stored))
	if ocr && r.OCRNote == "" {
		s += fmt.Sprintf(", %s found by reading the page again", commaInt(r.OCR))
	}
	s += fmt.Sprintf(", %s still not found.", commaInt(r.NotFound+r.Waiting))
	if r.Waiting > 0 {
		s += fmt.Sprintf(" %s not read again yet; run it again to continue.", plural(r.Waiting, "quote was", "quotes were"))
	}
	if r.OCRFailed > 0 {
		s += fmt.Sprintf(" %s could not be read again (see the job's log).", plural(r.OCRFailed, "page", "pages"))
	}
	if ocr && r.OCRNote != "" {
		s += " " + r.OCRNote
	}
	return s
}

// plural is "1 quote" / "12 quotes" (forms: singular, plural; the plural defaults to singular+"s").
func plural(n int, forms ...string) string {
	pl := forms[0] + "s"
	if len(forms) > 1 {
		pl = forms[1]
	}
	if n == 1 {
		return "1 " + forms[0]
	}
	return commaInt(n) + " " + pl
}

func commaInt(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0 && s[i-1] != '-'; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

type rcSighting struct {
	id, doc int64
	page    *int
	quote   string
}

// RecheckQuotes re-checks the quotes of the unreviewed sightings whose quote was not located: in the stored text,
// then (ocr) in a fresh OCR reading of their likely pages, at most ocrPages pages read per run. limit > 0: only
// that many sightings.
func (e *Env) RecheckQuotes(ctx context.Context, ocr bool, limit, ocrPages int) (*RecheckResult, error) {
	q := "SELECT id, document_id, page_idx, quote FROM sightings WHERE NOT quote_located AND review IS NULL " +
		"AND quote <> ''"
	if len(e.recheckDocs) > 0 { // --docs: only these documents
		ids := make([]string, len(e.recheckDocs))
		for i, d := range e.recheckDocs {
			ids[i] = strconv.FormatInt(d, 10)
		}
		q += " AND document_id IN (" + strings.Join(ids, ",") + ")"
	}
	q += " ORDER BY document_id, id"
	if limit > 0 {
		q += " LIMIT " + strconv.Itoa(limit)
	}
	rows, err := e.Pool.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	var todo []rcSighting
	for rows.Next() {
		var s rcSighting
		var pg *int32
		if err := rows.Scan(&s.id, &s.doc, &pg, &s.quote); err != nil {
			rows.Close()
			return nil, err
		}
		if pg != nil {
			p := int(*pg)
			s.page = &p
		}
		todo = append(todo, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	res := &RecheckResult{Checked: len(todo), Stages: map[string]int{}}
	byDoc := map[int64][]rcSighting{}
	var docs []int64
	for _, s := range todo {
		if byDoc[s.doc] == nil {
			docs = append(docs, s.doc)
		}
		byDoc[s.doc] = append(byDoc[s.doc], s)
	}
	if ocr && !e.recheckCachedOnly && LocalOCR != nil && LocalOCRCheck != nil { // without LocalOCR, OCR runs in the worker (ocrImage)
		if err := LocalOCRCheck(); err != nil {
			res.OCRNote = "The pages were not read again because local OCR (Tesseract) is not installed. System → Models shows what is missing."
		}
	}
	runOCR := ocr && res.OCRNote == ""
	ocrBroken := false // OCR failed on every page it tried: the rest of the run does without
	done := 0
	for di, docID := range docs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if e.Stopped() { // what is left counts as not re-checked; a later run picks it up
			for _, d := range docs[di:] {
				res.Checked -= len(byDoc[d])
			}
			break
		}
		pages, err := e.getPages(ctx, docID)
		if err != nil {
			return nil, err
		}
		qd := quoteloc.NewDoc(qlPages(pages))
		var left []rcSighting
		for _, s := range byDoc[docID] {
			m, ok := qd.Locate(s.quote, s.page)
			if !ok {
				left = append(left, s)
				continue
			}
			if err := e.rcFound(ctx, s, m, "", res); err != nil {
				return nil, err
			}
			res.Stored++
		}
		if len(left) > 0 && runOCR && !ocrBroken {
			rd := &rcReader{e: e, docID: docID, pages: pages, qd: qd}
			for _, s := range left {
				if ocrBroken {
					res.Waiting++ // left for the next run
					continue
				}
				m, ok, status, capped := rd.find(ctx, s, ocrPages, res)
				if res.OCRFailed >= 5 && res.OCRPages == 0 {
					ocrBroken = true
					res.OCRNote = "Reading the pages again stopped because OCR failed on every page it tried; see the job's log."
				}
				if ok {
					if err := e.rcFound(ctx, s, m, "ocr", res); err != nil {
						return nil, err
					}
					res.OCR++
					continue
				}
				if capped {
					res.Waiting++ // left for the next run
					continue
				}
				if err := e.rcNotFound(ctx, s, map[string]any{"ocr": status}); err != nil {
					return nil, err
				}
				res.NotFound++
			}
		} else if ocrBroken {
			res.Waiting += len(left)
		} else {
			status := map[string]any{"read": 0, "why": "not asked"}
			if ocr {
				status["why"] = "OCR unavailable"
			}
			for _, s := range left {
				if err := e.rcNotFound(ctx, s, map[string]any{"ocr": status}); err != nil {
					return nil, err
				}
				res.NotFound++
			}
		}
		done += len(byDoc[docID])
		e.Sayf("re-check: %d of %d quotes checked (%d found in the stored text, %d by reading the page again)",
			done, len(todo), res.Stored, res.OCR)
	}
	return res, nil
}

// rcFound records a found quote: quote_located, the page, quote_check (stage "ocr" with via for an OCR find); the
// quote and every other field are left as they are. Only while nobody has reviewed the sighting.
func (e *Env) rcFound(ctx context.Context, s rcSighting, m quoteloc.Match, stage string, res *RecheckResult) error {
	extra := map[string]any{}
	if s.page == nil {
		extra["was_page"] = nil
	} else if *s.page != m.Page {
		extra["was_page"] = *s.page
	}
	if stage != "" {
		via := m.Stage
		if m.Via != "" {
			via = m.Stage + "/" + m.Via
		}
		m.Stage, m.Via = stage, via
	}
	qc := quoteCheck(m, true, "re-check", extra)
	tag, err := e.Pool.Exec(ctx, "UPDATE sightings SET quote_located=true, page_idx=$2, quote_check=$3::jsonb "+
		"WHERE id=$1 AND review IS NULL AND NOT quote_located", s.id, m.Page, *qc)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	key := m.Stage
	if m.Via != "" {
		key += "/" + m.Via
	}
	res.Stages[key]++
	if len(res.Samples) < 400 {
		res.Samples = append(res.Samples, RecheckFound{s.id, s.doc, m.Page, key, round2(m.Score), Trunc(s.quote, 300)})
	}
	return nil
}

func (e *Env) rcNotFound(ctx context.Context, s rcSighting, extra map[string]any) error {
	_, err := e.Pool.Exec(ctx, "UPDATE sightings SET quote_check=$2::jsonb WHERE id=$1 AND review IS NULL AND NOT quote_located",
		s.id, *quoteCheck(quoteloc.Match{}, false, "re-check", extra))
	return err
}

// rcReader reads one document's pages again by OCR (cached) for the re-check.
type rcReader struct {
	e        *Env
	docID    int64
	pages    []docPage
	qd       *quoteloc.Doc
	path     string // the document's file ("" = none here, or not a PDF or image)
	pathDone bool
	cacheDir string
	ocrText  map[int]string // page idx -> OCR text, this run
	failed   []int          // pages OCR could not read in this run
}

func (r *rcReader) open(ctx context.Context) {
	if r.pathDone {
		return
	}
	r.pathDone = true
	r.ocrText = map[int]string{}
	var raw []byte
	if err := r.e.Pool.QueryRow(ctx, "SELECT meta FROM documents WHERE id=$1", r.docID).Scan(&raw); err != nil {
		return
	}
	ref := docfile.FromJSON(raw)
	p := ref.Find(docfile.Roots(r.e.Workspace))
	suf := extract.Suffix(p)
	if p != "" && (suf == ".pdf" || suf == ".png" || suf == ".jpg" || suf == ".jpeg" || suf == ".webp") {
		r.path = p
	}
	if r.e.Workspace != "" {
		key := ref.SHA256
		if len(key) > 16 {
			key = key[:16]
		}
		if key == "" {
			key = "doc-" + strconv.FormatInt(r.docID, 10)
		}
		r.cacheDir = filepath.Join(r.e.Workspace, "cache", "page-ocr", key)
	}
}

// candidates is the pages to read for s, likeliest first: its page and the pages either side; else the pages
// where the quote's rarer words are; and for a short document, all its pages.
func (r *rcReader) candidates(s rcSighting) []int {
	have := map[int]bool{}
	for _, p := range r.pages {
		have[p.Idx] = true
	}
	var out []int
	add := func(i int) {
		if have[i] {
			have[i] = false
			out = append(out, i)
		}
	}
	if s.page != nil {
		for _, i := range []int{*s.page, *s.page - 1, *s.page + 1} {
			add(i)
		}
		return out
	}
	for _, i := range r.qd.RankPages(s.quote, 3) {
		add(i)
	}
	if len(r.pages) <= recheckSmallDoc || r.e.recheckAllPages {
		for _, p := range r.pages {
			add(p.Idx)
		}
	}
	return out
}

func (r *rcReader) cachePath(idx int) string {
	if r.cacheDir == "" {
		return ""
	}
	return filepath.Join(r.cacheDir, strconv.Itoa(idx)+".txt")
}

// read is page idx's OCR text: this run's, the cache's, or a fresh reading (counted in res.OCRPages).
func (r *rcReader) read(ctx context.Context, idx int, res *RecheckResult) (string, error) {
	if t, ok := r.ocrText[idx]; ok {
		return t, nil
	}
	cp := r.cachePath(idx)
	if cp != "" {
		if b, err := os.ReadFile(cp); err == nil {
			r.ocrText[idx] = string(b)
			return string(b), nil
		}
	}
	img, err := recheckPageImage(ctx, r.path, idx)
	if err != nil {
		r.ocrText[idx] = "" // a page that will not render: nothing to read, not an OCR failure
		return "", nil
	}
	text, err := r.e.ocrImage(ctx, img)
	if err != nil {
		// one page OCR cannot read (a timeout on a huge scan, say): not cached, so a later run tries again
		res.OCRFailed++
		r.e.Sayf("re-check: document %d, page index %d could not be read again: %v", r.docID, idx, err)
		r.ocrText[idx] = ""
		r.failed = append(r.failed, idx)
		return "", err
	}
	res.OCRPages++
	r.ocrText[idx] = text
	if cp != "" {
		if os.MkdirAll(filepath.Dir(cp), 0o755) == nil {
			os.WriteFile(cp, []byte(text), 0o644)
		}
	}
	return text, nil
}

// find reads s's candidate pages one by one (within the page cap) and looks for its quote in what was read so
// far. status is what quote_check records about the reading: {read: pages, pages: which, failed: pages OCR could
// not read, why: when none could be}; capped: the run's page cap stopped the reading before every candidate page
// was read.
func (r *rcReader) find(ctx context.Context, s rcSighting, capPages int, res *RecheckResult) (quoteloc.Match, bool, map[string]any, bool) {
	r.open(ctx)
	if r.path == "" {
		return quoteloc.Match{}, false, map[string]any{"read": 0, "why": "no page images"}, false
	}
	var read []quoteloc.Page
	var failed []int
	for _, idx := range r.candidates(s) {
		if slices.Contains(r.failed, idx) {
			failed = append(failed, idx)
			continue
		}
		if !r.have(idx) {
			if r.e.recheckCachedOnly {
				continue
			}
			if capPages > 0 && res.OCRPages >= capPages {
				return quoteloc.Match{}, false, nil, true
			}
		}
		text, err := r.read(ctx, idx, res)
		if err != nil {
			failed = append(failed, idx)
			continue
		}
		read = append(read, quoteloc.Page{Idx: idx, Text: text})
		sort.Slice(read, func(i, j int) bool { return read[i].Idx < read[j].Idx })
		if m, ok := quoteloc.Locate(read, s.quote, s.page); ok {
			return m, true, nil, false
		}
	}
	// the document's other cached readings (free): a quote whose page was misjudged, or a table read across
	if more := r.cachedPages(read, failed); len(more) > 0 {
		for _, idx := range more {
			if text, err := r.read(ctx, idx, res); err == nil {
				read = append(read, quoteloc.Page{Idx: idx, Text: text})
			}
		}
		sort.Slice(read, func(i, j int) bool { return read[i].Idx < read[j].Idx })
		if m, ok := quoteloc.Locate(read, s.quote, s.page); ok {
			return m, true, nil, false
		}
	}
	idxs := make([]int, len(read))
	for i, p := range read {
		idxs[i] = p.Idx
	}
	st := map[string]any{"read": len(read), "pages": idxs}
	if len(failed) > 0 {
		st["failed"] = failed
	}
	return quoteloc.Match{}, false, st, false
}

// cachedPages is the pages of the document with a cached reading (or read in this run) that are not in read nor
// in failed, in page order.
func (r *rcReader) cachedPages(read []quoteloc.Page, failed []int) []int {
	skip := map[int]bool{}
	for _, p := range read {
		skip[p.Idx] = true
	}
	for _, i := range failed {
		skip[i] = true
	}
	for _, i := range r.failed {
		skip[i] = true
	}
	have := map[int]bool{}
	for _, p := range r.pages {
		have[p.Idx] = true
	}
	var out []int
	add := func(i int) {
		if have[i] && !skip[i] {
			skip[i] = true
			out = append(out, i)
		}
	}
	for i := range r.ocrText {
		add(i)
	}
	if r.cacheDir != "" {
		if ents, err := os.ReadDir(r.cacheDir); err == nil {
			for _, en := range ents {
				if i, err := strconv.Atoi(strings.TrimSuffix(en.Name(), ".txt")); err == nil && strings.HasSuffix(en.Name(), ".txt") {
					add(i)
				}
			}
		}
	}
	sort.Ints(out)
	return out
}

// have: page idx has been read already (this run or an earlier one), so reading it costs nothing.
func (r *rcReader) have(idx int) bool {
	if _, ok := r.ocrText[idx]; ok {
		return true
	}
	return r.cachePath(idx) != "" && fileExists(r.cachePath(idx))
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// runRecheckQuotes is `sightings --recheck-quotes`.
func runRecheckQuotes(ctx context.Context, env *Env, a Args) (any, error) {
	ocr := a.Bool("ocr") || a.Bool("ocr_all") || a.Bool("ocr_cached_only")
	// --ocr-all reads every page of a sighting's document when its likely pages don't hold the quote (long scanned
	// files whose page is unknown); without it, only documents of up to recheckSmallDoc pages are read in full
	env.recheckAllPages = a.Bool("ocr_all")
	env.recheckCachedOnly = a.Bool("ocr_cached_only")
	env.recheckDocs = nil
	for _, f := range strings.Split(a.Str("docs"), ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		n, err := strconv.ParseInt(f, 10, 64)
		if err != nil || n <= 0 {
			return nil, valueError("--docs takes document numbers separated by commas, not %q", f)
		}
		env.recheckDocs = append(env.recheckDocs, n)
	}
	res, err := env.RecheckQuotes(ctx, ocr, a.Int("limit"), a.Int("ocr_pages"))
	if err != nil {
		return nil, err
	}
	for _, f := range res.Samples[:min(len(res.Samples), 10)] {
		env.Sayf("  found sighting %d (document %d, page index %d) by %s, score %.2f: %s", f.ID, f.Doc, f.Page, f.Stage,
			f.Score, Trunc(f.Quote, 120))
	}
	if res.OCRPages > 0 {
		env.Sayf("re-check: %s read again by OCR in this run", plural(res.OCRPages, "page"))
	}
	env.Sayf("%s", res.Summary(ocr))
	b, _ := json.Marshal(res)
	var out map[string]any
	json.Unmarshal(b, &out)
	out["summary"] = res.Summary(ocr)
	return out, nil
}
