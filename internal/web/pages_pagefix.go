package web

// Page fixes in the reader, ported from dixie/pagefix.py and the routes of dixie/web_review.py:
//
//	POST /doc/<id>/edit/<idx>    {text}: replace a page's text by hand (old text kept in meta.page_history)
//	POST /doc/<id>/reread/<idx>  transcribe the page again with the vision model
//	POST /doc/<id>/revert/<idx>  put back the page's previous text
//
// As in Python, a change rebuilds the page's search chunks (embedded with DIXIE_EMBEDDING_MODEL through the
// worker's /embed, or Hugging Face for huggingface/ models; a failed embedding fails the request, nothing is
// written), saves page_history and re-anchors the highlights and sighting quotes on the page.
//
// Re-reading renders a PDF page in Go (internal/pdf; the worker's /render if that fails) (pageview.render_pdf_page: 220 dpi is snapped to
// 200, a JPEG at quality 82) where Python rendered a 220 dpi PNG with PyMuPDF itself; both are then shrunk to at
// most 2000 px (images: 1800 px) and sent to the 'vision' model as a JPEG at quality 88, so the model sees
// the same size of image for any page larger than 2000 px at 200 dpi (a US letter page is 1700 x 2200).
// The scaling is Catmull-Rom (Pillow's thumbnail uses bicubic after a box reduction), so pixels differ.

import (
	"bytes"
	"context"
	"dixie/internal/pdf"
	"dixie/internal/quoteloc"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	xdraw "golang.org/x/image/draw"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"dixie/internal/llm"
	"dixie/internal/rag"
	"dixie/internal/paths"
)

// ── shared helpers (review act, annotations and the graph split use them too) ─────────────────────────

// fxJSONBody is web_review.body: a Content-Type starting with application/json and a body that is one JSON
// object (no origin check, unlike the chat's and the annotations' guard). nil otherwise.
func fxJSONBody(r *http.Request) *anObj {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return nil
	}
	return fxParseObj(r)
}

func fxParseObj(r *http.Request) *anObj {
	b, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	v, err := anJvalue(d)
	if err != nil {
		return nil
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil
	}
	o, _ := v.(*anObj)
	return o
}

// fxServerError is what Starlette answers when a handler raises: a plain 500. The cause goes to the log.
func fxServerError(w http.ResponseWriter, r *http.Request, err error) {
	log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusInternalServerError)
	w.Write([]byte("Internal Server Error"))
}

// fxMethodNotAllowed is Starlette's answer for a path whose route takes other methods.
func fxMethodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusMethodNotAllowed)
	w.Write([]byte("Method Not Allowed"))
}

// fxPyRepr is Python's repr() of a str.
func fxPyRepr(s string) string {
	q := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == rune(q):
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case !unicode.IsPrint(r) && r != ' ':
			switch {
			case r <= 0xff:
				fmt.Fprintf(&b, `\x%02x`, r)
			case r <= 0xffff:
				fmt.Fprintf(&b, `\u%04x`, r)
			default:
				fmt.Fprintf(&b, `\U%08x`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(q)
	return b.String()
}

func fxTypeName(v any) string {
	switch v.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case string:
		return "str"
	case json.Number:
		return "float"
	case []any:
		return "list"
	case *anObj:
		return "dict"
	}
	return fmt.Sprintf("%T", v)
}

// fxPyInt is Python's int(v) for a decoded JSON value; the error text is Python's.
func fxPyInt(v any) (int64, error) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, nil
		}
		f, err := x.Float64()
		if err != nil {
			return 0, fmt.Errorf("cannot convert float infinity to integer")
		}
		return int64(f), nil
	case string:
		if n, ok := pyInt(x); ok {
			return n, nil
		}
		return 0, fmt.Errorf("invalid literal for int() with base 10: %s", fxPyRepr(x))
	}
	return 0, fmt.Errorf("int() argument must be a string, a bytes-like object or a real number, not '%s'", fxTypeName(v))
}

// fxPage is one (idx, label, text) page as repo.get_pages gives them.
type fxPage struct {
	Idx  int64
	Text string
}

// fxNorm is tools._norm: re.sub(r"\s+", " ", text).strip().lower().
func fxNorm(s string) string {
	return strings.ToLower(strings.Join(strings.FieldsFunc(s, rdPyIsSpace), " "))
}

// fxSightingQuote is whether a sighting's quote is on the pages, as the extraction and the quote re-check find
// it (internal/quoteloc: also ignoring punctuation, hyphenation and lost spaces, allowing a few misread words).
// Annotations keep fxLocate: they need the exact place.
func fxSightingQuote(pages []fxPage, quote string, hint *int64) bool {
	ps := make([]quoteloc.Page, len(pages))
	for i, p := range pages {
		ps[i] = quoteloc.Page{Idx: int(p.Idx), Text: p.Text}
	}
	var h *int
	if hint != nil {
		x := int(*hint)
		h = &x
	}
	_, ok := quoteloc.Locate(ps, quote, h)
	return ok
}

// fxLocate is tools.locate_quote: the quote in the pages (the hinted page first, then in page order), exact
// first, then ignoring case and runs of whitespace. Offsets are code points.
func fxLocate(pages []fxPage, quote string, hint *int64) (int64, int, int, bool) {
	order := make([]fxPage, 0, len(pages))
	for _, p := range pages {
		if hint != nil && p.Idx == *hint {
			order = append(order, p)
		}
	}
	rest := make([]fxPage, 0, len(pages))
	for _, p := range pages {
		if hint == nil || p.Idx != *hint {
			rest = append(rest, p)
		}
	}
	sortPages := func(ps []fxPage) {
		for i := 1; i < len(ps); i++ {
			for j := i; j > 0 && ps[j].Idx < ps[j-1].Idx; j-- {
				ps[j], ps[j-1] = ps[j-1], ps[j]
			}
		}
	}
	sortPages(order)
	sortPages(rest)
	order = append(order, rest...)
	ql := len([]rune(quote))
	for _, p := range order {
		if i := rdRuneIndex(p.Text, quote); i >= 0 {
			return p.Idx, i, i + ql, true
		}
	}
	target := fxNorm(quote)
	if target == "" {
		return 0, 0, 0, false
	}
	tl := len([]rune(target))
	for _, p := range order {
		var norm []rune
		var mapping []int
		prev := false
		for i, ch := range []rune(p.Text) {
			if rdPyIsSpace(ch) {
				if prev || len(norm) == 0 {
					continue
				}
				norm = append(norm, ' ')
				prev = true
			} else {
				norm = append(norm, []rune(strings.ToLower(string(ch)))...)
				prev = false
			}
			mapping = append(mapping, i)
		}
		if pos := rdRuneIndex(string(norm), target); pos >= 0 && pos+tl-1 < len(mapping) {
			return p.Idx, mapping[pos], mapping[pos+tl-1] + 1, true
		}
	}
	return 0, 0, 0, false
}

// fxEnvInt is a pydantic int setting from the environment (DIXIE_CHUNK_SIZE, ...).
func fxEnvInt(name string, def int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name))); err == nil {
		return n
	}
	return def
}

func fxRuneLastIndex(s []rune, sep string) int {
	sr := []rune(sep)
	for i := len(s) - len(sr); i >= 0; i-- {
		if string(s[i:i+len(sr)]) == sep {
			return i
		}
	}
	return -1
}

// fxChunkText is rag.chunk_text with the configured size and overlap (DIXIE_CHUNK_SIZE 1200,
// DIXIE_CHUNK_OVERLAP 150): overlapping chunks, cut at a paragraph, line, sentence or word boundary in the last
// 30% of the window.
func fxChunkText(text string) []string {
	size := fxEnvInt("DIXIE_CHUNK_SIZE", 1200)
	if size == 0 {
		size = 1200
	}
	overlap := fxEnvInt("DIXIE_CHUNK_OVERLAP", 150)
	t := []rune(grStrip(text))
	if len(t) == 0 {
		return nil
	}
	if len(t) <= size {
		return []string{string(t)}
	}
	var chunks []string
	start, n := 0, len(t)
	for start < n {
		end := min(start+size, n)
		if end < n {
			window := t[start:end]
			floor := int(float64(size) * 0.7)
			for _, sep := range []string{"\n\n", "\n", ". ", " "} {
				if cut := fxRuneLastIndex(window, sep); cut >= floor {
					end = start + cut + len([]rune(sep))
					break
				}
			}
		}
		if piece := grStrip(string(t[start:end])); piece != "" {
			chunks = append(chunks, piece)
		}
		if end >= n {
			break
		}
		start = max(end-overlap, start+1)
	}
	return chunks
}

// fxEmbed embeds texts with the configured embedding model (llm.embed), recording usage.
func (s *Server) fxEmbed(ctx context.Context, texts []string) ([][]float32, error) {
	return s.chat().models(s).Embed(ctx, rag.Config(ctx, s.Pool).EmbeddingModel, texts)
}

// ── pagefix ───────────────────────────────────────────────────────────────────────────────────────────

// fxPageError is pagefix.PageFixError: answered 409 {"error"}.
type fxPageError struct{ msg string }

func (e *fxPageError) Error() string { return e.msg }

func fxErrf(f string, a ...any) error { return &fxPageError{fmt.Sprintf(f, a...)} }

// fxPageState is pagefix._page_state: the page's text and the document's meta (key order kept).
func (s *Server) fxPageState(ctx context.Context, docID, idx int64) (string, grObj, error) {
	var raw *string
	err := s.Pool.QueryRow(ctx, "SELECT meta::text FROM documents WHERE id=$1", docID).Scan(&raw)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", nil, err
	}
	var old *string
	if err := s.Pool.QueryRow(ctx, "SELECT text FROM doc_pages WHERE document_id=$1 AND idx=$2", docID, idx).Scan(&old); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", nil, err
	}
	if raw == nil {
		return "", nil, fxErrf("no document %d", docID)
	}
	if old == nil {
		return "", nil, fxErrf("document %d has no page %d", docID, idx+1)
	}
	meta, _ := grDecode([]byte(*raw)).(grObj)
	return *old, meta, nil
}

// fxHistory is meta.get("page_history") or {}.
func fxHistory(meta grObj) grObj {
	h, _ := meta.get("page_history").(grObj)
	if h == nil {
		h = grObj{}
	}
	return h
}

func fxSet(o grObj, k string, v any) grObj {
	for i := range o {
		if o[i].K == k {
			o[i].V = v
			return o
		}
	}
	return append(o, grKV{k, v})
}

func fxDel(o grObj, k string) grObj {
	out := grObj{}
	for _, kv := range o {
		if kv.K != k {
			out = append(out, kv)
		}
	}
	return out
}

// fxPushHistory appends {at, replaced_by, text} to history[str(idx)].
func fxPushHistory(history grObj, idx int64, method, old string) grObj {
	key := strconv.FormatInt(idx, 10)
	list, _ := history.get(key).([]any)
	list = append(list, grObj{{"at", time.Now().UTC().Format("2006-01-02T15:04:05") + "+00:00"},
		{"replaced_by", method}, {"text", old}})
	return fxSet(history, key, list)
}

// fxWritePage is pagefix._write_page: store the new text, rebuild the page's chunks, save page_history, and
// re-anchor the highlights and sighting quotes on the page. Returns the counts.
func (s *Server) fxWritePage(ctx context.Context, docID, idx int64, text string, history grObj) (grObj, error) {
	chunks := fxChunkText(text)
	var vectors [][]float32
	if len(chunks) > 0 {
		v, err := s.fxEmbed(ctx, chunks)
		if err != nil {
			return nil, err
		}
		vectors = v
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "UPDATE doc_pages SET text=$3 WHERE document_id=$1 AND idx=$2", docID, idx, text); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM chunks WHERE document_id=$1 AND page_idx=$2", docID, idx); err != nil {
		return nil, err
	}
	var start int64
	if err := tx.QueryRow(ctx, "SELECT coalesce(max(idx), -1) + 1 FROM chunks WHERE document_id=$1", docID).Scan(&start); err != nil {
		return nil, err
	}
	for i := 0; i < len(chunks) && i < len(vectors); i++ {
		if _, err := tx.Exec(ctx, "INSERT INTO chunks(document_id,idx,content,embedding,page_idx) VALUES($1,$2,$3,$4::text::vector,$5)",
			docID, start+int64(i), chunks[i], rag.VectorLiteral(vectors[i]), idx); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE documents SET meta = meta || $2::jsonb, updated_at=now() WHERE id=$1", docID,
		pyDumpsC(grObj{{"page_history", history}}, true)); err != nil {
		return nil, err
	}
	page := []fxPage{{idx, text}}
	var moved, lost, found, unfound int64
	type idq struct {
		id    int64
		quote *string
	}
	collect := func(sql string) ([]idq, error) {
		rows, err := tx.Query(ctx, sql, docID, idx)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, func(row pgx.CollectableRow) (idq, error) {
			var x idq
			return x, row.Scan(&x.id, &x.quote)
		})
	}
	anns, err := collect("SELECT id, quote FROM annotations WHERE document_id=$1 AND page_idx=$2")
	if err != nil {
		return nil, err
	}
	for _, a := range anns {
		q := rdDeref(a.quote)
		if q != "" {
			if _, st, en, ok := fxLocate(page, q, &idx); ok {
				if _, err := tx.Exec(ctx, "UPDATE annotations SET start_offset=$2, end_offset=$3 WHERE id=$1", a.id, st, en); err != nil {
					return nil, err
				}
				moved++
				continue
			}
		}
		lost++
	}
	sights, err := collect("SELECT id, quote FROM sightings WHERE document_id=$1 AND page_idx=$2 AND quote <> ''")
	if err != nil {
		return nil, err
	}
	for _, x := range sights {
		ok := fxSightingQuote(page, rdDeref(x.quote), &idx)
		if _, err := tx.Exec(ctx, "UPDATE sightings SET quote_located=$2 WHERE id=$1", x.id, ok); err != nil {
			return nil, err
		}
		if ok {
			found++
		} else {
			unfound++
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return grObj{{"annotations_moved", moved}, {"annotations_unplaced", lost}, {"sighting_quotes_found", found},
		{"sighting_quotes_not_found", unfound}}, nil
}

// fxReplacePage is pagefix.replace_page_text.
func (s *Server) fxReplacePage(ctx context.Context, docID, idx int64, text, method string) (grObj, error) {
	old, meta, err := s.fxPageState(ctx, docID, idx)
	if err != nil {
		return nil, err
	}
	text = grStrip(text)
	if text == "" {
		return nil, fxErrf("the new text is empty; the page was left as it was")
	}
	if text == grStrip(old) {
		return grObj{{"changed", false}, {"old_chars", int64(grLen(old))}, {"new_chars", int64(grLen(text))}, {"method", method}}, nil
	}
	history := fxPushHistory(fxHistory(meta), idx, method, old)
	counts, err := s.fxWritePage(ctx, docID, idx, text, history)
	if err != nil {
		return nil, err
	}
	return append(grObj{{"changed", true}, {"old_chars", int64(grLen(old))}, {"new_chars", int64(grLen(text))},
		{"method", method}}, counts...), nil
}

// fxRevertPage is pagefix.revert_page.
func (s *Server) fxRevertPage(ctx context.Context, docID, idx int64) (grObj, error) {
	_, meta, err := s.fxPageState(ctx, docID, idx)
	if err != nil {
		return nil, err
	}
	history := fxHistory(meta)
	key := strconv.FormatInt(idx, 10)
	hist, _ := history.get(key).([]any)
	if len(hist) == 0 {
		return nil, fxErrf("page %d of document %d has no earlier text to go back to", idx+1, docID)
	}
	last, _ := hist[len(hist)-1].(grObj)
	hist = hist[:len(hist)-1]
	if len(hist) > 0 {
		history = fxSet(history, key, hist)
	} else {
		history = fxDel(history, key)
	}
	text, ok := last.get("text").(string)
	if !ok {
		return nil, fmt.Errorf("page_history entry for page %d has no text", idx)
	}
	counts, err := s.fxWritePage(ctx, docID, idx, text, history)
	if err != nil {
		return nil, err
	}
	return append(grObj{{"restored_chars", int64(grLen(text))}, {"undid", last.get("replaced_by")}}, counts...), nil
}

// ── re-reading with the vision model ──────────────────────────────────────────────────────────────────

// The prompts of dixie/media.py (OCR_PROMPT, IMAGE_PROMPT) and its model alias.
const (
	fxVisionAlias    = "vision"
	fxVisionFallback = "huggingface/Qwen/Qwen3-VL-30B-A3B-Instruct"
	fxOCRPrompt      = "Transcribe all text in this scanned page exactly, in reading order, keeping line breaks. " +
		"Mark redactions as [REDACTED] and illegible words as [illegible]. Output only the text."
	fxImagePrompt = "You are cataloguing an image from a document release for an archive.\n" +
		"TEXT: transcribe every word visible in the image exactly (stamps, captions, labels, readouts, " +
		"handwriting); write 'none' if there is none.\n" +
		"DESCRIPTION: describe factually what the image shows: type (photo, scan, chart, map, diagram, screenshot), " +
		"subjects, setting, notable details. No speculation about meaning.\n" +
		"Answer in exactly that two-part format."
)

var fxImageSuffixes = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".tif": true, ".tiff": true,
	".webp": true, ".gif": true, ".bmp": true}

var fxThinkRe = regexp.MustCompile(`^<think>[\s\S]*?</think>\s*`)

// fxOpaque shows an image with its alpha channel dropped, as Pillow's convert("RGB") does.
type fxOpaque struct{ image.Image }

func (o fxOpaque) ColorModel() color.Model { return color.RGBAModel }
func (o fxOpaque) At(x, y int) color.Color {
	c := color.NRGBAModel.Convert(o.Image.At(x, y)).(color.NRGBA)
	return color.RGBA{c.R, c.G, c.B, 255}
}

// fxShrink is media.shrink_for_model: the image as RGB JPEG (quality 88) no larger than maxSide px.
func fxShrink(data []byte, maxSide int) ([]byte, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("cannot identify image file: %w", err)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w > maxSide || h > maxSide { // Image.thumbnail: keep the aspect, round to the nearest pixel
		if w >= h {
			h = max(1, int(float64(h)*float64(maxSide)/float64(w)+0.5))
			w = maxSide
		} else {
			w = max(1, int(float64(w)*float64(maxSide)/float64(h)+0.5))
			h = maxSide
		}
	}
	src := fxOpaque{img} // convert("RGB") drops the alpha channel
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	if w == b.Dx() && h == b.Dy() {
		draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
	} else {
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, b, xdraw.Src, nil)
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 88}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// fxVision is media.vision: one user message with the prompt and the images as data URLs, temperature 0.1,
// usage kind "vision"; a leading <think> block is removed.
func (s *Server) fxVision(ctx context.Context, prompt string, images [][]byte, maxTokens int) (string, error) {
	ref, err := llm.Resolve(ctx, s.Pool, fxVisionAlias, "")
	if err != nil {
		return "", err
	}
	parts := []llm.Part{{Type: "text", Text: prompt}}
	for _, img := range images {
		mime := "image/jpeg"
		if bytes.HasPrefix(img, []byte("\x89PNG")) {
			mime = "image/png"
		}
		parts = append(parts, llm.Part{Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:" + mime + ";base64," +
			base64.StdEncoding.EncodeToString(img)}})
	}
	res, err := s.chat().llmClient(s).Complete(ctx, ref, []llm.Message{{Role: "user", Parts: parts}},
		llm.Options{Temperature: llm.Temp(0.1), MaxTokens: maxTokens, Meta: llm.Meta{Kind: "vision"}})
	if err != nil {
		return "", err
	}
	return fxThinkRe.ReplaceAllString(grStrip(res.Text), ""), nil
}

var fxPageOfRe = regexp.MustCompile(`^page \d+ of (\d+)$`)

// fxRenderPDF renders page idx of a PDF through the worker (as JPEG bytes).
func (s *Server) fxRenderPDF(ctx context.Context, path string, idx int64, key string) ([]byte, error) {
	body := map[string]any{"path": path, "page": idx, "dpi": 220, "key": nil, "inline": true}
	if key != "" && rdSafeKey.MatchString(key) {
		body["key"] = key
	}
	if g, rangeErr, ok := pdfRenderLocal(ctx, path, idx, pdf.SnapDPI(220)); ok {
		if rangeErr != nil {
			if m := pdfPageOfRe.FindStringSubmatch(rangeErr.Error()); m != nil {
				return nil, fxErrf("the PDF has %s pages; page %d is not in it", m[2], idx+1)
			}
			return nil, rangeErr
		}
		return g, nil
	}
	var jpg []byte
	err := s.workerPost(ctx, "/render", body, &jpg, 2*time.Minute)
	var we *workerError
	if errors.As(err, &we) && we.Status == http.StatusNotFound {
		if m := fxPageOfRe.FindStringSubmatch(we.Msg); m != nil {
			return nil, fxErrf("the PDF has %s pages; page %d is not in it", m[1], idx+1)
		}
	}
	return jpg, err
}

// fxUnreliable is pagefix.unreliable: a sentence repeated over and over, or far more text than the page had.
func fxUnreliable(old, text string) string {
	var pieces []string
	add := func(p string) {
		if p = grStrip(p); grLen(p) >= 20 {
			pieces = append(pieces, strings.ToLower(p))
		}
	}
	// re.split(r"(?<=[.!?])\s+|\n+", text)
	rs := []rune(text)
	from := 0
	for i := 0; i < len(rs); {
		if rs[i] == '\n' {
			add(string(rs[from:i]))
			for i < len(rs) && rs[i] == '\n' {
				i++
			}
			from = i
			continue
		}
		if rdPyIsSpace(rs[i]) && i > 0 && strings.ContainsRune(".!?", rs[i-1]) {
			add(string(rs[from:i]))
			for i < len(rs) && rdPyIsSpace(rs[i]) {
				i++
			}
			from = i
			continue
		}
		i++
	}
	add(string(rs[from:]))
	if len(pieces) > 0 {
		counts := map[string]int{}
		var order []string
		for _, p := range pieces {
			if counts[p] == 0 {
				order = append(order, p)
			}
			counts[p]++
		}
		top, n := "", 0
		for _, p := range order {
			if counts[p] > n {
				top, n = p, counts[p]
			}
		}
		if n >= 4 {
			return fmt.Sprintf("'%s…' repeated %d times", cutRunes(top, 40), n)
		}
	}
	lo, ln := grLen(old), grLen(text)
	if old != "" && ln > max(3*lo, lo+6000) {
		return fmt.Sprintf("%d characters where the page had %d", ln, lo)
	}
	return ""
}

// fxRereadPage is pagefix.reread_page.
func (s *Server) fxRereadPage(ctx context.Context, docID, idx int64) (grObj, error) {
	var metaRaw *string
	var kind *string
	err := s.Pool.QueryRow(ctx, "SELECT meta::text, kind FROM documents WHERE id=$1", docID).Scan(&metaRaw, &kind)
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var old *string
	if err := s.Pool.QueryRow(ctx, "SELECT text FROM doc_pages WHERE document_id=$1 AND idx=$2", docID, idx).Scan(&old); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if !found {
		return nil, fxErrf("no document %d", docID)
	}
	if old == nil {
		return nil, fxErrf("document %d has no page %d", docID, idx+1)
	}
	var meta grObj
	if metaRaw != nil {
		meta, _ = grDecode([]byte(*metaRaw)).(grObj)
	}
	p := ""
	if v, ok := meta.get("original_path").(string); ok {
		p = v
	}
	if lp, _ := meta.get("library_path").(string); lp != "" {
		if r := paths.ResolveDocFile(lp, ""); r != "" {
			p = r
		}
	}
	path := filepath.Clean(p) // Path("") is "."
	if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
		return nil, fxErrf("the source file is not on disk (%s), so the page can't be re-read", path)
	}
	suffix := strings.ToLower(pySuffix(path))
	var text, method string
	switch {
	case suffix == ".pdf":
		key, _ := meta.get("sha256").(string)
		page, err := s.fxRenderPDF(ctx, path, idx, key)
		if err != nil {
			return nil, err
		}
		img, err := fxShrink(page, 2000)
		if err != nil {
			return nil, err
		}
		if text, err = s.fxVision(ctx, fxOCRPrompt, [][]byte{img}, 4000); err != nil {
			return nil, err
		}
		method = "vision OCR"
		if grLen(grStrip(text)) < 40 { // an image page: describe it as the importer does
			small, err := fxShrink(page, 1800)
			if err != nil {
				return nil, err
			}
			desc, err := s.fxVision(ctx, fxImagePrompt, [][]byte{small}, 900)
			if err != nil {
				return nil, err
			}
			lead := ""
			if t := grStrip(text); t != "" {
				lead = t + "\n\n"
			}
			text = lead + "[page image]\n" + grStrip(desc)
			method = "vision description"
		}
	case fxImageSuffixes[suffix] && idx == 0:
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		img, err := fxShrink(data, 1800)
		if err != nil {
			return nil, err
		}
		if text, err = s.fxVision(ctx, fxImagePrompt, [][]byte{img}, 900); err != nil {
			return nil, err
		}
		method = "vision description"
	default:
		what := suffix
		if what == "" {
			what = "this file"
		}
		return nil, fxErrf("re-reading is supported for PDF pages and images, not %s", what)
	}
	text = grStrip(text)
	if text == "" {
		return nil, fxErrf("the vision model returned no text; the page was left as it was")
	}
	if why := fxUnreliable(*old, text); why != "" {
		return nil, fxErrf("the vision transcription looks unreliable (%s); the page was left as it was", why)
	}
	changed := text != grStrip(*old)
	counts := grObj{{"annotations_moved", int64(0)}, {"annotations_unplaced", int64(0)}}
	if changed {
		history := fxPushHistory(fxHistory(meta), idx, method, *old)
		if counts, err = s.fxWritePage(ctx, docID, idx, text, history); err != nil {
			return nil, err
		}
	}
	return append(grObj{{"old_chars", int64(grLen(*old))}, {"new_chars", int64(grLen(text))}, {"changed", changed},
		{"method", method}}, counts...), nil
}

// pageFix serves POST /doc/<id>/{edit,reread,revert}/<idx> (web_review.page_change).
func (s *Server) pageFix(w http.ResponseWriter, r *http.Request, what string, docID, idx int64) {
	if r.Method != http.MethodPost {
		fxMethodNotAllowed(w, "POST")
		return
	}
	data := fxJSONBody(r)
	if data == nil {
		nwBad(w, r, http.StatusBadRequest, "send JSON")
		return
	}
	ctx := r.Context()
	var res grObj
	var err error
	switch what {
	case "edit":
		text, ok := data.Get("text").(string)
		if !ok {
			nwBad(w, r, http.StatusBadRequest, "text is required")
			return
		}
		res, err = s.fxReplacePage(ctx, docID, idx, text, "hand edit (web)")
	case "reread":
		res, err = s.fxRereadPage(ctx, docID, idx)
	default:
		res, err = s.fxRevertPage(ctx, docID, idx)
	}
	var pe *fxPageError
	if errors.As(err, &pe) {
		nwBad(w, r, http.StatusConflict, pe.msg)
		return
	}
	if err != nil {
		fxServerError(w, r, err)
		return
	}
	nwWriteJSON(w, r, http.StatusOK, res)
}
