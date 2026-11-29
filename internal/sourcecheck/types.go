// Package sourcecheck is the Go port of dixie/sourcecheck: does the page a piece of AI output cites say what the
// output claims? Text matching against the fetched page, no model in any verdict.
//
// The page layer (CheckPage) is about one URL: resolve it, capture its text, extract the body, decide liveness and
// quality. The citation layer (CheckCitation) is one claim against one page record: title, passage, datapoints.
// The runner (CheckDocument) checks a whole document under a budget and applies the caller's policy. Everything
// the package needs from its application comes through Host; runs, captures and checks are kept in the same six
// append-only tables the Python package writes (Store, SQLStore), with the same JSON in them.
package sourcecheck

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Version is the pipeline version (sourcecheck.VERSION); SchemaVersion the result schema.
const (
	Version       = "0.2.0"
	SchemaVersion = "1"
)

// Sha256 is types.sha256 for a present text.
func Sha256(text string) string {
	h := sha256.Sum256([]byte(strings.ToValidUTF8(text, "?")))
	return hex.EncodeToString(h[:])
}

func sha256p(text *string) *string {
	if text == nil {
		return nil
	}
	s := Sha256(*text)
	return &s
}

// Num is a number that remembers whether Python held it as an int (90) or a float (90.0).
type Num struct {
	F   float64
	Int bool
}

func IntNum(n int) Num       { return Num{float64(n), true} }
func FloatNum(f float64) Num { return Num{f, false} }

func (n Num) Py() any {
	if n.Int {
		return int64(n.F)
	}
	return n.F
}

// ---------------------------------------------------------------- input

// Citation is one sentence attributed to one URL.
type Citation struct {
	Ref          string
	URL          string
	ClaimText    string
	PrintedTitle *string
	Quote        *string
	ArticleID    any
}

func (c Citation) ClaimHash() string { return Sha256(strings.Join(pyFields(c.ClaimText), " ")) }

func (c Citation) Py() any {
	return O("ref", c.Ref, "url", c.URL, "claim_text", c.ClaimText, "printed_title", c.PrintedTitle, "quote", c.Quote,
		"article_id", c.ArticleID)
}

// Budget is a document's limits.
type Budget struct {
	Fetches       int
	DeadlineS     Num
	Concurrency   int
	Fresh         bool
	FetchTimeoutS Num
	MaxBytes      int
}

// DefaultBudget is Budget().
func DefaultBudget() Budget {
	return Budget{Fetches: 60, DeadlineS: FloatNum(120), Concurrency: 6, FetchTimeoutS: FloatNum(10), MaxBytes: 1_000_000}
}

func (b Budget) Py() any {
	return O("fetches", b.Fetches, "deadline_s", b.DeadlineS, "concurrency", b.Concurrency, "fresh", b.Fresh,
		"fetch_timeout_s", b.FetchTimeoutS, "max_bytes", b.MaxBytes)
}

// Policy is how a document verdict follows from its citations.
type Policy struct {
	Name             string
	HoldOn           []string
	UncheckedHolds   bool
	AllowOpenWeb     bool
	MinVerifiedShare *float64
	Methods          []string
	Patterns         *Obj // name -> regex (strings)
	HoldOnReputation []string
	HoldOnOrigin     []string
	// raw keeps values read from a stored definition whose type differs from the field's (Python keeps them)
	raw map[string]any
}

func strList(xs []string) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

func (p Policy) Py() any {
	var mvs any
	if p.MinVerifiedShare != nil {
		mvs = *p.MinVerifiedShare
	}
	pats := p.Patterns
	if pats == nil {
		pats = &Obj{}
	}
	o := O("name", p.Name, "hold_on", strList(p.HoldOn), "unchecked_holds", p.UncheckedHolds, "allow_open_web", p.AllowOpenWeb,
		"min_verified_share", mvs, "methods", strList(p.Methods), "patterns", pats,
		"hold_on_reputation", strList(p.HoldOnReputation), "hold_on_origin", strList(p.HoldOnOrigin))
	for k, v := range p.raw {
		o.Set(k, v)
	}
	return o
}

func defaultPolicy(name string) (Policy, bool) {
	switch name {
	case "customer_report_strict":
		return Policy{Name: name, HoldOn: []string{"contradicted", "unsupported", "unreachable"}, UncheckedHolds: true}, true
	case "interactive_advisory":
		return Policy{Name: name, HoldOn: []string{"contradicted"}}, true
	case "open_web_research":
		return Policy{Name: name, HoldOn: []string{"contradicted", "unsupported"}, AllowOpenWeb: true}, true
	}
	return Policy{}, false
}

// Document is a caller's list of citations with the policy and budget to apply.
type Document struct {
	Caller      string
	DocumentRef string
	Site        string
	Citations   []Citation
	Policy      *Policy // nil: PolicyName
	PolicyName  string
	Budget      Budget
	TriggerKind string
	TriggeredBy string
	Text        *string
}

func (d Document) DocumentHash() string {
	if d.Text != nil {
		return Sha256(*d.Text)
	}
	var rows []any
	for _, c := range d.Citations {
		rows = append(rows, []any{c.Ref, c.URL, c.ClaimText})
	}
	if rows == nil {
		rows = []any{}
	}
	return Sha256(PyJSONUnicode(rows))
}

// ---------------------------------------------------------------- output

// Finding is one check's answer.
type Finding struct {
	Check    string
	Version  string
	Outcome  string
	Why      string
	Evidence *Obj
	Cost     *Obj
}

func (f Finding) Py() any {
	ev, cost := f.Evidence, f.Cost
	if ev == nil {
		ev = &Obj{}
	}
	if cost == nil {
		cost = &Obj{}
	}
	return O("check", f.Check, "version", f.Version, "outcome", f.Outcome, "why", f.Why, "evidence", ev, "cost", cost)
}

// FindingFrom is Finding(**f) for a stored finding.
func FindingFrom(o *Obj) Finding {
	f := Finding{}
	f.Check, _ = o.Get("check").(string)
	f.Version, _ = o.Get("version").(string)
	f.Outcome, _ = o.Get("outcome").(string)
	f.Why, _ = o.Get("why").(string)
	f.Evidence, _ = o.Get("evidence").(*Obj)
	f.Cost, _ = o.Get("cost").(*Obj)
	return f
}

// Regions are the offsets (code points) of title, link-only and furniture lines in a capture's full text.
type Regions struct {
	Title, Links, Furniture []Span
	// Other keeps a stored regions dict this package did not write (Python keeps whatever is there).
	empty bool
}

func spansPy(xs []Span) []any {
	out := make([]any, len(xs))
	for i, s := range xs {
		out[i] = []any{s[0], s[1]}
	}
	return out
}

func (r *Regions) Py() any {
	if r == nil || r.empty {
		return &Obj{}
	}
	return O("title", spansPy(r.Title), "links", spansPy(r.Links), "furniture", spansPy(r.Furniture))
}

// regionsFrom reads a stored regions dict.
func regionsFrom(v any) *Regions {
	o, ok := v.(*Obj)
	if !ok || o.Len() == 0 {
		return &Regions{empty: true}
	}
	get := func(k string) []Span {
		var out []Span
		l, _ := o.Get(k).([]any)
		for _, x := range l {
			p, _ := x.([]any)
			if len(p) == 2 {
				out = append(out, Span{int(asInt64(p[0])), int(asInt64(p[1]))})
			}
		}
		return out
	}
	return &Regions{Title: get("title"), Links: get("links"), Furniture: get("furniture")}
}

func asInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	}
	return 0
}

// Capture is one attempt to get a page's text, as stored in page_captures.
type Capture struct {
	URL              string
	CanonicalURL     string
	Method           string
	FetchedAt        string // %Y-%m-%dT%H:%M:%SZ
	Status           *int
	FinalURL         *string
	PageTitle        *string
	BodyText         *string
	FullText         *string
	BodyHash         *string
	HTMLHash         *string
	Chars            int
	Quality          string
	Extractor        *string
	ExtractorVersion *string
	Error            *string
	Retryable        bool
	CostMS           int
	Regions          *Regions
	ID               *int64
	RunID            *int64
	FromCache        bool
}

func newCapture(url, method string) *Capture {
	return &Capture{URL: url, CanonicalURL: Canonical(url), Method: method, FetchedAt: nowISO(), Quality: "missing",
		Regions: &Regions{empty: true}}
}

func (c *Capture) Py() any {
	return O("url", c.URL, "canonical_url", c.CanonicalURL, "method", c.Method, "fetched_at", c.FetchedAt,
		"status", c.Status, "final_url", c.FinalURL, "page_title", c.PageTitle, "body_text", c.BodyText,
		"full_text", c.FullText, "body_hash", c.BodyHash, "html_hash", c.HTMLHash, "chars", c.Chars,
		"quality", c.Quality, "extractor", c.Extractor, "extractor_version", c.ExtractorVersion, "error", c.Error,
		"retryable", c.Retryable, "cost_ms", c.CostMS, "regions", c.Regions, "id", c.ID, "run_id", c.RunID,
		"from_cache", c.FromCache)
}

func (c *Capture) errStr() string {
	if c == nil || c.Error == nil {
		return ""
	}
	return *c.Error
}

func (c *Capture) setErr(s string) { c.Error = &s }

func (c *Capture) body() string { return deref(c.BodyText) }
func (c *Capture) full() string { return deref(c.FullText) }

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func sp(s string) *string { return &s }

// spOrNil is s or None for "".
func spOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func ip(n int) *int { return &n }

// UsableQualities may ground a passage.
var UsableQualities = setOf("usable", "short_usable", "possibly_truncated")

// PageRecord is one URL's page-layer answer.
type PageRecord struct {
	URL          string
	CanonicalURL string
	FinalURL     *string
	ArticleID    any
	CaptureID    *int64
	PageTitle    *string
	StoredTitle  *string
	Published    *string
	Liveness     string
	Quality      string
	Identity     string
	Reputation   string
	Origin       string
	Findings     []Finding
	Attempts     []*Capture
	CheckedAt    *string
	FromCache    bool
	Capture      *Capture
}

func (r *PageRecord) Usable() bool { return r.Capture != nil && UsableQualities[r.Capture.Quality] }

func findingsPy(fs []Finding) []any {
	out := make([]any, len(fs))
	for i, f := range fs {
		out[i] = f.Py()
	}
	return out
}

func (r *PageRecord) Py() any {
	atts := make([]any, len(r.Attempts))
	for i, a := range r.Attempts {
		atts[i] = a.Py()
	}
	var cap any
	if r.Capture != nil {
		cap = r.Capture.Py()
	}
	return O("url", r.URL, "canonical_url", r.CanonicalURL, "final_url", r.FinalURL, "article_id", r.ArticleID,
		"capture_id", r.CaptureID, "page_title", r.PageTitle, "stored_title", r.StoredTitle, "published", r.Published,
		"liveness", r.Liveness, "quality", r.Quality, "identity", r.Identity, "reputation", r.Reputation,
		"origin", r.Origin, "findings", findingsPy(r.Findings), "attempts", atts, "checked_at", r.CheckedAt,
		"from_cache", r.FromCache, "capture", cap)
}

// CitationResult is one citation's verdict.
type CitationResult struct {
	Ref          string
	URL          string
	CanonicalURL *string
	ArticleID    any
	CaptureID    *int64
	Verdict      string
	Findings     []Finding
	ClaimHash    *string
	Why          string
}

func (r CitationResult) Py() any {
	return O("ref", r.Ref, "url", r.URL, "canonical_url", r.CanonicalURL, "article_id", r.ArticleID,
		"capture_id", r.CaptureID, "verdict", r.Verdict, "findings", findingsPy(r.Findings), "claim_hash", r.ClaimHash,
		"why", r.Why)
}

// SentenceResult is one claim across every page cited for it.
type SentenceResult struct {
	ClaimHash        string
	ClaimText        string
	Refs             []string
	Verdict          string
	Why              string
	CitationVerdicts *Obj
}

func (s SentenceResult) Py() any {
	return O("claim_hash", s.ClaimHash, "claim_text", s.ClaimText, "refs", strList(s.Refs), "verdict", s.Verdict,
		"why", s.Why, "citation_verdicts", s.CitationVerdicts)
}

// DocumentResult is a whole document's answer.
type DocumentResult struct {
	RunID         *int64
	SchemaVersion string
	Verdict       string
	Counts        *Obj
	Pages         []*PageRecord
	Citations     []CitationResult
	Sentences     []SentenceResult
	Skipped       []any
	Versions      *Obj
	Policy        *Obj
	BudgetUsed    *Obj
	StartedAt     string
	FinishedAt    string
}

func (d *DocumentResult) Py() any {
	pages := make([]any, len(d.Pages))
	for i, p := range d.Pages {
		pages[i] = p.Py()
	}
	cits := make([]any, len(d.Citations))
	for i, c := range d.Citations {
		cits[i] = c.Py()
	}
	sents := make([]any, len(d.Sentences))
	for i, s := range d.Sentences {
		sents[i] = s.Py()
	}
	skipped := d.Skipped
	if skipped == nil {
		skipped = []any{}
	}
	return O("run_id", d.RunID, "schema_version", d.SchemaVersion, "verdict", d.Verdict, "counts", d.Counts,
		"pages", pages, "citations", cits, "sentences", sents, "skipped", skipped, "versions", d.Versions,
		"policy", d.Policy, "budget_used", d.BudgetUsed, "started_at", d.StartedAt, "finished_at", d.FinishedAt)
}
