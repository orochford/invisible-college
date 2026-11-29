package sourcecheck

// The two hosts: FakeHost (host.FakeHost: fixture pages by URL and an in-memory store, for tests) and DixieHost
// (dixie/sourcecheck_host.py: articles are the library's documents, runs go to the profile's database).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// FakePage is one fixture page.
type FakePage struct {
	Status    int // 0: 200
	HTML      *string
	Markdown  *string
	FinalURL  string
	Exception error
}

// FakeHost serves fixture pages and keeps rows in memory.
type FakeHost struct {
	SiteName        string
	Articles        map[string]*ArticleRef // canonical url -> ref
	Texts           map[string]string      // article id (as str) -> stored text
	Pages           map[string]FakePage
	DeniedProviders map[string]string
	JevAnswers      []*Obj // scripted, popped in order; nil entries are "no answer"
	Reputations     map[string]*Obj
	Tells           map[string]*Obj // body prefix (40 chars) -> detector result
	FetchersFn      func() []Fetcher
	store           Store
}

func NewFakeHost() *FakeHost {
	return &FakeHost{SiteName: "test", Articles: map[string]*ArticleRef{}, Texts: map[string]string{}, Pages: map[string]FakePage{},
		DeniedProviders: map[string]string{}, Reputations: map[string]*Obj{}, Tells: map[string]*Obj{}}
}

func (h *FakeHost) Site() string { return h.SiteName }

func (h *FakeHost) LookupArticle(ctx context.Context, canon string, vs []string) (*ArticleRef, error) {
	if r := h.Articles[canon]; r != nil {
		return r, nil
	}
	for _, v := range vs {
		if r := h.Articles[v]; r != nil {
			c := *r
			c.MatchedBy = "alias"
			return &c, nil
		}
	}
	return nil, nil
}

func (h *FakeHost) StoredText(ctx context.Context, a *ArticleRef) (*string, error) {
	if t, ok := h.Texts[pyStrAny(a.ID)]; ok {
		return &t, nil
	}
	return nil, nil
}

func (h *FakeHost) Store() Store {
	if h.store == nil {
		h.store = NewMemoryStore()
	}
	return h.store
}

// SetStore replaces the store (the SQL store tests).
func (h *FakeHost) SetStore(s Store) { h.store = s }

func (h *FakeHost) Reserve(p string) string { return h.DeniedProviders[p] }

// FakeTransport serves the fixture pages.
func (h *FakeHost) FakeTransport(ctx context.Context, u string, timeout float64, maxBytes int) (Response, error) {
	p, ok := h.Pages[u]
	if !ok {
		return Response{}, &TransportError{"ConnectionError", "no such fixture page"}
	}
	if p.Exception != nil {
		return Response{}, p.Exception
	}
	st := p.Status
	if st == 0 {
		st = 200
	}
	fu := p.FinalURL
	if fu == "" {
		fu = u
	}
	return Response{Status: &st, FinalURL: fu, HTML: p.HTML, Markdown: p.Markdown}, nil
}

// DefaultFetchers are the fake host's own routes: stored text and a guard-free direct fetch of the fixtures.
func (h *FakeHost) DefaultFetchers() []Fetcher {
	return []Fetcher{StoredFetcher{Host: h}, h.Direct()}
}

// Direct is the fake host's direct fetcher.
func (h *FakeHost) Direct() Fetcher {
	return DirectFetcher{Transport: h.FakeTransport, Guard: func(context.Context, string) (bool, string) { return true, "" }}
}

func (h *FakeHost) Fetchers() []Fetcher {
	if h.FetchersFn != nil {
		return h.FetchersFn()
	}
	return h.DefaultFetchers()
}

func (h *FakeHost) Jev(ctx context.Context, state, questions *Obj, useCase string) (*Obj, error) {
	if len(h.JevAnswers) == 0 {
		return nil, nil
	}
	a := h.JevAnswers[0]
	h.JevAnswers = h.JevAnswers[1:]
	return a, nil
}

func (h *FakeHost) Reputation(ctx context.Context, urls []string) (*Obj, error) {
	if len(urls) == 0 {
		return nil, nil
	}
	return h.Reputations[urls[0]], nil
}

func (h *FakeHost) AITells(ctx context.Context, text string) (*Obj, error) {
	return h.Tells[head(text, 40)], nil
}

// ---------------------------------------------------------------- Dixie

// DixieHost is the library's host: documents by URL, doc_pages as stored text, the profile database's tables.
type DixieHost struct {
	Pool     *pgxpool.Pool
	SiteName string
	// Transport and Guard replace the direct fetcher's (tests serve saved pages from a local server).
	Transport Transport
	Guard     func(ctx context.Context, url string) (bool, string)
	Bsky      BskyTransport
	store     *SQLStore
}

func NewDixieHost(pool *pgxpool.Pool, site string) *DixieHost {
	return &DixieHost{Pool: pool, SiteName: site, store: NewSQLStore(pool)}
}

func (h *DixieHost) Site() string { return h.SiteName }

func (h *DixieHost) LookupArticle(ctx context.Context, canon string, vs []string) (*ArticleRef, error) {
	seen := map[string]bool{}
	var urls []string
	for _, u := range append([]string{canon}, vs...) {
		if !seen[u] {
			seen[u] = true
			urls = append(urls, u)
		}
	}
	var id int64
	var url string
	var title, published *string
	var direct *bool
	err := h.Pool.QueryRow(ctx, "SELECT id, coalesce(url, source) AS url, title, published, (url = ANY($1) OR source = ANY($1)) AS direct "+
		"FROM documents WHERE url = ANY($1) OR source = ANY($1) ORDER BY direct DESC, id DESC LIMIT 1", urls).
		Scan(&id, &url, &title, &published, &direct)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	by := "alias"
	if seen[url] {
		by = "uri"
	}
	return &ArticleRef{ID: id, URL: url, Title: title, Published: published, MatchedBy: by}, nil
}

func (h *DixieHost) StoredText(ctx context.Context, a *ArticleRef) (*string, error) {
	id, _ := a.ID.(int64)
	rows, err := h.Pool.Query(ctx, "SELECT text FROM doc_pages WHERE document_id = $1 ORDER BY idx", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var parts []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		parts = append(parts, t)
	}
	if len(parts) == 0 {
		return nil, rows.Err()
	}
	s := strings.Join(parts, "\n\n")
	return &s, rows.Err()
}

func (h *DixieHost) Store() Store { return h.store }

func truthyEnv(k, def string) bool {
	v := os.Getenv(k)
	if v == "" {
		v = def
	}
	switch strings.ToLower(v) {
	case "1", "true", "yes":
		return true
	}
	return false
}

func (h *DixieHost) Reserve(provider string) string {
	if provider == "brightdata_web" {
		if !truthyEnv("DIXIE_SOURCECHECK_BRIGHTDATA", "0") {
			return "Bright Data route is off (set DIXIE_SOURCECHECK_BRIGHTDATA=1 to allow paid fetches)"
		}
		if os.Getenv("BRIGHTDATA_API_KEY") == "" {
			return "BRIGHTDATA_API_KEY is not set (/key BRIGHTDATA_API_KEY)"
		}
		if os.Getenv("BRIGHTDATA_ZONE") == "" {
			return "BRIGHTDATA_ZONE is not set (your Web Unlocker zone name)"
		}
	}
	return ""
}

func (h *DixieHost) Fetchers() []Fetcher {
	return []Fetcher{StoredFetcher{Host: h}, BlueskyFetcher{Transport: h.Bsky}, DirectFetcher{Transport: h.Transport, Guard: h.Guard},
		BrightDataRoute(h)}
}

// Policies are the policies Dixie's tools accept; DefaultPolicyName is theirs.
var Policies = []string{"interactive_advisory", "open_web_research", "customer_report_strict"}

const (
	DefaultPolicyName = "open_web_research"
	MaxCitations      = 60
)

// jevLabels are tools.LABELS.
const jevLabels = "ABCDEFGHIJKLMNOPQRST"

const jevDecideSystem = "Make the requested decision from the supplied state. Follow the output format exactly."

// Jev is DixieHost.jev: each question asked of the local jev endpoint (JEV_API_BASE) as an OpenJev direct
// decision (one token, the option letters' logprobs, softmax over the options). nil when JEV_API_BASE is unset.
// Only the jev_paraphrase method calls it; its reading never enters a verdict.
func (h *DixieHost) Jev(ctx context.Context, state, questions *Obj, useCase string) (*Obj, error) {
	base := os.Getenv("JEV_API_BASE")
	if base == "" {
		return nil, nil
	}
	model := os.Getenv("JEV_MODEL")
	if model == "" {
		model = "minicpm5-2b"
	}
	key := os.Getenv("JEV_API_KEY")
	if key == "" {
		key = "none"
	}
	var parts []string
	srcs, _ := state.Get("sources").([]any)
	for i, s := range srcs {
		so := s.(*Obj)
		parts = append(parts, fmt.Sprintf("sources[%d] (%s):\n%s", i, pyStrOf(so.Get("ref")), pyStrOf(so.Get("text"))))
	}
	stateText := "Claim:\n" + pyStrOf(state.Get("claim")) + "\n\n" + strings.Join(parts, "\n\n")
	client := &http.Client{Timeout: 120 * time.Second}
	answers := &Obj{}
	for qi, k := range questions.Keys {
		q := questions.Vals[qi].(*Obj)
		crit, _ := q.Get("criteria").(*Obj)
		if crit == nil {
			crit = &Obj{}
		}
		var options, grammar []string
		labels := jevLabels[:min(len(crit.Keys), len(jevLabels))]
		for i, n := range crit.Keys {
			options = append(options, n+": "+pyStrOf(crit.Vals[i]))
		}
		var block []string
		for i, o := range options {
			if i < len(labels) {
				block = append(block, string(labels[i])+". "+o)
				grammar = append(grammar, `"`+string(labels[i])+`"`)
			}
		}
		instr, _ := q.Get("instructions").(string)
		if instr == "" {
			instr = k
		}
		ls := strings.Split(labels, "")
		user := "State:\n" + stateText + "\n\nQuestion:\n" + instr + "\n\nAllowed options:\n" + strings.Join(block, "\n") +
			"\n\nReply with exactly one option letter from: " + strings.Join(ls, ", ") + "."
		body, _ := json.Marshal(map[string]any{"model": model, "messages": []map[string]string{{"role": "system", "content": jevDecideSystem},
			{"role": "user", "content": user}}, "max_tokens": 1, "temperature": 1, "logprobs": true, "top_logprobs": 20,
			"grammar": "root ::= " + strings.Join(grammar, " | "), "chat_template_kwargs": map[string]any{"enable_thinking": false}})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/chat/completions", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			return nil, &TransportError{"HTTPStatusError", fmt.Sprintf("HTTP %d from %s", resp.StatusCode, base)}
		}
		var r struct {
			Choices []struct {
				Logprobs struct {
					Content []struct {
						Top []struct {
							Token   string  `json:"token"`
							Logprob float64 `json:"logprob"`
						} `json:"top_logprobs"`
					} `json:"content"`
				} `json:"logprobs"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(b, &r); err != nil || len(r.Choices) == 0 || len(r.Choices[0].Logprobs.Content) == 0 ||
			len(r.Choices[0].Logprobs.Content[0].Top) == 0 {
			return nil, &TransportError{"KeyError", "no top_logprobs in the reply"}
		}
		tops := r.Choices[0].Logprobs.Content[0].Top
		found := map[string]float64{}
		floor := tops[0].Logprob
		for _, tp := range tops {
			tok := strings.TrimSpace(tp.Token)
			if strings.Contains(labels, tok) && len(tok) == 1 {
				if _, ok := found[tok]; !ok {
					found[tok] = tp.Logprob
				}
			}
			floor = min(floor, tp.Logprob)
		}
		floor -= 2.0
		logits := make([]float64, len(ls))
		mx := math.Inf(-1)
		for i, l := range ls {
			v, ok := found[l]
			if !ok {
				v = floor
			}
			logits[i] = v
			mx = max(mx, v)
		}
		sum := 0.0
		ex := make([]float64, len(ls))
		for i, v := range logits {
			ex[i] = math.Exp(v - mx)
			sum += ex[i]
		}
		probs := &Obj{}
		best, bestP := "", -1.0
		for i, n := range crit.Keys[:len(ls)] {
			p := ex[i] / sum
			probs.Set(n, p)
			if p > bestP {
				best, bestP = n, p
			}
		}
		if q.Get("type") == "noul" {
			v, _ := probs.Get("true").(float64)
			answers.Set(k, O("noul", v))
		} else {
			answers.Set(k, O("choice", best, "probabilities", probs))
		}
	}
	return O("answers", answers, "model", "jev:"+model), nil
}
