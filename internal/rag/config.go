package rag

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Cfg is the retrieval configuration (RAG.config): the settings table (System → RAG) over the environment
// defaults. RerankModel "" means no reranker.
type Cfg struct {
	TopK           int
	Candidates     int
	Hybrid         bool
	RerankModel    string
	EmbeddingModel string // DIXIE_EMBEDDING_MODEL (not in the settings table)
}

// Environment defaults, as dixie/config.py Settings.
const (
	DefaultTopK           = 5
	DefaultCandidates     = 20
	DefaultRerankModel    = "Xenova/ms-marco-MiniLM-L-12-v2"
	DefaultEmbeddingModel = "huggingface/BAAI/bge-m3" // without config.Load (tests); config.EmbeddingDefault otherwise
)

// EnvCfg is the configuration from the environment alone (DIXIE_RAG_TOP_K, DIXIE_RAG_CANDIDATES,
// DIXIE_RAG_HYBRID, DIXIE_RERANK_MODEL, DIXIE_EMBEDDING_MODEL), with Python's defaults.
func EnvCfg() Cfg {
	c := Cfg{TopK: DefaultTopK, Candidates: DefaultCandidates, Hybrid: true, RerankModel: DefaultRerankModel,
		EmbeddingModel: DefaultEmbeddingModel}
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("DIXIE_RAG_TOP_K"))); err == nil {
		c.TopK = n
	}
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("DIXIE_RAG_CANDIDATES"))); err == nil {
		c.Candidates = n
	}
	if b, ok := pyBool(os.Getenv("DIXIE_RAG_HYBRID")); ok {
		c.Hybrid = b
	}
	if v, set := os.LookupEnv("DIXIE_RERANK_MODEL"); set {
		c.RerankModel = v // "" = off, as pydantic reads it
	}
	if v := os.Getenv("DIXIE_EMBEDDING_MODEL"); v != "" {
		c.EmbeddingModel = v
	}
	return c
}

// pyBool parses a boolean as pydantic does.
func pyBool(s string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "t", "yes", "y", "on":
		return true, true
	case "0", "false", "f", "no", "n", "off":
		return false, true
	}
	return false, false
}

// ConfigTTL is how long a read configuration is reused (Python re-read every 10 s).
const ConfigTTL = 10 * time.Second

type cachedCfg struct {
	at  time.Time
	cfg Cfg
}

var (
	cfgMu    sync.Mutex
	cfgCache = map[*pgxpool.Pool]cachedCfg{}
)

// Config reads the retrieval settings: rag_top_k and rag_candidates (positive integers), rag_hybrid ("on" or
// "off") and rerank_model ("" or "off" = none) from the settings table over EnvCfg. A database without a
// settings table gives the defaults. Cached per pool for ConfigTTL.
func Config(ctx context.Context, pool *pgxpool.Pool) Cfg {
	cfgMu.Lock()
	if c, ok := cfgCache[pool]; ok && time.Since(c.at) < ConfigTTL {
		cfgMu.Unlock()
		return c.cfg
	}
	cfgMu.Unlock()
	cfg := EnvCfg()
	if pool != nil {
		rows := map[string]string{}
		r, err := pool.Query(ctx, "SELECT key, value FROM settings WHERE key = ANY($1)",
			[]string{"rag_top_k", "rag_candidates", "rag_hybrid", "rerank_model"})
		if err == nil {
			for r.Next() {
				var k string
				var v *string
				if r.Scan(&k, &v) == nil && v != nil {
					rows[k] = *v
				}
			}
			r.Close()
			if r.Err() != nil {
				rows = map[string]string{}
			}
		}
		cfg = applySettings(cfg, rows)
	}
	cfgMu.Lock()
	cfgCache[pool] = cachedCfg{time.Now(), cfg}
	cfgMu.Unlock()
	return cfg
}

func applySettings(cfg Cfg, rows map[string]string) Cfg {
	for key, dst := range map[string]*int{"rag_top_k": &cfg.TopK, "rag_candidates": &cfg.Candidates} {
		if v := rows[key]; isDigits(v) {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				*dst = n
			}
		}
	}
	if v := rows["rag_hybrid"]; v == "on" || v == "off" {
		cfg.Hybrid = v == "on"
	}
	if v, ok := rows["rerank_model"]; ok {
		if v == "off" {
			v = ""
		}
		cfg.RerankModel = v
	}
	return cfg
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// ForgetConfig drops the cached configuration (after a settings change, or in tests).
func ForgetConfig() {
	cfgMu.Lock()
	cfgCache = map[*pgxpool.Pool]cachedCfg{}
	cfgMu.Unlock()
}

// EmbeddingTagKey is the settings key naming the model the area's stored vectors were made with: written with
// the first chunks (TagEmbeddingModel), read by System > Retrieval and cmd/dixie to keep queries on that model.
const EmbeddingTagKey = "embedding_model"

// TagEmbeddingModel records model as the library's embedding model unless one is recorded already.
func TagEmbeddingModel(ctx context.Context, q interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, model string) error {
	_, err := q.Exec(ctx, "INSERT INTO settings(key, value) VALUES($1, $2) ON CONFLICT (key) DO NOTHING", EmbeddingTagKey, model)
	return err
}
