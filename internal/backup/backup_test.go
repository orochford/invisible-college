package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/db"
	"dixie/internal/paths"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func dbName(dsn string) string {
	u, _ := url.Parse(dsn)
	return strings.TrimPrefix(u.Path, "/")
}

func migrate(ctx context.Context, dsn string) error {
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	_, err = db.Apply(ctx, c, migrations.FS, 3, "30s")
	return err
}

func tarNames(t *testing.T, file string) []string {
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var out []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, h.Name)
	}
}

func write(t *testing.T, p, s string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCreateRestore(t *testing.T) {
	tools, err := FindTools()
	if err != nil {
		t.Skip(err)
	}
	ctx := context.Background()
	src := testdb.New(t)
	if err := migrate(ctx, src); err != nil {
		t.Fatal(err)
	}
	c, err := pgx.Connect(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, `INSERT INTO collections(id, slug, name) VALUES (1, 'gov', 'Gov');
		INSERT INTO documents(id, title, source, collection_id, meta) VALUES
		(10, 'memo', 'x', 1, '{"original_path": "/old/lib/collections/gov/memo.pdf"}'),
		(11, 'elsewhere', 'x', 1, '{"original_path": "/somewhere/else.pdf"}')`); err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	paths.SetRoot(home)
	defer paths.SetRoot("")
	t.Setenv("DIXIE_LIBRARY", "/old/lib")
	ws := filepath.Join(home, "workspace")
	write(t, filepath.Join(ws, "dossiers", "case.md"), "notes")
	write(t, filepath.Join(ws, "models", "families-x.json.gz"), "model")
	write(t, filepath.Join(ws, "collections", "gov", "memo.pdf"), "%PDF original")
	write(t, filepath.Join(ws, "graph", "backups", "graph-1.json.gz"), "old graph")
	write(t, filepath.Join(ws, "graph", "backup-before-fix-1.json.gz"), "old graph")
	write(t, filepath.Join(ws, "esoteric", "notes.md"), "nested area")
	write(t, filepath.Join(paths.Config(), ".env"), "ANTHROPIC_API_KEY=old\n")
	write(t, filepath.Join(paths.Config(), "postgres.json"), `{"password":"machine-a"}`)
	write(t, filepath.Join(paths.Config(), "starter", "pack.zip"), "big")

	dir := filepath.Join(home, "Backups")
	areas := []Area{{Name: "invisible-college", Database: dbName(src), DSN: src, Workspace: ws},
		{Name: "esoteric", Database: dbName(src), DSN: src, Workspace: filepath.Join(ws, "esoteric")}}
	m, err := Create(ctx, Options{Areas: areas, Dir: dir, Tools: &tools, Version: "0.1.0-test"})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Areas) != 1 || m.Areas[0].Entries == 0 || m.Areas[0].Documents != 2 || m.Areas[0].Schema == 0 {
		t.Fatalf("areas: %+v", m.Areas)
	}
	if len(m.Workspaces) != 1 || len(m.Workspaces[0].Areas) != 2 {
		t.Fatalf("workspaces: %+v", m.Workspaces)
	}
	if st, _ := os.Stat(m.Dir); st.Mode().Perm() != 0o700 {
		t.Errorf("backup folder mode %o", st.Mode().Perm())
	}
	if st, _ := os.Stat(filepath.Join(m.Dir, m.Areas[0].File)); st.Mode().Perm() != 0o600 {
		t.Errorf("dump mode %o", st.Mode().Perm())
	}
	names := strings.Join(tarNames(t, filepath.Join(m.Dir, m.Workspaces[0].File)), " ")
	for _, want := range []string{"workspace/dossiers/case.md", "workspace/models/families-x.json.gz", "workspace/esoteric/notes.md"} {
		if !strings.Contains(names, want) {
			t.Errorf("workspace archive lacks %s: %s", want, names)
		}
	}
	for _, not := range []string{"memo.pdf", "graph-1", "backup-before-fix"} {
		if strings.Contains(names, not) {
			t.Errorf("workspace archive has %s: %s", not, names)
		}
	}
	cfgNames := strings.Join(tarNames(t, filepath.Join(m.Dir, m.Config.File)), " ")
	if !strings.Contains(cfgNames, "config/.env") || strings.Contains(cfgNames, "pack.zip") {
		t.Errorf("config archive: %s", cfgNames)
	}
	// listed, and no .part left
	list, _ := List(dir)
	if len(list) != 1 || list[0].Name != m.Name {
		t.Fatalf("list: %+v", list)
	}
	if ents, _ := filepath.Glob(filepath.Join(dir, "*.part")); len(ents) > 0 {
		t.Errorf("left: %v", ents)
	}
	// with files, the original is in
	mf, err := Create(ctx, Options{Areas: areas[:1], Dir: dir, Tools: &tools, WithFiles: true, SkipConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Join(tarNames(t, filepath.Join(mf.Dir, mf.Workspaces[0].File)), " "); !strings.Contains(n, "collections/gov/memo.pdf") {
		t.Errorf("with files: %s", n)
	}

	// restore onto "a new machine": another database, another library root, other keys
	dst := testdb.New(t)
	ws2 := filepath.Join(home, "ws2")
	write(t, filepath.Join(paths.Config(), ".env"), "ANTHROPIC_API_KEY=new-machine\n")
	write(t, filepath.Join(paths.Config(), "postgres.json"), `{"password":"machine-b"}`)
	t.Setenv("DIXIE_LIBRARY", "/new/lib")
	migrated := 0
	res, err := Restore(ctx, m, RestoreOptions{Tools: &tools, Config: true, Workspace: true,
		Target: func(name string) (Area, error) {
			return Area{Name: name, Database: dbName(dst), DSN: dst, Workspace: ws2}, nil
		},
		Migrate: func(ctx context.Context, dsn string) error { migrated++; return migrate(ctx, dsn) }})
	if err != nil {
		t.Fatal(err)
	}
	admin, _ := WithDatabase(dst, "postgres")
	dropKept := func(name string) {
		if a, err := pgx.Connect(ctx, admin); err == nil {
			a.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
			a.Close(ctx)
		}
	}
	if len(res.Areas) == 1 {
		defer dropKept(res.Areas[0].Kept)
	}
	if len(res.Areas) != 1 || res.Areas[0].Kept == "" || migrated != 1 {
		t.Fatalf("restore: %+v (migrated %d)", res, migrated)
	}
	if p := res.Areas[0].Paths; p.Updated != 1 || p.Outside != 1 {
		t.Errorf("paths backfill: %+v", p)
	}
	d, err := pgx.Connect(ctx, dst)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close(ctx)
	var lib, orig string
	d.QueryRow(ctx, "SELECT meta->>'library_path', meta->>'original_path' FROM documents WHERE id=10").Scan(&lib, &orig)
	if lib != "collections/gov/memo.pdf" || orig != "/old/lib/collections/gov/memo.pdf" {
		t.Errorf("restored meta: library_path %q, original_path %q", lib, orig)
	}
	if b, _ := os.ReadFile(filepath.Join(paths.Config(), ".env")); !strings.Contains(string(b), "=old") {
		t.Errorf(".env not restored: %s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(paths.Config(), "postgres.json")); !strings.Contains(string(b), "machine-b") {
		t.Errorf("this machine's postgres.json overwritten: %s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(ws2, "dossiers", "case.md")); string(b) != "notes" {
		t.Errorf("workspace not restored: %q", b)
	}
	// the replaced database is kept aside, again
	res2, err := Restore(ctx, m, RestoreOptions{Tools: &tools,
		Target: func(name string) (Area, error) { return Area{Name: name, Database: dbName(dst), DSN: dst}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer dropKept(res2.Areas[0].Kept)
	if res2.Areas[0].Kept == "" || res2.Areas[0].Kept == res.Areas[0].Kept {
		t.Fatalf("the replaced database was not kept: %+v", res2.Areas)
	}
}

func TestKeep(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.Local)
	var list []Manifest
	// two a day for 60 days, newest first, and a pre-migration one 10 and 40 days ago
	for d := 0; d < 60; d++ {
		for _, h := range []int{9, 3} {
			ts := now.AddDate(0, 0, -d).Add(time.Duration(h-12) * time.Hour)
			list = append(list, Manifest{Name: ts.Format("2006-01-02_150405") + "-daily", Kind: "daily", Created: ts})
		}
	}
	list = append(list, Manifest{Name: "pre10", Kind: "premigrate", Created: now.AddDate(0, 0, -10)},
		Manifest{Name: "pre40", Kind: "premigrate", Created: now.AddDate(0, 0, -40)})
	keep := Keep(list, 7, 4, 30, now)
	daily, weekly := 0, 0
	for _, m := range list {
		if !keep[m.Name] || m.Kind != "daily" {
			continue
		}
		if now.Sub(m.Created) < 7*24*time.Hour {
			daily++
		} else {
			weekly++
		}
	}
	if daily != 7 || weekly != 4 || !keep["pre10"] || keep["pre40"] {
		t.Errorf("kept %d daily, %d weekly, pre10 %v, pre40 %v", daily, weekly, keep["pre10"], keep["pre40"])
	}
	if !keep[list[0].Name] {
		t.Error("the newest is not kept")
	}
}

func TestExtractRefusesTraversal(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "evil.tar.gz")
	out, _ := os.Create(f)
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "config/../../escape.txt", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg})
	tw.Write([]byte("x"))
	tw.Close()
	gz.Close()
	out.Close()
	if _, err := extract(f, "config/", filepath.Join(dir, "target"), nil); err == nil {
		t.Fatal("a path outside the target was extracted")
	}
	if _, err := os.Stat(filepath.Join(dir, "escape.txt")); err == nil {
		t.Fatal("escaped")
	}
}
