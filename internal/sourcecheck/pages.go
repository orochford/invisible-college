package sourcecheck

// The page layer (dixie/sourcecheck/pages.py): one URL in, one PageRecord out. resolve → capture → extract →
// identity, liveness, quality, then the enrichers. A usable capture younger than TextTTL is reused; every attempt
// is stored, failures included, before the record is returned.

import (
	"context"
	"sort"
	"strings"
	"time"
)

const (
	TextTTL     = 30 * 24 * time.Hour
	LivenessTTL = 24 * time.Hour
)

// variants is pages._variants: spellings an alias table may hold.
func variants(url string) []string {
	c := Canonical(url)
	set := map[string]bool{url: true, c: true}
	for _, base := range []string{url, c} {
		for _, scheme := range []string{"http://", "https://"} {
			for _, prefix := range []string{"", "www."} {
				rest := base
				if i := strings.Index(base, "://"); i >= 0 {
					rest = base[i+3:]
				}
				rest = strings.TrimPrefix(rest, "www.")
				v := scheme + prefix + rest
				set[v] = true
				set[strings.TrimRight(v, "/")] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// PageOpts are check_page's options.
type PageOpts struct {
	Budget       *Budget
	RunID        *int64
	TakeFetch    func() bool
	Fresh        *bool
	PrintedTitle *string
	Methods      []string
}

func onlyNamed(fs []Fetcher, name string) []Fetcher {
	var out []Fetcher
	for _, f := range fs {
		if f.Name() == name {
			out = append(out, f)
		}
	}
	return out
}

// EnrichPage is pages.enrich_page: the enabled enrichers' findings on the page; never a verdict.
func EnrichPage(ctx context.Context, rec *PageRecord, host Host, methods []string) {
	names := enrichers(Enabled(methods))
	if contains(names, "mbfc_reputation") {
		var data *Obj
		var err error
		if h, ok := host.(ReputationHost); ok {
			data, err = h.Reputation(ctx, []string{rec.URL})
		}
		f := checkReputation(data, err)
		rec.Reputation = f.Outcome
		rec.Findings = append(rec.Findings, f)
	}
	if contains(names, "ai_tells") {
		var data *Obj
		var err error
		if h, ok := host.(TellsHost); ok && rec.Capture != nil && pyStrip(rec.Capture.body()) != "" {
			data, err = h.AITells(ctx, rec.Capture.body())
		}
		f := checkOrigin(data, err)
		rec.Origin = f.Outcome
		rec.Findings = append(rec.Findings, f)
	}
}

// CheckPage is pages.check_page.
func CheckPage(ctx context.Context, url string, host Host, o PageOpts) (*PageRecord, error) {
	budget := DefaultBudget()
	if o.Budget != nil {
		budget = *o.Budget
	}
	fresh := budget.Fresh
	if o.Fresh != nil {
		fresh = *o.Fresh
	}
	store := host.Store()
	now := nowISO()
	rec := &PageRecord{URL: url, CanonicalURL: Canonical(url), CheckedAt: &now, Liveness: "unchecked", Quality: "unchecked",
		Identity: "unchecked", Reputation: "not_requested", Origin: "not_requested"}

	// 1. resolve
	target, wrapperUnopened := url, false
	if IsWrapper(url) {
		if inner := Unwrap(url); inner != "" {
			target = inner
			rec.CanonicalURL = Canonical(inner)
		} else {
			wrapperUnopened = true
		}
	}
	art, err := host.LookupArticle(ctx, rec.CanonicalURL, variants(target))
	if err != nil {
		return nil, err
	}
	if art != nil {
		rec.ArticleID, rec.Published, rec.StoredTitle = art.ID, art.Published, art.Title
	}
	fid := checkIdentity(rec, art, wrapperUnopened)
	rec.Identity = fid.Outcome
	rec.Findings = append(rec.Findings, fid)

	// 2. capture, cache first
	var attempts []*Capture
	var cached *Capture
	if !fresh {
		if cached, err = store.LatestCapture(ctx, rec.CanonicalURL, TextTTL, true); err != nil {
			return nil, err
		}
	}
	fo := FetchOpts{Timeout: budget.FetchTimeoutS.F, MaxBytes: budget.MaxBytes}
	var titleHint, summary *string
	if art != nil {
		titleHint, summary = art.Title, art.Summary
		fo.Article = art
	}
	if titleHint == nil || *titleHint == "" {
		titleHint = o.PrintedTitle
	}
	fo.Summary, fo.TitleHint = summary, titleHint
	var reusedLive *Capture
	if cached != nil && cached.Method != "stored" {
		reusedLive = cached
		rec.Capture, rec.CaptureID, rec.FromCache = cached, cached.ID, true
		if art != nil {
			held := CaptureChain(ctx, target, onlyNamed(host.Fetchers(), "stored"), fo, nil, o.TakeFetch)
			for _, a := range held {
				if UsableQualities[a.Quality] {
					a.RunID = o.RunID
					if _, err := store.AddCapture(ctx, a); err != nil {
						return nil, err
					}
					rec.Capture, rec.CaptureID = a, a.ID
					attempts = []*Capture{a}
					break
				}
			}
		}
		rec.Attempts = append(append([]*Capture{}, attempts...), cached)
	} else {
		fails, err := store.RecentFailures(ctx, rec.CanonicalURL, LastingFailureDays)
		if err != nil {
			return nil, err
		}
		skip := map[string]bool{}
		for k := range fails {
			skip[k] = true
		}
		var best *Capture
		if cached != nil {
			attempts = CaptureChain(ctx, target, onlyNamed(host.Fetchers(), "direct"), fo, skip, o.TakeFetch)
			best = cached
		} else {
			attempts = CaptureChain(ctx, target, host.Fetchers(), fo, skip, o.TakeFetch)
			for _, a := range attempts {
				if UsableQualities[a.Quality] {
					best = a
					break
				}
			}
			if best != nil && best.Method == "stored" {
				attempts = append(attempts, CaptureChain(ctx, target, onlyNamed(host.Fetchers(), "direct"), fo, skip, o.TakeFetch)...)
			}
		}
		for _, a := range attempts {
			a.RunID = o.RunID
			if _, err := store.AddCapture(ctx, a); err != nil {
				return nil, err
			}
		}
		rec.Attempts = attempts
		rec.Capture = best
		if best != nil {
			rec.CaptureID = best.ID
			rec.FromCache = best == cached
		}
	}

	// 3. page checks
	if rec.Capture != nil && rec.Capture.PageTitle != nil && *rec.Capture.PageTitle != "" {
		rec.PageTitle = rec.Capture.PageTitle
	} else {
		for _, a := range attempts {
			if a.PageTitle != nil && *a.PageTitle != "" {
				rec.PageTitle = a.PageTitle
				break
			}
		}
		if rec.PageTitle == nil && art != nil && art.Title != nil && *art.Title != "" {
			rec.PageTitle = art.Title
		}
	}
	for _, a := range attempts {
		if a.FinalURL != nil && *a.FinalURL != "" {
			rec.FinalURL = a.FinalURL
			break
		}
	}
	fl := checkLiveness(rec, attempts)
	if fl.Outcome == "stored_only" && reusedLive != nil {
		fl = finding("liveness", "live", "A live capture younger than the text TTL is reused.", "capture_id", idAny(reusedLive.ID),
			"fetched_at", reusedLive.FetchedAt)
	}
	rec.Liveness = fl.Outcome
	rec.Findings = append(rec.Findings, fl)
	qc := rec.Capture
	if qc == nil && len(attempts) > 0 {
		qc = attempts[len(attempts)-1]
	}
	fq := checkQuality(qc)
	rec.Quality = fq.Outcome
	rec.Findings = append(rec.Findings, fq)
	EnrichPage(ctx, rec, host, o.Methods)
	return rec, nil
}
