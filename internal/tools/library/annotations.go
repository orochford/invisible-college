package library

// Annotations, knowledge search and notes (dixie/tools.py's knowledge and annotation tools).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"

	"dixie/internal/agent"
	"dixie/internal/clijobs"
	"dixie/internal/rag"
)

type annotation struct {
	ID, DocumentID      int64
	PageIdx             int64
	Quote, Note, Kind   string
	Tags                []string
	CreatedBy, DocTitle string
	PageLabel           *string
	Score               float64
}

const annSelect = "SELECT a.id, a.document_id, a.page_idx, a.quote, a.note, a.kind, coalesce(a.tags, '{}'), a.created_by, " +
	"d.title AS document_title, pg.label AS page_label FROM annotations a JOIN documents d ON d.id=a.document_id " +
	"LEFT JOIN doc_pages pg ON pg.document_id=a.document_id AND pg.idx=a.page_idx "

func scanAnn(row pgx.Row, score bool) (*annotation, error) {
	var a annotation
	dest := []any{&a.ID, &a.DocumentID, &a.PageIdx, &a.Quote, &a.Note, &a.Kind, &a.Tags, &a.CreatedBy, &a.DocTitle, &a.PageLabel}
	if score {
		dest = append([]any{&a.Score}, dest...)
	}
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	return &a, nil
}

func getAnn(ctx context.Context, q querier, id int64) (*annotation, error) {
	a, err := scanAnn(q.QueryRow(ctx, annSelect+"WHERE a.id=$1", id), false)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

func listAnns(ctx context.Context, q querier, docID *int64, tag, kind *string, limit int64) ([]*annotation, error) {
	var tagArg, kindArg any
	if tag != nil && *tag != "" {
		if n := normTags([]string{*tag}); len(n) > 0 {
			tagArg = n[0]
		}
	}
	if kind != nil {
		kindArg = *kind
	}
	rows, err := q.Query(ctx, annSelect+"WHERE ($1::int IS NULL OR a.document_id=$1) AND ($2::text IS NULL OR $2 = ANY(a.tags)) "+
		"AND ($3::text IS NULL OR a.kind=$3) ORDER BY a.document_id, a.page_idx, a.start_offset NULLS LAST, a.id LIMIT $4",
		docID, tagArg, kindArg, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*annotation
	for rows.Next() {
		a, err := scanAnn(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// formatAnn is tools.format_annotation.
func formatAnn(a *annotation) string {
	where := ""
	if pyIsDigit(deref(a.PageLabel)) {
		where = "p. " + *a.PageLabel
	} else {
		where = deref(a.PageLabel)
	}
	if where == "" {
		where = fmt.Sprintf("page %d", a.PageIdx+1)
	}
	quote, note, tags := "", "", ""
	if a.Quote != "" {
		quote = ` "` + cut(a.Quote, 300) + `"`
	}
	if a.Note != "" {
		note = " — " + a.Note
	}
	if len(a.Tags) > 0 {
		tags = " #" + strings.Join(a.Tags, " #")
	}
	return fmt.Sprintf("[ann %d] %s · doc %d %s, %s%s%s%s (by %s)", a.ID, a.Kind, a.DocumentID, a.DocTitle, where, quote, note, tags, a.CreatedBy)
}

// embedOne is RAG.embed_one.
func (t *tc) embedOne(ctx context.Context, text string) ([]float32, error) {
	if t.env.Models == nil {
		return nil, toolErr("knowledge base unavailable")
	}
	vs, err := t.env.Models.Embed(ctx, clijobs.EmbeddingModel(), []string{text})
	if err != nil {
		return nil, err
	}
	if len(vs) != 1 {
		return nil, fmt.Errorf("embedding returned %d vectors", len(vs))
	}
	return vs[0], nil
}

func pyIsSpace(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) }

// locateQuote is tools.locate_quote: exact first, then whitespace- and case-insensitive; offsets in code points.
func locateQuote(pages []page, quote string, hint *int) (idx, start, end int, ok bool) {
	order := make([]page, 0, len(pages))
	if hint != nil {
		for _, p := range pages {
			if p.Idx == *hint {
				order = append(order, p)
			}
		}
	}
	for _, p := range pages {
		if hint == nil || p.Idx != *hint {
			order = append(order, p)
		}
	}
	q := []rune(quote)
	for _, p := range order {
		if i := strings.Index(p.Text, quote); i >= 0 {
			s := runeLen(p.Text[:i])
			return p.Idx, s, s + len(q), true
		}
	}
	target := []rune(normSpaces(quote))
	if len(target) == 0 {
		return 0, 0, 0, false
	}
	for _, p := range order {
		var norm []rune
		var mapping []int
		prevSpace := false
		for i, ch := range []rune(p.Text) {
			if pyIsSpace(ch) {
				if prevSpace || len(norm) == 0 {
					continue
				}
				norm = append(norm, ' ')
				prevSpace = true
			} else {
				norm = append(norm, []rune(strings.ToLower(string(ch)))...)
				prevSpace = false
			}
			mapping = append(mapping, i)
		}
		if pos := runeIndex(norm, target); pos >= 0 && pos+len(target)-1 < len(mapping) {
			return p.Idx, mapping[pos], mapping[pos+len(target)-1] + 1, true
		}
	}
	return 0, 0, 0, false
}

// normSpaces is tools._norm: whitespace runs to one space, stripped, lower case.
func normSpaces(s string) string {
	return strings.ToLower(strings.Join(strings.FieldsFunc(s, pyIsSpace), " "))
}

func runeIndex(hay, needle []rune) int {
	for i := 0; i+len(needle) <= len(hay); i++ {
		match := true
		for j := range needle {
			if hay[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func runeSlice(s string, lo, hi int) string {
	r := []rune(s)
	lo, hi = pySlice(len(r), lo, hi)
	return string(r[lo:hi])
}

func init() {
	add("list_annotations", params("", "document_id", "tag", "kind", "limit"), listAnnotationsTool)
	add("search_annotations", params("", "query!", "document_id", "top_k"), searchAnnotationsTool)
	add("annotate", params("", "document_id!", "quote!", "note", "kind", "tags", "page"), annotateTool)
	add("update_annotation", params("", "annotation_id!", "note", "kind", "add_tags", "remove_tags"), updateAnnotationTool)
	add("delete_annotation", params("", "annotation_id!"), deleteAnnotationTool)
	add("search_knowledge", params("", "query!", "top_k", "tags", "collections", "document_id"), searchKnowledgeTool)
	add("save_note", params("", "title!", "text!", "tags"), saveNoteTool)
	add("update_document", params("", "document_id!", "title", "add_tags", "remove_tags", "text"), updateDocumentTool)
}

func listAnnotationsTool(ctx context.Context, t *tc, a *Args) (string, error) {
	docID, err := a.IntP("document_id")
	if err != nil {
		return "", err
	}
	tag, err := a.StrP("tag")
	if err != nil {
		return "", err
	}
	kind, err := a.StrP("kind")
	if err != nil {
		return "", err
	}
	limit, err := a.Int("limit", 50)
	if err != nil {
		return "", err
	}
	rows, err := listAnns(ctx, t.db(), docID, tag, kind, min(max(limit, 1), 500))
	if err != nil {
		return "", err
	}
	lines := make([]string, len(rows))
	for i, x := range rows {
		lines[i] = formatAnn(x)
	}
	return agent.Truncate(joinOr(lines, "\n", "No annotations."), agent.MaxOutput), nil
}

func searchAnnotationsTool(ctx context.Context, t *tc, a *Args) (string, error) {
	query, err := a.Str("query", "")
	if err != nil {
		return "", err
	}
	docID, err := a.IntP("document_id")
	if err != nil {
		return "", err
	}
	topK, err := a.Int("top_k", 8)
	if err != nil {
		return "", err
	}
	vec, err := t.embedOne(ctx, query)
	if err != nil {
		return "", err
	}
	sel := strings.Replace(annSelect, "SELECT a.id", "SELECT 1 - (a.embedding <=> $1::text::vector) AS score, a.id", 1)
	rows, err := t.db().Query(ctx, sel+"WHERE a.embedding IS NOT NULL AND ($3::int IS NULL OR a.document_id=$3) "+
		"ORDER BY a.embedding <=> $1::text::vector LIMIT $2", rag.VectorLiteral(vec), min(max(topK, 1), 30), docID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		x, err := scanAnn(rows, true)
		if err != nil {
			return "", err
		}
		lines = append(lines, fmt.Sprintf("%.2f %s", x.Score, formatAnn(x)))
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return agent.Truncate(joinOr(lines, "\n", "No annotations match."), agent.MaxOutput), nil
}

func annotateTool(ctx context.Context, t *tc, a *Args) (string, error) {
	docID, err := a.Int("document_id", 0)
	if err != nil {
		return "", err
	}
	quote, err := a.Str("quote", "")
	if err != nil {
		return "", err
	}
	note, err := a.Str("note", "")
	if err != nil {
		return "", err
	}
	kind, err := a.Str("kind", "highlight")
	if err != nil {
		return "", err
	}
	tags, err := a.Strs("tags")
	if err != nil {
		return "", err
	}
	pg, err := a.IntP("page")
	if err != nil {
		return "", err
	}
	pages, err := getPages(ctx, t.db(), docID)
	if err != nil {
		return "", err
	}
	if len(pages) == 0 {
		return "", toolErr("no document %d", docID)
	}
	var hint *int
	if pg != nil && *pg != 0 {
		h := int(*pg - 1)
		hint = &h
	}
	idx, s, e, ok := locateQuote(pages, quote, hint)
	if !ok {
		return "", toolErr("quote not found in the document; copy it exactly from read_pages")
	}
	if idx >= len(pages) { // pages[page_idx] indexes the list by position (pages are 0..n-1)
		return "", fmt.Errorf("list index out of range")
	}
	exact := runeSlice(pages[idx].Text, s, e)
	vec, err := t.embedOne(ctx, exact+"\n"+note)
	if err != nil {
		return "", err
	}
	var id int64
	if err := t.db().QueryRow(ctx, "INSERT INTO annotations(document_id,page_idx,start_offset,end_offset,quote,note,kind,tags,created_by,"+
		"embedding) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::text::vector) RETURNING id", docID, idx, s, e, exact, note, kind,
		normTags(tags), t.agentName(), rag.VectorLiteral(vec)).Scan(&id); err != nil {
		return "", err
	}
	x, err := getAnn(ctx, t.db(), id)
	if err != nil {
		return "", err
	}
	return formatAnn(x), nil
}

func updateAnnotationTool(ctx context.Context, t *tc, a *Args) (string, error) {
	id, err := a.Int("annotation_id", 0)
	if err != nil {
		return "", err
	}
	note, err := a.StrP("note")
	if err != nil {
		return "", err
	}
	kind, err := a.StrP("kind")
	if err != nil {
		return "", err
	}
	add, err := a.Strs("add_tags")
	if err != nil {
		return "", err
	}
	remove, err := a.Strs("remove_tags")
	if err != nil {
		return "", err
	}
	cur, err := getAnn(ctx, t.db(), id)
	if err != nil {
		return "", err
	}
	if cur == nil {
		return "", toolErr("no annotation %d", id)
	}
	var vec any
	if note != nil {
		v, err := t.embedOne(ctx, cur.Quote+"\n"+*note)
		if err != nil {
			return "", err
		}
		vec = rag.VectorLiteral(v)
	}
	tags := normTags(append(append([]string{}, cur.Tags...), add...))
	drop := map[string]bool{}
	for _, x := range normTags(remove) {
		drop[x] = true
	}
	kept := []string{}
	for _, x := range tags {
		if !drop[x] {
			kept = append(kept, x)
		}
	}
	if _, err := t.db().Exec(ctx, "UPDATE annotations SET note=coalesce($2,note), kind=coalesce($3,kind), tags=$4, "+
		"embedding=coalesce($5::text::vector, embedding), updated_at=now() WHERE id=$1", id, note, kind, kept, vec); err != nil {
		return "", err
	}
	x, err := getAnn(ctx, t.db(), id)
	if err != nil {
		return "", err
	}
	return formatAnn(x), nil
}

func deleteAnnotationTool(ctx context.Context, t *tc, a *Args) (string, error) {
	id, err := a.Int("annotation_id", 0)
	if err != nil {
		return "", err
	}
	tag, err := t.db().Exec(ctx, "DELETE FROM annotations WHERE id=$1", id)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "", toolErr("no annotation %d", id)
	}
	return fmt.Sprintf("Deleted annotation %d.", id), nil
}

func searchKnowledgeTool(ctx context.Context, t *tc, a *Args) (string, error) {
	query, err := a.Str("query", "")
	if err != nil {
		return "", err
	}
	topK, err := a.Int("top_k", 5)
	if err != nil {
		return "", err
	}
	tags, err := a.Strs("tags")
	if err != nil {
		return "", err
	}
	colls, err := a.Strs("collections")
	if err != nil {
		return "", err
	}
	docID, err := a.IntP("document_id")
	if err != nil {
		return "", err
	}
	if t.env.Models == nil {
		return "", toolErr("knowledge base unavailable")
	}
	scope, docs := t.call.Turn.Collections, t.call.Turn.Documents // None: the turn's defaults
	if docID != nil && *docID != 0 {
		docs = []int64{*docID}
	} else if len(colls) > 0 {
		docs = nil // naming collections lifts a document default
	}
	if len(colls) > 0 {
		scope = nil
		if !(len(colls) == 1 && colls[0] == "*") {
			for _, name := range colls {
				c, err := getCollection(ctx, t.db(), name)
				if err != nil {
					return "", err
				}
				if c == nil {
					return "", toolErr("no collection '%s'; see list_collections", name)
				}
				scope = append(scope, c.ID)
			}
		}
	}
	res, err := rag.Search(ctx, t.db(), t.env.Models, query, rag.Options{TopK: int(topK), Collections: scope, Documents: docs, Tags: tags})
	if err != nil {
		return "", err
	}
	if res.KeywordOnly { // Python's search fails when the query can't be embedded
		return "", fmt.Errorf("%s", res.EmbedError)
	}
	if len(res.Chunks) == 0 {
		if len(tags) > 0 || len(colls) > 0 || (docID != nil && *docID != 0) {
			return "No matches. Try without the filters.", nil
		}
		return "No matches. The knowledge base may be empty.", nil
	}
	note := ""
	if res.RerankError != "" {
		note = "(reranker unavailable, results in fused order: " + res.RerankError + ")\n\n"
	}
	parts := make([]string, len(res.Chunks))
	for i, c := range res.Chunks {
		s := fmt.Sprintf("[doc %d: %s, %s] score=%.2f", c.DocumentID, c.DocumentTitle, c.Where(), c.Score)
		if c.Relevance != nil {
			s += fmt.Sprintf(" relevance=%.2f", *c.Relevance)
		}
		if len(c.Tags) > 0 {
			s += " tags=" + strings.Join(c.Tags, ",")
		}
		parts[i] = s + "\n" + c.Content
	}
	return note + strings.Join(parts, "\n\n---\n\n"), nil
}

func (t *tc) jobsEnv() *clijobs.Env {
	return &clijobs.Env{Pool: t.db(), Workspace: t.env.Workspace, Repo: t.env.Repo, WorkerURL: t.env.Worker, Embed: t.env.Models,
		Creatures: t.env.Has != nil && t.env.Has("creatures")}
}

func saveNoteTool(ctx context.Context, t *tc, a *Args) (string, error) {
	title, err := a.Str("title", "")
	if err != nil {
		return "", err
	}
	text, err := a.Str("text", "")
	if err != nil {
		return "", err
	}
	tags, err := a.Strs("tags")
	if err != nil {
		return "", err
	}
	if t.env.Models == nil {
		return "", toolErr("knowledge base unavailable")
	}
	id, n, err := clijobs.IngestText(ctx, t.jobsEnv(), title, "note://"+title, text, tags, t.agentName(), "note")
	if err != nil {
		return "", err
	}
	ids := "None"
	if id != 0 {
		ids = fmt.Sprint(id)
	}
	out := fmt.Sprintf("Saved note doc %s '%s' (%d chunk(s))", ids, title, n)
	if len(tags) > 0 {
		out += " tags " + pyList(tags)
	}
	return out + ".", nil
}

func updateDocumentTool(ctx context.Context, t *tc, a *Args) (string, error) {
	id, err := a.Int("document_id", 0)
	if err != nil {
		return "", err
	}
	title, err := a.StrP("title")
	if err != nil {
		return "", err
	}
	add, err := a.Strs("add_tags")
	if err != nil {
		return "", err
	}
	remove, err := a.Strs("remove_tags")
	if err != nil {
		return "", err
	}
	text, err := a.StrP("text")
	if err != nil {
		return "", err
	}
	var cur []string
	if err := t.db().QueryRow(ctx, "SELECT coalesce(tags, '{}') FROM documents WHERE id=$1", id).Scan(&cur); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", toolErr("no document %d", id)
		}
		return "", err
	}
	tags := normTags(append(append([]string{}, cur...), add...))
	drop := map[string]bool{}
	for _, x := range normTags(remove) {
		drop[x] = true
	}
	kept := []string{}
	for _, x := range tags {
		if !drop[x] {
			kept = append(kept, x)
		}
	}
	if _, err := t.db().Exec(ctx, "UPDATE documents SET title=coalesce($2,title), tags=$3, updated_at=now() WHERE id=$1", id, title, kept); err != nil {
		return "", err
	}
	d, err := getDoc(ctx, t.db(), id)
	if err != nil {
		return "", err
	}
	if d == nil {
		return "", toolErr("no document %d", id)
	}
	note := ""
	if text != nil {
		n, err := t.rewrite(ctx, id, *text)
		if err != nil {
			return "", err
		}
		note = fmt.Sprintf(", text replaced (%d chunks)", n)
	}
	return fmt.Sprintf("doc %d: '%s' tags [%s]%s.", d.ID, d.Title, joinOr(d.Tags, ", ", "-"), note), nil
}

// rewrite is RAG.rewrite: the document's content replaced in place as one page, re-embedded.
func (t *tc) rewrite(ctx context.Context, id int64, text string) (int, error) {
	if t.env.Models == nil {
		return 0, toolErr("knowledge base unavailable")
	}
	chunks := clijobs.ChunkText(text)
	if len(chunks) == 0 {
		return 0, &ValueError{"new text is empty"}
	}
	vecs, err := t.env.Models.Embed(ctx, clijobs.EmbeddingModel(), chunks)
	if err != nil {
		return 0, err
	}
	if len(vecs) != len(chunks) {
		return 0, fmt.Errorf("embedding: %d vectors for %d chunks", len(vecs), len(chunks))
	}
	tx, err := t.db().Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	// repo.replace_chunks
	if _, err := tx.Exec(ctx, "DELETE FROM chunks WHERE document_id=$1", id); err != nil {
		return 0, err
	}
	for i, c := range chunks {
		if _, err := tx.Exec(ctx, "INSERT INTO chunks(document_id,idx,content,embedding,page_idx) VALUES($1,$2,$3,$4::text::vector,$5)",
			id, i, c, rag.VectorLiteral(vecs[i]), 0); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE documents SET updated_at=now() WHERE id=$1", id); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	// repo.replace_pages
	if _, err := t.db().Exec(ctx, "DELETE FROM doc_pages WHERE document_id=$1", id); err != nil {
		return 0, err
	}
	if _, err := t.db().Exec(ctx, "INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,0,'1',$2)", id, strings.TrimSpace(text)); err != nil {
		return 0, err
	}
	return len(chunks), nil
}

// ValueError is a Python ValueError (shown as "Error: ValueError: <msg>").
type ValueError struct{ Msg string }

func (e *ValueError) Error() string { return e.Msg }
