package rag

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/llm"
	"dixie/internal/testdb"
	"dixie/migrations"
)

// bagEmbed is a deterministic fake embedding: hashed bag of lowercase words, normalised, 1024 dims.
func bagEmbed(text string) []float32 {
	v := make([]float32, 1024)
	for _, w := range strings.Fields(strings.ToLower(text)) {
		w = strings.Trim(w, ".,?!")
		h := fnv.New32a()
		h.Write([]byte(w))
		v[h.Sum32()%1024] += 1
	}
	var n float64
	for _, x := range v {
		n += float64(x * x)
	}
	if n == 0 {
		v[0] = 1
		return v
	}
	for i := range v {
		v[i] = float32(float64(v[i]) / math.Sqrt(n))
	}
	return v
}

// fakeModels embeds with bagEmbed and reranks by passage length (longest first) unless told to fail.
type fakeModels struct {
	mu         sync.Mutex
	embedErr   error
	rerankErr  error
	embeds     []string
	reranked   [][]string
	rerankWith string
}

func (f *fakeModels) Embed(_ context.Context, model string, texts []string) ([][]float32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.embeds = append(f.embeds, model)
	if f.embedErr != nil {
		return nil, f.embedErr
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = bagEmbed(t)
	}
	return out, nil
}

func (f *fakeModels) Rerank(_ context.Context, model, query string, passages []string) ([]float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rerankWith = model
	f.reranked = append(f.reranked, passages)
	if f.rerankErr != nil {
		return nil, f.rerankErr
	}
	out := make([]float64, len(passages))
	for i, p := range passages {
		out[i] = float64(len(p)) / 1000
	}
	return out, nil
}

func migratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	c, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	return pool
}

type doc struct {
	title      string
	tags       []string
	collection *int
	pages      []string // page labels, one chunk per page
	chunks     []string
}

// seed stores documents with one chunk per entry; chunk i of a document sits on page i if pages are given.
func seed(t *testing.T, pool *pgxpool.Pool, docs []doc) map[string]int64 {
	t.Helper()
	ctx := context.Background()
	ids := map[string]int64{}
	for _, d := range docs {
		var id int64
		tags := d.tags
		if tags == nil {
			tags = []string{}
		}
		if err := pool.QueryRow(ctx, "INSERT INTO documents(title, source, tags, collection_id) VALUES($1,$2,$3,$4) RETURNING id",
			d.title, "test://"+d.title, tags, d.collection).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for i, label := range d.pages {
			if _, err := pool.Exec(ctx, "INSERT INTO doc_pages(document_id, idx, label, text) VALUES($1,$2,$3,'')", id, i, label); err != nil {
				t.Fatal(err)
			}
		}
		for i, c := range d.chunks {
			var page any
			if i < len(d.pages) {
				page = i
			}
			var cid int64
			if err := pool.QueryRow(ctx, "INSERT INTO chunks(document_id, idx, content, embedding, page_idx) VALUES($1,$2,$3,$4::text::vector,$5) RETURNING id",
				id, i, c, VectorLiteral(bagEmbed(c)), page).Scan(&cid); err != nil {
				t.Fatal(err)
			}
			ids[c] = cid
		}
	}
	return ids
}

func ptr[T any](v T) *T { return &v }

func setEnv(t *testing.T) {
	t.Setenv("DIXIE_RAG_TOP_K", "")
	t.Setenv("DIXIE_RAG_CANDIDATES", "")
	t.Setenv("DIXIE_RAG_HYBRID", "")
	t.Setenv("DIXIE_RERANK_MODEL", "test-reranker")
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/test-embed")
	ForgetConfig()
	ForgetLexemeChecks()
}

func library(t *testing.T) (*pgxpool.Pool, map[string]int64, int) {
	pool := migratedPool(t)
	var coll int
	if err := pool.QueryRow(context.Background(), "INSERT INTO collections(name, slug) VALUES('Books','books') RETURNING id").Scan(&coll); err != nil {
		t.Fatal(err)
	}
	ids := seed(t, pool, []doc{
		{title: "Socorro report", tags: []string{"nicap"}, collection: &coll, pages: []string{"12", "xiv"},
			chunks: []string{"Lonnie Zamora saw an egg shaped craft near Socorro", "Zamora policeman landing traces burned bushes"}},
		{title: "Arnold sighting", tags: []string{"bluebook"},
			chunks: []string{"Kenneth Arnold saw nine objects near Mount Rainier", "flying saucer press coined after Arnold"}},
		{title: "Misc", chunks: []string{"weather balloon debris ranch", "Venus misidentified as a craft at dusk",
			"radar returns over Washington", "lights over Phoenix in formation", "a much longer passage about the Socorro landing site and the investigators who measured the imprints"}},
	})
	return pool, ids, coll
}

func idsOf(cs []Chunk) []int64 {
	out := make([]int64, len(cs))
	for i, c := range cs {
		out[i] = c.ID
	}
	return out
}

func TestSearchHybridRerankAndFilters(t *testing.T) {
	setEnv(t)
	pool, ids, coll := library(t)
	ctx := context.Background()
	m := &fakeModels{}
	res, err := Search(ctx, pool, m, "Zamora Socorro craft", Options{TopK: 3})
	if err != nil {
		t.Fatal(err)
	}
	if res.KeywordOnly || res.RerankError != "" || len(res.Chunks) != 3 {
		t.Fatalf("result %+v", res)
	}
	if m.embeds[0] != "fastembed/test-embed" || m.rerankWith != "test-reranker" {
		t.Errorf("models %v %q", m.embeds, m.rerankWith)
	}
	// The longest candidate wins under the fake reranker; every result carries its relevance.
	if res.Chunks[0].ID != ids["a much longer passage about the Socorro landing site and the investigators who measured the imprints"] {
		t.Errorf("top %+v", res.Chunks[0])
	}
	for i, c := range res.Chunks {
		if c.Relevance == nil || (i > 0 && *c.Relevance > *res.Chunks[i-1].Relevance) {
			t.Errorf("relevance order %+v", res.Chunks)
		}
	}
	// The keyword weights were built on first use.
	var built int
	pool.QueryRow(ctx, "SELECT chunks FROM chunk_lexeme_meta WHERE id=1").Scan(&built)
	if built != 9 {
		t.Errorf("lexeme meta %d", built)
	}
	// Fields: title, page label, tags, score = cosine.
	for _, c := range res.Chunks {
		if c.Content == "Lonnie Zamora saw an egg shaped craft near Socorro" {
			if c.DocumentTitle != "Socorro report" || c.Where() != "p. 12" || !reflect.DeepEqual(c.Tags, []string{"nicap"}) || c.Score <= 0 || c.Score > 1.0000001 {
				t.Errorf("chunk %+v", c)
			}
		}
	}

	// Filters: collection, tags (normalised), documents.
	res, err = Search(ctx, pool, m, "Zamora Socorro craft", Options{TopK: 10, Collections: []int64{int64(coll)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Chunks) != 2 {
		t.Errorf("collection filter: %d chunks", len(res.Chunks))
	}
	res, _ = Search(ctx, pool, m, "Arnold", Options{TopK: 10, Tags: []string{" #BlueBook"}})
	if len(res.Chunks) != 2 || res.Chunks[0].DocumentTitle != "Arnold sighting" {
		t.Errorf("tag filter: %+v", res.Chunks)
	}
	var arnold int64
	pool.QueryRow(ctx, "SELECT id FROM documents WHERE title='Arnold sighting'").Scan(&arnold)
	res, _ = Search(ctx, pool, m, "craft", Options{TopK: 10, Documents: []int64{arnold}})
	if len(res.Chunks) != 2 {
		t.Errorf("document filter: %d", len(res.Chunks))
	}
	for _, c := range res.Chunks {
		if c.Where() != "#"+string(rune('0'+c.Idx)) {
			t.Errorf("where without a page: %q", c.Where())
		}
	}
}

func TestSearchFallbacks(t *testing.T) {
	setEnv(t)
	pool, ids, _ := library(t)
	ctx := context.Background()

	// Reranker down: fused order, rerank_error set, no relevance.
	m := &fakeModels{rerankErr: errors.New("worker /rerank unreachable: connection refused")}
	res, err := Search(ctx, pool, m, "Zamora policeman", Options{TopK: 4})
	if err != nil {
		t.Fatal(err)
	}
	if res.RerankError != "worker /rerank unreachable: connection refused" || res.Chunks[0].Relevance != nil {
		t.Errorf("rerank failure %+v", res)
	}
	// "zamora" and "policeman" are rare: the chunk with both is first in both lists.
	if res.Chunks[0].ID != ids["Zamora policeman landing traces burned bushes"] {
		t.Errorf("fused top %+v", res.Chunks[0])
	}

	// Embedder down: keyword hits only, flagged, score 0.
	m = &fakeModels{embedErr: errors.New("worker /embed unreachable")}
	// (with 9 chunks only terms in a single chunk count: "zamora" is in two)
	res, err = Search(ctx, pool, m, "Rainier policeman", Options{TopK: 5})
	if err != nil {
		t.Fatal(err)
	}
	if !res.KeywordOnly || res.EmbedError != "worker /embed unreachable" || len(res.Chunks) != 2 {
		t.Fatalf("keyword only %+v", res)
	}
	for _, c := range res.Chunks {
		if c.Score != 0 || !(strings.Contains(c.Content, "Rainier") || strings.Contains(c.Content, "policeman")) {
			t.Errorf("keyword chunk %+v", c)
		}
	}

	// ...but with keyword search off there is nothing to fall back to.
	if _, err := pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('rag_hybrid','off'), ('rerank_model','off'), ('rag_top_k','2')"); err != nil {
		t.Fatal(err)
	}
	ForgetConfig()
	if _, err := Search(ctx, pool, m, "Zamora", Options{}); err == nil || !strings.Contains(err.Error(), "embed query") {
		t.Errorf("want an embedding error, got %v", err)
	}
	m = &fakeModels{}
	res, err = Search(ctx, pool, m, "Zamora", Options{})
	if err != nil || len(res.Chunks) != 2 || len(m.reranked) != 0 {
		t.Errorf("dense only, top 2, no rerank: %+v %v", res, err)
	}
}

func TestConfig(t *testing.T) {
	setEnv(t)
	t.Setenv("DIXIE_RAG_TOP_K", "7")
	t.Setenv("DIXIE_RAG_HYBRID", "false")
	c := EnvCfg()
	if c.TopK != 7 || c.Candidates != 20 || c.Hybrid || c.RerankModel != "test-reranker" {
		t.Errorf("env %+v", c)
	}
	t.Setenv("DIXIE_RERANK_MODEL", "")
	if EnvCfg().RerankModel != "" {
		t.Error("DIXIE_RERANK_MODEL='' should turn the reranker off")
	}
	got := applySettings(Cfg{TopK: 5, Candidates: 20, Hybrid: true, RerankModel: "x"},
		map[string]string{"rag_top_k": "0", "rag_candidates": "40", "rag_hybrid": "maybe", "rerank_model": "off"})
	if got.TopK != 5 || got.Candidates != 40 || !got.Hybrid || got.RerankModel != "" {
		t.Errorf("settings %+v", got)
	}

	pool := migratedPool(t)
	ctx := context.Background()
	pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('rag_top_k','3'), ('rerank_model','BAAI/bge-reranker-v2-m3')")
	ForgetConfig()
	if c := Config(ctx, pool); c.TopK != 3 || c.RerankModel != "BAAI/bge-reranker-v2-m3" || c.Hybrid {
		t.Errorf("db %+v", c)
	}
	pool.Exec(ctx, "UPDATE settings SET value='9' WHERE key='rag_top_k'")
	if Config(ctx, pool).TopK != 3 {
		t.Error("config not cached")
	}
	ForgetConfig()
	if Config(ctx, pool).TopK != 9 {
		t.Error("config not re-read")
	}
}

func TestLexemes(t *testing.T) {
	setEnv(t)
	pool := migratedPool(t)
	ctx := context.Background()
	if stale, err := LexemesStale(ctx, pool); err != nil || !stale {
		t.Fatalf("no weights yet should be stale: %v %v", stale, err)
	}
	seed(t, pool, []doc{{title: "a", chunks: []string{"alpha beta", "beta gamma"}}})
	if err := EnsureLexemes(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var ndoc int
	pool.QueryRow(ctx, "SELECT ndoc FROM chunk_lexemes WHERE word='beta'").Scan(&ndoc)
	if ndoc != 2 {
		t.Errorf("beta in %d chunks", ndoc)
	}
	if stale, _ := LexemesStale(ctx, pool); stale {
		t.Error("fresh weights reported stale")
	}
	pool.Exec(ctx, "UPDATE chunk_lexeme_meta SET chunks=100")
	if stale, _ := LexemesStale(ctx, pool); !stale {
		t.Error("drift of 98 should be stale")
	}
	// The next check within 10 minutes does nothing; after ForgetLexemeChecks it rebuilds in the background.
	if err := EnsureLexemes(ctx, pool); err != nil {
		t.Fatal(err)
	}
	ForgetLexemeChecks()
	if err := EnsureLexemes(ctx, pool); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		pool.QueryRow(ctx, "SELECT chunks FROM chunk_lexeme_meta").Scan(&n)
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background rebuild did not run (chunks=%d)", n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestFuse(t *testing.T) {
	c := func(id int64) Chunk { return Chunk{ID: id, Content: string(rune('a' + id))} }
	dense := []Chunk{c(1), c(2), c(3)}
	kw := []Chunk{c(3), c(4), c(1)}
	got := idsOf(Fuse([][]Chunk{dense, kw}, 60))
	// 1: 1/61+1/63, 3: 1/63+1/61 (tie, first seen wins), 2: 1/62, 4: 1/62 (tie)
	if !reflect.DeepEqual(got, []int64{1, 3, 2, 4}) {
		t.Errorf("fused %v", got)
	}
	if len(Fuse(nil, 60)) != 0 {
		t.Error("empty")
	}
}

func TestFormatContextAndTags(t *testing.T) {
	rel := 0.876
	cs := []Chunk{{ID: 1, DocumentID: 4, DocumentTitle: "Book", Idx: 2, Content: "text one", Score: 0.5049, PageLabel: ptr("12"),
		Relevance: &rel, Tags: []string{"ufo", "1947"}},
		{ID: 2, DocumentID: 5, DocumentTitle: "Notes", Idx: 3, Content: "text two", Score: 0.3, PageLabel: ptr("Preface")}}
	want := "Context documents retrieved from the knowledge base:\n\n" +
		"[1] (doc 4: Book, p. 12, score 0.50, relevance 0.88, tags ufo 1947)\ntext one\n\n---\n\n" +
		"[2] (doc 5: Notes, Preface, score 0.30)\ntext two"
	if got := FormatContext(cs); got != want {
		t.Errorf("format\n%s\nwant\n%s", got, want)
	}
	if FormatContext(nil) != "" {
		t.Error("empty context")
	}
	if got := NormalizeTags([]string{" #UFO ", "ufo", "Blue Book", "", "#"}); !reflect.DeepEqual(got, []string{"ufo", "blue-book"}) {
		t.Errorf("tags %v", got)
	}
	q, tags := SplitTagQuery("#osint #acme login portal #")
	if q != "login portal #" || !reflect.DeepEqual(tags, []string{"osint", "acme"}) {
		t.Errorf("split %q %v", q, tags)
	}
	if VectorLiteral([]float32{0.1, -2, 1e-7}) != "[0.1,-2,1e-07]" {
		t.Errorf("literal %s", VectorLiteral([]float32{0.1, -2, 1e-7}))
	}
}

type memRec struct {
	mu   sync.Mutex
	recs []llm.UsageRecord
}

func (m *memRec) RecordUsage(_ context.Context, r *llm.UsageRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recs = append(m.recs, *r)
	return nil
}

func TestWorkerClient(t *testing.T) {
	var mu sync.Mutex
	var batches []int
	var tokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		tokens = append(tokens, r.Header.Get("X-Dixie-Worker-Token"))
		mu.Unlock()
		switch r.URL.Path {
		case "/embed":
			texts := body["texts"].([]any)
			mu.Lock()
			batches = append(batches, len(texts))
			mu.Unlock()
			vecs := make([][]float64, len(texts))
			for i := range texts {
				vecs[i] = []float64{float64(i), 0.5}
			}
			json.NewEncoder(w).Encode(map[string]any{"vectors": vecs})
		case "/rerank":
			if body["model"] == "broken" {
				w.WriteHeader(500)
				io.WriteString(w, "model not found")
				return
			}
			ps := body["passages"].([]any)
			scores := make([]float64, len(ps))
			for i := range ps {
				scores[i] = 1 / float64(i+1)
			}
			json.NewEncoder(w).Encode(map[string]any{"scores": scores})
		}
	}))
	defer srv.Close()
	rec := &memRec{}
	w := &Worker{URL: srv.URL + "/", Token: "secret-token", Recorder: rec}
	texts := make([]string, 130)
	for i := range texts {
		texts[i] = "some text here"
	}
	vecs, err := w.Embed(context.Background(), "fastembed/BAAI/bge-m3", texts)
	if err != nil || len(vecs) != 130 || vecs[64][0] != 0 || vecs[65][0] != 1 {
		t.Fatalf("embed %v %v", len(vecs), err)
	}
	if !reflect.DeepEqual(batches, []int{64, 64, 2}) || tokens[0] != "secret-token" {
		t.Errorf("batches %v tokens %v", batches, tokens)
	}
	if len(rec.recs) != 1 || rec.recs[0].Kind != "embed" || rec.recs[0].PromptTokens != 130*3 || !rec.recs[0].Estimated {
		t.Errorf("usage %+v", rec.recs)
	}
	scores, err := w.Rerank(context.Background(), "m", "q", []string{"a", "b"})
	if err != nil || !reflect.DeepEqual(scores, []float64{1, 0.5}) {
		t.Errorf("rerank %v %v", scores, err)
	}
	_, err = w.Rerank(context.Background(), "broken", "q", []string{"a"})
	if err == nil || err.Error() != "worker /rerank failed (500): model not found" {
		t.Errorf("rerank error %v", err)
	}
	if _, err := w.Embed(context.Background(), "text-embedding-3-small", []string{"x"}); err == nil {
		t.Error("unsupported model accepted")
	}
	down := &Worker{URL: "http://127.0.0.1:1"}
	_, err = down.Embed(context.Background(), "fastembed/x", []string{"x"})
	var we *WorkerError
	if !errors.As(err, &we) || we.Status != 0 || !strings.HasPrefix(err.Error(), "worker /embed unreachable") {
		t.Errorf("unreachable %v", err)
	}
}

func TestHuggingFaceEmbeddings(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	var paths, auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		paths = append(paths, r.URL.Path)
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(503) // loading: retried
			io.WriteString(w, `{"error":"Model is loading"}`)
			return
		}
		var body struct {
			Inputs []string `json:"inputs"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		out := make([][]float32, len(body.Inputs))
		for i := range out {
			out[i] = []float32{0.25, float32(len(body.Inputs))}
		}
		json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	w := &Worker{HFBase: srv.URL + "/models", HFToken: "hf_x", RetryBase: time.Millisecond}
	texts := make([]string, 40)
	vecs, err := w.Embed(context.Background(), "huggingface/BAAI/bge-m3", texts)
	if err != nil {
		t.Fatal(err)
	}
	if len(vecs) != 40 || vecs[0][1] != 32 || vecs[39][1] != 8 {
		t.Errorf("vectors %v", vecs)
	}
	if calls != 3 || paths[1] != "/models/BAAI/bge-m3/pipeline/feature-extraction" || auths[1] != "Bearer hf_x" {
		t.Errorf("calls %d paths %v", calls, paths)
	}
	// A 400 is not retried.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		io.WriteString(w, `{"error":"bad input"}`)
	}))
	defer srv2.Close()
	w2 := &Worker{HFBase: srv2.URL, RetryBase: time.Hour}
	if _, err := w2.Embed(context.Background(), "huggingface/x/y", []string{"a"}); err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Errorf("400: %v", err)
	}
}
