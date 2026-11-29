package sourcecheck

// The document runner (dixie/sourcecheck/runner.py): every citation of one document under one budget, to one
// verdict the caller's policy defines. Pages are checked concurrently, one per distinct canonical URL; the
// citation layer follows; everything is written to the store.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// ResolvePolicy is runner.resolve_policy: a stored definition, else a default, else an error.
func ResolvePolicy(ctx context.Context, name string, store Store) (Policy, error) {
	if name == "" {
		name = "customer_report_strict"
	}
	stored, err := store.Policy(ctx, name)
	if err == nil && stored != nil && stored.Len() > 0 {
		p := Policy{Name: name}
		for i, k := range stored.Keys {
			v := stored.Vals[i]
			switch k {
			case "hold_on":
				p.HoldOn = anyStrings(v)
			case "unchecked_holds":
				p.UncheckedHolds = pyTruthy(v)
			case "allow_open_web":
				p.AllowOpenWeb = pyTruthy(v)
			case "min_verified_share":
				if v != nil {
					f := toFloat(v)
					p.MinVerifiedShare = &f
				}
			case "methods":
				p.Methods = anyStrings(v)
			case "patterns":
				p.Patterns, _ = v.(*Obj)
			case "hold_on_reputation":
				p.HoldOnReputation = anyStrings(v)
			case "hold_on_origin":
				p.HoldOnOrigin = anyStrings(v)
			}
		}
		if !stored.Has("hold_on") {
			p.HoldOn = []string{"contradicted", "unsupported", "unreachable"}
		}
		if !stored.Has("unchecked_holds") {
			p.UncheckedHolds = true
		}
		return p, nil
	}
	if p, ok := defaultPolicy(name); ok {
		return p, nil
	}
	return Policy{}, fmt.Errorf("unknown policy %s", PyRepr(name))
}

func anyStrings(v any) []string {
	l, _ := v.([]any)
	var out []string
	for _, x := range l {
		out = append(out, pyStrOf(x))
	}
	return out
}

// SentenceRollup is runner.sentence_rollup.
func SentenceRollup(doc Document, results []CitationResult) []SentenceResult {
	texts := map[string]string{}
	for _, c := range doc.Citations {
		if _, ok := texts[c.ClaimHash()]; !ok {
			texts[c.ClaimHash()] = c.ClaimText
		}
	}
	var order []string
	by := map[string][]CitationResult{}
	for _, r := range results {
		k := deref(r.ClaimHash)
		if _, ok := by[k]; !ok {
			order = append(order, k)
		}
		by[k] = append(by[k], r)
	}
	var out []SentenceResult
	for _, ch := range order {
		rs := by[ch]
		verdicts := &Obj{}
		var refs []string
		vs := map[string]bool{}
		for _, r := range rs {
			verdicts.Set(r.Ref, r.Verdict)
			refs = append(refs, r.Ref)
		}
		for _, v := range verdicts.Vals {
			vs[v.(string)] = true
		}
		mk := func(verdict, why string) SentenceResult {
			return SentenceResult{ClaimHash: ch, ClaimText: texts[ch], Refs: refs, Verdict: verdict, Why: why, CitationVerdicts: verdicts}
		}
		if vs["verified"] {
			out = append(out, mk("verified", "A cited page carries the quote."))
			continue
		}
		wanted := &Obj{}
		covered := map[string]bool{}
		usableSeen := false
		for _, r := range rs {
			for _, f := range r.Findings {
				if f.Check != "datapoints" || f.Outcome == "unchecked" {
					continue
				}
				usableSeen = true
				for _, k := range []string{"found", "missing", "outside_body"} {
					l, _ := f.Evidence.Get(k).([]any)
					for _, d := range l {
						if o, ok := d.(*Obj); ok {
							wanted.Set(objStr(o, "text"), objStr(o, "kind"))
						}
					}
				}
				l, _ := f.Evidence.Get("found").([]any)
				for _, d := range l {
					if o, ok := d.(*Obj); ok {
						covered[objStr(o, "text")] = true
					}
				}
			}
		}
		var missing, hard []string
		for i, t := range wanted.Keys {
			if !covered[t] {
				missing = append(missing, t)
				if k := wanted.Vals[i].(string); k == "figure" || k == "date" {
					hard = append(hard, t)
				}
			}
		}
		reprs := func(xs []string) string {
			var p []string
			for _, x := range xs[:min(4, len(xs))] {
				p = append(p, PyRepr(x))
			}
			return strings.Join(p, ", ")
		}
		onlyUnreach := true
		for v := range vs {
			if v != "unchecked" && v != "unreachable" {
				onlyUnreach = false
			}
		}
		switch {
		case usableSeen && len(hard) > 0:
			out = append(out, mk("unsupported", "No cited page carries: "+reprs(hard)+"."))
		case usableSeen && wanted.Len() > 0 && len(missing) == 0:
			out = append(out, mk("partial", "Every figure, name and date is in the cited pages; no quote verifies the wording."))
		case usableSeen && len(missing) > 0:
			out = append(out, mk("partial", "Figures and dates are in the cited pages; not found: "+reprs(missing)+"."))
		case vs["unsupported"]:
			out = append(out, mk("unsupported", "No cited page supports the sentence."))
		case vs["partial"]:
			out = append(out, mk("partial", "Partly supported across the cited pages."))
		case onlyUnreach:
			v := "unchecked"
			if len(vs) == 1 && vs["unreachable"] {
				v = "unreachable"
			}
			out = append(out, mk(v, "No cited page could be checked."))
		default:
			out = append(out, mk("unchecked", "The checks did not settle the sentence."))
		}
	}
	return out
}

// DocumentVerdict is runner.document_verdict over verdicts (sentence or citation results).
func DocumentVerdict(verdicts []string, p Policy) (string, *Obj, []any) {
	counts := &Obj{}
	for _, v := range verdicts {
		n, _ := counts.Get(v).(int)
		counts.Set(v, n+1)
	}
	holdOn := setOf(p.HoldOn...)
	heldSet := map[string]bool{}
	held, unchecked := 0, 0
	for _, v := range verdicts {
		if holdOn[v] {
			held++
			heldSet[v] = true
		}
		if v == "unchecked" {
			unchecked++
		}
	}
	verified, _ := counts.Get("verified").(int)
	total := len(verdicts)
	reasons := []any{}
	if held > 0 {
		var hs []string
		for v := range heldSet {
			hs = append(hs, v)
		}
		sort.Strings(hs)
		reasons = append(reasons, fmt.Sprintf("%d citation(s) %s", held, strings.Join(hs, ", ")))
	}
	if unchecked > 0 && p.UncheckedHolds {
		reasons = append(reasons, fmt.Sprintf("%d citation(s) unchecked", unchecked))
	}
	if p.MinVerifiedShare != nil && total > 0 && float64(verified)/float64(total) < *p.MinVerifiedShare {
		reasons = append(reasons, fmt.Sprintf("verified share %d/%d below %.0f%%", verified, total, *p.MinVerifiedShare*100))
	}
	if len(reasons) > 0 {
		return "hold", counts, reasons
	}
	if unchecked > 0 && !p.UncheckedHolds {
		return "pass_with_unchecked", counts, []any{fmt.Sprintf("%d citation(s) unchecked, allowed by policy", unchecked)}
	}
	return "pass", counts, reasons
}

// ConfigHash is runner.config_hash.
func ConfigHash(b Budget, p Policy) string {
	parts := O("policy", p.Py(), "budget", b.Py(), "checks", AllVersions(nil),
		"markers", []any{len(ConsentMarkers), len(PlaceholderMarkers), len(paywallRes), len(botWallRes)})
	return Sha256(PyJSONSorted(parts))
}

func isoZ(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

// RecordEvent is runner.record_event: what the caller did with the verdict.
func RecordEvent(ctx context.Context, store Store, runID int64, kind, actor, actorKind string, checkID *int64, note *string, payload *Obj) (int64, error) {
	if actorKind == "" {
		actorKind = "service"
	}
	if payload == nil {
		payload = &Obj{}
	}
	return store.AddEvent(ctx, O("run_id", runID, "check_id", checkID, "kind", kind, "actor", actor, "actor_kind", actorKind,
		"at", Now(), "note", note, "payload", payload))
}

func typeName(err error) string {
	name, _ := errName(err)
	if name == "TransportError" {
		return "RuntimeError"
	}
	return name
}

// CheckDocument is runner.check_document.
func CheckDocument(ctx context.Context, doc Document, host Host) (*DocumentResult, error) {
	store := host.Store()
	var policy Policy
	if doc.Policy != nil {
		policy = *doc.Policy
	} else {
		var err error
		if policy, err = ResolvePolicy(ctx, doc.PolicyName, store); err != nil {
			return nil, err
		}
	}
	budget := doc.Budget
	started := Now()
	deadline := time.Now().Add(time.Duration(budget.DeadlineS.F * float64(time.Second)))
	versions := AllVersions(policy.Methods).Set("pipeline", Version)
	runID, err := store.StartRun(ctx, O("site", doc.Site, "caller", doc.Caller, "document_ref", doc.DocumentRef,
		"document_hash", doc.DocumentHash(), "triggered_by", doc.TriggeredBy, "trigger_kind", doc.TriggerKind, "started_at", started,
		"policy", policy.Py(), "budget", budget.Py(), "schema_version", SchemaVersion, "versions", versions,
		"config_hash", ConfigHash(budget, policy)))
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	fetches := 0
	takeFetch := func() bool {
		mu.Lock()
		defer mu.Unlock()
		if time.Now().After(deadline) || fetches >= budget.Fetches {
			return false
		}
		fetches++
		return true
	}

	var canons []string
	first := map[string]int{}
	for i, c := range doc.Citations {
		k := Canonical(c.URL)
		if _, ok := first[k]; !ok {
			first[k] = i
			canons = append(canons, k)
		}
	}
	pages := map[string]*PageRecord{}
	skippedBy := map[string][]any{}
	sem := make(chan struct{}, max(1, budget.Concurrency))
	var wg sync.WaitGroup
	rid := runID
	for _, canon := range canons {
		wg.Add(1)
		go func(canon string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			c := doc.Citations[first[canon]]
			if time.Now().After(deadline) {
				mu.Lock()
				skippedBy[canon] = append(skippedBy[canon], O("url", c.URL, "reason", "deadline passed before the page was checked"))
				mu.Unlock()
				return
			}
			rec, err := func() (rec *PageRecord, err error) {
				defer func() {
					if r := recover(); r != nil {
						err = fmt.Errorf("%v", r)
					}
				}()
				return CheckPage(ctx, c.URL, host, PageOpts{Budget: &budget, RunID: &rid, TakeFetch: takeFetch,
					PrintedTitle: c.PrintedTitle, Methods: policy.Methods})
			}()
			if err != nil {
				reason := "page check failed: " + typeName(err) + ": " + head(Redact(err.Error()), 200)
				mu.Lock()
				skippedBy[canon] = append(skippedBy[canon], O("url", c.URL, "reason", reason))
				mu.Unlock()
				RecordEvent(ctx, store, runID, "page_check_failed", "runner", "", nil, &reason, O("url", c.URL))
				return
			}
			mu.Lock()
			pages[canon] = rec
			mu.Unlock()
		}(canon)
	}
	wg.Wait()
	var skipped []any
	var pageList []*PageRecord
	for _, k := range canons {
		skipped = append(skipped, skippedBy[k]...)
		if p := pages[k]; p != nil {
			pageList = append(pageList, p)
		}
	}

	vh := VersionsHash(policy.Methods)
	var results []CitationResult
	for _, c := range doc.Citations {
		ch := c.ClaimHash()
		rec := pages[Canonical(c.URL)]
		if rec == nil {
			cu := Canonical(c.URL)
			results = append(results, CitationResult{Ref: c.Ref, URL: c.URL, CanonicalURL: &cu, Verdict: "unchecked", Findings: []Finding{},
				ClaimHash: &ch, Why: "The page was not checked (deadline or failure)."})
			continue
		}
		cu := rec.CanonicalURL
		if !budget.Fresh && rec.CaptureID != nil {
			reuse, err := store.FindCheck(ctx, ch, rec.CaptureID, vh)
			if err != nil {
				return nil, err
			}
			if reuse != nil {
				var fs []Finding
				l, _ := reuse.Get("findings").([]any)
				for _, f := range l {
					if o, ok := f.(*Obj); ok {
						fs = append(fs, FindingFrom(o))
					}
				}
				if fs == nil {
					fs = []Finding{}
				}
				v, _ := reuse.Get("verdict").(string)
				results = append(results, CitationResult{Ref: c.Ref, URL: c.URL, CanonicalURL: &cu, ArticleID: rec.ArticleID,
					CaptureID: rec.CaptureID, Verdict: v, Findings: fs, ClaimHash: &ch,
					Why: "Reused from an earlier run with the same claim, page text and check versions."})
				continue
			}
		}
		if time.Now().After(deadline) {
			results = append(results, CitationResult{Ref: c.Ref, URL: c.URL, CanonicalURL: &cu, ArticleID: rec.ArticleID,
				CaptureID: rec.CaptureID, Verdict: "unchecked", Findings: []Finding{}, ClaimHash: &ch,
				Why: "The deadline passed before this citation was checked."})
			skipped = append(skipped, O("ref", c.Ref, "reason", "deadline"))
			continue
		}
		results = append(results, CheckCitation(ctx, c, rec, host, policy.AllowOpenWeb, policy.Methods, policy.Patterns))
	}

	for _, r := range results {
		var cit Citation
		for _, c := range doc.Citations {
			if c.Ref == r.Ref {
				cit = c
				break
			}
		}
		for _, f := range r.Findings {
			if f.Check != "paraphrase" || f.Outcome == "not_requested" {
				continue
			}
			resp := &Obj{}
			for _, k := range []string{"probabilities", "chunk", "chunk_p", "error"} {
				if f.Evidence.Has(k) {
					resp.Set(k, f.Evidence.Get(k))
				}
			}
			resp.Set("outcome", f.Outcome)
			alias := f.Evidence.Get("model")
			if !pyTruthy(alias) {
				alias = f.Evidence.Get("method")
			}
			if _, err := store.AddCall(ctx, O("run_id", runID, "claim_hash", r.ClaimHash, "tier", "jev", "model_alias", alias,
				"prompt_version", f.Evidence.Get("method"), "latency_ms", f.Evidence.Get("latency_ms"), "response", resp,
				"response_hash", f.Evidence.Get("response_hash"), "quote_in_body", nil)); err != nil {
				return nil, err
			}
			break
		}
		if _, err := store.AddCheck(ctx, O("run_id", runID, "ref", r.Ref, "url", r.URL, "canonical_url", r.CanonicalURL,
			"article_id", r.ArticleID, "claim_hash", r.ClaimHash, "claim_text", cit.ClaimText, "printed_title", cit.PrintedTitle,
			"quote", cit.Quote, "capture_id", r.CaptureID, "verdict", r.Verdict, "findings", findingsPy(r.Findings),
			"versions_hash", vh)); err != nil {
			return nil, err
		}
	}

	sentences := SentenceRollup(doc, results)
	var sv []string
	for _, s := range sentences {
		sv = append(sv, s.Verdict)
	}
	verdict, sc, reasons := DocumentVerdict(sv, policy)
	counts := O("sentences", sc, "reasons", reasons)
	rep, org := &Obj{}, &Obj{}
	holdRep, holdOrg := setOf(policy.HoldOnReputation...), setOf(policy.HoldOnOrigin...)
	badRep, badOrg := 0, 0
	for _, pg := range pageList {
		n, _ := rep.Get(pg.Reputation).(int)
		rep.Set(pg.Reputation, n+1)
		n, _ = org.Get(pg.Origin).(int)
		org.Set(pg.Origin, n+1)
		if holdRep[pg.Reputation] {
			badRep++
		}
		if holdOrg[pg.Origin] {
			badOrg++
		}
	}
	counts.Set("reputation", rep).Set("origin", org)
	if badRep > 0 || badOrg > 0 {
		verdict = "hold"
		if badRep > 0 {
			reasons = append(reasons, fmt.Sprintf("%d cited page(s) from an outlet the policy does not accept", badRep))
		}
		if badOrg > 0 {
			reasons = append(reasons, fmt.Sprintf("%d cited page(s) read as AI-written", badOrg))
		}
		counts.Set("reasons", reasons)
	}
	vc, oc := &Obj{}, &Obj{}
	for _, r := range results {
		n, _ := vc.Get(r.Verdict).(int)
		vc.Set(r.Verdict, n+1)
		for _, f := range r.Findings {
			m, _ := oc.Get(f.Check).(*Obj)
			if m == nil {
				m = &Obj{}
				oc.Set(f.Check, m)
			}
			n, _ := m.Get(f.Outcome).(int)
			m.Set(f.Outcome, n+1)
		}
	}
	counts.Set("verdicts", vc).Set("outcomes", oc)
	finished := Now()
	if skipped == nil {
		skipped = []any{}
	}
	if err := store.FinishRun(ctx, runID, O("finished_at", finished, "counts", counts, "verdict", verdict, "skipped", skipped)); err != nil {
		return nil, err
	}
	return &DocumentResult{RunID: &rid, SchemaVersion: SchemaVersion, Verdict: verdict, Counts: counts, Pages: pageList,
		Citations: results, Sentences: sentences, Skipped: skipped, Versions: versions, Policy: policy.Py().(*Obj),
		BudgetUsed: O("fetches", fetches, "seconds", pyRound(finished.Sub(started).Seconds(), 2)),
		StartedAt:  isoZ(started), FinishedAt: isoZ(finished)}, nil
}
