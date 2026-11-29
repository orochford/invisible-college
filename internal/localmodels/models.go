package localmodels

import (
	"context"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Models embeds and reranks with llama-server: rag.Models for the "fastembed/..." embedding models and the
// local rerankers of Catalog. One Server per model, created on first use.
type Models struct {
	mu      sync.Mutex
	servers map[string]*Server
	// Configure, when set, adjusts each new Server (tests: binary, idle time).
	Configure func(*Server)
}

// Default is the process-wide instance (cmd/dixie stops it on exit).
var Default = &Models{}

// Backend is DIXIE_MODELS_BACKEND: "local" (llama-server, the default) or "worker" (the Python worker's
// /embed and /rerank, kept for one release).
func Backend() string {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("DIXIE_MODELS_BACKEND")), "worker") {
		return "worker"
	}
	return "local"
}

// Server returns the server for a catalog model.
func (m *Models) Server(model *Model) *Server {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.servers == nil {
		m.servers = map[string]*Server{}
	}
	s := m.servers[model.Name]
	if s == nil {
		s = &Server{Model: model}
		if m.Configure != nil {
			m.Configure(s)
		}
		m.servers[model.Name] = s
	}
	return s
}

// Close stops the servers this process started.
func (m *Models) Close() {
	m.mu.Lock()
	servers := m.servers
	m.mu.Unlock()
	for _, s := range servers {
		s.Stop()
	}
}

func lookup(name, kind string) (*Model, error) {
	md := Lookup(name)
	if md == nil || md.Kind != kind {
		what := map[string]string{"embed": "embedding", "rerank": "reranking"}[kind]
		return nil, fmt.Errorf("%s model %q has no local (llama.cpp) version; choose another or set "+
			"DIXIE_MODELS_BACKEND=worker", what, name)
	}
	return md, nil
}

// embedBatch is texts per request: small enough that a slow CPU (bge-m3 runs at ~30-150 tokens/s on four
// busy cores) finishes one well inside the request timeout.
const embedBatch = 16

// Embed returns one L2-normalised vector per text.
func (m *Models) Embed(ctx context.Context, model string, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	md, err := lookup(model, "embed")
	if err != nil {
		return nil, err
	}
	s := m.Server(md)
	out := make([][]float32, 0, len(texts))
	for i := 0; i < len(texts); i += embedBatch {
		batch := texts[i:min(i+embedBatch, len(texts))]
		var r struct {
			Data []struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			} `json:"data"`
		}
		batch, err := s.truncate(ctx, batch, md.Ctx-2) // room for [CLS] and [SEP]
		if err != nil {
			return nil, err
		}
		if err := s.post(ctx, "/v1/embeddings", map[string]any{"input": nonEmpty(batch), "model": md.Name,
			"encoding_format": "float"}, &r, 10*time.Minute); err != nil {
			return nil, err
		}
		if len(r.Data) != len(batch) {
			return nil, fmt.Errorf("llama-server %s: %d vectors for %d texts", md.Name, len(r.Data), len(batch))
		}
		vecs := make([][]float32, len(batch))
		for _, d := range r.Data {
			if d.Index < 0 || d.Index >= len(batch) || len(d.Embedding) != md.Dim {
				return nil, fmt.Errorf("llama-server %s: bad vector (index %d, dim %d)", md.Name, d.Index, len(d.Embedding))
			}
			vecs[d.Index] = normalize(d.Embedding)
		}
		out = append(out, vecs...)
	}
	return out, nil
}

// nonEmpty replaces empty texts with one space: llama-server refuses an empty input, fastembed embeds
// [CLS][SEP]; a space tokenizes to the same.
func nonEmpty(texts []string) []string {
	var out []string
	for i, t := range texts {
		if t == "" {
			if out == nil {
				out = append([]string(nil), texts...)
			}
			out[i] = " "
		}
	}
	if out == nil {
		return texts
	}
	return out
}

func normalize(v []float32) []float32 {
	var n float64
	for _, x := range v {
		n += float64(x) * float64(x)
	}
	if n == 0 {
		return v
	}
	inv := float32(1 / math.Sqrt(n))
	for i := range v {
		v[i] *= inv
	}
	return v
}

// rerankMaxChars is dixie/rerank.py MAX_CHARS: passages are cut to ~400 tokens (the encoders read 512 at most).
const rerankMaxChars = 1600

// cleanPassage is rerank._clean: whitespace runs to one space, cut to 1600 code points.
func cleanPassage(s string) string {
	s = strings.Join(strings.FieldsFunc(s, unicode.IsSpace), " ")
	if r := []rune(s); len(r) > rerankMaxChars {
		s = string(r[:rerankMaxChars])
	}
	return s
}

// Rerank returns a 0-1 relevance per passage (the sigmoid of the cross-encoder's logit, as the worker gives).
func (m *Models) Rerank(ctx context.Context, model, query string, passages []string) ([]float64, error) {
	if len(passages) == 0 {
		return nil, nil
	}
	md, err := lookup(model, "rerank")
	if err != nil {
		return nil, err
	}
	s := m.Server(md)
	docs := make([]string, len(passages))
	for i, p := range passages {
		docs[i] = cleanPassage(p)
		if docs[i] == "" {
			docs[i] = " "
		}
	}
	if docs, err = s.truncatePairs(ctx, query, docs, md.Ctx-3); err != nil { // [CLS] q [SEP] p [SEP]
		return nil, err
	}
	var r struct {
		Results []struct {
			Index int     `json:"index"`
			Score float64 `json:"relevance_score"`
		} `json:"results"`
	}
	if err := s.post(ctx, "/v1/rerank", map[string]any{"model": md.Name, "query": query, "documents": docs,
		"top_n": len(docs)}, &r, 60*time.Second); err != nil {
		return nil, err
	}
	if len(r.Results) != len(docs) {
		return nil, fmt.Errorf("llama-server %s: %d scores for %d passages", md.Name, len(r.Results), len(docs))
	}
	out := make([]float64, len(docs))
	seen := make([]bool, len(docs))
	for _, x := range r.Results {
		if x.Index < 0 || x.Index >= len(docs) || seen[x.Index] {
			return nil, fmt.Errorf("llama-server %s: bad rerank index %d", md.Name, x.Index)
		}
		seen[x.Index] = true
		out[x.Index] = sigmoid(x.Score)
	}
	return out, nil
}

func sigmoid(x float64) float64 { return 1 / (1 + math.Exp(-max(-30, min(30, x)))) }

// truncate cuts texts longer than max tokens to their first max tokens, as fastembed's tokenizer truncates
// (llama-server refuses an input larger than its batch instead). Only texts with more than max code points can
// be that long, so short ones are not tokenized.
func (s *Server) truncate(ctx context.Context, texts []string, max int) ([]string, error) {
	out, copied := texts, false
	for i, t := range texts {
		if utf8.RuneCountInString(t) <= max {
			continue
		}
		var tok struct {
			Tokens []int `json:"tokens"`
		}
		if err := s.post(ctx, "/tokenize", map[string]any{"content": t, "add_special": false}, &tok, time.Minute); err != nil {
			return nil, err
		}
		if len(tok.Tokens) <= max {
			continue
		}
		var det struct {
			Content string `json:"content"`
		}
		if err := s.post(ctx, "/detokenize", map[string]any{"tokens": tok.Tokens[:max]}, &det, time.Minute); err != nil {
			return nil, err
		}
		if !copied {
			out, copied = append([]string(nil), texts...), true
		}
		out[i] = det.Content
	}
	return out, nil
}

// truncatePairs cuts passages so query and passage fit max tokens together, as the worker's tokenizer truncates
// a pair (longest first: tokens come off the longer of the two until they fit; the query is never changed here,
// only the passage's share is computed that way). Pairs that cannot be that long are not tokenized.
func (s *Server) truncatePairs(ctx context.Context, query string, docs []string, max int) ([]string, error) {
	qn := -1
	out := docs
	copied := false
	for i, d := range docs {
		if utf8.RuneCountInString(query)+utf8.RuneCountInString(d) <= max {
			continue
		}
		if qn < 0 {
			q, err := s.tokenize(ctx, query)
			if err != nil {
				return nil, err
			}
			qn = len(q)
		}
		dt, err := s.tokenize(ctx, d)
		if err != nil {
			return nil, err
		}
		a, b := qn, len(dt)
		for a+b > max {
			if b >= a {
				b--
			} else {
				a--
			}
		}
		if b >= len(dt) {
			continue
		}
		// detokenized text can tokenize a little longer (word pieces rejoined): cut again until it fits
		text := ""
		for try := 0; try < 4; try++ {
			var det struct {
				Content string `json:"content"`
			}
			if err := s.post(ctx, "/detokenize", map[string]any{"tokens": dt[:b]}, &det, time.Minute); err != nil {
				return nil, err
			}
			// an unknown-token marker would be read back as several word pieces: leave it out
			text = strings.TrimSpace(unkMarker.Replace(det.Content))
			again, err := s.tokenize(ctx, text)
			if err != nil {
				return nil, err
			}
			if over := qn + len(again) - max; over > 0 && b > over {
				b -= over
				continue
			}
			break
		}
		if !copied {
			out, copied = append([]string(nil), docs...), true
		}
		out[i] = text
	}
	return out, nil
}

var unkMarker = strings.NewReplacer("[UNK]", "", "<unk>", "")

func (s *Server) tokenize(ctx context.Context, text string) ([]int, error) {
	var tok struct {
		Tokens []int `json:"tokens"`
	}
	err := s.post(ctx, "/tokenize", map[string]any{"content": text, "add_special": false}, &tok, time.Minute)
	return tok.Tokens, err
}
