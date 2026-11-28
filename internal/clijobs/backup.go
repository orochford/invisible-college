package clijobs

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/jobs"
)

// dixie backup (dixie/backup.py, graph_clean.backup_graph): the graph (entities, relations, evidence) as gzipped
// JSON in <workspace>/graph/backups, keeping the newest 14; --list lists them. The file is the one Python writes,
// byte for byte, so `backup --restore` (still in Python) and read_backup take either.

var graphTables = []string{"entities", "relations", "evidence"}

func init() {
	register(&Command{
		Name: "backup",
		Opts: []Opt{Int("--keep", 14), Bool("--list"), Str("--restore", nil), Bool("--yes")},
		// restoring replaces the graph and rebuilds the news-to-entity links (news_intel.relink_all): Python
		Python: func(a Args) bool { return a.Has("restore") },
		Run:    runBackup,
	})
}

func backupDir(ws string) string { return filepath.Join(ws, "graph", "backups") }

// listBackups is backup.list_backups: graph-*.json.gz in the backup folder, sorted by name.
func listBackups(ws string) []string {
	out, _ := filepath.Glob(filepath.Join(backupDir(ws), "graph-*.json.gz"))
	sort.Strings(out)
	return out
}

func runBackup(ctx context.Context, env *Env, a Args) (any, error) {
	if a.Bool("list") {
		files := listBackups(env.Workspace)
		more, _ := filepath.Glob(filepath.Join(env.Workspace, "graph", "backup-*.json.gz"))
		sort.Strings(more)
		files = append(files, more...)
		out := []any{}
		for _, f := range files {
			var size int64
			if st, err := os.Stat(f); err == nil {
				size = st.Size()
			}
			env.Sayf("  %s  %.1f MB", f, float64(size)/1e6)
			out = append(out, f)
		}
		env.Sayf("%d backup(s)", len(files))
		return out, nil
	}
	r, err := scheduledBackup(ctx, env.Pool, env.Workspace, a.Int("keep"))
	if err != nil {
		return nil, err
	}
	msg := fmt.Sprintf("backup: %d rows in %s", r["rows"], r["path"])
	if rm := r["removed"].([]any); len(rm) > 0 {
		msg += fmt.Sprintf("; removed %d older", len(rm))
	}
	env.Say(msg)
	return r, nil
}

// scheduledBackup is backup.scheduled_backup.
func scheduledBackup(ctx context.Context, pool *pgxpool.Pool, ws string, keep int) (map[string]any, error) {
	stamp := time.Now().Format("20060102-150405")
	path := filepath.Join(backupDir(ws), "graph-"+stamp+".json.gz")
	for n := 2; ; n++ { // two in the same second
		if _, err := os.Stat(path); err != nil {
			break
		}
		path = filepath.Join(backupDir(ws), fmt.Sprintf("graph-%s_%d.json.gz", stamp, n)) // "_" sorts after "."
	}
	rows, err := backupGraph(ctx, pool, path)
	if err != nil {
		return nil, err
	}
	removed := []any{}
	if keep > 0 {
		files := listBackups(ws)
		if len(files) > keep {
			for _, old := range files[:len(files)-keep] {
				if err := os.Remove(old); err != nil {
					return nil, err
				}
				removed = append(removed, filepath.Base(old))
			}
		}
	}
	return map[string]any{"path": path, "rows": rows, "removed": removed}, nil
}

// backupGraph is graph_clean.backup_graph: {"entities": [...], "relations": [...], "evidence": [...]}, each row
// with its columns in table order, written as Python's json.dump(default=str) writes asyncpg's values (jsonb as
// its text, timestamps as str(datetime)). Rows stream to the file, so memory stays flat.
func backupGraph(ctx context.Context, pool *pgxpool.Pool, path string) (int, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return 0, err
	}
	tmp := path + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp)
	gz, _ := gzip.NewWriterLevel(f, gzip.BestCompression)
	w := bufio.NewWriterSize(gz, 1<<16)
	n := 0
	conn, err := pool.Acquire(ctx)
	if err != nil {
		f.Close()
		return 0, err
	}
	defer conn.Release()
	// one snapshot for the three tables, as close as Python's three queries get to one
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		f.Close()
		return 0, err
	}
	defer tx.Rollback(ctx)
	w.WriteByte('{')
	for i, t := range graphTables {
		if i > 0 {
			w.WriteString(", ")
		}
		writePyString(w, t)
		w.WriteString(": [")
		k, err := dumpRows(ctx, tx, t, w)
		if err != nil {
			f.Close()
			return 0, err
		}
		n += k
		w.WriteByte(']')
	}
	w.WriteByte('}')
	if err := w.Flush(); err != nil {
		f.Close()
		return 0, err
	}
	if err := gz.Close(); err != nil {
		f.Close()
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	return n, os.Rename(tmp, path)
}

type colInfo struct{ name, typ string }

func tableColumns(ctx context.Context, q pgx.Tx, table string) ([]colInfo, error) {
	rows, err := q.Query(ctx, `SELECT column_name, data_type FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = $1 ORDER BY ordinal_position`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []colInfo
	for rows.Next() {
		var c colInfo
		if err := rows.Scan(&c.name, &c.typ); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// dumpRows writes `SELECT * FROM table` as Python objects, comma-separated, and returns the row count.
func dumpRows(ctx context.Context, tx pgx.Tx, table string, w *bufio.Writer) (int, error) {
	cols, err := tableColumns(ctx, tx, table)
	if err != nil {
		return 0, err
	}
	sel := make([]string, len(cols))
	for i, c := range cols {
		q := `"` + c.name + `"`
		switch c.typ {
		case "integer", "bigint", "smallint", "boolean", "real", "double precision", "text", "character varying",
			"timestamp with time zone", "timestamp without time zone", "date":
			sel[i] = q
		case "ARRAY":
			sel[i] = "to_json(" + q + ")::text"
		default: // jsonb and json come back from asyncpg as their text; numeric, uuid, ... are str()ed
			sel[i] = q + "::text"
		}
	}
	rows, err := tx.Query(ctx, "SELECT "+strings.Join(sel, ", ")+" FROM "+table)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	keys := make([]string, len(cols))
	for i, c := range cols {
		keys[i] = c.name
	}
	n := 0
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return 0, err
		}
		obj := pyObj{Keys: keys, Vals: make([]any, len(cols))}
		for i, v := range vals {
			obj.Vals[i] = pyValue(cols[i].typ, v)
		}
		if n > 0 {
			w.WriteString(", ")
		}
		writePyJSON(w, obj)
		n++
	}
	return n, rows.Err()
}

// pyValue is a pgx value as asyncpg returns it, then json.dump(default=str).
func pyValue(typ string, v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return x
	case float32:
		return float64(x)
	case float64:
		return x
	case bool:
		return x
	case string:
		if typ == "ARRAY" {
			var arr []any
			d := json.NewDecoder(strings.NewReader(x))
			d.UseNumber()
			if d.Decode(&arr) == nil {
				return pyArray(arr)
			}
		}
		return x
	case time.Time:
		switch typ {
		case "date":
			return PyDate(x)
		case "timestamp without time zone":
			s := x.Format("2006-01-02 15:04:05")
			if us := x.Nanosecond() / 1000; us != 0 {
				s += fmt.Sprintf(".%06d", us)
			}
			return s
		}
		return PyDatetime(x)
	}
	return fmt.Sprint(v)
}

func pyArray(arr []any) []any {
	out := make([]any, len(arr))
	for i, e := range arr {
		switch x := e.(type) {
		case json.Number:
			if n, err := x.Int64(); err == nil {
				out[i] = n
			} else if f, err := x.Float64(); err == nil {
				out[i] = f
			}
		case []any:
			out[i] = pyArray(x)
		default:
			out[i] = x
		}
	}
	return out
}

// BackupGraphJob is job kind backup.graph (scheduled hourly by the Go server): a backup when the newest one is
// a day old (jobs_runner.run_backup_graph).
func BackupGraphJob(s Setup) jobs.Handler {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		var args struct {
			Force bool `json:"force"`
		}
		json.Unmarshal(raw, &args)
		files := listBackups(s.Workspace)
		if len(files) > 0 && !args.Force {
			var newest time.Time
			for _, f := range files {
				if st, err := os.Stat(f); err == nil && st.ModTime().After(newest) {
					newest = st.ModTime()
				}
			}
			if time.Since(newest) < 24*time.Hour {
				return map[string]any{"summary": "skipped: the newest backup is less than a day old"}, nil
			}
		}
		r, err := scheduledBackup(context.WithoutCancel(ctx), s.Pool, s.Workspace, 14)
		if err != nil {
			return nil, err
		}
		r["summary"] = fmt.Sprintf("graph backed up (%d rows)", r["rows"])
		return r, nil
	}
}
