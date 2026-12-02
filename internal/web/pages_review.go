package web

// The review queue (/review), ported from dixie/web_review.py: the page and its GET JSON (the queue with its
// counts, one sighting with its document's pages). The POSTs are in pages_review_act.go (/review/s/<id>/act) and
// pages_pagefix.go (/doc/<id>/edit|reread|revert/<idx>); other methods get 405 (notServed).
// Template: webassets/review.html.

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"dixie/internal/analyses"
	"dixie/internal/paths"
	"dixie/webassets"
)

func (s *Server) registerReview() {
	s.Handle("/review", http.HandlerFunc(s.reviewPage))
	s.Handle("/review/queue", http.HandlerFunc(s.reviewQueue))
	s.Handle("/review/s/", http.HandlerFunc(s.reviewOne))
}

var reviewScopes = map[string]string{"unlocated": "NOT s.quote_located", "unplaced": "s.lat IS NULL",
	"both": "(NOT s.quote_located OR s.lat IS NULL)"}

const reviewBase = "FROM sightings s JOIN documents d ON d.id = s.document_id LEFT JOIN collections c ON c.id = d.collection_id"

func (s *Server) reviewPage(w http.ResponseWriter, r *http.Request) {
	if !newsIsGet(r) {
		s.notServed(w, r)
		return
	}
	t := pyLastQ(r, "t", "")
	scope := pyLastQ(r, "scope", "unlocated")
	if reviewScopes[scope] == "" {
		scope = "unlocated"
	}
	start := int64(0)
	if n, ok := pyInt(pyLastQ(r, "s", "")); ok {
		start = max(0, n)
	}
	html := webassets.Get("review.html")
	for _, kv := range [][2]string{{"__STYLE__", webassets.Get("style.css")}, {"__TITLE__", H(s.Title)},
		{"__TOPBAR__", webassets.Get("topbar.html") + s.Nav(t, "Review", "review", "")}, {"__T__", H(t)},
		{"__TOKEN__", pyDumpsC(t, true)}, {"__SCOPE__", pyDumpsC(scope, true)}, {"__START__", strconv.FormatInt(start, 10)},
		{"__RECHECK__", flashHTML(r) + s.reviewRecheckBar(r.Context(), t)}} {
		html = strings.ReplaceAll(html, kv[0], kv[1])
	}
	nwHTML(w, pyCSP, html+webassets.Get("dossierpick.html"))
}

// reviewRecheckTip is the "Re-check quotes" button's tooltip.
const reviewRecheckTip = "Look for each waiting sighting's quote again: first in the stored page text, ignoring case, " +
	"punctuation, hyphenation and lost word spaces; then by reading the page image again with OCR. Sightings whose " +
	"quote is found leave this queue. No sighting's details are changed, and sightings you have reviewed are skipped."

// reviewRecheckBar is the line above the queue with "Re-check quotes" (the sightings-recheck analysis) and its
// last run's result. "" in an area without it.
func (s *Server) reviewRecheckBar(ctx context.Context, t string) string {
	a := analyses.Get("sightings-recheck")
	if a == nil || !a.On(s.Profile.Features) {
		return ""
	}
	status := ""
	if a.Last(ctx, s.Pool) != nil {
		status = s.anRunStatus(ctx, t, a)
	}
	return `<div class="anbar k" id="recheck" data-analysis="` + H(a.ID) + `">` +
		s.anButtonTip(ctx, t, a, "/review", "Re-check quotes", reviewRecheckTip) + ` ` + status + `</div>`
}

// reviewQueue is GET /review/queue: sightings.review_queue ids and review_counts. With order=helper the
// sightings the review helper has looked at come first, likely drops first, then fixes, then the unsure, then
// keeps, each by the helper's confidence; "helper" gives each such sighting's {verdict, confidence}.
func (s *Server) reviewQueue(w http.ResponseWriter, r *http.Request) {
	if !newsIsGet(r) {
		s.notServed(w, r)
		return
	}
	scope := pyLastQ(r, "scope", "unlocated")
	cond := reviewScopes[scope]
	if cond == "" {
		nwBad(w, r, http.StatusBadRequest, "scope must be unlocated, unplaced or both")
		return
	}
	qcond := cond
	if pyLastQ(r, "all", "") != "1" {
		qcond += " AND s.review IS NULL"
	}
	ctx := r.Context()
	helper := s.rhTable(ctx)
	join, order, cols := "", "", ", NULL::text, NULL::real"
	if helper {
		join = " LEFT JOIN review_suggestions rs ON rs.sighting_id = s.id"
		cols = ", rs.verdict, rs.confidence"
		if pyLastQ(r, "order", "") == "helper" {
			order = "CASE rs.verdict WHEN 'drop' THEN 0 WHEN 'fix' THEN 1 WHEN 'unsure' THEN 2 WHEN 'keep' THEN 3 ELSE 4 END, " +
				"rs.confidence DESC NULLS LAST, "
		}
	}
	rows, err := s.Pool.Query(ctx, "SELECT s.id"+cols+" "+reviewBase+join+" WHERE "+qcond+
		" ORDER BY "+order+"(c.name ILIKE 'PURSUE%') DESC, c.name NULLS LAST, s.document_id, s.page_idx NULLS LAST, s.id LIMIT 2000")
	if err != nil {
		anServerErr(w, err)
		return
	}
	ids := []any{}
	hints := grObj{}
	for rows.Next() {
		var id int64
		var verdict *string
		var conf *float32
		if err := rows.Scan(&id, &verdict, &conf); err != nil {
			rows.Close()
			anServerErr(w, err)
			return
		}
		ids = append(ids, id)
		if verdict != nil {
			c := 0.0
			if conf != nil {
				c = float64(int(*conf*100+0.5)) / 100 // real: two places, not 0.8999999761581421
			}
			hints = append(hints, grKV{strconv.FormatInt(id, 10), grObj{{"verdict", *verdict}, {"confidence", c}}})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		anServerErr(w, err)
		return
	}
	crows, err := s.Pool.Query(ctx, "SELECT coalesce(s.review, 'open') AS k, count(*) AS n FROM sightings s WHERE "+cond+
		" GROUP BY 1")
	if err != nil {
		anServerErr(w, err)
		return
	}
	counts := grObj{}
	for crows.Next() {
		var k string
		var n int64
		if err := crows.Scan(&k, &n); err != nil {
			crows.Close()
			anServerErr(w, err)
			return
		}
		counts = append(counts, grKV{k, n})
	}
	crows.Close()
	nwWriteJSON(w, r, http.StatusOK, grObj{{"ids", ids}, {"counts", counts}, {"helper", hints}})
}

// pySuffix is pathlib's Path(p).suffix.
func pySuffix(p string) string {
	name := p[strings.LastIndexByte(p, '/')+1:]
	i := strings.LastIndexByte(name, '.')
	if i <= 0 || i == len(name)-1 {
		return ""
	}
	return name[i:]
}

var reviewImageTypes = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
	".bmp": true, ".tif": true, ".tiff": true}
var reviewVideoTypes = map[string]bool{".mp4": true, ".m4v": true, ".mov": true, ".webm": true, ".mkv": true}

// reviewDocView is pageview.doc_info's "view" and "pages": what the left side shows (from the original file's
// suffix, when the file is still on disk) and the document's pages.
func (s *Server) reviewDocView(ctx context.Context, docID int64) (string, []any, bool, error) {
	var meta []byte
	err := s.Pool.QueryRow(ctx, "SELECT d.meta::text FROM documents d WHERE d.id=$1", docID).Scan(&meta)
	if err != nil {
		return "", nil, false, nil
	}
	rows, err := s.Pool.Query(ctx, "SELECT idx, label FROM doc_pages WHERE document_id=$1 ORDER BY idx", docID)
	if err != nil {
		return "", nil, false, err
	}
	objs, err := pyRowObjs(rows, pyStrTime)
	if err != nil {
		return "", nil, false, err
	}
	pages := []any{}
	for _, o := range objs {
		pages = append(pages, o)
	}
	view := "text"
	var m map[string]any
	if json.Unmarshal(meta, &m) == nil {
		op, _ := m["original_path"].(string)
		lp, _ := m["library_path"].(string)
		if p := paths.ResolveDocFile(lp, op); p != "" {
			{
				switch suf := strings.ToLower(pySuffix(p)); {
				case suf == ".pdf":
					view = "pdf"
				case reviewImageTypes[suf]:
					view = "image"
				case reviewVideoTypes[suf]:
					view = "video"
				}
			}
		}
	}
	return view, pages, true, nil
}

// reviewOne is GET /review/s/<id>: the sighting (s.*, document, collection), its document's view and pages,
// as json.loads(json.dumps(s, default=str)) gives it (timestamps as str()).
func (s *Server) reviewOne(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/review/s/")
	if rest == "helper" { // the review helper's status (under /review/s/ so the Sightings module gates it)
		s.reviewHelperStatus(w, r)
		return
	}
	if n, ok := strings.CutSuffix(rest, "/act"); ok {
		if sid, ok := pyPathInt(n); ok {
			s.reviewActRoute(w, r, sid)
			return
		}
	}
	if n, ok := strings.CutSuffix(rest, "/suggest"); ok {
		if sid, ok := pyPathInt(n); ok {
			s.reviewSuggestRoute(w, r, sid)
			return
		}
	}
	sid, ok := pyPathInt(rest)
	if !ok || !newsIsGet(r) {
		s.notServed(w, r)
		return
	}
	ctx := r.Context()
	rows, err := s.Pool.Query(ctx, "SELECT s.*, d.title AS document, c.name AS collection "+reviewBase+" WHERE s.id=$1", sid)
	if err != nil {
		anServerErr(w, err)
		return
	}
	objs, err := pyRowObjs(rows, pyStrTime)
	if err != nil {
		anServerErr(w, err)
		return
	}
	if len(objs) == 0 {
		nwBad(w, r, http.StatusNotFound, "no sighting "+strconv.FormatInt(sid, 10))
		return
	}
	out := grObj{}
	var docID int64
	for _, kv := range objs[0] {
		switch kv.K {
		case "embedding":
			continue
		case "review_prev", "quote_check":
			if txt, ok := kv.V.(string); ok {
				kv.V = grDecode([]byte(txt))
			}
		case "document_id":
			docID, _ = kv.V.(int64)
		}
		out = append(out, kv)
	}
	view, pages, found, err := s.reviewDocView(ctx, docID)
	if err != nil {
		anServerErr(w, err)
		return
	}
	if !found {
		view, pages = "text", []any{}
	}
	nwWriteJSON(w, r, http.StatusOK, append(out, grKV{"view", view}, grKV{"pages", pages}))
}
