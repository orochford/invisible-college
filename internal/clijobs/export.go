package clijobs

// dixie export (dixie/export.py export_all): <workspace>/exports/export-<local time>/ with dixie.pgdump
// (pg_dump -Fc, or pg_dump inside the database container when the local one fails), csv/<table>.csv.gz (COPY ...
// CSV HEADER straight from Postgres), library.sqlite (the same tables, values as Python's sqlite3 module stores
// them), schema.json and README.md. The SQLite file is written with github.com/ncruces/go-sqlite3 (SQLite
// compiled to WebAssembly and run by wazero, as go-pdfium is): no cgo.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/ncruces/go-sqlite3"
	_ "github.com/ncruces/go-sqlite3/embed"
)

func init() {
	register(&Command{
		Name: "export",
		Opts: []Opt{Str("--out", nil), Bool("--chat"), Bool("--no-dump"), Bool("--no-sqlite")},
		Run:  runExport,
	})
}

type exportTable struct{ name, what string }

var exportTables = []exportTable{
	{"collections", "datasets: records releases, book shelves"},
	{"documents", "one row per document: title, author, year, source, tags, collection, metadata (JSON)"},
	{"doc_pages", "the text of every page (OCR'd where scanned), by document and page index"},
	{"annotations", "highlights and notes on pages"},
	{"sightings", "one row per reported sighting: date, place, coordinates, objects, witnesses, sensors, " +
		"outcome, the located quote, source document and page"},
	{"sky_checks", "what was in the sky for a sighting (JSON data) and the time it assumed"},
	{"events", "incidents: sightings grouped across documents"},
	{"event_sightings", "which sightings belong to which event"},
	{"event_reviews", "model decisions on near-miss event pairs"},
	{"entities", "research graph: people, organisations, places, programmes, documents, claims"},
	{"relations", "research graph: typed links between entities"},
	{"evidence", "the quoted passages (document and page) behind entities and relations"},
	{"geocache", "place-name lookups and what they resolved to"},
	{"feeds", "watched source pages"},
	{"feed_links", "links each feed has seen"},
	{"graph_reviews", "model decisions on near-duplicate entity pairs"},
	{"rss_feeds", "news feeds subscribed to"},
	{"rss_items", "news items: title, link, summary, relevance score and reason"},
	{"rss_item_entities", "which graph entities each news item names"},
	{"news_watch", "watchlist terms (and the entity each points to)"},
	{"news_watch_hits", "news items that matched a watch term"},
	{"reference_counts", "official yearly totals (AARO, ODNI, national surveys) with their citations"},
}

var exportChatTables = []exportTable{
	{"conversations", "chat conversations"},
	{"messages", "chat messages, reasoning and tool steps"},
	{"llm_usage", "model calls: tokens, latency, cost"},
}

// expandUser is Path.expanduser for "~" and "~/...".
func expandUser(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return h + p[1:]
		}
	}
	return p
}

func runExport(ctx context.Context, env *Env, a Args) (any, error) {
	out := ""
	if a.Str("out") != "" {
		out = expandUser(a.Str("out"))
	}
	res, err := exportAll(ctx, env, out, a.Bool("chat"), !a.Bool("no_dump"), !a.Bool("no_sqlite"))
	if err != nil {
		return nil, err
	}
	line := "export done: " + res.Get("path").(string)
	if d, ok := res.Get("dump").(string); ok {
		line += " · dump " + d
	}
	if s, ok := res.Get("sqlite").(string); ok {
		line += " · SQLite " + s
	}
	env.Say(line)
	return res, nil
}

// orderedMap is a dict that keeps its keys' order (the result JSON goes through jsonb, but the printed and
// written forms keep Python's order).
type orderedMap struct {
	keys []string
	m    map[string]any
}

func newOrdered() *orderedMap { return &orderedMap{m: map[string]any{}} }

func (o *orderedMap) Set(k string, v any) {
	if _, ok := o.m[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.m[k] = v
}
func (o *orderedMap) Get(k string) any { return o.m[k] }

func (o *orderedMap) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	w := bufio.NewWriter(&b)
	writePyJSON(w, o.py())
	w.Flush()
	return b.Bytes(), nil
}

func (o *orderedMap) py() pyObj {
	p := pyObj{}
	for _, k := range o.keys {
		v := o.m[k]
		if om, ok := v.(*orderedMap); ok {
			v = om.py()
		}
		p.Keys, p.Vals = append(p.Keys, k), append(p.Vals, v)
	}
	return p
}

type pgCol struct{ name, typ string }

func exportColumns(ctx context.Context, env *Env, table string) ([]pgCol, error) {
	rs, err := env.Pool.Query(ctx, "SELECT column_name, data_type FROM information_schema.columns WHERE table_schema='public' "+
		"AND table_name=$1 ORDER BY ordinal_position", table)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []pgCol
	for rs.Next() {
		var c pgCol
		if err := rs.Scan(&c.name, &c.typ); err != nil {
			return nil, err
		}
		if c.name != "embedding" {
			out = append(out, c)
		}
	}
	return out, rs.Err()
}

// pgDump is export._pg_dump: pg_dump on this machine, else inside the database container.
func pgDump(ctx context.Context, dsn, out string) (string, error) {
	c := exec.CommandContext(ctx, "pg_dump", "-Fc", "--no-owner", "-f", out, dsn)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	err := c.Run()
	if err == nil {
		return "pg_dump", nil
	}
	first := ""
	if _, ok := err.(*exec.ExitError); ok {
		first = stderr.String()
	}
	container := os.Getenv("DIXIE_DB_CONTAINER")
	if container == "" {
		container = "dixie_db"
	}
	db := dsn[strings.LastIndex(dsn, "/")+1:]
	user := dsn
	if _, rest, ok := strings.Cut(dsn, "://"); ok {
		user, _, _ = strings.Cut(rest, ":")
	}
	f, ferr := os.Create(out)
	if ferr != nil {
		return "", ferr
	}
	d := exec.CommandContext(ctx, "docker", "exec", container, "pg_dump", "-U", user, "-Fc", "--no-owner", db)
	var stderr2 bytes.Buffer
	d.Stdout, d.Stderr = f, &stderr2
	derr := d.Run()
	f.Close()
	if derr != nil {
		os.Remove(out)
		return "", &PyError{"RuntimeError", fmt.Sprintf("pg_dump failed: %s / %s", pyBytesRepr(Trunc(first, 200)),
			pyBytesRepr(Trunc(stderr2.String(), 200)))}
	}
	return "pg_dump in container " + container, nil
}

// pyBytesRepr is repr(b"...") for mostly-ASCII text.
func pyBytesRepr(s string) string {
	r := PyRepr(s)
	return "b" + r
}

func sqliteType(pg string) string {
	switch pg {
	case "integer", "bigint", "smallint", "boolean":
		return "INTEGER"
	case "real", "double precision", "numeric":
		return "REAL"
	}
	return "TEXT"
}

// sqliteBind binds one Postgres value as export._cell would hand it to sqlite3: numbers and text as they are,
// booleans as 0/1, timestamps as str(datetime), anything else as its str().
func sqliteBind(st *sqlite3.Stmt, i int, oid uint32, v any) error {
	switch x := v.(type) {
	case nil:
		return st.BindNull(i)
	case bool:
		if x {
			return st.BindInt64(i, 1)
		}
		return st.BindInt64(i, 0)
	case int16:
		return st.BindInt64(i, int64(x))
	case int32:
		return st.BindInt64(i, int64(x))
	case int64:
		return st.BindInt64(i, x)
	case float32:
		return st.BindFloat(i, float64(x))
	case float64:
		return st.BindFloat(i, x)
	case string:
		return st.BindText(i, x)
	case [16]byte: // uuid
		return st.BindText(i, fmt.Sprintf("%x-%x-%x-%x-%x", x[0:4], x[4:6], x[6:8], x[8:10], x[10:16]))
	case pgtype.Numeric:
		b, _ := x.Value()
		if s, ok := b.(string); ok {
			return st.BindText(i, s)
		}
		return st.BindNull(i)
	}
	return st.BindText(i, pyStr(pyConv(oid, v)))
}

func exportAll(ctx context.Context, env *Env, out string, chat, dump, withSQLite bool) (*orderedMap, error) {
	if out == "" {
		out = filepath.Join(env.Workspace, "exports", "export-"+time.Now().Format("20060102-150405"))
	}
	if err := os.MkdirAll(filepath.Join(out, "csv"), 0o755); err != nil {
		return nil, err
	}
	tables := append([]exportTable{}, exportTables...)
	if chat {
		tables = append(tables, exportChatTables...)
	}
	report := newOrdered()
	report.Set("path", out)
	counts := newOrdered()
	report.Set("tables", counts)
	if dump {
		env.Say("dumping the whole database (exact backup)…")
		p := filepath.Join(out, "dixie.pgdump")
		how, err := pgDump(ctx, env.DSN, p)
		if err != nil {
			return nil, err
		}
		st, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		report.Set("dump", fmt.Sprintf("%.0f MB via %s", float64(st.Size())/1e6, how))
	}
	var lite *sqlite3.Conn
	if withSQLite {
		var err error
		if lite, err = sqlite3.Open(filepath.Join(out, "library.sqlite")); err != nil {
			return nil, err
		}
		defer func() {
			if lite != nil {
				lite.Close()
			}
		}()
	}
	present := map[string]bool{}
	rs, err := env.Pool.Query(ctx, "SELECT table_name FROM information_schema.tables WHERE table_schema='public'")
	if err != nil {
		return nil, err
	}
	for rs.Next() {
		var t string
		rs.Scan(&t)
		present[t] = true
	}
	rs.Close()
	schema := pyObj{}
	for _, tb := range tables {
		if !present[tb.name] {
			continue
		}
		cols, err := exportColumns(ctx, env, tb.name)
		if err != nil {
			return nil, err
		}
		colObj := pyObj{}
		var sel, liteSel []string
		for _, c := range cols {
			colObj.Keys, colObj.Vals = append(colObj.Keys, c.name), append(colObj.Vals, c.typ)
			s := `"` + c.name + `"`
			switch c.typ {
			case "jsonb", "json", "ARRAY", "USER-DEFINED":
				s += "::text"
			}
			sel = append(sel, s)
			if c.typ == "numeric" {
				s = `"` + c.name + `"::text`
			}
			liteSel = append(liteSel, s)
		}
		schema.Keys = append(schema.Keys, tb.name)
		schema.Vals = append(schema.Vals, pyObj{Keys: []string{"description", "columns"}, Vals: []any{tb.what, colObj}})
		// CSV straight from Postgres, gzipped
		if err := exportCSV(ctx, env, tb.name, strings.Join(sel, ", "), filepath.Join(out, "csv", tb.name+".csv")); err != nil {
			return nil, err
		}
		var n int64
		if err := env.Pool.QueryRow(ctx, "SELECT count(*) FROM "+tb.name).Scan(&n); err != nil {
			return nil, err
		}
		counts.Set(tb.name, n)
		if lite != nil {
			if err := exportSQLite(ctx, env, lite, tb.name, cols, strings.Join(liteSel, ", ")); err != nil {
				return nil, err
			}
		}
		env.Sayf("%s: %s rows", tb.name, Commas(int(n)))
	}
	if lite != nil {
		for _, idx := range []string{"CREATE INDEX IF NOT EXISTS pages_doc ON doc_pages(document_id, idx)",
			"CREATE INDEX IF NOT EXISTS sightings_doc ON sightings(document_id)",
			"CREATE INDEX IF NOT EXISTS sightings_year ON sightings(year)",
			"CREATE INDEX IF NOT EXISTS rel_src ON relations(src_id)",
			"CREATE INDEX IF NOT EXISTS rel_dst ON relations(dst_id)",
			"CREATE INDEX IF NOT EXISTS ev_rel ON evidence(relation_id)",
			"CREATE INDEX IF NOT EXISTS es_event ON event_sightings(event_id)"} {
			lite.Exec(idx) // a table that isn't there: skipped, as Python skips the OperationalError
		}
		if err := lite.Close(); err != nil {
			return nil, err
		}
		lite = nil
		st, err := os.Stat(filepath.Join(out, "library.sqlite"))
		if err != nil {
			return nil, err
		}
		report.Set("sqlite", fmt.Sprintf("%.0f MB", float64(st.Size())/1e6))
	}
	if err := os.WriteFile(filepath.Join(out, "schema.json"), []byte(pyJSONIndent(schema, 1)), 0o644); err != nil {
		return nil, err
	}
	lines := []string{"# Library export", "", "Exported " + time.Now().Format("2006-01-02 15:04") + ".", ""}
	if dump {
		lines = append(lines, "- `dixie.pgdump`: the whole database, for an exact restore: "+
			"`pg_restore --no-owner -d <new database> dixie.pgdump`.")
	} else {
		lines = append(lines, "")
	}
	if withSQLite {
		lines = append(lines, "- `library.sqlite`: the tables below in one SQLite file (open with Datasette, DB Browser, pandas, R).")
	} else {
		lines = append(lines, "")
	}
	lines = append(lines, "- `csv/<table>.csv.gz`: one CSV per table, with a header row.",
		"- `schema.json`: columns and types.", "", "Search vectors are not in the CSV or SQLite files "+
			"(they are in the dump). JSON columns (metadata, sky data) are JSON text.", "", "| table | rows | holds |",
		"|---|---|---|")
	for _, tb := range tables {
		if n, ok := counts.m[tb.name]; ok {
			lines = append(lines, fmt.Sprintf("| %s | %s | %s |", tb.name, Commas(int(n.(int64))), tb.what))
		}
	}
	if err := os.WriteFile(filepath.Join(out, "README.md"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		return nil, err
	}
	return report, nil
}

func exportCSV(ctx context.Context, env *Env, table, sel, raw string) error {
	conn, err := env.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	f, err := os.Create(raw + ".gz")
	if err != nil {
		return err
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	gz.Name, gz.ModTime = filepath.Base(raw), time.Now()
	bw := bufio.NewWriterSize(gz, 1<<16)
	if _, err := conn.Conn().PgConn().CopyTo(ctx, bw, "COPY (SELECT "+sel+" FROM "+table+") TO STDOUT WITH (FORMAT csv, HEADER true)"); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	return f.Close()
}

func exportSQLite(ctx context.Context, env *Env, lite *sqlite3.Conn, table string, cols []pgCol, sel string) error {
	if err := lite.Exec(`DROP TABLE IF EXISTS "` + table + `"`); err != nil {
		return err
	}
	defs := make([]string, len(cols))
	marks := make([]string, len(cols))
	for i, c := range cols {
		defs[i] = `"` + c.name + `" ` + sqliteType(c.typ)
		marks[i] = "?"
	}
	if err := lite.Exec(`CREATE TABLE "` + table + `" (` + strings.Join(defs, ", ") + ")"); err != nil {
		return err
	}
	if err := lite.Exec("BEGIN"); err != nil {
		return err
	}
	st, _, err := lite.Prepare(`INSERT INTO "` + table + `" VALUES (` + strings.Join(marks, ",") + ")")
	if err != nil {
		return err
	}
	defer st.Close()
	rs, err := env.Pool.Query(ctx, "SELECT "+sel+" FROM "+table)
	if err != nil {
		return err
	}
	defer rs.Close()
	fds := rs.FieldDescriptions()
	for rs.Next() {
		vals, err := rs.Values()
		if err != nil {
			return err
		}
		for i, v := range vals {
			if err := sqliteBind(st, i+1, fds[i].DataTypeOID, v); err != nil {
				return err
			}
		}
		if err := st.Exec(); err != nil {
			return err
		}
	}
	if err := rs.Err(); err != nil {
		return err
	}
	return lite.Exec("COMMIT")
}

// pyJSONIndent is json.dumps(v, indent=n) for nested pyObj of strings: ",\n" between items, ": " after keys,
// non-ASCII as \uXXXX.
func pyJSONIndent(v any, n int) string {
	var b bytes.Buffer
	w := bufio.NewWriter(&b)
	var rec func(v any, depth int)
	rec = func(v any, depth int) {
		o, ok := v.(pyObj)
		if !ok {
			writePyJSON(w, v)
			return
		}
		if len(o.Keys) == 0 {
			w.WriteString("{}")
			return
		}
		w.WriteString("{")
		for i, k := range o.Keys {
			if i > 0 {
				w.WriteString(",")
			}
			w.WriteString("\n" + strings.Repeat(" ", n*(depth+1)))
			writePyString(w, k)
			w.WriteString(": ")
			rec(o.Vals[i], depth+1)
		}
		w.WriteString("\n" + strings.Repeat(" ", n*depth) + "}")
	}
	rec(v, 0)
	w.Flush()
	return b.String()
}
