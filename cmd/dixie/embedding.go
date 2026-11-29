package main

// Which embedding model an app install uses, and the tag that says which model made each area's vectors.

import (
	"context"
	"log"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/clijobs"
	"dixie/internal/config"
)

// reconcileEmbedding runs at serve start in the app when the user has not chosen an embedding model
// (cfg.EmbeddingDefaulted). New installs embed locally (config.EmbeddingDefault). An area that already holds
// vectors but no tag was embedded by an earlier app with the hosted default: it is tagged so, and while any
// area is on the hosted model the install stays on it, so the library is not switched silently; System >
// Retrieval says so and offers the switch (the vectors are compatible). Areas without vectors get the current
// model's tag when their first chunks are stored.
func reconcileEmbedding(ctx context.Context, cfg *config.Config, pools []*pgxpool.Pool, readOnly bool) {
	if !cfg.EmbeddingDefaulted || readOnly {
		return
	}
	hosted := false
	for _, p := range pools {
		var tag string
		var n int64
		p.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", clijobs.EmbeddingTagKey).Scan(&tag)
		if tag == "" {
			if p.QueryRow(ctx, "SELECT count(*) FROM chunks WHERE embedding IS NOT NULL").Scan(&n) != nil || n == 0 {
				continue
			}
			tag = config.HostedEmbeddingModel // the app's default before it embedded locally
			if err := clijobs.TagEmbeddingModel(ctx, p, tag); err != nil {
				log.Printf("embedding tag: %v", err)
			}
		}
		if strings.HasPrefix(tag, "huggingface/") {
			hosted = true
		}
	}
	if hosted && cfg.EmbeddingModel != config.HostedEmbeddingModel {
		log.Printf("embedding: this install's library was embedded with %s; staying on it (System > Retrieval can switch to %s)",
			config.HostedEmbeddingModel, config.LocalEmbeddingModel)
		cfg.EmbeddingModel = config.HostedEmbeddingModel
		os.Setenv("DIXIE_EMBEDDING_MODEL", cfg.EmbeddingModel)
	}
}
