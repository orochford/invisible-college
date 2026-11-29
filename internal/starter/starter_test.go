package starter

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func adminDSN() string {
	if v := os.Getenv("DIXIE_TEST_ADMIN_DSN"); v != "" {
		return v
	}
	return "postgresql://dixie:dixie@127.0.0.1:5433/dixie"
}

func migrated(t *testing.T) (string, *pgx.Conn) {
	t.Helper()
	dsn := testdb.New(t)
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(context.Background()) })
	if _, err := db.Apply(ctx, c, migrations.FS, 3, "30s"); err != nil {
		t.Fatal(err)
	}
	return dsn, c
}

func exec(t *testing.T, c *pgx.Conn, q string, args ...any) {
	t.Helper()
	if _, err := c.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// seed: collection 1 (gov, flagged by the licence file), collection 2 (books, not flagged); a sighting and
// evidence on each; one entity with evidence in both, one only in the gov document.
func seed(t *testing.T, c *pgx.Conn, leak bool) {
	exec(t, c, `INSERT INTO collections(id, name, slug) VALUES (1, 'Gov releases', 'gov'), (2, 'Books', 'books')`)
	exec(t, c, `INSERT INTO documents(id, title, source, collection_id, meta) VALUES
		(10, 'Memo', 'file:aa', 1, '{"original_path": "/home/x/lib/collections/gov/memo.pdf", "frames": ["/home/x/lib/f.jpg"]}'),
		(20, 'A Book', 'file:bb', 2, '{"original_path": "/home/x/lib/collections/books/book.pdf"}')`)
	exec(t, c, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES
		(10, 0, '1', 'The object was seen over the airfield at dusk by two pilots who reported a bright light.'),
		(20, 0, '1', 'In my opinion the witnesses were sincere but mistaken about the nature of what they saw that night.')`)
	exec(t, c, `INSERT INTO chunks(document_id, idx, content, embedding, page_idx) VALUES
		(10, 0, 'The object was seen over the airfield', '[1,0,0]', 0), (20, 0, 'In my opinion', '[0,1,0]', 0)`)
	q := "seen over the airfield at dusk by two pilots"
	if leak {
		q = "the witnesses were sincere but mistaken about the nature"
	}
	exec(t, c, `INSERT INTO sightings(id, document_id, page_idx, quote, summary, review) VALUES
		(100, 10, 0, $1, 'light over airfield', 'ok'), (200, 20, 0, 'sincere but mistaken about the nature of what', 'x', NULL)`, q)
	exec(t, c, `INSERT INTO sky_checks(sighting_id, time_basis, summary, data) VALUES (100, 'local', 'Venus low in the west', '{}'), (200, 'local', 'none', '{}')`)
	exec(t, c, `INSERT INTO entities(id, name, type, description, attrs) VALUES
		(1, 'Pilot A', 'person', 'a pilot', '{"k":1}'), (2, 'Airfield', 'place', 'from the book: haunted', '{"b":2}'),
		(3, 'Author', 'person', 'book author', '{}')`)
	exec(t, c, `INSERT INTO relations(id, src_id, rel, dst_id, note) VALUES (1, 1, 'saw_at', 2, 'note from gov'), (2, 3, 'wrote_about', 2, 'book note'),
		(3, 2, 'near', 2, 'from the book: near itself')`)
	exec(t, c, `INSERT INTO annotations(id, document_id, page_idx, quote, note) VALUES (5, 10, 0, 'airfield', 'Oliver thinks')`)
	exec(t, c, `INSERT INTO evidence(entity_id, relation_id, document_id, page_idx, quote, annotation_id) VALUES
		(1, NULL, 10, 0, 'two pilots who reported a bright light', 5), (2, NULL, 10, 0, 'over the airfield at dusk by two', NULL),
		(2, NULL, 20, 0, 'what they saw that night', NULL), (NULL, 1, 10, 0, 'seen over the airfield at dusk', NULL),
		(NULL, 2, 20, 0, 'in my opinion the witnesses', NULL), (3, NULL, 20, 0, 'in my opinion', NULL),
		(NULL, 3, 10, 0, 'over the airfield at dusk', NULL), (NULL, 3, 20, 0, 'the witnesses were sincere', NULL)`)
}

var lic = LicenceFile{Collections: map[string]Licence{"gov": {Shippable: true, Licence: "Public domain", Attribution: "Gov"}}}

func TestExportInstall(t *testing.T) {
	srcDSN, src := migrated(t)
	seed(t, src, false)
	ctx := context.Background()
	dir := t.TempDir()
	out := filepath.Join(dir, "pack.zip")
	var exportDB string
	m, err := Export(ctx, Options{SourceDSN: srcDSN, AdminDSN: adminDSN(), Licences: lic, LibRoot: "/home/x/lib",
		Out: out, Dim: 3, AreaName: "invisible-college", Say: func(s string) {
			if strings.HasPrefix(s, "export database ") {
				exportDB = strings.Fields(s)[2]
			}
		}})
	if err != nil {
		t.Fatal(err)
	}
	if exportDB == "" {
		t.Fatal("no export database named")
	}
	// the export database is dropped
	var n int
	src.QueryRow(ctx, "SELECT count(*) FROM pg_database WHERE datname=$1", exportDB).Scan(&n)
	if n != 0 {
		t.Errorf("export database %s left behind", exportDB)
	}
	if !m.Checks.OK || m.Checks.QuoteLeaks != 0 || m.Checks.ForeignDocuments != 0 {
		t.Fatalf("checks: %+v", m.Checks)
	}
	if len(m.Included) != 1 || m.Included[0].Slug != "gov" || len(m.Excluded) != 0 || m.ExcludedCount != 1 || m.ExcludedNote == "" {
		t.Fatalf("included %+v excluded %+v (%d: %s)", m.Included, m.Excluded, m.ExcludedCount, m.ExcludedNote)
	}
	if b, _ := os.ReadFile(strings.TrimSuffix(out, ".zip") + ".manifest.json"); strings.Contains(string(b), "Books") || strings.Contains(string(b), `"books"`) {
		t.Error("the manifest names an excluded collection")
	}
	if _, err := os.Stat(strings.TrimSuffix(out, ".zip") + ".manifest.json"); err != nil {
		t.Error(err)
	}
	// the source is unchanged (its licence flag too: the file's flag went only into the export)
	var settings string
	src.QueryRow(ctx, "SELECT settings::text FROM collections WHERE slug='gov'").Scan(&settings)
	if settings != "{}" {
		t.Errorf("source collection settings changed: %s", settings)
	}

	dstDSN, dst := migrated(t)
	res, err := Install(ctx, out, dstDSN, "dixie_x", filepath.Join(dir, "ws"), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"collections": 1, "documents": 1, "doc_pages": 1, "chunks": 1, "sightings": 1, "sky_checks": 1,
		"entities": 2, "relations": 2, "evidence": 4}
	for k, v := range want {
		if res.Tables[k] != v {
			t.Errorf("%s: %d rows, want %d (all: %v)", k, res.Tables[k], v, res.Tables)
		}
	}
	var meta, review *string
	dst.QueryRow(ctx, "SELECT meta::text FROM documents WHERE id=10").Scan(&meta)
	if meta == nil || strings.Contains(*meta, "/home/") || !strings.Contains(*meta, `"library_path": "collections/gov/memo.pdf"`) {
		t.Errorf("document meta: %v", *meta)
	}
	dst.QueryRow(ctx, "SELECT review FROM sightings WHERE id=100").Scan(&review)
	if review != nil {
		t.Errorf("review kept: %v", *review)
	}
	var d1, d2 string
	dst.QueryRow(ctx, "SELECT description FROM entities WHERE id=1").Scan(&d1)
	dst.QueryRow(ctx, "SELECT description FROM entities WHERE id=2").Scan(&d2)
	if d1 != "a pilot" || d2 != "" {
		t.Errorf("descriptions: %q %q (the airfield's has book evidence and must be dropped)", d1, d2)
	}
	// a relation with book evidence loses its note (NOT NULL: blanked, not NULL)
	var n1, n3 string
	dst.QueryRow(ctx, "SELECT note FROM relations WHERE id=1").Scan(&n1)
	dst.QueryRow(ctx, "SELECT note FROM relations WHERE id=3").Scan(&n3)
	if n1 != "note from gov" || n3 != "" {
		t.Errorf("relation notes: %q %q", n1, n3)
	}
	var ann *int64
	dst.QueryRow(ctx, "SELECT annotation_id FROM evidence WHERE entity_id=1").Scan(&ann)
	if ann != nil {
		t.Error("annotation id kept")
	}
	var lc string
	dst.QueryRow(ctx, "SELECT settings->'licence'->>'licence' FROM collections WHERE slug='gov'").Scan(&lc)
	var emb string
	dst.QueryRow(ctx, "SELECT value FROM settings WHERE key='embedding_model'").Scan(&emb)
	if emb == "" {
		t.Error("the installed library is not tagged with its embedding model")
	}
	if lc != "Public domain" {
		t.Errorf("licence flag: %q", lc)
	}
	// the sequences are past the loaded ids
	var id int64
	if err := dst.QueryRow(ctx, "INSERT INTO documents(title, source) VALUES ('new','x') RETURNING id").Scan(&id); err != nil || id <= 10 {
		t.Errorf("next document id %d (%v)", id, err)
	}
	// a second install is refused
	if _, err := Install(ctx, out, dstDSN, "dixie_x", dir, nil); err == nil {
		t.Error("installed into a database with documents")
	}
}

func TestExportRefusesLeak(t *testing.T) {
	srcDSN, src := migrated(t)
	seed(t, src, true)
	m, err := Export(context.Background(), Options{SourceDSN: srcDSN, AdminDSN: adminDSN(), Licences: lic, Dim: 3})
	if err == nil || m == nil || m.Checks.QuoteLeaks != 1 {
		t.Fatalf("leak not caught: err %v, checks %+v", err, m)
	}
}

func TestExportDropLeaks(t *testing.T) {
	// with DropLeaks the leaking row is left out, the checks run again and pass
	srcDSN, src := migrated(t)
	seed(t, src, true)
	out := filepath.Join(t.TempDir(), "pack.zip")
	m, err := Export(context.Background(), Options{SourceDSN: srcDSN, AdminDSN: adminDSN(), Licences: lic, Dim: 3,
		Out: out, DropLeaks: true})
	if err != nil {
		t.Fatal(err)
	}
	if !m.Checks.OK || m.Checks.QuoteLeaks != 0 || m.Checks.DroppedLeaks != 1 || len(m.Checks.DroppedSamples) != 1 {
		t.Fatalf("checks: %+v", m.Checks)
	}
	for _, ti := range m.Tables {
		if ti.Name == "sightings" && ti.Rows != 0 {
			t.Errorf("the leaking sighting was shipped: %+v", ti)
		}
	}
}

func TestExportNothingFlagged(t *testing.T) {
	srcDSN, src := migrated(t)
	seed(t, src, false)
	if _, err := Export(context.Background(), Options{SourceDSN: srcDSN, AdminDSN: adminDSN(), Dim: 3}); err == nil {
		t.Fatal("exported with no flagged collection")
	}
}

func TestSourceReadOnly(t *testing.T) {
	// the export's source session refuses writes: Postgres enforces it, not our code
	srcDSN, _ := migrated(t)
	cfg, _ := pgx.ParseConfig(srcDSN)
	cfg.RuntimeParams["default_transaction_read_only"] = "on"
	c, err := pgx.ConnectConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	if _, err := c.Exec(context.Background(), "INSERT INTO collections(name, slug) VALUES ('x','x')"); err == nil {
		t.Fatal("write allowed")
	}
}
