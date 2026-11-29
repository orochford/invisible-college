package library

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func docsCalls() []tcall {
	return []tcall{
		call("list_documents", ""),
		call("list_documents", `{"tag": "#Books"}`),
		call("list_documents", `{"title_contains": "ruppelt", "limit": 1}`),
		call("list_documents", `{"collection": "pursue-releases"}`),
		call("list_documents", `{"collection": "nope"}`),
		call("list_documents", `{"limit": 0}`),
		call("list_documents", `{"tag": "nothing"}`),
		call("list_documents", `{"bogus": 1}`),
		call("list_tags", ""),
		call("list_tags", `{"x": 1}`),
		call("read_document", `{"document_id": 1}`),
		call("read_document", `{"document_id": 3, "max_chars": 10}`),
		call("read_document", `{"document_id": 5}`),
		call("read_document", `{"document_id": 99}`),
		call("read_document", `{}`),
		call("read_pages", `{"document_id": 1}`),
		call("read_pages", `{"document_id": 1, "start": 3, "count": 9}`),
		call("read_pages", `{"document_id": 1, "start": 9}`),
		call("read_pages", `{"document_id": 4, "start": -2, "count": 0}`),
		call("read_pages", `{"document_id": 5}`),
		call("read_pages", `{"document_id": 77}`),
		call("list_agents", ""),
		call("list_collections", ""),
		call("list_collections", "", 2),
		call("collection_info", `{"name": "UFO books"}`),
		call("collection_info", `{"name": "2", "documents": 1}`),
		call("collection_info", `{"name": "empty one"}`),
		call("collection_info", `{"name": "missing"}`),
		call("list_dir", ""),
		call("list_dir", `{"path": "sub"}`),
		call("list_dir", `{"path": "a.txt"}`),
		call("list_dir", `{"path": "../.."}`),
		call("read_file", `{"path": "a.txt"}`),
		call("read_file", `{"path": "a.txt", "start_line": 2, "max_lines": 2}`),
		call("read_file", `{"path": "sub/b.md", "start_line": 0}`),
		call("read_file", `{"path": ".env"}`),
		call("read_file", `{"path": "sub"}`),
		call("read_file", `{"path": "/etc/passwd"}`),
	}
}

func seedWorkspace(t *testing.T, ws string) {
	os.MkdirAll(filepath.Join(ws, "sub"), 0o755)
	os.MkdirAll(filepath.Join(ws, "Zdir"), 0o755)
	os.MkdirAll(filepath.Join(ws, ".git"), 0o755)
	os.WriteFile(filepath.Join(ws, "a.txt"), []byte("line one\nline two\r\nline three\rfour\n\nsix\xff end\n"), 0o644)
	os.WriteFile(filepath.Join(ws, "B.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(ws, ".env"), []byte("SECRET=1"), 0o644)
	os.WriteFile(filepath.Join(ws, "server.key"), []byte("k"), 0o644)
	os.WriteFile(filepath.Join(ws, "sub", "b.md"), []byte(strings.Repeat("row\n", 450)), 0o644)
	// an import log for collection_info's health lines
	os.MkdirAll(filepath.Join(ws, "imports"), 0o755)
	os.WriteFile(filepath.Join(ws, "imports", "ufo-books-20260301-120000.jsonl"), []byte(
		`{"path": "/drop/a.pdf", "status": "failed", "message": "OCR failed: timeout"}`+"\n"+
			`{"path": "/drop/b.xyz", "status": "unsupported"}`+"\n"+`not json`+"\n"+
			`{"path": "/drop/c", "status": "unsupported"}`+"\n"+`{"path": "/drop/d.XYZ", "status": "unsupported"}`+"\n"), 0o644)
	os.MkdirAll(filepath.Join(ws, "collections", "ufo-books"), 0o755)
	os.WriteFile(filepath.Join(ws, "collections", "ufo-books", "f.bin"), make([]byte, 3000), 0o644)
}

func TestDocsParity(t *testing.T) {
	d := newDB(t)
	seedLibrary(t, d)
	seedWorkspace(t, d.WS)
	calls := docsCalls()
	gol := goTools(t, d, calls)
	py := pyTools(t, d, calls, "")
	same(t, calls, py, gol)
}

func TestDocsWritesParity(t *testing.T) {
	calls := []tcall{
		call("move_to_collection", `{"document_ids": [3, 5], "collection": "New Shelf", "kind": "books"}`),
		call("move_to_collection", `{"document_ids": [4], "collection": "ufo books"}`),
		call("move_to_collection", `{"document_ids": [1, 999], "collection": "  "}`),
		call("move_to_collection", `{"document_ids": [2], "collection": "Odd kind", "kind": "zzz"}`),
		call("list_collections", ""),
		call("delete_document", `{"document_id": 4, "reason": "dupe"}`),
		call("delete_document", `{"document_id": 4}`),
		call("list_documents", ""),
	}
	dp, dg := newDB(t), newDB(t)
	seedLibrary(t, dp)
	seedLibrary(t, dg)
	py := pyTools(t, dp, calls, "")
	gol := goTools(t, dg, calls)
	same(t, calls, py, gol)
	q := "SELECT id, name, slug, kind FROM collections ORDER BY id"
	sameRows(t, q, dp, dg)
	sameRows(t, "SELECT id, collection_id FROM documents ORDER BY id", dp, dg)
}
