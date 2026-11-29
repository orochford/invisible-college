package library

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIngestParity(t *testing.T) {
	calls := []tcall{
		call("ingest_file", `{"path": "drop/notes.txt", "tags": ["Drop"], "collection": "Inbox"}`),
		call("ingest_file", `{"path": "drop/notes.txt", "tags": ["again"]}`),
		call("ingest_file", `{"path": "drop/report.md"}`),
		call("ingest_file", `{"path": "drop/missing.txt"}`),
		call("ingest_file", `{"path": "drop"}`),
		call("ingest_url", `{"url": "ftp://example.org/x"}`),
		call("ingest_url", `{}`),
		call("news_save", `{"item_id": 99}`),
		call("news_save", `{"item_id": 2}`),
		call("news_save", `{"item_id": 5}`),
		call("list_documents", ""),
	}
	dp, dg := newDB(t), newDB(t)
	for _, d := range []*tdb{dp, dg} {
		seedLibrary(t, d)
		seedGraph(t, d)
		seedNews(t, d)
		d.exec(t, `INSERT INTO rss_items(id, feed_id, guid, title, link) VALUES (5, 1, 'e', 'No link', NULL)`)
		os.MkdirAll(filepath.Join(d.WS, "drop"), 0o755)
		os.WriteFile(filepath.Join(d.WS, "drop", "notes.txt"), []byte("Field notes from Rendlesham.\n\nLights in the forest at night, seen by airmen."), 0o644)
		os.WriteFile(filepath.Join(d.WS, "drop", "report.md"), []byte("# The Report\n\nA *markdown* report about a disc.\n\n## Part two\n\nMore."), 0o644)
	}
	py := pyTools(t, dp, calls, "")
	gol := goTools(t, dg, calls)
	same(t, calls, py, gol)
	sameRows(t, "SELECT id, title, tags, created_by, kind, collection_id, meta - 'imported_at' - 'original_path' AS meta FROM documents ORDER BY id", dp, dg)
	sameRows(t, "SELECT document_id, idx, label, text FROM doc_pages ORDER BY 1, 2", dp, dg)
	sameRows(t, "SELECT document_id, idx, content, page_idx FROM chunks ORDER BY 1, 2", dp, dg)
	sameRows(t, "SELECT id, name, slug, kind FROM collections ORDER BY id", dp, dg)
}
