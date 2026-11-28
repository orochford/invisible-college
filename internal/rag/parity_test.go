package rag

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/config"
)

// TestParityWithPython compares Search with Python's RAG.search on a real database. It runs only when
// DIXIE_RAG_PARITY_PY names the JSON written by scripts/rag_parity.py and DIXIE_RAG_PARITY_DSN the same
// database; the connection is read-only. DIXIE_WORKER_URL must reach the worker the Python run used.
//
//	DIXIE_WORKER_URL=http://127.0.0.1:8770 .venv/bin/python scripts/rag_parity.py --dsn $DSN --out /tmp/py.json
//	DIXIE_RAG_PARITY_PY=/tmp/py.json DIXIE_RAG_PARITY_DSN=$DSN DIXIE_WORKER_URL=http://127.0.0.1:8770 \
//	  go test ./internal/rag -run Parity -v
func TestParityWithPython(t *testing.T) {
	pyPath, dsn := os.Getenv("DIXIE_RAG_PARITY_PY"), os.Getenv("DIXIE_RAG_PARITY_DSN")
	if pyPath == "" || dsn == "" {
		t.Skip("set DIXIE_RAG_PARITY_PY and DIXIE_RAG_PARITY_DSN to compare with Python")
	}
	raw, err := os.ReadFile(pyPath)
	if err != nil {
		t.Fatal(err)
	}
	var py struct {
		Config struct {
			TopK        int    `json:"top_k"`
			Candidates  int    `json:"candidates"`
			Hybrid      bool   `json:"hybrid"`
			RerankModel string `json:"rerank_model"`
		} `json:"config"`
		EmbeddingModel string `json:"embedding_model"`
		Runs           []struct {
			Query       string    `json:"query"`
			TopK        int       `json:"top_k"`
			RerankError *string   `json:"rerank_error"`
			Chunks      []pyChunk `json:"chunks"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(raw, &py); err != nil {
		t.Fatal(err)
	}
	config.Load() // the .env files, as the Python side reads them (DIXIE_EMBEDDING_MODEL, DIXIE_RAG_*)
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	pc.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	ctx := context.Background()
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ForgetConfig()
	cfg := Config(ctx, pool)
	if cfg.TopK != py.Config.TopK || cfg.Candidates != py.Config.Candidates || cfg.Hybrid != py.Config.Hybrid ||
		cfg.RerankModel != py.Config.RerankModel || cfg.EmbeddingModel != py.EmbeddingModel {
		t.Fatalf("config differs: go %+v, python %+v %s", cfg, py.Config, py.EmbeddingModel)
	}
	w := EnvWorker()
	var report []string
	exact, sameSet, total := map[int]int{}, map[int]int{}, map[int]int{}
	for _, run := range py.Runs {
		started := time.Now()
		res, err := Search(ctx, pool, w, run.Query, Options{TopK: run.TopK})
		for try := 0; try < 3 && (err != nil || res.RerankError != "" || res.KeywordOnly); try++ {
			// the worker can be OOM-killed on a busy machine; it restarts and reloads its models
			t.Logf("%q: retrying after a worker failure: %v %s %s", run.Query, err, res.RerankError, res.EmbedError)
			time.Sleep(60 * time.Second)
			res, err = Search(ctx, pool, w, run.Query, Options{TopK: run.TopK})
		}
		if err != nil {
			t.Fatalf("%q: %v", run.Query, err)
		}
		if res.RerankError != "" || res.KeywordOnly {
			t.Errorf("%q: rerank error %q, keyword only %v (%s)", run.Query, res.RerankError, res.KeywordOnly, res.EmbedError)
		}
		total[run.TopK]++
		var gi, pi []string
		for _, c := range res.Chunks {
			gi = append(gi, fmt.Sprint(c.ID))
		}
		for _, c := range run.Chunks {
			pi = append(pi, fmt.Sprint(c.ID))
		}
		same := strings.Join(gi, ",") == strings.Join(pi, ",")
		if same {
			exact[run.TopK]++
		}
		// The configured top_k (5) is the prefix of a wider run: compare it too.
		if run.TopK > cfg.TopK {
			total[-cfg.TopK]++
			if strings.Join(gi[:min(cfg.TopK, len(gi))], ",") == strings.Join(pi[:min(cfg.TopK, len(pi))], ",") {
				exact[-cfg.TopK]++
				sameSet[-cfg.TopK]++
			}
		}
		set := map[string]bool{}
		for _, x := range gi {
			set[x] = true
		}
		inter := 0
		for _, x := range pi {
			if set[x] {
				inter++
			}
		}
		if inter == len(pi) && len(pi) == len(gi) {
			sameSet[run.TopK]++
		}
		// Field checks on matching chunks: title, where, score and relevance.
		for i := range min(len(res.Chunks), len(run.Chunks)) {
			g, p := res.Chunks[i], run.Chunks[i]
			if g.ID != p.ID {
				continue
			}
			if g.DocumentTitle != p.Title || g.Where() != p.Where || abs(g.Score-p.Score) > 1e-6 ||
				(g.Relevance == nil) != (p.Relevance == nil) || (g.Relevance != nil && abs(*g.Relevance-*p.Relevance) > 1e-6) {
				t.Errorf("%q chunk %d fields differ: go %+v / python %+v", run.Query, g.ID, g, p)
			}
		}
		line := fmt.Sprintf("k=%-2d %-5v %4dms %q", run.TopK, same, time.Since(started).Milliseconds(), run.Query)
		if !same {
			line += "\n      go " + strings.Join(gi, ",") + "\n      py " + strings.Join(pi, ",") + "\n      " + rankDetail(res.Chunks, run.Chunks)
		}
		report = append(report, line)
	}
	t.Log("\n" + strings.Join(report, "\n"))
	for k, n := range total {
		label := fmt.Sprintf("top_k=%d", k)
		if k < 0 {
			label = fmt.Sprintf("head %d of the wide run", -k)
		}
		t.Logf("%s: %d/%d identical order, %d/%d identical set", label, exact[k], n, sameSet[k], n)
		if exact[k] != n {
			t.Errorf("%s: %d of %d queries differ", label, n-exact[k], n)
		}
	}
}

type pyChunk struct {
	ID        int64    `json:"id"`
	Where     string   `json:"where"`
	Title     string   `json:"title"`
	Score     float64  `json:"score"`
	Relevance *float64 `json:"relevance"`
}

// rankDetail prints relevance pairs where the orders diverge, to tell ties from real differences.
func rankDetail(g []Chunk, p []pyChunk) string {
	var b strings.Builder
	for i := range min(len(g), len(p)) {
		gr, pr := 0.0, 0.0
		if g[i].Relevance != nil {
			gr = *g[i].Relevance
		}
		if p[i].Relevance != nil {
			pr = *p[i].Relevance
		}
		fmt.Fprintf(&b, "[%d go %d %.9f / py %d %.9f] ", i, g[i].ID, gr, p[i].ID, pr)
	}
	return b.String()
}

func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}
