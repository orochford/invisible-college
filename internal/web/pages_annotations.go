package web

// Highlights and notes made in the reader, the writes of dixie/web_annotations.py:
//
//	POST /doc/<id>/annotations               {page, quote, start?, end?, note?, colour?, tags?}: a highlight (no
//	                                         note) or a note; the quote is checked against the page text (offsets
//	                                         first, then its first occurrence); quote "" = a note on the page
//	POST /doc/<id>/annotations/<aid>         {note?, colour?, tags?}: change a note, its colour or its tags
//	POST /doc/<id>/annotations/<aid>/delete  delete it
//
// `#tags` written in the note become tags; the colour is kept as a tag hl-<colour> (yellow, the default, has
// none). Each write embeds "quote\nnote" for search_annotations with the configured embedding model; when that
// fails the annotation is saved without a vector and the answer says so (embedded: false, warning).
// Writes need the token, a JSON body and an Origin (or Referer) of this server (jsonPost).

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"dixie/internal/rag"
)

const (
	anMaxQuote   = 4000
	anMaxNote    = 20000
	anGuardMsg   = "needs the token, JSON and this page's origin"
	anEmbedWarn  = "saved without a search embedding (the embedding service did not answer): list_annotations shows it, search_annotations will not find it until the note is saved again"
	anColourList = "yellow, green, blue, pink"
)

// [\w-]+ as Python's Unicode \w
var (
	anTagRe    = regexp.MustCompile(`#([\p{L}\p{N}_-]+)`)
	anSpacesRe = regexp.MustCompile(`[ \t]{2,}`)
)

// anSplitNote is web_annotations.split_note: 'claim #grusch #testimony' -> ('claim', ['grusch', 'testimony']).
// A tag starts at the beginning or after whitespace ((?<!\S)#).
func anSplitNote(value string) (string, []string) {
	var tags []string
	var keep strings.Builder
	last := 0
	for _, m := range anTagRe.FindAllStringSubmatchIndex(value, -1) {
		if m[0] > 0 {
			prev := []rune(value[:m[0]])
			if !rdPyIsSpace(prev[len(prev)-1]) {
				continue
			}
		}
		tags = append(tags, value[m[2]:m[3]])
		keep.WriteString(value[last:m[0]])
		last = m[1]
	}
	keep.WriteString(value[last:])
	lines := strings.Split(keep.String(), "\n")
	for i, l := range lines {
		lines[i] = grStrip(anSpacesRe.ReplaceAllString(l, " "))
	}
	return grStrip(strings.Join(lines, "\n")), tags
}

// anWithColour is with_colour: the tags without colour tags, plus hl-<colour> unless yellow.
func anWithColour(tags []string, colour string) []string {
	out := []string{}
	for _, t := range tags {
		if !rdIsColourTag(t) {
			out = append(out, t)
		}
	}
	if anIsColour(colour) && colour != "yellow" {
		out = append(out, "hl-"+colour)
	}
	return out
}

func anIsColour(c string) bool {
	for _, x := range rdColours {
		if c == x {
			return true
		}
	}
	return false
}

// anNormalizeTags is repo.normalize_tags: lower case, trimmed, no leading '#', spaces to dashes, deduped.
func anNormalizeTags(tags []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, t := range tags {
		t = strings.ReplaceAll(strings.ToLower(strings.TrimLeft(grStrip(t), "#")), " ", "-")
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

// anNoteTags is routes.note_tags: the note's text and #tags, plus up to 30 tags from a "tags" list.
func anNoteTags(note, extra any) (string, []string) {
	s := ""
	if anJtruthy(note) {
		s = anPyStr(note)
	}
	text, tags := anSplitNote(cutRunes(s, anMaxNote))
	if l, ok := extra.([]any); ok {
		var more []string
		for _, t := range l {
			if v := anPyStr(t); grStrip(v) != "" {
				more = append(more, v)
			}
		}
		if len(more) > 30 {
			more = more[:30]
		}
		tags = append(tags, more...)
	}
	return text, tags
}

// anEmbed is web_annotations._embed: the vector of "quote\nnote", or "" when the embedding fails.
func (s *Server) anEmbed(ctx context.Context, quote, note string) string {
	vs, err := s.fxEmbed(ctx, []string{cutRunes(quote+"\n"+note, 8000)})
	if err != nil || len(vs) != 1 || len(vs[0]) == 0 {
		return ""
	}
	return rag.VectorLiteral(vs[0])
}

func (s *Server) anGet(ctx context.Context, aid int64) (*rdAnn, error) {
	rows, err := s.Pool.Query(ctx, rdAnnSelect+"WHERE a.id=$1", aid)
	if err != nil {
		return nil, err
	}
	a, err := pgx.CollectOneRow(rows, rdScanAnn)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func (s *Server) anPageText(ctx context.Context, docID, idx int64) (*string, error) {
	var text *string
	err := s.Pool.QueryRow(ctx, "SELECT text FROM doc_pages WHERE document_id=$1 AND idx=$2", docID, idx).Scan(&text)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return text, err
}

func anVec(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// annotationCreate is POST /doc/<id>/annotations.
func (s *Server) annotationCreate(w http.ResponseWriter, r *http.Request, docID int64) {
	data := s.jsonPost(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, anGuardMsg)
		return
	}
	idx, err := fxPyInt(data.Get("page"))
	if err != nil || idx < -1<<31 || idx > 1<<31-1 {
		nwBad(w, r, http.StatusBadRequest, "page needed")
		return
	}
	ctx := r.Context()
	text, err := s.anPageText(ctx, docID, idx)
	if err != nil {
		fxServerError(w, r, err)
		return
	}
	if text == nil {
		nwBad(w, r, http.StatusNotFound, "no such page")
		return
	}
	quote := ""
	if q := data.Get("quote"); anJtruthy(q) {
		quote = cutRunes(anPyStr(q), anMaxQuote)
	}
	note, tags := anNoteTags(data.Get("note"), data.Get("tags"))
	colour := "yellow"
	if c := data.Get("colour"); anJtruthy(c) {
		colour = anPyStr(c)
	}
	if !anIsColour(colour) {
		nwBad(w, r, http.StatusBadRequest, "colour is one of "+anColourList)
		return
	}
	var start, end *int64
	if grStrip(quote) != "" {
		num := func(k string) *int64 {
			if !data.Has(k) {
				return nil
			}
			n, err := fxPyInt(data.Get(k))
			if err != nil {
				return nil
			}
			return &n
		}
		at := rdPlace(*text, &quote, num("start"), num("end"))
		if at == nil {
			nwBad(w, r, http.StatusConflict, "the selected text was not found on this page")
			return
		}
		start, end = &at[0], &at[1]
		quote = string([]rune(*text)[at[0]:at[1]])
	} else if note == "" {
		nwBad(w, r, http.StatusBadRequest, "select a passage, or write a note")
		return
	} else {
		quote = ""
	}
	vec := s.anEmbed(ctx, quote, note)
	kind := "highlight"
	if note != "" {
		kind = "note"
	}
	var aid int64
	if err := s.Pool.QueryRow(ctx, "INSERT INTO annotations(document_id,page_idx,start_offset,end_offset,quote,note,kind,tags,"+
		"created_by,embedding) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::text::vector) RETURNING id",
		docID, idx, start, end, quote, note, kind, anNormalizeTags(anWithColour(tags, colour)), "you", anVec(vec)).Scan(&aid); err != nil {
		fxServerError(w, r, err)
		return
	}
	a, err := s.anGet(ctx, aid)
	if err != nil || a == nil {
		fxServerError(w, r, errors.Join(err, errors.New("annotation not found after insert")))
		return
	}
	var at []int64
	if quote != "" {
		at = []int64{*start, *end}
	}
	out := grObj{{"annotation", rdAnnJSON(*a, at)}, {"embedded", vec != ""}}
	if vec == "" {
		out = append(out, grKV{"warning", anEmbedWarn})
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

// annotationOwn is routes.own: the annotation when it belongs to the document.
func (s *Server) annotationOwn(ctx context.Context, docID, aid int64) (*rdAnn, error) {
	a, err := s.anGet(ctx, aid)
	if err != nil || a == nil || a.doc != docID {
		return nil, err
	}
	return a, nil
}

// annotationUpdate is POST /doc/<id>/annotations/<aid>.
func (s *Server) annotationUpdate(w http.ResponseWriter, r *http.Request, docID, aid int64) {
	data := s.jsonPost(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, anGuardMsg)
		return
	}
	ctx := r.Context()
	a, err := s.annotationOwn(ctx, docID, aid)
	if err != nil {
		fxServerError(w, r, err)
		return
	}
	if a == nil {
		nwBad(w, r, http.StatusNotFound, "no such annotation on this document")
		return
	}
	tags := append([]string{}, a.tags...)
	var note, kind *string
	vec := ""
	if data.Has("note") || data.Has("tags") {
		var nv any = rdDeref(a.note)
		if a.note == nil {
			nv = nil
		}
		if data.Has("note") {
			nv = data.Get("note")
		}
		n, newTags := anNoteTags(nv, data.Get("tags"))
		if n == "" && rdDeref(a.quote) == "" {
			nwBad(w, r, http.StatusBadRequest, "a page note needs some text; delete it instead")
			return
		}
		var keep []string
		for _, t := range tags {
			if t == "ask" {
				keep = append(keep, t)
			}
		}
		keep = append(keep, newTags...)
		for _, t := range tags {
			if strings.HasPrefix(t, "hl-") {
				keep = append(keep, t)
			}
		}
		tags = keep
		k := "highlight"
		switch {
		case rdDeref(a.kind) == "question":
			k = "question"
		case n != "":
			k = "note"
		}
		note, kind = &n, &k
		vec = s.anEmbed(ctx, rdDeref(a.quote), n)
	}
	if data.Has("colour") {
		c, _ := data.Get("colour").(string)
		if !anIsColour(c) {
			nwBad(w, r, http.StatusBadRequest, "colour is one of "+anColourList)
			return
		}
		tags = anWithColour(tags, c)
	}
	// repo.update_annotation(add_tags=tags, remove_tags=[old tags not in tags])
	keepSet := map[string]bool{}
	for _, t := range tags {
		keepSet[t] = true
	}
	var remove []string
	for _, t := range a.tags {
		if !keepSet[t] {
			remove = append(remove, t)
		}
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		fxServerError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	var cur []string
	if err := tx.QueryRow(ctx, "SELECT tags FROM annotations WHERE id=$1", a.id).Scan(&cur); err != nil {
		fxServerError(w, r, err)
		return
	}
	all := anNormalizeTags(append(append([]string{}, cur...), tags...))
	drop := map[string]bool{}
	for _, t := range anNormalizeTags(remove) {
		drop[t] = true
	}
	final := []string{}
	for _, t := range all {
		if !drop[t] {
			final = append(final, t)
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE annotations SET note=coalesce($2,note), kind=coalesce($3,kind), tags=$4, "+
		"embedding=coalesce($5::text::vector, embedding), updated_at=now() WHERE id=$1", a.id, note, kind, final, anVec(vec)); err != nil {
		fxServerError(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		fxServerError(w, r, err)
		return
	}
	if a, err = s.anGet(ctx, a.id); err != nil || a == nil {
		fxServerError(w, r, errors.Join(err, errors.New("annotation gone after update")))
		return
	}
	text, err := s.anPageText(ctx, a.doc, a.page)
	if err != nil {
		fxServerError(w, r, err)
		return
	}
	var embedded any
	if note != nil {
		embedded = vec != ""
	}
	out := grObj{{"annotation", rdAnnJSON(*a, rdPlace(rdDeref(text), a.quote, a.start, a.end))}, {"embedded", embedded}}
	if note != nil && vec == "" {
		out = append(out, grKV{"warning", anEmbedWarn})
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

// annotationDelete is POST /doc/<id>/annotations/<aid>/delete.
func (s *Server) annotationDelete(w http.ResponseWriter, r *http.Request, docID, aid int64) {
	if s.jsonPost(r) == nil {
		nwBad(w, r, http.StatusForbidden, anGuardMsg)
		return
	}
	ctx := r.Context()
	a, err := s.annotationOwn(ctx, docID, aid)
	if err != nil {
		fxServerError(w, r, err)
		return
	}
	if a == nil {
		nwBad(w, r, http.StatusNotFound, "no such annotation on this document")
		return
	}
	if _, err := s.Pool.Exec(ctx, "DELETE FROM annotations WHERE id=$1", a.id); err != nil {
		fxServerError(w, r, err)
		return
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"deleted", a.id}})
}
