package clijobs

import (
	"context"
	"errors"
	"testing"

	"dixie/internal/extract"
)

type flakyEmbed struct{ fail bool }

func (f *flakyEmbed) Embed(_ context.Context, _ string, texts []string) ([][]float32, error) {
	if f.fail {
		return nil, errors.New("Hugging Face feature-extraction: HTTP 401: Unauthorized")
	}
	out := make([][]float32, len(texts))
	for i := range out {
		v := make([]float32, 1024)
		v[i%1024] = 1
		out[i] = v
	}
	return out, nil
}

func (f *flakyEmbed) Rerank(context.Context, string, string, []string) ([]float64, error) { return nil, nil }

// A failed embedding leaves no document behind (no 0-page document), the earlier copy stays, and a retry works
// and tags the library with the embedding model.
func TestIngestFailureLeavesNothingAndRetryWorks(t *testing.T) {
	gd := newDB(t)
	ctx := context.Background()
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	fe := &flakyEmbed{fail: true}
	env := &Env{Pool: gd.Pool, Workspace: gd.WS, Embed: fe}
	src := &extract.Source{Kind: "pdf", Title: "Report", Pages: []extract.Page{{Label: "1", Text: "Lights over the lake at dusk."}}}
	if _, _, err := env.ingestSource(ctx, src, "file:abc", nil, "test", nil); err == nil {
		t.Fatal("no error from a failed embedding")
	}
	var docs, pages, chunks, tags int
	count := func() {
		gd.Pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM documents), (SELECT count(*) FROM doc_pages), (SELECT count(*) FROM chunks), (SELECT count(*) FROM settings WHERE key='embedding_model')").
			Scan(&docs, &pages, &chunks, &tags)
	}
	count()
	if docs != 0 || pages != 0 || chunks != 0 || tags != 0 {
		t.Fatalf("after the failure: %d documents, %d pages, %d chunks, %d tags", docs, pages, chunks, tags)
	}
	fe.fail = false
	id, n, err := env.ingestSource(ctx, src, "file:abc", nil, "test", nil)
	if err != nil || id == 0 || n != 1 {
		t.Fatalf("retry: id %d, %d chunks, %v", id, n, err)
	}
	count()
	if docs != 1 || pages != 1 || chunks != 1 || tags != 1 {
		t.Fatalf("after the retry: %d documents, %d pages, %d chunks, %d tags", docs, pages, chunks, tags)
	}
	var tag string
	gd.Pool.QueryRow(ctx, "SELECT value FROM settings WHERE key='embedding_model'").Scan(&tag)
	if tag != "fastembed/BAAI/bge-m3" {
		t.Errorf("tag %q", tag)
	}
	// a re-import that fails keeps the earlier copy
	fe.fail = true
	env.ingestSource(ctx, src, "file:abc", nil, "test", nil)
	count()
	if docs != 1 || chunks != 1 {
		t.Fatalf("a failed re-import dropped the document: %d documents, %d chunks", docs, chunks)
	}
}
