package web

// The document reader (/doc/<id>), ported from dixie/webui.py (doc, page_png, page_text, page_boxes, doc_find,
// doc_file, doc_frame), dixie/pageview.py (doc_info, page_payload, find_pages, the page template), the side
// panel's JSON from dixie/web_crossref.py (/doc/<id>/xref/<idx>, /atlas/sky/<id>), dixie/web_pagelinks.py
// (/doc/<id>/entities/<idx>) and the GET of dixie/web_annotations.py (/doc/<id>/annotations).
// Template: webassets/reader.html (pageview.DOC).
//
// What needs Python goes to the worker: a PDF page not yet in the page cache is rendered there (POST /render,
// PyMuPDF; the JPEG lands in ~/.cache/dixie/pages, which Go then serves), quote boxes on a PDF's text layer
// (POST /boxes), and the "Report family" neighbours (POST /family-neighbours, the saved scikit-learn model).
// Cached pages are served by Go directly, so they are byte-identical with what Python serves.
//
// Files are served only when they are recorded in the document's metadata (original_path, frames), exist, and
// resolve (symlinks followed) inside one of the allowed roots (readerRoots). Everything else under /doc/ is
// 404 (405 for another method). The writes (page edits, annotations) are in pages_pagefix.go and
// pages_annotations.go; the chat and notes in pages_chat.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	"dixie/webassets"
	"dixie/internal/paths"
)

func (s *Server) registerReader() {
	s.Handle("/doc/", http.HandlerFunc(s.readerRoute))
	s.Handle("/atlas/sky/", http.HandlerFunc(s.atlasSky))
}

var (
	rdImageTypes = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
		".webp": "image/webp", ".bmp": "image/bmp", ".tif": "image/tiff", ".tiff": "image/tiff"}
	rdVideoTypes = map[string]string{".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/quicktime", ".webm": "video/webm",
		".mkv": "video/x-matroska"}
	rdDPI = []int{96, 144, 200, 300}
)

// readerRoute dispatches /doc/<id>[/...]; anything else is 404, or 405 for another method.
func (s *Server) readerRoute(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/doc/"), "/")
	if s.readerWrite(w, r, parts) {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	id, ok := pyPathInt(parts[0])
	if !ok {
		s.notServed(w, r)
		return
	}
	arg := func() (int64, bool) {
		if len(parts) != 3 {
			return 0, false
		}
		return pyPathInt(parts[2])
	}
	switch {
	case len(parts) == 1:
		s.readerPage(w, r, id)
		return
	case len(parts) == 2 && parts[1] == "find":
		s.readerFind(w, r, id)
		return
	case len(parts) == 2 && parts[1] == "file":
		s.readerFile(w, r, id)
		return
	case len(parts) == 2 && parts[1] == "annotations":
		s.readerAnnotations(w, r, id)
		return
	case len(parts) == 3 && parts[1] == "page" && strings.HasSuffix(parts[2], ".jpg"):
		if idx, ok := pyPathInt(strings.TrimSuffix(parts[2], ".jpg")); ok {
			s.readerImage(w, r, id, idx)
			return
		}
	case len(parts) == 3:
		if n, ok := arg(); ok {
			switch parts[1] {
			case "text":
				s.readerText(w, r, id, n)
				return
			case "boxes":
				s.readerBoxes(w, r, id, n)
				return
			case "frame":
				s.readerFrame(w, r, id, n)
				return
			case "xref":
				s.readerXref(w, r, id, n)
				return
			case "entities":
				s.readerEntities(w, r, id, n)
				return
			}
		}
	}
	s.notServed(w, r)
}

// readerWrite serves the reader's writes: page edits (pages_pagefix.go) and annotations
// (pages_annotations.go). false: not one of those paths.
func (s *Server) readerWrite(w http.ResponseWriter, r *http.Request, parts []string) bool {
	id, ok := pyPathInt(parts[0])
	if !ok || len(parts) < 2 {
		return false
	}
	post := r.Method == http.MethodPost
	switch {
	case len(parts) == 2 && (parts[1] == "graph" || parts[1] == "sightings"):
		if !post {
			fxMethodNotAllowed(w, "POST")
		} else {
			s.rdDocJob(w, r, id, parts[1])
		}
		return true
	case len(parts) == 3 && (parts[1] == "edit" || parts[1] == "reread" || parts[1] == "revert"):
		idx, ok := pyPathInt(parts[2])
		if !ok {
			return false
		}
		s.pageFix(w, r, parts[1], id, idx)
		return true
	case len(parts) == 2 && parts[1] == "relink":
		if !post {
			fxMethodNotAllowed(w, "POST")
		} else {
			s.readerRelink(w, r, id)
		}
		return true
	case len(parts) == 2 && parts[1] == "annotations" && !newsIsGet(r):
		if !post {
			fxMethodNotAllowed(w, "GET, HEAD, POST")
		} else {
			s.annotationCreate(w, r, id)
		}
		return true
	case len(parts) == 3 && parts[1] == "annotations":
		aid, ok := pyPathInt(parts[2])
		if !ok {
			return false
		}
		if !post {
			fxMethodNotAllowed(w, "POST")
		} else {
			s.annotationUpdate(w, r, id, aid)
		}
		return true
	case len(parts) == 4 && parts[1] == "annotations" && parts[3] == "delete":
		aid, ok := pyPathInt(parts[2])
		if !ok {
			return false
		}
		if !post {
			fxMethodNotAllowed(w, "POST")
		} else {
			s.annotationDelete(w, r, id, aid)
		}
		return true
	}
	return false
}

// rdPlain is Starlette's PlainTextResponse(msg, code): no trailing newline, unlike http.Error.
func rdPlain(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	w.Write([]byte(msg))
}

func rdFail(w http.ResponseWriter, err error) {
	log.Printf("reader: %v", err)
	rdPlain(w, http.StatusInternalServerError, "Internal Server Error")
}

// ── files on disk ──────────────────────────────────────────────────────────────────────────────────────

// readerRoots are the folders the reader may serve files from: the profile's workspace and the folders the
// worker container mounts (the workspaces, the old upload folder), plus DIXIE_FILE_ROOTS (":"-separated).
func (s *Server) readerRoots() []string {
	home, _ := os.UserHomeDir()
	roots := []string{s.Profile.Workspace, paths.Library()}
	if home != "" && !paths.AppLayout() {
		roots = append(roots, filepath.Join(home, "dixie-workspace"), filepath.Join(home, "dixie-osint-workspace"),
			filepath.Join(home, "dixie", "uploads"))
	}
	roots = append(roots, filepath.SplitList(os.Getenv("DIXIE_FILE_ROOTS"))...)
	var out []string
	for _, r := range roots {
		if r == "" {
			continue
		}
		if real, err := filepath.EvalSymlinks(r); err == nil {
			out = append(out, real)
		}
	}
	return out
}

// rdAllowedFile is Path(p).is_file() (symlinks followed) for a file whose real path lies under a root.
func rdAllowedFile(p string, roots []string) bool {
	if p == "" || !filepath.IsAbs(p) {
		return false
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return false
	}
	st, err := os.Stat(real)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	for _, root := range roots {
		// filepath.Rel's separator is the OS's: on Windows an outside file is `..\x`, not `../x`
		if rel, err := filepath.Rel(root, real); err == nil && !filepath.IsAbs(rel) && rel != ".." &&
			!strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// rdMeta is a document's meta as Python's json.loads gives it (key order kept, numbers as json.Number).
type rdMeta struct{ o grObj }

func rdParseMeta(b []byte) rdMeta {
	if o, ok := grDecode(b).(grObj); ok {
		return rdMeta{o}
	}
	return rdMeta{}
}

func (m rdMeta) str(k string) string {
	v, _ := m.o.get(k).(string)
	return v
}

// truthy is Python's bool() of a decoded JSON value.
func rdTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case grObj:
		return len(x) > 0
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	}
	return true
}

// sourceFile is pageview.source_file: meta.original_path when it is a file (and, here, under a root).
func (s *Server) rdSourceFile(m rdMeta, roots []string) string {
	if p := paths.ResolveDocFile(m.str("library_path"), m.str("original_path")); p != "" && rdAllowedFile(p, roots) {
		return p
	}
	return ""
}

func (s *Server) rdFrames(m rdMeta, roots []string) []string {
	var out []string
	rel, _ := m.o.get("library_frames").([]any)
	if fs, ok := m.o.get("frames").([]any); ok {
		for i, f := range fs {
			p, _ := f.(string)
			var lp string
			if i < len(rel) {
				lp, _ = rel[i].(string)
			}
			if p = paths.ResolveDocFile(lp, p); p != "" && rdAllowedFile(p, roots) {
				out = append(out, p)
			}
		}
	}
	return out
}

func rdViewKind(path string) string {
	if path == "" {
		return "text"
	}
	ext := strings.ToLower(filepath.Ext(path))
	switch {
	case ext == ".pdf":
		return "pdf"
	case rdImageTypes[ext] != "":
		return "image"
	case rdVideoTypes[ext] != "":
		return "video"
	}
	return "text"
}

// rdDocFile is pageview.doc_file_for: the document's source file ("" when none) and its meta.
func (s *Server) rdDocFile(ctx context.Context, id int64) (string, rdMeta, error) {
	var raw []byte
	err := s.Pool.QueryRow(ctx, "SELECT meta FROM documents WHERE id=$1", id).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", rdMeta{}, nil
	}
	if err != nil {
		return "", rdMeta{}, err
	}
	m := rdParseMeta(raw)
	return s.rdSourceFile(m, s.readerRoots()), m, nil
}

// ── the page ───────────────────────────────────────────────────────────────────────────────────────────

type rdPageRef struct {
	Idx   int64
	Label string
}

func (s *Server) readerPage(w http.ResponseWriter, r *http.Request, id int64) {
	ctx := r.Context()
	var (
		title, kind, collURL               string
		author, published, url, collection *string
		metaRaw                            []byte
		tags                               []string
	)
	err := s.Pool.QueryRow(ctx, "SELECT d.title, d.kind, d.author, d.published, d.url, d.meta, d.tags, "+
		"c.name AS collection, coalesce(c.source_url, '') FROM documents d LEFT JOIN collections c ON c.id=d.collection_id "+
		"WHERE d.id=$1", id).
		Scan(&title, &kind, &author, &published, &url, &metaRaw, &tags, &collection, &collURL)
	if errors.Is(err, pgx.ErrNoRows) {
		rdPlain(w, http.StatusNotFound, fmt.Sprintf("no document %d", id))
		return
	}
	if err != nil {
		rdFail(w, err)
		return
	}
	rows, err := s.Pool.Query(ctx, "SELECT idx, label FROM doc_pages WHERE document_id=$1 ORDER BY idx", id)
	if err != nil {
		rdFail(w, err)
		return
	}
	pages, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (rdPageRef, error) {
		var p rdPageRef
		return p, row.Scan(&p.Idx, &p.Label)
	})
	if err != nil {
		rdFail(w, err)
		return
	}
	meta := rdParseMeta(metaRaw)
	roots := s.readerRoots()
	path := s.rdSourceFile(meta, roots)
	var file any = meta.o.get("file_name")
	if path != "" {
		file = filepath.Base(path)
	}
	if tags == nil {
		tags = []string{}
	}
	pageList := make([]any, len(pages))
	for i, p := range pages {
		pageList[i] = grObj{{"idx", p.Idx}, {"label", p.Label}}
	}
	info := grObj{{"id", id}, {"title", title}, {"kind", kind}, {"author", author}, {"published", published},
		{"url", url}, {"collection", collection}, {"tags", tags}, {"view", rdView(path, kind)}, {"file", file},
		{"missing_file", rdMissingFile(meta, path)},
		{"frames", int64(len(s.rdFrames(meta, roots)))}, {"pages", pageList}}
	info = append(info, rdMissingInfo(id, kind, meta, path, rdDeref(url), collURL)...)

	// highlights: ?q= find words, ?hq= a passage, ?s= a sighting's quote; ?p= / ?label= / the sighting's page
	q := pyLastQ(r, "q", "")
	hl := grObj{{"q", q}}
	set := func(k string, v any) {
		for i := range hl {
			if hl[i].K == k {
				hl[i].V = v
				return
			}
		}
		hl = append(hl, grKV{k, v})
	}
	qv := r.URL.Query()
	if hq := pyLastQ(r, "hq", ""); hq != "" {
		set("quote", cutRunes(hq, 400))
	}
	var start int64
	if len(pages) > 0 {
		start = pages[0].Idx
	}
	_, hasP := qv["p"]
	if hasP {
		if n, ok := pyInt(pyLastQ(r, "p", "")); ok {
			start = n
		}
	} else if label := pyLastQ(r, "label", ""); label != "" {
		for _, p := range pages {
			if p.Label == label {
				start = p.Idx
				break
			}
		}
	}
	if sid, ok := pyInt(pyLastQ(r, "s", "")); ok && sid != 0 && sid >= math.MinInt32 && sid <= math.MaxInt32 {
		var quote *string
		var pidx *int64
		err := s.Pool.QueryRow(ctx, "SELECT quote, page_idx FROM sightings WHERE id=$1 AND document_id=$2", sid, id).
			Scan(&quote, &pidx)
		if err == nil {
			set("s", sid)
			set("quote", rdDeref(quote))
			if !hasP && pidx != nil {
				start = *pidx
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			rdFail(w, err)
			return
		}
	}
	tok := pyLastQ(r, "t", "")
	js := func(v any) string { return strings.ReplaceAll(grDumps(v), "</", `<\/`) }
	// the same replacement chain as pageview.doc_html, in the same order
	page := webassets.Get("reader.html")
	for _, kv := range [][2]string{
		{"__STYLE__", webassets.Get("style.css")}, {"__TITLE__", H(s.Title)}, {"__DOCTITLE__", H(title)},
		{"__TOPBAR__", webassets.Get("topbar.html") + s.Nav(tok, "Reader", "library", "")},
		{"__T__", H(tok)}, {"__TOKEN__", js(tok)}, {"__DOCJSON__", js(info)},
		{"__START__", strconv.FormatInt(start, 10)}, {"__HL__", js(hl)},
		{"__DOCACTIONS__", s.rdDocActions(ctx, tok, id, pyLastQ(r, "flash", ""))},
	} {
		page = strings.ReplaceAll(page, kv[0], kv[1])
	}
	page += webassets.Get("dossierpick.html")
	w.Header().Set("Content-Security-Policy", pyCSP)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	pyWriteMaybeGzip(w, r, []byte(strings.Replace(webassets.Get("skeleton.html"), "__PAGE__", page, 1)))
}

func rdDeref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ── page text, find ────────────────────────────────────────────────────────────────────────────────────

// rdTextSource is pageview.text_source.
func rdTextSource(kind string, m rdMeta, idx int64) string {
	key := strconv.FormatInt(idx, 10)
	if hist, ok := m.o.get("page_history").(grObj); ok {
		if h, ok := hist.get(key).([]any); ok && len(h) > 0 {
			last, _ := h[len(h)-1].(grObj)
			by := "vision"
			for _, kv := range last {
				if kv.K == "replaced_by" {
					by = anPyStr(kv.V)
				}
			}
			at, _ := last.get("at").(string)
			return "re-read (" + by + ", " + cutRunes(at, 10) + ")"
		}
	}
	in := func(k string) bool {
		l, _ := m.o.get(k).([]any)
		for _, v := range l {
			if n, ok := v.(json.Number); ok {
				if f, err := n.Float64(); err == nil && f == float64(idx) {
					return true
				}
			}
		}
		return false
	}
	if in("described_pages") {
		return "vision description of the page image"
	}
	if in("ocr_pages") {
		ocr := "local"
		if v := m.o.get("ocr"); rdTruthy(v) {
			ocr = anPyStr(v)
		}
		return "OCR (" + ocr + ")"
	}
	switch kind {
	case "pdf":
		return "the PDF's own text layer"
	case "image":
		return "vision description"
	case "video":
		return "speech transcript and keyframe descriptions"
	case "epub":
		return "the EPUB chapter text"
	case "web":
		return "the article text"
	}
	return "stored text"
}

func (s *Server) readerText(w http.ResponseWriter, r *http.Request, id, idx int64) {
	ctx := r.Context()
	var kind string
	var metaRaw []byte
	err := s.Pool.QueryRow(ctx, "SELECT kind, meta FROM documents WHERE id=$1", id).Scan(&kind, &metaRaw)
	var label, text string
	if err == nil {
		err = s.Pool.QueryRow(ctx, "SELECT label, text FROM doc_pages WHERE document_id=$1 AND idx=$2", id, idx).
			Scan(&label, &text)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		rdPlain(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		rdFail(w, err)
		return
	}
	rows, err := s.Pool.Query(ctx, "SELECT id, date, location, quote, review FROM sightings WHERE document_id=$1 "+
		"AND page_idx=$2 ORDER BY id", id, idx)
	if err != nil {
		rdFail(w, err)
		return
	}
	sights, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (any, error) {
		var sid int64
		var date, place, quote, review *string
		err := row.Scan(&sid, &date, &place, &quote, &review)
		return grObj{{"id", sid}, {"date", date}, {"place", place}, {"quote", quote}, {"review", review}}, err
	})
	if err != nil {
		rdFail(w, err)
		return
	}
	rows, err = s.Pool.Query(ctx, "SELECT kind, quote, note FROM annotations WHERE document_id=$1 AND page_idx=$2 "+
		"ORDER BY start_offset NULLS LAST", id, idx)
	if err != nil {
		rdFail(w, err)
		return
	}
	notes, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (any, error) {
		var kind, quote, note *string
		err := row.Scan(&kind, &quote, &note)
		return grObj{{"kind", kind}, {"quote", quote}, {"note", note}}, err
	})
	if err != nil {
		rdFail(w, err)
		return
	}
	meta := rdParseMeta(metaRaw)
	var history int64
	if hist, ok := meta.o.get("page_history").(grObj); ok {
		if h, ok := hist.get(strconv.FormatInt(idx, 10)).([]any); ok {
			history = int64(len(h))
		}
	}
	if sights == nil {
		sights = []any{}
	}
	if notes == nil {
		notes = []any{}
	}
	pyWriteJSON(w, r, grObj{{"idx", idx}, {"label", label}, {"text", text}, {"source", rdTextSource(kind, meta, idx)},
		{"history", history}, {"sightings", sights}, {"notes", notes}})
}

// rdRuneIndex is str.find on code points: the rune index of sub in s, or -1.
func rdRuneIndex(s, sub string) int {
	i := strings.Index(s, sub)
	if i < 0 {
		return -1
	}
	return len([]rune(s[:i]))
}

func (s *Server) readerFind(w http.ResponseWriter, r *http.Request, id int64) {
	words := pyFields(cutRunes(pyLastQ(r, "q", ""), 200))
	if len(words) > 8 {
		words = words[:8]
	}
	out := []any{}
	if len(words) == 0 {
		pyWriteJSON(w, r, out)
		return
	}
	args := []any{id}
	var cond []string
	for i, wd := range words {
		cond = append(cond, fmt.Sprintf("text ILIKE $%d", i+2))
		args = append(args, "%"+wd+"%")
	}
	rows, err := s.Pool.Query(r.Context(), "SELECT idx, label, text FROM doc_pages WHERE document_id=$1 AND "+
		strings.Join(cond, " AND ")+" ORDER BY idx LIMIT 100", args...)
	if err != nil {
		rdFail(w, err)
		return
	}
	defer rows.Close()
	first := strings.ToLower(words[0])
	for rows.Next() {
		var idx int64
		var label, text string
		if err := rows.Scan(&idx, &label, &text); err != nil {
			rdFail(w, err)
			return
		}
		t := []rune(strings.Join(pyFields(text), " "))
		i := rdRuneIndex(strings.ToLower(string(t)), first)
		lo, hi := max(0, i-60), min(len(t), max(0, i+120))
		if hi < lo {
			hi = lo
		}
		out = append(out, grObj{{"idx", idx}, {"label", label}, {"snippet", string(t[lo:hi])}})
	}
	if err := rows.Err(); err != nil {
		rdFail(w, err)
		return
	}
	pyWriteJSON(w, r, out)
}

// ── page images, boxes, files, frames ──────────────────────────────────────────────────────────────────

var rdUnsafe = regexp.MustCompile(`[^A-Za-z0-9]+`)

// rdCachePath is pageview.page_cache_path: <home>/.cache/dixie/pages/<sha256 or the path made safe>/<idx>-<dpi>.jpg
// with dpi snapped to the nearest of rdDPI (the first one on a tie, like Python's min).
func rdCachePath(path string, idx int64, dpi int64, key string) (string, int) {
	best := rdDPI[0]
	for _, d := range rdDPI[1:] {
		if math.Abs(float64(int64(d)-dpi)) < math.Abs(float64(int64(best)-dpi)) {
			best = d
		}
	}
	if key == "" {
		r := []rune(rdUnsafe.ReplaceAllString(path, "_"))
		if len(r) > 80 {
			r = r[len(r)-80:]
		}
		key = string(r)
	}
	return filepath.Join(paths.CacheSub("pages"), key, fmt.Sprintf("%d-%d.jpg", idx, best)), best
}

var rdSafeKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func (s *Server) readerImage(w http.ResponseWriter, r *http.Request, id, idx int64) {
	path, meta, err := s.rdDocFile(r.Context(), id)
	if err != nil {
		rdFail(w, err)
		return
	}
	if path == "" || strings.ToLower(filepath.Ext(path)) != ".pdf" {
		rdPlain(w, http.StatusNotFound, "no PDF on disk for this document")
		return
	}
	dpi := int64(144)
	if n, ok := pyInt(pyLastQ(r, "dpi", "")); ok {
		dpi = n
	}
	key, _ := meta.o.get("sha256").(string)
	if key != "" && !rdSafeKey.MatchString(key) {
		rdPlain(w, http.StatusNotFound, "bad file hash in the document's metadata")
		return
	}
	cached, best := rdCachePath(path, idx, dpi, key)
	jpg, err := os.ReadFile(cached)
	if err != nil { // not rendered yet: Go renders it into the cache (the worker if Go can't)
		if g, rangeErr, ok := pdfRenderLocal(r.Context(), path, idx, best); ok {
			if rangeErr != nil {
				rdPlain(w, http.StatusNotFound, pdfRangeMsg(rangeErr))
				return
			}
			pdfWriteCache(cached, g)
			jpg, err = g, nil
		}
	}
	if err != nil { // the worker renders it into the cache
		var res struct {
			Path string `json:"path"`
		}
		body := map[string]any{"path": path, "page": idx, "dpi": best, "key": key}
		if key == "" {
			body["key"] = nil
		}
		err = s.workerPost(r.Context(), "/render", body, &res, 2*time.Minute)
		var we *workerError
		if errors.As(err, &we) && we.Status == http.StatusNotFound {
			rdPlain(w, http.StatusNotFound, we.Msg)
			return
		}
		if err != nil {
			rdPlain(w, http.StatusBadGateway, "the worker could not render the page: "+err.Error())
			return
		}
		if jpg, err = os.ReadFile(cached); err != nil { // a worker with other mounts: ask for the bytes
			body["inline"] = true
			if err = s.workerPost(r.Context(), "/render", body, &jpg, 2*time.Minute); err != nil {
				rdPlain(w, http.StatusBadGateway, "the worker could not render the page: "+err.Error())
				return
			}
		}
	}
	w.Header().Set("Content-Security-Policy", pyCSP)
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Header().Set("Content-Length", strconv.Itoa(len(jpg)))
	w.Write(jpg)
}

func (s *Server) readerBoxes(w http.ResponseWriter, r *http.Request, id, idx int64) {
	path, _, err := s.rdDocFile(r.Context(), id)
	if err != nil {
		rdFail(w, err)
		return
	}
	q := cutRunes(pyLastQ(r, "q", ""), 4000)
	if path == "" || strings.ToLower(filepath.Ext(path)) != ".pdf" || len(pyFields(q)) == 0 {
		pyWriteJSON(w, r, []any{})
		return
	}
	if raw, ok := pdfBoxesLocal(r.Context(), path, idx, q); ok {
		w.Header().Set("Content-Type", "application/json")
		w.Write(raw)
		return
	}
	var raw []byte
	if err := s.workerPost(r.Context(), "/boxes", map[string]any{"path": path, "page": idx, "q": q}, &raw, time.Minute); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte(grDumps(grObj{{"error", "the worker could not find the boxes: " + err.Error()}})))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(raw)
}

// rdServeFile serves a file whole or by Range (videos seek), with the Python FileResponse's headers.
func rdServeFile(w http.ResponseWriter, r *http.Request, path, media string) {
	f, err := os.Open(path)
	if err != nil {
		rdPlain(w, http.StatusNotFound, "the source file is not on disk")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		rdFail(w, err)
		return
	}
	w.Header().Del("X-Frame-Options")
	w.Header().Set("Content-Type", media)
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeContent(w, r, "", st.ModTime(), f)
}

func (s *Server) readerFile(w http.ResponseWriter, r *http.Request, id int64) {
	path, _, err := s.rdDocFile(r.Context(), id)
	if err != nil {
		rdFail(w, err)
		return
	}
	if path == "" {
		rdPlain(w, http.StatusNotFound, "the source file is not on disk")
		return
	}
	media := rdMediaType(path)
	if media == "" {
		rdPlain(w, http.StatusNotFound, "only images and videos are served whole")
		return
	}
	rdServeFile(w, r, path, media)
}

func (s *Server) readerFrame(w http.ResponseWriter, r *http.Request, id, k int64) {
	_, meta, err := s.rdDocFile(r.Context(), id)
	if err != nil {
		rdFail(w, err)
		return
	}
	frames := s.rdFrames(meta, s.readerRoots())
	if k < 0 || k >= int64(len(frames)) {
		rdPlain(w, http.StatusNotFound, "no such keyframe")
		return
	}
	w.Header().Del("Referrer-Policy") // Python's frame response sends only Cache-Control
	rdServeFile(w, r, frames[k], "image/jpeg")
}

// ── side panel: cross-references (web_crossref) and page entities (web_pagelinks) ─────────────────────

const rdEntitiesSQL = `
WITH ev AS (
    SELECT e.entity_id AS eid, e.quote, NULL::text AS rel FROM evidence e
     WHERE e.document_id = $1 AND e.page_idx = $2 AND e.entity_id IS NOT NULL
    UNION ALL
    SELECT r.src_id, e.quote, r.rel FROM evidence e JOIN relations r ON r.id = e.relation_id
     WHERE e.document_id = $1 AND e.page_idx = $2
    UNION ALL
    SELECT r.dst_id, e.quote, r.rel FROM evidence e JOIN relations r ON r.id = e.relation_id
     WHERE e.document_id = $1 AND e.page_idx = $2 AND r.dst_id <> r.src_id
)
SELECT en.id, en.name, en.type, count(*) AS n,
       count(ev.rel) AS rels,
       (array_agg(ev.quote ORDER BY length(ev.quote) DESC) FILTER (WHERE ev.quote <> ''))[1] AS quote
  FROM ev JOIN entities en ON en.id = ev.eid
 GROUP BY en.id, en.name, en.type
 ORDER BY n DESC, lower(en.name)
`

type rdEntity struct {
	ID, Cites, Rels int64
	Name            string
	Type            *string
	Quote           string
}

// rdPageEntities is web_pagelinks.page_entities: every entity cited on the page (total) and the first limit.
func (s *Server) rdPageEntities(ctx context.Context, id, idx int64, limit int) ([]rdEntity, int, error) {
	rows, err := s.Pool.Query(ctx, rdEntitiesSQL, id, idx)
	if err != nil {
		return nil, 0, err
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (rdEntity, error) {
		var e rdEntity
		var q *string
		err := row.Scan(&e.ID, &e.Name, &e.Type, &e.Cites, &e.Rels, &q)
		e.Quote = cutRunes(rdDeref(q), 300)
		return e, err
	})
	if err != nil {
		return nil, 0, err
	}
	n := len(all)
	if len(all) > limit {
		all = all[:limit]
	}
	return all, n, nil
}

func (s *Server) readerEntities(w http.ResponseWriter, r *http.Request, id, idx int64) {
	ents, total, err := s.rdPageEntities(r.Context(), id, idx, 60)
	if err != nil {
		rdFail(w, err)
		return
	}
	out := []any{}
	for _, e := range ents {
		out = append(out, grObj{{"id", e.ID}, {"name", e.Name}, {"type", e.Type}, {"cites", e.Cites},
			{"relations", e.Rels}, {"quote", e.Quote}})
	}
	pyWriteJSON(w, r, grObj{{"total", int64(total)}, {"entities", out}})
}

// rdShort is web_crossref._short: whitespace collapsed, cut at a word before n characters with "…".
func rdShort(s *string, n int) string {
	t := strings.Join(pyFields(rdDeref(s)), " ")
	r := []rune(t)
	if len(r) <= n {
		return t
	}
	cut := string(r[:n-1])
	if i := strings.LastIndex(cut, " "); i >= 0 {
		cut = cut[:i]
	}
	return cut + "…"
}

const rdIncidentsSQL = `
SELECT es.event_id, ev.date AS ev_date, ev.place AS ev_place, ev.n_documents,
       s2.id AS sighting_id, s2.document_id, d.title, s2.page_idx, pg.label, s2.quote, s2.date, s2.location
  FROM sightings s
  JOIN event_sightings me ON me.sighting_id = s.id
  JOIN events ev ON ev.id = me.event_id
  JOIN event_sightings es ON es.event_id = me.event_id
  JOIN sightings s2 ON s2.id = es.sighting_id
  JOIN documents d ON d.id = s2.document_id
  LEFT JOIN doc_pages pg ON pg.document_id = s2.document_id AND pg.idx = s2.page_idx
 WHERE s.document_id = $1 AND s.page_idx = $2 AND s2.document_id <> $1
   AND coalesce(s.review, '') <> 'dropped' AND coalesce(s2.review, '') <> 'dropped'
 ORDER BY es.event_id, s2.date NULLS LAST, s2.id
`

func (s *Server) rdIncidents(ctx context.Context, id, idx int64) ([]any, error) {
	rows, err := s.Pool.Query(ctx, rdIncidentsSQL, id, idx)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []any{}
	at := map[int64]int{}
	for rows.Next() {
		var ev, nDocs, sid, doc int64
		var evDate, evPlace, label, quote, date, loc *string
		var title string
		var pidx *int64
		if err := rows.Scan(&ev, &evDate, &evPlace, &nDocs, &sid, &doc, &title, &pidx, &label, &quote, &date, &loc); err != nil {
			return nil, err
		}
		i, ok := at[ev]
		if !ok {
			i = len(out)
			at[ev] = i
			out = append(out, grObj{{"event", ev}, {"date", evDate}, {"place", evPlace}, {"documents", nDocs},
				{"reports", []any{}}})
		}
		o := out[i].(grObj)
		o[4].V = append(o[4].V.([]any), grObj{{"sighting", sid}, {"doc", doc}, {"title", title}, {"idx", pidx},
			{"label", label}, {"date", date}, {"place", loc}, {"quote", rdShort(quote, 240)}})
	}
	return out, rows.Err()
}

const rdElsewhereSQL = `
WITH ev AS (
    SELECT e.entity_id AS eid, e.document_id, e.page_idx, e.quote FROM evidence e
     WHERE e.entity_id = ANY($1::int[]) AND e.document_id <> $2
), per AS (
    SELECT eid, document_id, count(*) AS n, min(page_idx) AS first_page,
           (array_agg(quote ORDER BY length(quote) DESC) FILTER (WHERE quote <> ''))[1] AS quote,
           row_number() OVER (PARTITION BY eid ORDER BY count(*) DESC, document_id) AS rk,
           count(*) OVER (PARTITION BY eid) AS n_docs
      FROM ev WHERE document_id IS NOT NULL GROUP BY eid, document_id
)
SELECT per.eid, per.document_id, per.n, per.first_page, per.quote, per.n_docs, d.title, pg.label
  FROM per JOIN documents d ON d.id = per.document_id
  LEFT JOIN doc_pages pg ON pg.document_id = per.document_id AND pg.idx = per.first_page
 WHERE rk <= $3
 ORDER BY eid, rk
`

func (s *Server) rdEntitiesElsewhere(ctx context.Context, id, idx int64) ([]any, error) {
	here, _, err := s.rdPageEntities(ctx, id, idx, 40)
	if err != nil || len(here) == 0 {
		return []any{}, err
	}
	ids := make([]int64, len(here))
	for i, e := range here {
		ids[i] = e.ID
	}
	rows, err := s.Pool.Query(ctx, rdElsewhereSQL, ids, id, 5)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	by, total := map[int64][]any{}, map[int64]int64{}
	for rows.Next() {
		var eid, doc, n, nDocs int64
		var first *int64
		var quote, label *string
		var title string
		if err := rows.Scan(&eid, &doc, &n, &first, &quote, &nDocs, &title, &label); err != nil {
			return nil, err
		}
		total[eid] = nDocs
		by[eid] = append(by[eid], grObj{{"doc", doc}, {"title", title}, {"idx", first}, {"label", label},
			{"cites", n}, {"quote", rdShort(quote, 240)}})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []any{}
	for _, e := range here {
		in := by[e.ID]
		if in == nil {
			in = []any{}
		}
		out = append(out, grObj{{"id", e.ID}, {"name", e.Name}, {"type", e.Type}, {"cites", e.Cites},
			{"quote", e.Quote}, {"documents", total[e.ID]}, {"in", in}})
	}
	return out, nil
}

// rdSimilar is web_crossref.similar: passages in other documents nearest to the page's averaged chunk vectors,
// one per document title.
func (s *Server) rdSimilar(ctx context.Context, id, idx int64) ([]any, error) {
	out := []any{}
	var vec *string
	if err := s.Pool.QueryRow(ctx, "SELECT avg(embedding)::text FROM chunks WHERE document_id=$1 AND page_idx=$2",
		id, idx).Scan(&vec); err != nil || vec == nil {
		return out, err
	}
	var title *string
	if err := s.Pool.QueryRow(ctx, "SELECT title FROM documents WHERE id=$1", id).Scan(&title); err != nil &&
		!errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	for _, q := range []string{"SET LOCAL hnsw.iterative_scan = relaxed_order", "SET LOCAL hnsw.ef_search = 200"} {
		if _, err := tx.Exec(ctx, q); err != nil {
			return nil, err
		}
	}
	rows, err := tx.Query(ctx, "SELECT * FROM (SELECT ch.document_id, d.title, ch.page_idx, pg.label, ch.content, "+
		"ch.embedding <=> $1::text::vector AS distance FROM chunks ch "+
		"JOIN documents d ON d.id = ch.document_id "+
		"LEFT JOIN doc_pages pg ON pg.document_id = ch.document_id AND pg.idx = ch.page_idx "+
		"WHERE ch.document_id <> $2 ORDER BY ch.embedding <=> $1::text::vector LIMIT $3) s "+
		"ORDER BY distance", *vec, id, 60)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{strings.ToLower(libStrip(rdDeref(title))): true}
	for rows.Next() {
		var doc int64
		var t string
		var pidx *int64
		var label, content *string
		var dist float64
		if err := rows.Scan(&doc, &t, &pidx, &label, &content, &dist); err != nil {
			return nil, err
		}
		key := strings.ToLower(libStrip(t))
		if seen[key] {
			continue
		}
		seen[key] = true
		score, _ := strconv.ParseFloat(strconv.FormatFloat(1-dist, 'f', 3, 64), 64)
		out = append(out, grObj{{"doc", doc}, {"title", t}, {"idx", pidx}, {"label", label}, {"score", score},
			{"quote", rdShort(content, 300)}})
		if len(out) >= 8 {
			break
		}
	}
	return out, rows.Err()
}

// rdFamilySQL is families.SQL for given sighting ids: the fields the family model vectorises.
const rdFamilySQL = `
SELECT s.id, s.summary, s.shape, s.color, s.time_of_day, s.duration, s.object_count, s.sensors, s.outcome,
       s.explanation, s.country, s.year, s.date, s.location, s.document_id, s.page_idx,
       coalesce(c.name, '(no collection)') AS coll
FROM sightings s JOIN documents d ON d.id = s.document_id LEFT JOIN collections c ON c.id = d.collection_id
WHERE s.id = ANY($1::int[]) ORDER BY s.id`

// rdFamilies is web_crossref.page_families: each sighting's report family and its most similar reports in
// that family. The neighbours come from the worker (families.similar_reports needs the saved model); when the
// model or the worker is missing the panel shows no families, as Python's does when similar_reports fails.
// ok=false means the worker failed, so the answer is not cached.
func (s *Server) rdFamilies(ctx context.Context, id, idx int64) ([]any, bool, error) {
	out := []any{}
	var exists bool
	if err := s.Pool.QueryRow(ctx, "SELECT to_regclass('sighting_family') IS NOT NULL").Scan(&exists); err != nil || !exists {
		return out, true, err
	}
	rows, err := s.Pool.Query(ctx, "SELECT id FROM sightings WHERE document_id=$1 AND page_idx=$2 "+
		"AND coalesce(review, '') <> 'dropped' ORDER BY id", id, idx)
	if err != nil {
		return nil, false, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil || len(ids) == 0 {
		return out, err == nil, err
	}
	var run *int64
	var dbname string
	if err := s.Pool.QueryRow(ctx, "SELECT CASE WHEN to_regclass('report_family_runs') IS NOT NULL THEN "+
		"(SELECT max(id) FROM report_family_runs) END, current_database()").Scan(&run, &dbname); err != nil {
		return nil, false, err
	}
	if run == nil {
		return out, true, nil
	}
	rows, err = s.Pool.Query(ctx, rdFamilySQL, ids)
	if err != nil {
		return nil, false, err
	}
	objs, err := pyRowObjs(rows, pyISOTime)
	if err != nil {
		return nil, false, err
	}
	reports := make([]any, len(objs))
	for i, o := range objs {
		reports[i] = o
	}
	type famInfo struct {
		famID, fidx int64
		name        string
		kind        *string
	}
	fam := map[int64]famInfo{}
	famIdx := map[string]int64{}
	rows, err = s.Pool.Query(ctx, "SELECT f.sighting_id, f.family_id, rf.name, rf.idx, g.name AS kind FROM sighting_family f "+
		"JOIN report_families rf ON rf.id = f.family_id LEFT JOIN report_family_groups g "+
		"ON g.run_id = rf.run_id AND g.idx = rf.group_idx WHERE f.sighting_id = ANY($1::int[])", ids)
	if err != nil {
		return nil, false, err
	}
	for rows.Next() {
		var sid int64
		var f famInfo
		if err := rows.Scan(&sid, &f.famID, &f.name, &f.fidx, &f.kind); err != nil {
			rows.Close()
			return nil, false, err
		}
		fam[sid] = f
		famIdx[strconv.FormatInt(sid, 10)] = f.fidx
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(fam) == 0 {
		return out, true, nil
	}
	var res struct {
		Similar map[string][]int64 `json:"similar"`
	}
	if s.familiesGo(dbname, *run) { // the Go model file (families_go.go)
		sim, err := s.goFamilyNeighbours(ctx, dbname, *run, reports, famIdx, 3)
		if errors.Is(err, os.ErrNotExist) {
			return out, true, nil
		}
		if err != nil {
			log.Printf("reader: family neighbours (Go): %v", err)
			return out, false, nil
		}
		res.Similar = sim
	} else if err := s.workerPost(ctx, "/family-neighbours", rdObjJSON{grObj{{"db", dbname}, {"run", *run}, {"rows", reports},
		{"families", famIdx}, {"n", int64(3)}}}, &res, time.Minute); err != nil {
		var we *workerError
		if errors.As(err, &we) && we.Status == http.StatusNotFound { // no saved model for this run
			return out, true, nil
		}
		log.Printf("reader: family neighbours: %v", err)
		return out, false, nil
	}
	var want []int64
	for _, l := range res.Similar {
		want = append(want, l...)
	}
	info := map[int64]grObj{}
	if len(want) > 0 {
		rows, err := s.Pool.Query(ctx, "SELECT s.id, s.date, s.location, s.country, left(s.summary, 220) AS summary, "+
			"s.document_id, s.page_idx, d.title FROM sightings s JOIN documents d ON d.id = s.document_id "+
			"WHERE s.id = ANY($1::int[])", want)
		if err != nil {
			return nil, false, err
		}
		for rows.Next() {
			var sid, doc int64
			var date, loc, country, summary *string
			var pidx *int64
			var title string
			if err := rows.Scan(&sid, &date, &loc, &country, &summary, &doc, &pidx, &title); err != nil {
				rows.Close()
				return nil, false, err
			}
			var place []string
			for _, v := range []*string{loc, country} {
				if v != nil && *v != "" {
					place = append(place, *v)
				}
			}
			info[sid] = grObj{{"sighting", sid}, {"doc", doc}, {"idx", pidx}, {"title", title}, {"date", date},
				{"place", strings.Join(place, ", ")}, {"quote", rdShort(summary, 240)}}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, false, err
		}
	}
	for _, sid := range ids {
		best, ok := res.Similar[strconv.FormatInt(sid, 10)]
		f, hasFam := fam[sid]
		if !ok || !hasFam {
			continue
		}
		sim := []any{}
		for _, b := range best {
			if o, ok := info[b]; ok {
				sim = append(sim, o)
			}
		}
		out = append(out, grObj{{"sighting", sid}, {"family_id", f.famID}, {"family", f.name}, {"kind", f.kind},
			{"similar", sim}})
	}
	return out, true, nil
}

// rdObjJSON lets an ordered object (and the pgx values inside it) go through encoding/json as Python writes it.
type rdObjJSON struct{ o grObj }

func (g rdObjJSON) MarshalJSON() ([]byte, error) { return []byte(grDumps(g.o)), nil }

// The cross-references are cached like web_crossref's (256 pages), here for ten minutes so re-reads show.
type rdXrefEntry struct {
	at  time.Time
	val grObj
}

var (
	rdXrefMu    sync.Mutex
	rdXrefCache = map[string]rdXrefEntry{}
)

func (s *Server) readerXref(w http.ResponseWriter, r *http.Request, id, idx int64) {
	ctx := r.Context()
	key := fmt.Sprintf("%p/%d/%d", s, id, idx)
	rdXrefMu.Lock()
	hit, ok := rdXrefCache[key]
	rdXrefMu.Unlock()
	if ok && time.Since(hit.at) < 10*time.Minute {
		pyWriteJSON(w, r, hit.val)
		return
	}
	inc, err := s.rdIncidents(ctx, id, idx)
	if err != nil {
		rdFail(w, err)
		return
	}
	ents, err := s.rdEntitiesElsewhere(ctx, id, idx)
	if err != nil {
		rdFail(w, err)
		return
	}
	sim, err := s.rdSimilar(ctx, id, idx)
	if err != nil {
		rdFail(w, err)
		return
	}
	fams, cacheable, err := s.rdFamilies(ctx, id, idx)
	if err != nil {
		rdFail(w, err)
		return
	}
	res := grObj{{"incidents", inc}, {"entities", ents}, {"similar", sim}, {"families", fams}}
	if cacheable {
		rdXrefMu.Lock()
		if len(rdXrefCache) >= 256 {
			for k, v := range rdXrefCache { // drop the oldest
				oldest := k
				for k2, v2 := range rdXrefCache {
					if v2.at.Before(v.at) {
						oldest, v = k2, v2
					}
				}
				delete(rdXrefCache, oldest)
				break
			}
		}
		rdXrefCache[key] = rdXrefEntry{time.Now(), res}
		rdXrefMu.Unlock()
	}
	pyWriteJSON(w, r, res)
}

func (s *Server) atlasSky(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/atlas/sky/")
	sid, ok := pyPathInt(rest)
	if !ok || r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	var v *string
	err := s.Pool.QueryRow(r.Context(), "SELECT summary FROM sky_checks WHERE sighting_id = $1", sid).Scan(&v)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		rdFail(w, err)
		return
	}
	var sky any
	if t := cutRunes(rdDeref(v), 420); t != "" {
		sky = t
	}
	pyWriteJSON(w, r, grObj{{"sky", sky}})
}

// ── annotations (GET of web_annotations) ───────────────────────────────────────────────────────────────

var rdColours = []string{"yellow", "green", "blue", "pink"}

func rdIsColourTag(t string) bool {
	if !strings.HasPrefix(t, "hl-") {
		return false
	}
	for _, c := range rdColours {
		if t[3:] == c {
			return true
		}
	}
	return false
}

// rdPyIsSpace is str.isspace() for one character.
func rdPyIsSpace(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) }

// rdNorm is tools._norm: whitespace runs to one space, stripped, lower case.
func rdNorm(s string) []rune {
	return []rune(strings.ToLower(strings.Join(strings.FieldsFunc(s, rdPyIsSpace), " ")))
}

// rdPlace is web_annotations.place (with tools.locate_quote on one page): where a quote sits in a page's text,
// as code-point offsets; nil when it is not there.
func rdPlace(text string, quote *string, start, end *int64) []int64 {
	if quote == nil || *quote == "" {
		return nil
	}
	t := []rune(text)
	if start != nil && end != nil && 0 <= *start && *start < *end && *end <= int64(len(t)) && string(t[*start:*end]) == *quote {
		return []int64{*start, *end}
	}
	if i := rdRuneIndex(text, *quote); i >= 0 {
		return []int64{int64(i), int64(i + len([]rune(*quote)))}
	}
	target := rdNorm(*quote)
	if len(target) == 0 {
		return nil
	}
	var norm []rune
	var mapping []int
	prev := false
	for i, ch := range t {
		if rdPyIsSpace(ch) {
			if prev || len(norm) == 0 {
				continue
			}
			norm = append(norm, ' ')
			prev = true
		} else {
			norm = append(norm, unicode.ToLower(ch))
			prev = false
		}
		mapping = append(mapping, i)
	}
	if pos := rdRuneIndex(string(norm), string(target)); pos >= 0 {
		return []int64{int64(mapping[pos]), int64(mapping[pos+len(target)-1] + 1)}
	}
	return nil
}

func (s *Server) readerAnnotations(w http.ResponseWriter, r *http.Request, id int64) {
	ctx := r.Context()
	rows, err := s.Pool.Query(ctx, rdAnnSelect+"WHERE a.document_id=$1 ORDER BY a.document_id, a.page_idx, a.start_offset NULLS LAST, a.id LIMIT 5000", id)
	if err != nil {
		rdFail(w, err)
		return
	}
	anns, err := pgx.CollectRows(rows, rdScanAnn)
	if err != nil {
		rdFail(w, err)
		return
	}
	texts := map[int64]string{}
	if len(anns) > 0 {
		var idxs []int64
		for _, a := range anns {
			idxs = append(idxs, a.page)
		}
		rows, err := s.Pool.Query(ctx, "SELECT idx, text FROM doc_pages WHERE document_id=$1 AND idx = ANY($2::int[])", id, idxs)
		if err != nil {
			rdFail(w, err)
			return
		}
		for rows.Next() {
			var i int64
			var t *string
			if err := rows.Scan(&i, &t); err != nil {
				rows.Close()
				rdFail(w, err)
				return
			}
			texts[i] = rdDeref(t)
		}
		rows.Close()
	}
	out := []any{}
	for _, a := range anns {
		out = append(out, rdAnnJSON(a, rdPlace(texts[a.page], a.quote, a.start, a.end)))
	}
	pyWriteJSON(w, r, out)
}

// rdAnn is an annotation row as repo.ANN_SELECT reads it.
type rdAnn struct {
	id, doc, page     int64
	start, end        *int64
	quote, note, kind *string
	tags              []string
	by, label         *string
	created, updated  *time.Time
}

const rdAnnSelect = "SELECT a.id, a.document_id, a.page_idx, a.start_offset, a.end_offset, a.quote, a.note, a.kind, " +
	"a.tags, a.created_by, a.created_at, a.updated_at, pg.label AS page_label " +
	"FROM annotations a JOIN documents d ON d.id=a.document_id " +
	"LEFT JOIN doc_pages pg ON pg.document_id=a.document_id AND pg.idx=a.page_idx "

func rdScanAnn(row pgx.CollectableRow) (rdAnn, error) {
	var a rdAnn
	err := row.Scan(&a.id, &a.doc, &a.page, &a.start, &a.end, &a.quote, &a.note, &a.kind, &a.tags, &a.by, &a.created,
		&a.updated, &a.label)
	return a, err
}

// rdAnnJSON is web_annotations._json: the annotation as the reader's script reads it; at is where it sits on
// its page now (nil: not found).
func rdAnnJSON(a rdAnn, at []int64) grObj {
	iso := func(t *time.Time) any {
		if t == nil {
			return nil
		}
		return pyDatetime(*t, true, pyISOTime)
	}
	tags := []string{}
	colour, found := "yellow", false
	for _, t := range a.tags {
		if !rdIsColourTag(t) {
			tags = append(tags, t)
		} else if !found {
			colour, found = t[3:], true // colour_of: the first hl-<colour> tag
		}
	}
	var where any
	if at != nil {
		where = []any{at[0], at[1]}
	}
	return grObj{{"id", a.id}, {"page", a.page}, {"label", a.label}, {"quote", a.quote},
		{"note", a.note}, {"kind", a.kind}, {"tags", tags}, {"colour", colour}, {"by", a.by}, {"at", where},
		{"created", iso(a.created)}, {"updated", iso(a.updated)}}
}
