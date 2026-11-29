package starter

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/migrations"
)

// FormatVersion is the pack format; Install refuses newer ones.
const FormatVersion = 1

// copySpec is one table copied from the source: the rows whose source document is flagged ({D} is the flagged
// documents' ids as a subquery, {R} the relations those documents give evidence for) and the columns whose
// value is replaced by an expression.
type copySpec struct {
	Table string
	Where string
	Expr  map[string]string
}

// outside is "this evidence row is not from a flagged document" (no document counts as outside).
const outside = `(e.document_id IS NULL OR e.document_id NOT IN {D})`

var copies = []copySpec{
	{Table: "collections", Where: "id = ANY({C})"},
	{Table: "documents", Where: "collection_id = ANY({C})"},
	{Table: "doc_pages", Where: "document_id IN {D}"},
	{Table: "chunks", Where: "document_id IN {D}"},
	{Table: "sightings", Where: "document_id IN {D}",
		Expr: map[string]string{"review": "NULL", "reviewed_at": "NULL", "review_prev": "NULL"}},
	{Table: "sky_checks", Where: "sighting_id IN (SELECT id FROM sightings WHERE document_id IN {D})"},
	// entities named by the flagged documents' evidence, or ends of their relations; what an unflagged source
	// (a book) may have contributed, the description and attributes, is dropped unless all of the entity's
	// evidence is from flagged documents
	{Table: "entities", Where: "id IN (SELECT entity_id FROM evidence WHERE document_id IN {D} AND entity_id IS NOT NULL) " +
		"OR id IN (SELECT src_id FROM relations WHERE id IN {R}) OR id IN (SELECT dst_id FROM relations WHERE id IN {R})",
		Expr: map[string]string{
			"description": "CASE WHEN {ENT_OUTSIDE} THEN '' ELSE description END",
			"attrs":       "CASE WHEN {ENT_OUTSIDE} THEN '{}'::jsonb ELSE attrs END",
		}},
	{Table: "relations", Where: "id IN {R}",
		Expr: map[string]string{"note": "CASE WHEN EXISTS (SELECT 1 FROM evidence e WHERE e.relation_id = relations.id AND " +
			outside + ") THEN '' ELSE note END"}}, // NOT NULL
	{Table: "evidence", Where: "document_id IN {D}", Expr: map[string]string{"annotation_id": "NULL"}},
}

const entOutside = `(EXISTS (SELECT 1 FROM evidence e WHERE e.entity_id = entities.id AND ` + outside + `) OR ` +
	`EXISTS (SELECT 1 FROM evidence e JOIN relations r ON r.id = e.relation_id WHERE (r.src_id = entities.id OR ` +
	`r.dst_id = entities.id) AND ` + outside + `))`

// packTables is the order tables are written and installed in (foreign keys first). Rows in any other table of
// the export database are left out and reported.
var packTables = []string{
	"collections", "documents", "doc_pages", "chunks", "sightings", "sky_checks", "entities", "relations", "evidence",
	"events", "event_sightings", "incident_independence",
	"report_family_runs", "report_families", "report_family_groups", "sighting_family", "sighting_family_neighbors",
	"resemblance_runs", "resemblance_scores", "flap_runs", "flaps", "flap_reports",
	"graph_community_runs", "graph_communities", "entity_community", "chunk_lexemes", "chunk_lexeme_meta",
}

// notPacked: the export database's own working rows, never shipped.
var notPacked = map[string]bool{"schema_migrations": true, "dixie_schema": true, "jobs": true, "llm_usage": true,
	"settings": true, "agents": true, "agent_versions": true, "model_aliases": true, "geocache": true}

// Options for Export.
type Options struct {
	SourceDSN  string // the research area's database: opened read-only
	AdminDSN   string // a server where the export database may be created (and dropped unless Keep)
	ExportDB   string // its name ("" = dixie_starter_<time>)
	Keep       bool   // keep the export database afterwards
	DropLeaks  bool   // leave out the sightings and evidence whose quote is found only in unflagged documents (then check again)
	Licences   LicenceFile
	LibRoot    string // the library root the source's original_path values start with (library_path)
	Out        string // the zip to write ("" = check and size only, no file)
	Workspace  string // scratch workspace for the recomputed models
	Recompute  func(ctx context.Context, dsn, workspace string, pool *pgxpool.Pool, argv []string) error
	Steps      [][]string // the recompute commands (nil = DefaultSteps)
	Dim        int
	Say        func(string)
	AreaName   string // the profile the pack is for ("invisible-college")
	AppVersion string
}

// DefaultSteps recompute the models on the subset. families --rebuild names its families with the model
// (alias small): it needs an API key, and is skipped with Steps that leave it out.
var DefaultSteps = [][]string{
	{"events"}, {"resemblance", "--train"}, {"resemblance", "--score"}, {"flaps", "--rebuild", "--no-names"},
	{"graph-communities"}, {"families", "--rebuild"},
}

// Manifest is manifest.json in the pack.
type Manifest struct {
	Format      int                    `json:"format"`
	Name        string                 `json:"name"`
	Area        string                 `json:"area"`
	Created     string                 `json:"created"`
	AppVersion  string                 `json:"app_version"`
	Schema      int                    `json:"schema_version"`
	Embedding   map[string]any         `json:"embedding"`
	Included    []Collection           `json:"included"`
	// Excluded stays empty in a written manifest: the collections left out are counted, never named (their
	// names can be private). Packs made before this have it filled; install ignores it.
	Excluded      []Collection `json:"excluded"`
	ExcludedCount int          `json:"excluded_count"`
	ExcludedNote  string       `json:"excluded_note,omitempty"`
	Tables      []TableInfo            `json:"tables"`
	Files       []string               `json:"files,omitempty"`
	Checks      Checks                 `json:"checks"`
	Recomputed  []map[string]string    `json:"recomputed"`
	Notice      string                 `json:"notice"`
	Attribution []map[string]string    `json:"attribution"`
	Extra       map[string]interface{} `json:"extra,omitempty"`
}

type TableInfo struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
	Rows    int64    `json:"rows"`
	Bytes   int64    `json:"bytes"`      // uncompressed COPY text
	Packed  int64    `json:"compressed"` // in the zip
	Serial  string   `json:"serial,omitempty"`
}

// Checks are the export's proofs.
type Checks struct {
	ForeignDocuments int      `json:"rows_pointing_at_unflagged_documents"`
	Quotes           int      `json:"quotes_checked"`
	QuotesLocated    int      `json:"quotes_found_in_their_own_document"`
	QuotesUnlocated  int      `json:"quotes_not_found_anywhere"`
	QuoteLeaks       int      `json:"quotes_found_only_in_unflagged_documents"`
	LeakSamples      []string `json:"leak_samples,omitempty"`
	DroppedLeaks     int      `json:"rows_dropped_for_leaks,omitempty"` // with DropLeaks: rows left out, then checked again
	DroppedSamples   []string `json:"dropped_samples,omitempty"`
	OtherTables      []string `json:"unshipped_tables_with_rows,omitempty"`
	OK               bool     `json:"ok"`
}

func (o *Options) say(f string, a ...any) {
	if o.Say != nil {
		o.Say(fmt.Sprintf(f, a...))
	}
}

func dsnWithDB(dsn, name string) string {
	i := strings.LastIndex(dsn, "/")
	q := ""
	if j := strings.Index(dsn[i:], "?"); j >= 0 {
		q = dsn[i+j:]
	}
	return dsn[:i] + "/" + name + q
}

// Export builds the pack (see the package comment) and returns its manifest.
func Export(ctx context.Context, o Options) (*Manifest, error) {
	if o.Dim == 0 {
		o.Dim = 1024
	}
	if o.ExportDB == "" {
		o.ExportDB = "dixie_starter_" + time.Now().UTC().Format("20060102_150405")
	}
	if o.Steps == nil {
		o.Steps = DefaultSteps
	}
	// the source: one read-only snapshot (Postgres refuses every write in it)
	scfg, err := pgx.ParseConfig(o.SourceDSN)
	if err != nil {
		return nil, err
	}
	scfg.RuntimeParams["default_transaction_read_only"] = "on"
	src, err := pgx.ConnectConfig(ctx, scfg)
	if err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	defer src.Close(context.Background())
	if _, err := src.Exec(ctx, "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY"); err != nil {
		return nil, err
	}
	defer src.Exec(context.Background(), "ROLLBACK")

	cols, err := Flags(ctx, src, o.Licences)
	if err != nil {
		return nil, err
	}
	m := &Manifest{Format: FormatVersion, Name: "Invisible College starter pack", Area: o.AreaName,
		Created: time.Now().UTC().Format(time.RFC3339), AppVersion: o.AppVersion,
		Embedding: map[string]any{"dim": o.Dim, "model": firstNonEmpty(os.Getenv("DIXIE_EMBEDDING_MODEL"), PackEmbeddingModel)},
		Extra:     map[string]interface{}{}}
	var ids []string
	for _, c := range cols {
		if c.Licence.Shippable {
			m.Included = append(m.Included, c)
			ids = append(ids, strconv.FormatInt(c.ID, 10))
			m.Attribution = append(m.Attribution, map[string]string{"collection": c.Name, "licence": c.Licence.Licence,
				"attribution": c.Licence.Attribution, "source": firstNonEmpty(c.Licence.Source, c.SourceURL)})
		} else {
			m.ExcludedCount++
		}
	}
	m.Excluded = []Collection{}
	if m.ExcludedCount > 0 {
		m.ExcludedNote = fmt.Sprintf("%d collection(s) of the source library were left out: their licences do not allow "+
			"redistribution. They are not named here.", m.ExcludedCount)
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("no collection is flagged shippable")
	}
	C := "'{" + strings.Join(ids, ",") + "}'::int[]"
	D := "(SELECT id FROM documents WHERE collection_id = ANY(" + C + "))"
	R := "(SELECT relation_id FROM evidence WHERE document_id IN " + D + " AND relation_id IS NOT NULL)"
	sub := func(s string) string {
		s = strings.ReplaceAll(s, "{ENT_OUTSIDE}", entOutside)
		return strings.NewReplacer("{C}", C, "{D}", D, "{R}", R).Replace(s)
	}
	m.Notice = "Only collections whose licence allows redistribution are included: " + strings.Join(names(m.Included), ", ") +
		". Original files are not included; each document keeps its source URL."

	// the export database: fresh and migrated
	admin, err := pgx.Connect(ctx, o.AdminDSN)
	if err != nil {
		return nil, fmt.Errorf("admin: %w", err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{o.ExportDB}.Sanitize()); err != nil {
		admin.Close(ctx)
		return nil, err
	}
	admin.Close(ctx)
	if !o.Keep {
		defer func() {
			c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if a, err := pgx.Connect(c, o.AdminDSN); err == nil {
				a.Exec(c, "DROP DATABASE IF EXISTS "+pgx.Identifier{o.ExportDB}.Sanitize()+" WITH (FORCE)")
				a.Close(c)
			}
		}()
	}
	tdsn := dsnWithDB(o.AdminDSN, o.ExportDB)
	tgt, err := pgx.Connect(ctx, tdsn)
	if err != nil {
		return nil, err
	}
	defer tgt.Close(context.Background())
	if _, err := db.Apply(ctx, tgt, migrations.FS, o.Dim, "30s"); err != nil {
		return nil, fmt.Errorf("migrate the export database: %w", err)
	}
	if m.Schema, _, _, err = db.Status(ctx, tgt, migrations.FS); err != nil {
		return nil, err
	}
	o.say("export database %s created and migrated (schema %04d)", o.ExportDB, m.Schema)

	for _, cs := range copies {
		n, err := copyTable(ctx, src, tgt, cs, sub)
		if err != nil {
			return nil, fmt.Errorf("copy %s: %w", cs.Table, err)
		}
		o.say("copied %s: %d row(s)", cs.Table, n)
	}
	// the licence flags and portable paths, in the export database only
	for _, c := range m.Included {
		js, _ := json.Marshal(c.Licence)
		if _, err := tgt.Exec(ctx, `UPDATE collections SET settings = jsonb_set(settings, '{licence}', $2::jsonb) WHERE id=$1`, c.ID, js); err != nil {
			return nil, err
		}
	}
	root := strings.TrimRight(filepath.ToSlash(o.LibRoot), "/")
	if _, err := tgt.Exec(ctx, `UPDATE documents SET
		meta = (meta || CASE WHEN NOT meta ? 'library_path' AND $1 <> '' AND left(meta->>'original_path', length($1) + 1) = $1 || '/'
			THEN jsonb_build_object('library_path', substr(meta->>'original_path', length($1) + 2)) ELSE '{}'::jsonb END)
			- 'original_path' - 'frames' - 'library_frames' - 'copied_from',
		url = CASE WHEN url LIKE 'file:%' THEN NULL ELSE url END`, root); err != nil {
		return nil, err
	}
	if err := fixSequences(ctx, tgt); err != nil {
		return nil, err
	}

	leaks, err := checkRows(ctx, src, tgt, D, m)
	if err != nil {
		return nil, err
	}
	if len(leaks) > 0 && o.DropLeaks {
		// a quote seen only in an unflagged document (a book quoting the record, a model's paraphrase): the row
		// isn't shipped; then every check runs again on what is left
		dropped, samples := 0, m.Checks.LeakSamples
		for _, l := range leaks {
			tag, err := tgt.Exec(ctx, "DELETE FROM "+l.table+" WHERE id=$1", l.id)
			if err != nil {
				return nil, err
			}
			dropped += int(tag.RowsAffected())
		}
		o.say("left out %d row(s) whose quote is found only in unflagged documents; checking again", dropped)
		m.Checks = Checks{}
		if leaks, err = checkRows(ctx, src, tgt, D, m); err != nil {
			return nil, err
		}
		m.Checks.DroppedLeaks, m.Checks.DroppedSamples = dropped, samples
	}
	o.say("checks: %d quote(s), %d in their own document, %d found nowhere, %d leak(s); %d row(s) on unflagged documents",
		m.Checks.Quotes, m.Checks.QuotesLocated, m.Checks.QuotesUnlocated, m.Checks.QuoteLeaks, m.Checks.ForeignDocuments)
	if m.Checks.QuoteLeaks > 0 || m.Checks.ForeignDocuments > 0 {
		return m, fmt.Errorf("the checks failed: %d quote(s) from unflagged documents, %d row(s) on unflagged documents",
			m.Checks.QuoteLeaks, m.Checks.ForeignDocuments)
	}

	// the models, recomputed on the subset
	if o.Recompute != nil {
		pool, err := pgxpool.New(ctx, tdsn)
		if err != nil {
			return nil, err
		}
		ws := o.Workspace
		if ws == "" {
			ws, _ = os.MkdirTemp("", "dixie-starter-ws-")
			defer os.RemoveAll(ws)
		}
		for _, st := range o.Steps {
			res := map[string]string{"command": strings.Join(st, " "), "status": "ok"}
			o.say("recompute: %s", strings.Join(st, " "))
			if err := o.Recompute(ctx, tdsn, ws, pool, st); err != nil {
				res["status"] = "failed: " + err.Error()
				o.say("  failed: %v", err)
			}
			m.Recomputed = append(m.Recomputed, res)
		}
		pool.Close()
		if fs, _ := filepath.Glob(filepath.Join(ws, "models", "families-*.json.gz")); len(fs) > 0 {
			m.Extra["families_files"] = fs
		}
		m.Extra["workspace"] = ws
	}
	if _, err := tgt.Exec(ctx, `INSERT INTO chunk_lexemes(word, ndoc) SELECT word, ndoc FROM ts_stat('SELECT tsv FROM chunks')
		ON CONFLICT DO NOTHING`); err == nil {
		tgt.Exec(ctx, `INSERT INTO chunk_lexeme_meta(id, chunks, built_at) VALUES (1, (SELECT count(*) FROM chunks), now())
			ON CONFLICT (id) DO UPDATE SET chunks = excluded.chunks, built_at = now()`)
	}
	other, err := otherTables(ctx, tgt)
	if err != nil {
		return nil, err
	}
	m.Checks.OtherTables = other
	m.Checks.OK = true

	// sizes, and the zip
	if err := writePack(ctx, tgt, m, o); err != nil {
		return m, err
	}
	return m, nil
}

func names(cs []Collection) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Name)
	}
	return out
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}

// columns of a table in the given database, in order.
func columns(ctx context.Context, c *pgx.Conn, table string) ([]string, error) {
	rows, err := c.Query(ctx, `SELECT column_name FROM information_schema.columns WHERE table_schema = 'public'
		AND table_name = $1 AND is_generated = 'NEVER' ORDER BY ordinal_position`, table)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func copyTable(ctx context.Context, src, tgt *pgx.Conn, cs copySpec, sub func(string) string) (int64, error) {
	tcols, err := columns(ctx, tgt, cs.Table)
	if err != nil {
		return 0, err
	}
	scols, err := columns(ctx, src, cs.Table)
	if err != nil {
		return 0, err
	}
	have := map[string]bool{}
	for _, c := range scols {
		have[c] = true
	}
	var use, sel []string
	for _, c := range tcols {
		if !have[c] {
			continue // a column the source's schema doesn't have yet: its default
		}
		use = append(use, pgx.Identifier{c}.Sanitize())
		if e, ok := cs.Expr[c]; ok {
			sel = append(sel, sub(e)+" AS "+pgx.Identifier{c}.Sanitize())
		} else {
			sel = append(sel, pgx.Identifier{c}.Sanitize())
		}
	}
	q := "COPY (SELECT " + strings.Join(sel, ", ") + " FROM " + cs.Table + " WHERE " + sub(cs.Where) + ") TO STDOUT"
	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	go func() {
		_, err := src.PgConn().CopyTo(ctx, pw, q)
		pw.CloseWithError(err)
		errc <- err
	}()
	tag, err := tgt.PgConn().CopyFrom(ctx, pr, "COPY "+cs.Table+" ("+strings.Join(use, ", ")+") FROM STDIN")
	pr.CloseWithError(err)
	if serr := <-errc; serr != nil && err == nil {
		err = serr
	}
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// fixSequences sets every serial column's sequence past its table's largest value.
func fixSequences(ctx context.Context, c *pgx.Conn) error {
	seqs, err := serials(ctx, c)
	if err != nil {
		return err
	}
	for t, col := range seqs {
		if _, err := c.Exec(ctx, fmt.Sprintf(`SELECT setval(pg_get_serial_sequence('%s', '%s'), coalesce((SELECT max(%s) FROM %s), 0) + 1, false)`,
			t, col, pgx.Identifier{col}.Sanitize(), pgx.Identifier{t}.Sanitize())); err != nil {
			return fmt.Errorf("sequence of %s.%s: %w", t, col, err)
		}
	}
	return nil
}

func serials(ctx context.Context, c *pgx.Conn) (map[string]string, error) {
	rows, err := c.Query(ctx, `SELECT table_name, column_name FROM information_schema.columns WHERE table_schema = 'public'
		AND (column_default LIKE 'nextval(%' OR is_identity = 'YES')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var t, col string
		if err := rows.Scan(&t, &col); err != nil {
			return nil, err
		}
		out[t] = col
	}
	return out, rows.Err()
}

var nonWord = regexp.MustCompile(`[^\p{L}\p{N}]+`)

// norm lowercases and keeps letters and digits, one space between words: quotes are matched across line
// breaks, hyphenation-free punctuation and OCR spacing.
func norm(s string) string {
	return strings.TrimSpace(nonWord.ReplaceAllString(strings.Map(unicode.ToLower, s), " "))
}

// checkRows proves the export: no row in the export database points at a document outside the flagged
// collections, and every quote in a derived row (sightings.quote, evidence.quote) is either found in its own
// (flagged) document or found nowhere in the unflagged documents of the source.
// leak is a row whose quote is found only in unflagged documents.
type leak struct {
	table string
	id    int64
}

func checkRows(ctx context.Context, src, tgt *pgx.Conn, D string, m *Manifest) ([]leak, error) {
	flagged := map[int64]bool{}
	for _, c := range m.Included {
		flagged[c.ID] = true
	}
	var bad int
	for _, q := range []string{
		"SELECT count(*) FROM documents WHERE collection_id IS NULL OR NOT (collection_id = ANY($1))",
		"SELECT count(*) FROM doc_pages p WHERE NOT EXISTS (SELECT 1 FROM documents d WHERE d.id = p.document_id AND d.collection_id = ANY($1))",
		"SELECT count(*) FROM chunks p WHERE NOT EXISTS (SELECT 1 FROM documents d WHERE d.id = p.document_id AND d.collection_id = ANY($1))",
		"SELECT count(*) FROM sightings p WHERE NOT EXISTS (SELECT 1 FROM documents d WHERE d.id = p.document_id AND d.collection_id = ANY($1))",
		"SELECT count(*) FROM evidence p WHERE NOT EXISTS (SELECT 1 FROM documents d WHERE d.id = p.document_id AND d.collection_id = ANY($1))",
		"SELECT count(*) FROM annotations",
	} {
		var n int
		var ids []int64
		for id := range flagged {
			ids = append(ids, id)
		}
		var args []any
		if strings.Contains(q, "$1") {
			args = append(args, ids)
		}
		if err := tgt.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			return nil, err
		}
		bad += n
	}
	m.Checks.ForeignDocuments = bad

	// the quotes
	type quote struct {
		table string
		id    int64
		doc   int64
		q     string
	}
	var quotes []quote
	var leaks []leak
	for _, table := range []string{"sightings", "evidence"} {
		rows, err := tgt.Query(ctx, "SELECT id, document_id, quote FROM "+table+" WHERE coalesce(quote,'') <> ''")
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, d int64
			var s string
			if err := rows.Scan(&id, &d, &s); err != nil {
				rows.Close()
				return nil, err
			}
			if n := norm(s); len(n) >= 20 {
				if len(n) > 160 {
					n = n[:160]
					if i := strings.LastIndex(n, " "); i > 0 {
						n = n[:i]
					}
				}
				quotes = append(quotes, quote{table, id, d, n})
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	m.Checks.Quotes = len(quotes)
	own := map[int64]string{}
	docText := func(id int64) (string, error) {
		if t, ok := own[id]; ok {
			return t, nil
		}
		var t string
		err := tgt.QueryRow(ctx, "SELECT coalesce(string_agg(text, ' ' ORDER BY idx), '') FROM doc_pages WHERE document_id=$1", id).Scan(&t)
		own[id] = norm(t)
		return own[id], err
	}
	var pending []quote
	for _, q := range quotes {
		t, err := docText(q.doc)
		if err != nil {
			return nil, err
		}
		if strings.Contains(t, q.q) {
			m.Checks.QuotesLocated++
		} else {
			pending = append(pending, q)
		}
	}
	if len(pending) > 0 {
		// the unflagged corpus, once (pages, and documents' text kept as chunks only)
		var b strings.Builder
		rows, err := src.Query(ctx, "SELECT text FROM doc_pages WHERE document_id NOT IN "+D)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var t string
			rows.Scan(&t)
			b.WriteString(norm(t))
			b.WriteString(" | ")
		}
		rows.Close()
		rows, err = src.Query(ctx, "SELECT content FROM chunks WHERE document_id NOT IN "+D+
			" AND document_id NOT IN (SELECT document_id FROM doc_pages)")
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var t string
			rows.Scan(&t)
			b.WriteString(norm(t))
			b.WriteString(" | ")
		}
		rows.Close()
		corpus := b.String()
		for _, q := range pending {
			if strings.Contains(corpus, q.q) {
				m.Checks.QuoteLeaks++
				leaks = append(leaks, leak{q.table, q.id})
				if len(m.Checks.LeakSamples) < 10 {
					m.Checks.LeakSamples = append(m.Checks.LeakSamples, fmt.Sprintf("document %d: %q", q.doc, q.q))
				}
			} else {
				m.Checks.QuotesUnlocated++
			}
		}
	}
	return leaks, nil
}

// otherTables lists tables with rows that the pack leaves out (besides the export's own working rows).
func otherTables(ctx context.Context, c *pgx.Conn) ([]string, error) {
	rows, err := c.Query(ctx, `SELECT table_name FROM information_schema.tables WHERE table_schema='public' AND table_type='BASE TABLE' ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	in := map[string]bool{}
	for _, t := range packTables {
		in[t] = true
	}
	var out []string
	for _, t := range all {
		if in[t] || notPacked[t] {
			continue
		}
		var any bool
		if err := c.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+pgx.Identifier{t}.Sanitize()+")").Scan(&any); err != nil {
			return nil, err
		}
		if any {
			out = append(out, t)
		}
	}
	return out, nil
}

// countingWriter counts bytes.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

func writePack(ctx context.Context, tgt *pgx.Conn, m *Manifest, o Options) error {
	var zw *zip.Writer
	var f *os.File
	var err error
	if o.Out != "" {
		if f, err = os.Create(o.Out + ".part"); err != nil {
			return err
		}
		defer f.Close()
		zw = zip.NewWriter(f)
	}
	seqs, err := serials(ctx, tgt)
	if err != nil {
		return err
	}
	for _, t := range packTables {
		cols, err := columns(ctx, tgt, t)
		if err != nil {
			return err
		}
		if len(cols) == 0 {
			continue // a table this schema doesn't have
		}
		var n int64
		if err := tgt.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{t}.Sanitize()).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		var qc []string
		for _, c := range cols {
			qc = append(qc, pgx.Identifier{c}.Sanitize())
		}
		ti := TableInfo{Name: t, Columns: cols, Rows: n, Serial: seqs[t]}
		var w io.Writer = io.Discard
		var zf io.Writer
		if zw != nil {
			if zf, err = zw.Create("data/" + t + ".copy"); err != nil {
				return err
			}
			w = zf
		}
		cw := &countingWriter{w: w}
		if _, err := tgt.PgConn().CopyTo(ctx, cw, "COPY "+t+" ("+strings.Join(qc, ", ")+") TO STDOUT"); err != nil {
			return fmt.Errorf("write %s: %w", t, err)
		}
		ti.Bytes = cw.n
		m.Tables = append(m.Tables, ti)
		o.say("pack %s: %d row(s), %d bytes", t, n, cw.n)
	}
	if fs, ok := m.Extra["families_files"].([]string); ok && zw != nil {
		sort.Strings(fs)
		for _, p := range fs {
			// families-<db>-run<N>.json.gz: the database name changes on install
			base := filepath.Base(p)
			if i := strings.LastIndex(base, "-run"); i > 0 {
				base = "families" + base[i:]
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			zf, err := zw.CreateHeader(&zip.FileHeader{Name: "files/models/" + base, Method: zip.Store})
			if err != nil {
				return err
			}
			zf.Write(b)
			m.Files = append(m.Files, "files/models/"+base)
		}
	}
	delete(m.Extra, "families_files")
	delete(m.Extra, "workspace")
	if zw == nil {
		return nil
	}
	mw, err := zw.Create("manifest.json")
	if err != nil {
		return err
	}
	enc := json.NewEncoder(mw)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// the compressed sizes, from the finished zip
	if zr, err := zip.OpenReader(o.Out + ".part"); err == nil {
		sizes := map[string]int64{}
		for _, zf := range zr.File {
			sizes[zf.Name] = int64(zf.CompressedSize64)
		}
		zr.Close()
		for i := range m.Tables {
			m.Tables[i].Packed = sizes["data/"+m.Tables[i].Name+".copy"]
		}
	}
	if err := os.Rename(o.Out+".part", o.Out); err != nil {
		return err
	}
	// the manifest beside the zip too, with the compressed sizes
	b, _ := json.MarshalIndent(m, "", "  ")
	return os.WriteFile(strings.TrimSuffix(o.Out, ".zip")+".manifest.json", b, 0o644)
}
