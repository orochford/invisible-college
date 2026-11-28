// Package rag is retrieval over the library (dixie/rag.py RAG.search and the repo queries behind it): the query
// is embedded, matched by cosine distance on the HNSW index and by keyword rarity (chunk_lexemes), the two lists
// are fused by reciprocal rank, and the fused candidates are rescored by the reranker.
package rag

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Chunk is one retrieved passage (models.Chunk).
type Chunk struct {
	ID            int64    `json:"id"`
	DocumentID    int64    `json:"document_id"`
	DocumentTitle string   `json:"document_title"`
	Idx           int      `json:"idx"`
	Content       string   `json:"content"`
	Score         float64  `json:"score"` // cosine similarity to the query (0 when the query could not be embedded)
	Tags          []string `json:"tags"`
	PageLabel     *string  `json:"page_label"`
	Relevance     *float64 `json:"relevance"` // the reranker's 0-1 judgement, when it ran
}

// Where is "p. 12" for a numbered page, the label for other pages, or "#idx" without a page.
func (c Chunk) Where() string {
	if c.PageLabel == nil || *c.PageLabel == "" {
		return "#" + strconv.Itoa(c.Idx)
	}
	if pyIsDigit(*c.PageLabel) {
		return "p. " + *c.PageLabel
	}
	return *c.PageLabel
}

func pyIsDigit(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// Options narrow a search. Nil or empty slices mean no filter. TopK 0 uses the configured top_k.
type Options struct {
	TopK        int
	Collections []int64 // only documents in one of these collections (the library scope)
	Documents   []int64 // only these documents (the reader's Ask panel)
	Tags        []string
}

// Result is a search's chunks plus what went wrong on the way without failing it.
type Result struct {
	Chunks []Chunk
	// KeywordOnly: the query could not be embedded (EmbedError says why), so only keyword hits were used and
	// Chunk.Score is 0. Callers should say so.
	KeywordOnly bool
	EmbedError  string
	// RerankError is why the reranker did not run (RAG.last_rerank_error); the fused order is kept.
	RerankError string
	Cfg         Cfg
}

// Search is RAG.search: hybrid retrieval, fused by reciprocal rank and reranked, best TopK first.
//
// If the embedding fails and keyword search is on (and the query is not blank) the search goes on with keyword
// hits alone and sets KeywordOnly; otherwise the embedding error is returned. A reranker failure keeps the fused
// order and sets RerankError.
func Search(ctx context.Context, pool *pgxpool.Pool, models Models, query string, opts Options) (Result, error) {
	cfg := Config(ctx, pool)
	res := Result{Cfg: cfg}
	topK := opts.TopK
	if topK <= 0 {
		topK = cfg.TopK
	}
	f := Filters{Tags: NormalizeTags(opts.Tags), Collections: nonEmpty(opts.Collections), Documents: nonEmpty(opts.Documents)}
	n := max(topK, cfg.Candidates)
	hybrid := cfg.Hybrid && strings.TrimSpace(query) != ""

	vecs, err := models.Embed(ctx, cfg.EmbeddingModel, []string{query})
	if err == nil && len(vecs) != 1 {
		err = fmt.Errorf("embedding returned %d vectors", len(vecs))
	}
	var vec []float32
	if err != nil {
		if !hybrid || ctx.Err() != nil {
			return res, fmt.Errorf("embed query: %w", err)
		}
		res.KeywordOnly, res.EmbedError = true, err.Error()
	} else {
		vec = vecs[0]
	}

	var lists [][]Chunk
	if vec != nil {
		dense, err := SearchChunks(ctx, pool, vec, n, f)
		if err != nil {
			return res, err
		}
		lists = append(lists, dense)
	}
	if hybrid {
		if err := EnsureLexemes(ctx, pool); err != nil {
			return res, err
		}
		kw, err := KeywordChunks(ctx, pool, query, vec, n, f)
		if err != nil {
			return res, err
		}
		lists = append(lists, kw)
	}
	fused := Fuse(lists, 60)
	if len(fused) > n {
		fused = fused[:n]
	}
	if cfg.RerankModel != "" && len(fused) > 1 {
		passages := make([]string, len(fused))
		for i, c := range fused {
			passages[i] = c.Content
		}
		rel, err := models.Rerank(ctx, cfg.RerankModel, query, passages)
		if err != nil {
			res.RerankError = err.Error()
		} else {
			for i := range fused {
				r := rel[i]
				fused[i].Relevance = &r
			}
			sort.SliceStable(fused, func(i, j int) bool { return relOr0(fused[i]) > relOr0(fused[j]) })
		}
	}
	if len(fused) > topK {
		fused = fused[:topK]
	}
	res.Chunks = fused
	return res, nil
}

func relOr0(c Chunk) float64 {
	if c.Relevance == nil {
		return 0
	}
	return *c.Relevance
}

func nonEmpty(xs []int64) []int64 {
	if len(xs) == 0 {
		return nil
	}
	return xs
}

// Fuse is reciprocal rank fusion (rag.fuse): a chunk scores the sum of 1/(k + rank) over the lists it is in
// (rank from 1), highest first; ties keep first-seen order, and the first copy of each chunk is kept.
func Fuse(lists [][]Chunk, k int) []Chunk {
	score := map[int64]float64{}
	var order []Chunk
	for _, hits := range lists {
		for rank, c := range hits {
			if _, seen := score[c.ID]; !seen {
				order = append(order, c)
			}
			score[c.ID] += 1.0 / float64(k+rank+1)
		}
	}
	sort.SliceStable(order, func(i, j int) bool { return score[order[i].ID] > score[order[j].ID] })
	return order
}

// NormalizeTags is repo.normalize_tags: trimmed, leading '#' removed, lowercased, spaces to dashes, deduped.
func NormalizeTags(tags []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range tags {
		t = strings.ToLower(strings.TrimLeft(strings.TrimSpace(t), "#"))
		t = strings.ReplaceAll(t, " ", "-")
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

// SplitTagQuery is RAG.split_tag_query: "#osint #acme login portal" -> ("login portal", [osint acme]).
func SplitTagQuery(query string) (string, []string) {
	var rest, tags []string
	for _, w := range strings.Fields(query) {
		if strings.HasPrefix(w, "#") && len(w) > 1 {
			tags = append(tags, w[1:])
		} else {
			rest = append(rest, w)
		}
	}
	return strings.Join(rest, " "), tags
}

// FormatContext is RAG.format_context: the numbered passages injected into a system prompt.
func FormatContext(chunks []Chunk) string {
	if len(chunks) == 0 {
		return ""
	}
	parts := make([]string, len(chunks))
	for i, c := range chunks {
		s := fmt.Sprintf("[%d] (doc %d: %s, %s, score %.2f", i+1, c.DocumentID, c.DocumentTitle, c.Where(), c.Score)
		if c.Relevance != nil {
			s += fmt.Sprintf(", relevance %.2f", *c.Relevance)
		}
		if len(c.Tags) > 0 {
			s += ", tags " + strings.Join(c.Tags, " ")
		}
		parts[i] = s + ")\n" + c.Content
	}
	return "Context documents retrieved from the knowledge base:\n\n" + strings.Join(parts, "\n\n---\n\n")
}
