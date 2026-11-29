package main

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/config"
	"dixie/internal/db"
	"dixie/internal/rag"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func migrated(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	p, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	c, _ := p.Acquire(ctx)
	defer c.Release()
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	return p
}

// The upgrade path of the app's embedding default: a new install embeds locally; one whose library was
// embedded with the hosted default (no tag) is tagged so and kept on it (System > Retrieval offers the switch);
// a model the user chose is never changed.
func TestReconcileEmbedding(t *testing.T) {
	ctx := context.Background()
	fresh, old := migrated(t), migrated(t)
	var doc int64
	old.QueryRow(ctx, "INSERT INTO documents(title, source) VALUES('a', 'x') RETURNING id").Scan(&doc)
	vec := "[" + "1" + func() string { s := ""; for i := 1; i < 1024; i++ { s += ",0" }; return s }() + "]"
	if _, err := old.Exec(ctx, "INSERT INTO chunks(document_id, idx, content, embedding) VALUES($1, 0, 'x', $2::text::vector)", doc, vec); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DIXIE_EMBEDDING_MODEL", config.LocalEmbeddingModel)
	cfg := config.Config{EmbeddingModel: config.LocalEmbeddingModel, EmbeddingDefaulted: true}
	reconcileEmbedding(ctx, &cfg, []*pgxpool.Pool{fresh}, false)
	if cfg.EmbeddingModel != config.LocalEmbeddingModel {
		t.Errorf("a new install: %s", cfg.EmbeddingModel)
	}
	var tag string
	if fresh.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", rag.EmbeddingTagKey).Scan(&tag); tag != "" {
		t.Errorf("an empty library was tagged %q before it had vectors", tag)
	}

	reconcileEmbedding(ctx, &cfg, []*pgxpool.Pool{fresh, old}, false)
	if cfg.EmbeddingModel != config.HostedEmbeddingModel || rag.EnvCfg().EmbeddingModel != config.HostedEmbeddingModel {
		t.Errorf("an old install switched silently: %s", cfg.EmbeddingModel)
	}
	old.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", rag.EmbeddingTagKey).Scan(&tag)
	if tag != config.HostedEmbeddingModel {
		t.Errorf("old library tag %q", tag)
	}

	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	chosen := config.Config{EmbeddingModel: "fastembed/BAAI/bge-m3"}
	reconcileEmbedding(ctx, &chosen, []*pgxpool.Pool{old}, false)
	if chosen.EmbeddingModel != "fastembed/BAAI/bge-m3" {
		t.Error("the user's choice was overridden")
	}
}
