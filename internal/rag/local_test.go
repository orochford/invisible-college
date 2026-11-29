package rag

import (
	"context"
	"testing"
)

type countModels struct{ embeds, reranks int }

func (c *countModels) Embed(_ context.Context, _ string, texts []string) ([][]float32, error) {
	c.embeds++
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{1}
	}
	return out, nil
}

func (c *countModels) Rerank(_ context.Context, _, _ string, p []string) ([]float64, error) {
	c.reranks++
	return make([]float64, len(p)), nil
}

// With Local set, fastembed/ embeddings and reranks go to it, not to the worker (whose URL is unset here, so a
// worker call would fail); NoLocal sends them to the worker again.
func TestWorkerUsesLocal(t *testing.T) {
	c := &countModels{}
	Local = c
	defer func() { Local = nil }()
	w := &Worker{}
	ctx := context.Background()
	if _, err := w.Embed(ctx, "fastembed/BAAI/bge-m3", []string{"a"}); err != nil || c.embeds != 1 {
		t.Fatalf("embed: %v %d", err, c.embeds)
	}
	if _, err := w.Rerank(ctx, "Xenova/ms-marco-MiniLM-L-12-v2", "q", []string{"a", "b"}); err != nil || c.reranks != 1 {
		t.Fatalf("rerank: %v %d", err, c.reranks)
	}
	w.NoLocal = true
	if _, err := w.Embed(ctx, "fastembed/BAAI/bge-m3", []string{"a"}); err == nil || c.embeds != 1 {
		t.Fatalf("NoLocal embed went local: %v %d", err, c.embeds)
	}
}
