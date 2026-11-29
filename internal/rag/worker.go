package rag

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"dixie/internal/httperr"
	"dixie/internal/llm"
)

// Models embeds texts and reranks passages. *Worker is the real one; tests use fakes.
type Models interface {
	Embed(ctx context.Context, model string, texts []string) ([][]float32, error)
	// Rerank returns a 0-1 relevance per passage, in order.
	Rerank(ctx context.Context, model, query string, passages []string) ([]float64, error)
}

// Worker reaches the local models in the Python worker (dixie/worker: POST /embed, /rerank) and the Hugging Face
// feature-extraction API for "huggingface/..." embedding models (llm.embed).
type Worker struct {
	URL   string // DIXIE_WORKER_URL, e.g. http://127.0.0.1:8770
	Token string // DIXIE_WORKER_TOKEN, sent as X-Dixie-Worker-Token when set
	HTTP  *http.Client
	// HFBase is the Hugging Face inference base ("" = DefaultHFInferenceBase); HFToken "" = $HF_TOKEN.
	HFBase  string
	HFToken string
	// Recorder, when set, gets one llm_usage row per successful embedding call (kind "embed", estimated
	// tokens), as llm.embed records.
	Recorder llm.Recorder
	// RetryBase is the first backoff of the HF embedding retries (5 s, doubling, 6 attempts; 0 = 5 s).
	RetryBase time.Duration
	// NoLocal sends local models to the worker even when Local is set.
	NoLocal bool
}

// Local runs "fastembed/..." embeddings and the rerankers without the worker: llama.cpp's llama-server
// (internal/localmodels), set by cmd/dixie unless DIXIE_MODELS_BACKEND=worker. Nil (tests, other programs):
// the worker's /embed and /rerank.
var Local Models

func (w *Worker) local() Models {
	if w.NoLocal {
		return nil
	}
	return Local
}

// DefaultHFInferenceBase is where huggingface_hub's InferenceClient sends feature-extraction requests.
const DefaultHFInferenceBase = "https://router.huggingface.co/hf-inference/models"

// Batch sizes as Python: 64 texts per worker request, 32 per HF request.
const (
	workerBatch = 64
	hfBatch     = 32
)

// EnvWorker is a Worker from DIXIE_WORKER_URL and DIXIE_WORKER_TOKEN.
func EnvWorker() *Worker {
	return &Worker{URL: strings.TrimRight(os.Getenv("DIXIE_WORKER_URL"), "/"), Token: os.Getenv("DIXIE_WORKER_TOKEN")}
}

func (w *Worker) client() *http.Client {
	if w.HTTP != nil {
		return w.HTTP
	}
	return http.DefaultClient
}

// WorkerError is a failed worker call: unreachable (Status 0) or an error reply.
type WorkerError struct {
	Path   string
	Status int
	Body   string
	Err    error
}

func (e *WorkerError) Error() string {
	if e.Status == 0 {
		return fmt.Sprintf("worker %s unreachable: %v", e.Path, e.Err)
	}
	return fmt.Sprintf("worker %s failed (%d): %s", e.Path, e.Status, e.Body)
}

func (e *WorkerError) Unwrap() error { return e.Err }

func (w *Worker) post(ctx context.Context, path string, payload, out any, timeout time.Duration) error {
	if w.URL == "" {
		return &WorkerError{Path: path, Err: errors.New("DIXIE_WORKER_URL is not set")}
	}
	raw, _ := json.Marshal(payload)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(w.URL, "/")+path, bytes.NewReader(raw))
	if err != nil {
		return &WorkerError{Path: path, Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	if w.Token != "" {
		req.Header.Set("X-Dixie-Worker-Token", w.Token)
	}
	resp, err := w.client().Do(req)
	if err != nil {
		return &WorkerError{Path: path, Err: err}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return &WorkerError{Path: path, Err: err}
	}
	if resp.StatusCode != 200 {
		return &WorkerError{Path: path, Status: resp.StatusCode, Body: truncRunes(string(b), 300)}
	}
	if err := json.Unmarshal(b, out); err != nil {
		return &WorkerError{Path: path, Status: resp.StatusCode, Body: "bad JSON: " + err.Error(), Err: err}
	}
	return nil
}

// Embed returns one vector per text. "fastembed/..." models run in the worker, "huggingface/..." models on the
// Hugging Face API; other model strings are not supported here.
func (w *Worker) Embed(ctx context.Context, model string, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	started := time.Now()
	var out [][]float32
	var err error
	switch {
	case strings.HasPrefix(model, "fastembed/") && w.local() != nil:
		out, err = w.local().Embed(ctx, model, texts)
	case strings.HasPrefix(model, "fastembed/"):
		out, err = w.embedWorker(ctx, model, texts)
	case strings.HasPrefix(model, "huggingface/"):
		out, err = w.embedHF(ctx, strings.TrimPrefix(model, "huggingface/"), texts)
	default:
		return nil, fmt.Errorf("embedding model %q is not supported by the Go client (use fastembed/ or huggingface/)", model)
	}
	if err != nil {
		return nil, err
	}
	if len(out) != len(texts) {
		return nil, fmt.Errorf("embedding: %d vectors for %d texts", len(out), len(texts))
	}
	if w.Recorder != nil {
		tok := 0
		for _, t := range texts {
			tok += llm.EstimateTokens(t)
		}
		rec := &llm.UsageRecord{Model: model, Kind: "embed", Estimated: true, PromptTokens: tok,
			LatencyMS: int(time.Since(started).Milliseconds()), OK: true}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		w.Recorder.RecordUsage(rctx, rec) // as usage.record: a failed insert never fails the call
		cancel()
	}
	return out, nil
}

func (w *Worker) embedWorker(ctx context.Context, model string, texts []string) ([][]float32, error) {
	var out [][]float32
	for i := 0; i < len(texts); i += workerBatch {
		var r struct {
			Vectors [][]float32 `json:"vectors"`
		}
		if err := w.post(ctx, "/embed", map[string]any{"model": model, "texts": texts[i:min(i+workerBatch, len(texts))]},
			&r, 120*time.Second); err != nil {
			return nil, err
		}
		out = append(out, r.Vectors...)
	}
	return out, nil
}

// Rerank scores passages against the query: with Local, llama-server; else in the worker (POST /rerank, 60 s
// timeout).
func (w *Worker) Rerank(ctx context.Context, model, query string, passages []string) ([]float64, error) {
	if l := w.local(); l != nil {
		return l.Rerank(ctx, model, query, passages)
	}
	var r struct {
		Scores []float64 `json:"scores"`
	}
	if err := w.post(ctx, "/rerank", map[string]any{"model": model, "query": query, "passages": passages}, &r,
		60*time.Second); err != nil {
		return nil, err
	}
	if len(r.Scores) != len(passages) {
		return nil, fmt.Errorf("worker /rerank: %d scores for %d passages", len(r.Scores), len(passages))
	}
	return r.Scores, nil
}

// HFError is an error reply from the Hugging Face API.
type HFError struct {
	Status int
	Body   string
}

func (e *HFError) Error() string {
	return httperr.Format("Hugging Face feature-extraction", e.Status, []byte(e.Body), httperr.HFAuthHint)
}

// embedHF calls feature extraction in batches of 32 with Python's retry (_retry: 6 attempts, 5 s doubling, on
// 5xx, 429, timeouts and connection errors).
func (w *Worker) embedHF(ctx context.Context, repo string, texts []string) ([][]float32, error) {
	base := w.HFBase
	if base == "" {
		base = DefaultHFInferenceBase
	}
	token := w.HFToken
	if token == "" {
		token = os.Getenv("HF_TOKEN")
	}
	delay := w.RetryBase
	if delay == 0 {
		delay = 5 * time.Second
	}
	var out [][]float32
	for i := 0; i < len(texts); i += hfBatch {
		batch := texts[i:min(i+hfBatch, len(texts))]
		var vecs [][]float32
		var err error
		d := delay
		for attempt := 0; attempt < 6; attempt++ {
			vecs, err = hfFeatures(ctx, w.client(), strings.TrimRight(base, "/")+"/"+repo+"/pipeline/feature-extraction", token, batch)
			if err == nil || attempt == 5 || !transient(err) {
				break
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(d):
			}
			d *= 2
		}
		if err != nil {
			return nil, err
		}
		out = append(out, vecs...)
	}
	return out, nil
}

func hfFeatures(ctx context.Context, c *http.Client, url, token string, texts []string) ([][]float32, error) {
	raw, _ := json.Marshal(map[string]any{"inputs": texts})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, &HFError{Status: resp.StatusCode, Body: truncRunes(strings.TrimSpace(string(b)), 300)}
	}
	var vecs [][]float32
	if err := json.Unmarshal(b, &vecs); err != nil {
		// A model without sentence pooling returns per-token vectors ([n][tokens][dim]): not a sentence embedding.
		return nil, fmt.Errorf("Hugging Face feature-extraction: unexpected reply (want one vector per text): %v", err)
	}
	return vecs, nil
}

func transient(err error) bool {
	var he *HFError
	if errors.As(err, &he) {
		return he.Status >= 500 || he.Status == 429
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	var ne net.Error
	return errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF)
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}
