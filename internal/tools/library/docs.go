package library

// Documents, tags, pages, collections, agents and workspace files (dixie/tools.py, collection_tools.py,
// repo.Repo's document queries).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	"dixie/internal/profile"
)

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// doc is models.Document with repo.DOC_COUNTS.
type doc struct {
	ID                         int64
	Title, Source, Kind        string
	Tags                       []string
	CreatedBy, Author, Pub     *string
	UpdatedAt                  time.Time
	PageCount, AnnotationCount int64
	CollectionID               *int64
	CollectionName             *string
}

const docCounts = "(SELECT count(*) FROM doc_pages pg WHERE pg.document_id=d.id) AS page_count, " +
	"(SELECT count(*) FROM annotations an WHERE an.document_id=d.id) AS annotation_count, " +
	"(SELECT co.name FROM collections co WHERE co.id=d.collection_id) AS collection_name"

const docCols = "d.id, d.title, d.source, d.kind, coalesce(d.tags, '{}'), d.created_by, d.author, d.published, " +
	"d.updated_at, d.collection_id, " + docCounts

func scanDoc(row pgx.Row) (*doc, error) {
	var d doc
	err := row.Scan(&d.ID, &d.Title, &d.Source, &d.Kind, &d.Tags, &d.CreatedBy, &d.Author, &d.Pub, &d.UpdatedAt,
		&d.CollectionID, &d.PageCount, &d.AnnotationCount, &d.CollectionName)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// citation is Document.citation.
func (d *doc) citation() string {
	author, pub := deref(d.Author), deref(d.Pub)
	if (d.Kind == "pdf" || d.Kind == "epub" || d.Kind == "book") && author != "" {
		if y := pyYear(pub); y != "" {
			return author + ", " + d.Title + " (" + y + ")"
		}
	}
	bits := []string{d.Title}
	if author != "" {
		bits = append(bits, author)
	}
	if pub != "" {
		bits = append(bits, cut(pub, 10))
	}
	return strings.Join(bits, ", ")
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// normTags is repo.normalize_tags.
func normTags(tags []string) []string {
	out := []string{}
	for _, t := range tags {
		t = strings.ToLower(strings.TrimLeft(strings.TrimSpace(t), "#"))
		t = strings.ReplaceAll(t, " ", "-")
		if t == "" {
			continue
		}
		dup := false
		for _, o := range out {
			if o == t {
				dup = true
			}
		}
		if !dup {
			out = append(out, t)
		}
	}
	return out
}

// listDocuments is repo.list_documents (order recent or author).
func listDocuments(ctx context.Context, q querier, tag, title *string, limit int64, collID *int64, order string) ([]*doc, error) {
	var tagArg any
	if tag != nil && *tag != "" {
		if n := normTags([]string{*tag}); len(n) > 0 {
			tagArg = n[0]
		}
	}
	var titleArg any
	if title != nil {
		titleArg = *title
	}
	orderSQL := "d.updated_at DESC, d.id DESC"
	if order == "author" {
		orderSQL = "lower(coalesce(d.author, '~')), d.published, lower(d.title)"
	}
	rows, err := q.Query(ctx, "SELECT "+docCols+" FROM documents d WHERE ($1::text IS NULL OR $1 = ANY(d.tags)) "+
		"AND ($2::text IS NULL OR d.title ILIKE '%' || $2 || '%' OR d.author ILIKE '%' || $2 || '%') "+
		"AND ($4::int IS NULL OR d.collection_id=$4) ORDER BY "+orderSQL+" LIMIT $3", tagArg, titleArg, limit, collID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*doc
	for rows.Next() {
		d, err := scanDoc(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func getDoc(ctx context.Context, q querier, id int64) (*doc, error) {
	d, err := scanDoc(q.QueryRow(ctx, "SELECT "+docCols+" FROM documents d WHERE d.id=$1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return d, err
}

type page struct {
	Idx         int
	Label, Text string
}

// getPages is repo.get_pages: the pages, or one page rebuilt from the chunks.
func getPages(ctx context.Context, q querier, id int64) ([]page, error) {
	rows, err := q.Query(ctx, "SELECT idx, label, text FROM doc_pages WHERE document_id=$1 ORDER BY idx", id)
	if err != nil {
		return nil, err
	}
	pages, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (page, error) {
		var p page
		return p, r.Scan(&p.Idx, &p.Label, &p.Text)
	})
	if err != nil || len(pages) > 0 {
		return pages, err
	}
	parts, err := chunkTexts(ctx, q, id)
	if err != nil || len(parts) == 0 {
		return nil, err
	}
	return []page{{0, "1", strings.Join(parts, "\n\n")}}, nil
}

func chunkTexts(ctx context.Context, q querier, id int64) ([]string, error) {
	rows, err := q.Query(ctx, "SELECT content FROM chunks WHERE document_id=$1 ORDER BY idx", id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// docText is the text half of repo.get_document.
func docText(ctx context.Context, q querier, id int64) (string, error) {
	rows, err := q.Query(ctx, "SELECT label, text FROM doc_pages WHERE document_id=$1 ORDER BY idx", id)
	if err != nil {
		return "", err
	}
	pages, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (page, error) {
		var p page
		return p, r.Scan(&p.Label, &p.Text)
	})
	if err != nil {
		return "", err
	}
	if len(pages) > 0 {
		parts := make([]string, len(pages))
		for i, p := range pages {
			head := ""
			if len(pages) > 1 {
				head = "[" + pageWhere(p.Label) + "]\n"
			}
			parts[i] = head + p.Text
		}
		return strings.Join(parts, "\n\n"), nil
	}
	parts, err := chunkTexts(ctx, q, id)
	return strings.Join(parts, "\n\n"), err
}

// collection is models.Collection with repo.COLL_STATS.
type collection struct {
	ID                     int64
	Name, Slug, Kind, Desc string
	SourceURL              *string
	Settings, Kinds        []byte
	Documents, Pages       int64
	Bytes                  int64
	MediaSeconds           float64
	Annotations, Entities  int64
}

const collStats = "(SELECT count(*) FROM documents d WHERE d.collection_id=co.id) AS documents, " +
	"(SELECT count(*) FROM doc_pages pg JOIN documents d ON d.id=pg.document_id WHERE d.collection_id=co.id) AS pages, " +
	"(SELECT coalesce(sum((d.meta->>'size')::bigint), 0) FROM documents d WHERE d.collection_id=co.id AND d.meta ? 'size') AS bytes, " +
	"(SELECT coalesce(sum((d.meta->'media'->>'duration')::float), 0) FROM documents d " +
	" WHERE d.collection_id=co.id AND d.meta->'media' ? 'duration') AS media_seconds, " +
	"(SELECT count(*) FROM annotations a JOIN documents d ON d.id=a.document_id WHERE d.collection_id=co.id) AS annotations, " +
	"(SELECT count(DISTINCT coalesce(e.entity_id, r.src_id)) FROM evidence e " +
	" LEFT JOIN relations r ON r.id=e.relation_id JOIN documents d ON d.id=e.document_id " +
	" WHERE d.collection_id=co.id) AS entities, " +
	"(SELECT coalesce(jsonb_object_agg(k, n), '{}'::jsonb) FROM (SELECT d.kind AS k, count(*) AS n " +
	" FROM documents d WHERE d.collection_id=co.id GROUP BY d.kind) x) AS kinds"

const collCols = "co.id, co.name, co.slug, coalesce(co.kind, 'records'), coalesce(co.description, ''), co.source_url, " +
	"coalesce(co.settings, '{}'::jsonb)::text, " + collStats

func scanColl(row pgx.Row) (*collection, error) {
	var c collection
	var settings, kinds string
	var ms *float64
	err := row.Scan(&c.ID, &c.Name, &c.Slug, &c.Kind, &c.Desc, &c.SourceURL, &settings, &c.Documents, &c.Pages,
		&c.Bytes, &ms, &c.Annotations, &c.Entities, &kinds)
	if err != nil {
		return nil, err
	}
	if ms != nil {
		c.MediaSeconds = *ms
	}
	c.Settings, c.Kinds = []byte(settings), []byte(kinds)
	return &c, nil
}

func listCollections(ctx context.Context, q querier) ([]*collection, error) {
	rows, err := q.Query(ctx, "SELECT "+collCols+" FROM collections co ORDER BY lower(co.name)")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*collection
	for rows.Next() {
		c, err := scanColl(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

// slugify is research.slugify.
func slugify(text string, limit int) string {
	s := strings.Trim(slugRe.ReplaceAllString(strings.ToLower(text), "-"), "-")
	s = strings.TrimRight(cut(s, limit), "-")
	if s == "" {
		return "topic"
	}
	return s
}

// getCollection is repo.get_collection: by id (digits), slug or name.
func getCollection(ctx context.Context, q querier, key string) (*collection, error) {
	var row pgx.Row
	if pyIsDigit(key) {
		id, err := strconv.ParseInt(key, 10, 64)
		if err != nil {
			return nil, err
		}
		row = q.QueryRow(ctx, "SELECT "+collCols+" FROM collections co WHERE co.id=$1", id)
	} else {
		row = q.QueryRow(ctx, "SELECT "+collCols+" FROM collections co WHERE co.slug=$1 OR lower(co.name)=lower($2)",
			slugify(key, 60), key)
	}
	c, err := scanColl(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

var collectionKinds = []string{"records", "books", "research", "web", "mixed"}

// ensureCollection is repo.ensure_collection(name, kind).
func ensureCollection(ctx context.Context, q *pgxpool.Pool, name, kind string) (*collection, error) {
	if c, err := getCollection(ctx, q, name); c != nil || err != nil {
		return c, err
	}
	ok := false
	for _, k := range collectionKinds {
		ok = ok || k == kind
	}
	if !ok {
		kind = "records"
	}
	if _, err := q.Exec(ctx, "INSERT INTO collections(name, slug, kind, description, source_url, settings) "+
		"VALUES($1,$2,$3,$4,$5,$6::jsonb) ON CONFLICT (slug) DO NOTHING", strings.TrimSpace(name), slugify(name, 60), kind,
		"", nil, "{}"); err != nil {
		return nil, err
	}
	return getCollection(ctx, q, name)
}

func init() {
	add("list_documents", params("", "tag", "title_contains", "limit", "collection"), listDocumentsTool)
	add("list_tags", params(""), listTagsTool)
	add("read_document", params("", "document_id!", "max_chars"), readDocumentTool)
	add("read_pages", params("", "document_id!", "start", "count"), readPagesTool)
	add("delete_document", params("", "document_id!", "reason"), deleteDocumentTool)
	add("list_agents", params(""), listAgentsTool)
	add("list_dir", params("", "path"), listDirTool)
	add("read_file", params("", "path!", "start_line", "max_lines"), readFileTool)
	add("list_collections", params(""), listCollectionsTool)
	add("collection_info", params("", "name!", "documents"), collectionInfoTool)
	add("move_to_collection", params("", "document_ids!", "collection!", "kind"), moveToCollectionTool)
}

func listDocumentsTool(ctx context.Context, t *tc, a *Args) (string, error) {
	tag, err := a.StrP("tag")
	if err != nil {
		return "", err
	}
	title, err := a.StrP("title_contains")
	if err != nil {
		return "", err
	}
	limit, err := a.Int("limit", 50)
	if err != nil {
		return "", err
	}
	coll, err := a.StrP("collection")
	if err != nil {
		return "", err
	}
	var cid *int64
	if coll != nil && *coll != "" {
		c, err := getCollection(ctx, t.db(), *coll)
		if err != nil {
			return "", err
		}
		if c == nil {
			return "", toolErr("no collection '%s'; see list_collections", *coll)
		}
		cid = &c.ID
	}
	docs, err := listDocuments(ctx, t.db(), tag, title, min(max(limit, 1), 500), cid, "recent")
	if err != nil {
		return "", err
	}
	if len(docs) == 0 {
		return "No documents match.", nil
	}
	lines := make([]string, len(docs))
	for i, d := range docs {
		in := ""
		if deref(d.CollectionName) != "" {
			in = " · in " + *d.CollectionName
		}
		by := deref(d.CreatedBy)
		if by == "" {
			by = "you"
		}
		lines[i] = fmt.Sprintf("%d: [%s] %s%s · tags [%s] · %d pages · %d annotations · added by %s %s", d.ID, d.Kind,
			d.citation(), in, joinOr(d.Tags, ", ", "-"), d.PageCount, d.AnnotationCount, by, d.UpdatedAt.UTC().Format("2006-01-02"))
	}
	return agent.Truncate(strings.Join(lines, "\n"), agent.MaxOutput), nil
}

func listTagsTool(ctx context.Context, t *tc, a *Args) (string, error) {
	rows, err := t.db().Query(ctx, "SELECT t, count(*) AS n FROM documents, unnest(tags) t GROUP BY t ORDER BY n DESC, t")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var parts []string
	for rows.Next() {
		var tag string
		var n int64
		if err := rows.Scan(&tag, &n); err != nil {
			return "", err
		}
		parts = append(parts, fmt.Sprintf("%s (%d)", tag, n))
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return joinOr(parts, ", ", "No tags yet."), nil
}

func readDocumentTool(ctx context.Context, t *tc, a *Args) (string, error) {
	id, err := a.Int("document_id", 0)
	if err != nil {
		return "", err
	}
	maxChars, err := a.Int("max_chars", 12000)
	if err != nil {
		return "", err
	}
	d, err := getDoc(ctx, t.db(), id)
	if err != nil {
		return "", err
	}
	if d == nil {
		return "", toolErr("no document %d", id)
	}
	text, err := docText(ctx, t.db(), id)
	if err != nil {
		return "", err
	}
	head := fmt.Sprintf("doc %d: %s\ntags: %s\nsource: %s\n\n", d.ID, d.Title, joinOr(d.Tags, ", ", "-"), d.Source)
	return agent.Truncate(head+text, int(max(500, min(maxChars, agent.MaxOutput)))), nil
}

func readPagesTool(ctx context.Context, t *tc, a *Args) (string, error) {
	id, err := a.Int("document_id", 0)
	if err != nil {
		return "", err
	}
	start, err := a.Int("start", 1)
	if err != nil {
		return "", err
	}
	count, err := a.Int("count", 3)
	if err != nil {
		return "", err
	}
	pages, err := getPages(ctx, t.db(), id)
	if err != nil {
		return "", err
	}
	if len(pages) == 0 {
		return "", toolErr("no document %d or it has no text", id)
	}
	s := max(start, 1) - 1
	lo, hi := pySlice(len(pages), int(min(s, 1<<40)), int(min(s+max(count, 1), 1<<40)))
	sel := pages[lo:hi]
	if len(sel) == 0 {
		return "", toolErr("document %d has %d pages", id, len(pages))
	}
	parts := make([]string, len(sel))
	for i, p := range sel {
		parts[i] = fmt.Sprintf("=== [%d] %s ===\n%s", p.Idx+1, pageWhere(p.Label), p.Text)
	}
	return agent.Truncate(fmt.Sprintf("doc %d: pages %d-%d of %d\n\n", id, sel[0].Idx+1, sel[len(sel)-1].Idx+1, len(pages))+
		strings.Join(parts, "\n\n"), agent.MaxOutput), nil
}

func deleteDocumentTool(ctx context.Context, t *tc, a *Args) (string, error) {
	id, err := a.Int("document_id", 0)
	if err != nil {
		return "", err
	}
	if _, err := a.Str("reason", ""); err != nil {
		return "", err
	}
	d, err := getDoc(ctx, t.db(), id)
	if err != nil {
		return "", err
	}
	if d == nil {
		return "", toolErr("no document %d", id)
	}
	if _, err := t.db().Exec(ctx, "DELETE FROM documents WHERE id=$1", id); err != nil {
		return "", err
	}
	return fmt.Sprintf("Deleted doc %d '%s'.", id, d.Title), nil
}

func listAgentsTool(ctx context.Context, t *tc, a *Args) (string, error) {
	rows, err := t.db().Query(ctx, "SELECT name, coalesce(model, ''), system_prompt, coalesce(tools, '{}') FROM agents WHERE NOT archived ORDER BY id")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var name, model, prompt string
		var tools []string
		if err := rows.Scan(&name, &model, &prompt, &tools); err != nil {
			return "", err
		}
		if t.env.Has != nil && !t.env.Has(profile.AgentModule(name)) {
			continue // a stock agent of a module that is off here (the osint agent): hidden like an archived one
		}
		if model == "" {
			model = "default"
		}
		lines = append(lines, fmt.Sprintf("- %s (model: %s; tools: %s): %s", name, model, joinOr(tools, ", ", "none"), cut(prompt, 140)))
	}
	return strings.Join(lines, "\n"), rows.Err()
}

func listDirTool(ctx context.Context, t *tc, a *Args) (string, error) {
	path, err := a.Str("path", ".")
	if err != nil {
		return "", err
	}
	p, err := agent.ResolveInWorkspace(t.env.Workspace, path)
	if err != nil {
		return "", err
	}
	if st, err := os.Stat(p); err != nil || !st.IsDir() {
		return "", toolErr("'%s' is not a directory", path)
	}
	ents, err := os.ReadDir(p)
	if err != nil {
		return "", err
	}
	type item struct {
		name  string
		dir   bool
		size  int64
		error error
	}
	var items []item
	for _, e := range ents {
		full := filepath.Join(p, e.Name())
		st, err := os.Stat(full)
		it := item{name: e.Name()}
		if err == nil {
			it.dir, it.size = st.IsDir(), st.Size()
		} else {
			it.error = err
		}
		items = append(items, it)
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].dir != items[j].dir {
			return items[i].dir
		}
		return strings.ToLower(items[i].name) < strings.ToLower(items[j].name)
	})
	skip := map[string]bool{".git": true, ".venv": true, "node_modules": true, "__pycache__": true}
	var lines []string
	for _, it := range items {
		if skip[it.name] || agent.IsSecretFile(filepath.Join(p, it.name)) {
			continue
		}
		if it.dir {
			lines = append(lines, it.name+"/")
		} else {
			if it.error != nil {
				return "", fmt.Errorf("[Errno 2] No such file or directory: '%s'", filepath.Join(p, it.name))
			}
			lines = append(lines, fmt.Sprintf("%s  (%d B)", it.name, it.size))
		}
	}
	return agent.Truncate(joinOr(lines, "\n", "(empty)"), agent.MaxOutput), nil
}

func readFileTool(ctx context.Context, t *tc, a *Args) (string, error) {
	path, err := a.Str("path", "")
	if err != nil {
		return "", err
	}
	startLine, err := a.Int("start_line", 1)
	if err != nil {
		return "", err
	}
	maxLines, err := a.Int("max_lines", 400)
	if err != nil {
		return "", err
	}
	p, err := agent.ResolveInWorkspace(t.env.Workspace, path)
	if err != nil {
		return "", err
	}
	if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
		return "", toolErr("'%s' is not a file", path)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	lines := pySplitlines(decodeReplace(raw))
	start := max(startLine, 1)
	lo, hi := pySlice(len(lines), int(min(start-1, 1<<40)), int(max(min(start-1+maxLines, 1<<40), -(1<<40))))
	chunk := lines[lo:hi]
	body := make([]string, len(chunk))
	for i, l := range chunk {
		body[i] = fmt.Sprintf("%5d  %s", start+int64(i), l)
	}
	out := strings.Join(body, "\n")
	if more := int64(len(lines)) - (start - 1 + int64(len(chunk))); more > 0 {
		out += fmt.Sprintf("\n\n[%d more lines]", more)
	}
	return agent.Truncate(out, agent.MaxOutput), nil
}

func listCollectionsTool(ctx context.Context, t *tc, a *Args) (string, error) {
	cols, err := listCollections(ctx, t.db())
	if err != nil {
		return "", err
	}
	if len(cols) == 0 {
		return "No collections yet. Imports with a collection name create one.", nil
	}
	scope := map[int64]bool{}
	for _, id := range t.call.Turn.Collections {
		scope[id] = true
	}
	lines := make([]string, len(cols))
	for i, c := range cols {
		use := ""
		if scope[c.ID] {
			use = " (in use)"
		}
		lines[i] = fmt.Sprintf("- %s [%s]%s: %d docs, %d pages, %d highlights", c.Name, c.Kind, use, c.Documents, c.Pages, c.Annotations)
		if c.Desc != "" {
			lines[i] += "; " + c.Desc
		}
	}
	return strings.Join(lines, "\n"), nil
}

func moveToCollectionTool(ctx context.Context, t *tc, a *Args) (string, error) {
	ids, err := a.Ints("document_ids")
	if err != nil {
		return "", err
	}
	if ids == nil {
		ids = []int64{}
	}
	coll, err := a.Str("collection", "")
	if err != nil {
		return "", err
	}
	kind, err := a.Str("kind", "")
	if err != nil {
		return "", err
	}
	var cid *int64
	name := strings.TrimSpace(coll)
	if name != "" {
		c, err := ensureCollection(ctx, t.db(), name, kind)
		if err != nil {
			return "", err
		}
		if c == nil {
			return "", fmt.Errorf("'NoneType' object has no attribute 'id'")
		}
		cid = &c.ID
		tag, err := t.db().Exec(ctx, "UPDATE documents SET collection_id=$2, updated_at=now() WHERE id = ANY($1::int[])", ids, cid)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("moved %d document(s) into %s", tag.RowsAffected(), c.Name), nil
	}
	tag, err := t.db().Exec(ctx, "UPDATE documents SET collection_id=$2, updated_at=now() WHERE id = ANY($1::int[])", ids, nil)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("removed %d document(s) from their collection", tag.RowsAffected()), nil
}

// collectionInfoTool is collection_info: datasets.describe and the documents.
func collectionInfoTool(ctx context.Context, t *tc, a *Args) (string, error) {
	name, err := a.Str("name", "")
	if err != nil {
		return "", err
	}
	n, err := a.Int("documents", 30)
	if err != nil {
		return "", err
	}
	c, err := getCollection(ctx, t.db(), name)
	if err != nil {
		return "", err
	}
	if c == nil {
		cols, err := listCollections(ctx, t.db())
		if err != nil {
			return "", err
		}
		names := make([]string, len(cols))
		for i, x := range cols {
			names[i] = x.Name
		}
		return "", toolErr("no collection '%s' (collections: %s)", name, joinOr(names, ", ", "none yet"))
	}
	order := "recent"
	if c.Kind == "books" {
		order = "author"
	}
	docs, err := listDocuments(ctx, t.db(), nil, nil, max(1, min(n, 300)), &c.ID, order)
	if err != nil {
		return "", err
	}
	card, err := describeCollection(c, t.env.Workspace)
	if err != nil {
		return "", err
	}
	lines := make([]string, len(docs))
	for i, d := range docs {
		lines[i] = fmt.Sprintf("%d: [%s] %s · %d pages · %d marks", d.ID, d.Kind, d.citation(), d.PageCount, d.AnnotationCount)
		if len(d.Tags) > 0 {
			lines[i] += " · #" + strings.Join(d.Tags, " #")
		}
	}
	return agent.Truncate(card+"\n\nDocuments:\n"+strings.Join(lines, "\n"), agent.MaxOutput), nil
}

// fmtBytes is datasets.fmt_bytes.
func fmtBytes(n float64) string {
	for _, unit := range []string{"B", "KB", "MB", "GB", "TB"} {
		if n < 1024 || unit == "TB" {
			if unit == "B" {
				return fmt.Sprintf("%.0f %s", n, unit)
			}
			return fmt.Sprintf("%.1f %s", n, unit)
		}
		n /= 1024
	}
	return ""
}

// fmtDuration is datasets.fmt_duration.
func fmtDuration(seconds float64) string {
	s := int64(seconds)
	if s >= 3600 {
		return fmt.Sprintf("%dh%02dm", s/3600, s%3600/60)
	}
	return fmt.Sprintf("%dm%02ds", s/60, s%60)
}

type healthRow struct {
	path, status, message string
	hasMessage            bool
}

// importHealth is datasets.import_health: the latest outcome per file across the collection's import logs.
func importHealth(workspace, slug string) (runs int, failed, unsupported []healthRow) {
	logs, _ := filepath.Glob(filepath.Join(globEscape(filepath.Join(workspace, "imports")), globEscape(slug)+"-*.jsonl"))
	sort.Strings(logs)
	type entry struct {
		row   healthRow
		order int
	}
	latest := map[string]*entry{}
	n := 0
	for _, log := range logs {
		raw, err := os.ReadFile(log)
		if err != nil {
			continue
		}
		for _, line := range pySplitlines(string(raw)) {
			var row map[string]any
			if json.Unmarshal([]byte(line), &row) != nil {
				continue
			}
			p, _ := row["path"].(string)
			st, _ := row["status"].(string)
			msg, hasMsg := row["message"].(string)
			if e, ok := latest[p]; ok {
				e.row = healthRow{p, st, msg, hasMsg}
			} else {
				latest[p] = &entry{healthRow{p, st, msg, hasMsg}, n}
				n++
			}
		}
	}
	all := make([]*entry, 0, len(latest))
	for _, e := range latest {
		all = append(all, e)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].order < all[j].order })
	for _, e := range all {
		switch e.row.status {
		case "failed":
			failed = append(failed, e.row)
		case "unsupported":
			unsupported = append(unsupported, e.row)
		}
	}
	return len(logs), failed, unsupported
}

func globEscape(s string) string {
	r := strings.NewReplacer("[", "[[]", "*", "[*]", "?", "[?]")
	return r.Replace(s)
}

func diskUsage(dir string) int64 {
	var total int64
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
				total += st.Size()
			}
		}
		return nil
	})
	return total
}

// describeCollection is datasets.describe(c, workspace) (not scoped).
func describeCollection(c *collection, workspace string) (string, error) {
	runs, failed, unsupported := importHealth(workspace, c.Slug)
	kv, err := decodeOrdered(c.Kinds)
	if err != nil {
		return "", err
	}
	type kn struct {
		k string
		n int64
	}
	var kinds []kn
	if obj, ok := kv.(orderedObj); ok {
		for _, x := range obj {
			n, _ := x.v.(json.Number).Int64()
			kinds = append(kinds, kn{x.k, n})
		}
	}
	sort.SliceStable(kinds, func(i, j int) bool { return kinds[i].n > kinds[j].n })
	kparts := make([]string, len(kinds))
	for i, x := range kinds {
		kparts[i] = fmt.Sprintf("%d %s", x.n, x.k)
	}
	store := filepath.Join(workspace, "collections", c.Slug)
	line1 := fmt.Sprintf("- **%d** documents (%s), **%d** pages", c.Documents, joinOr(kparts, ", ", "empty"), c.Pages)
	if c.MediaSeconds != 0 {
		line1 += ", **" + fmtDuration(c.MediaSeconds) + "** of video/audio"
	}
	line2 := "- " + fmtBytes(float64(c.Bytes)) + " imported"
	if _, err := os.Stat(store); err == nil {
		line2 += "; " + fmtBytes(float64(diskUsage(store))) + " kept in `" + store + "`"
	}
	lines := []string{"### " + c.Name + "  ·  " + c.Kind, c.Desc, "", line1, line2,
		fmt.Sprintf("- %d highlights and notes, %d graph entities with evidence here", c.Annotations, c.Entities)}
	if deref(c.SourceURL) != "" {
		lines = append(lines, "- source: "+*c.SourceURL)
	}
	sv, err := decodeOrdered(c.Settings)
	if err != nil {
		return "", err
	}
	if obj, ok := sv.(orderedObj); ok && len(obj) > 0 {
		parts := make([]string, len(obj))
		for i, x := range obj {
			parts[i] = x.k + "=" + pyStrJSON(x.v)
		}
		lines = append(lines, "- import defaults: "+strings.Join(parts, ", "))
	}
	if runs > 0 {
		lines = append(lines, fmt.Sprintf("- %d import run(s); %d file(s) failed, %d unsupported", runs, len(failed), len(unsupported)))
		for i, row := range failed {
			if i == 8 {
				break
			}
			lines = append(lines, "  - ✗ `"+filepath.Base(row.path)+"`: "+cut(row.message, 120))
		}
		if len(unsupported) > 0 {
			counts := map[string]int{}
			var order []string
			for _, r := range unsupported {
				ext := strings.ToLower(pySuffix(r.path))
				if ext == "" {
					ext = "(none)"
				}
				if counts[ext] == 0 {
					order = append(order, ext)
				}
				counts[ext]++
			}
			sort.SliceStable(order, func(i, j int) bool { return counts[order[i]] > counts[order[j]] })
			parts := make([]string, len(order))
			for i, e := range order {
				parts[i] = fmt.Sprintf("%s %d", e, counts[e])
			}
			lines = append(lines, "  - unsupported: "+strings.Join(parts, ", "))
		}
	}
	return strings.Join(lines, "\n"), nil
}

// pySuffix is PurePath.suffix.
func pySuffix(p string) string {
	name := filepath.Base(p)
	i := strings.LastIndex(name, ".")
	if i <= 0 || i == len(name)-1 {
		return ""
	}
	return name[i:]
}
