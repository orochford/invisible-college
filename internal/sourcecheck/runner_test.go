package sourcecheck

// tests/sourcecheck/test_runner.py, test_methods.py, test_enrichers.py, test_urls_store_redact.py and the CLI half
// of test_cli_and_extract_more.py (check-document, export, replay, docs)

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func doc(cits []Citation, policy string) Document {
	return Document{Caller: "test", DocumentRef: "doc-1", Site: "test", Citations: cits, PolicyName: policy, Budget: DefaultBudget(),
		TriggerKind: "shadow", TriggeredBy: "pytest"}
}

func run(t *testing.T, h Host, d Document) *DocumentResult {
	t.Helper()
	res, err := CheckDocument(bg, d, h)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func q(s string) *string { return &s }

func TestStrictPolicyHoldsOnAnUnsupportedCitation(t *testing.T) {
	h := makeHost(t)
	res := run(t, h, doc([]Citation{
		{Ref: "A1", URL: articleURL, ClaimText: "Oviva raised 60 million euros.", Quote: q("it had raised 60 million euros to extend")},
		{Ref: "A2", URL: articleURL, ClaimText: "Oviva raised 90 million euros.", PrintedTitle: ovivaTitle},
	}, "customer_report_strict"))
	if res.Verdict != "hold" || PyJSON(res.Counts.Get("verdicts")) != `{"verified": 1, "unsupported": 1}` || len(res.Pages) != 1 || *res.RunID != 1 {
		t.Fatal(res.Verdict, PyJSON(res.Counts))
	}
	ms := h.Store().(*MemoryStore)
	if ms.Runs[0].Get("verdict") != "hold" || ms.Runs[0].Get("trigger_kind") != "shadow" || len(ms.Checks) != 2 || ms.Checks[0].Get("versions_hash") == "" {
		t.Fatal(PyJSON(ms.Runs[0]))
	}
	for _, c := range ms.Captures {
		if *c.RunID != 1 {
			t.Fatal("run id")
		}
	}
}

func TestAdvisoryPolicyPassesWithUnchecked(t *testing.T) {
	h := makeHost(t)
	res := run(t, h, doc([]Citation{{Ref: "A1", URL: "https://down.example/x", ClaimText: "Anything."},
		{Ref: "A2", URL: articleURL, ClaimText: "Oviva raised 60 million euros.", Quote: q("it had raised 60 million euros to extend")}}, "interactive_advisory"))
	if res.Counts.Get("verdicts").(*Obj).Get("unreachable") != 1 || res.Verdict != "pass" {
		t.Fatal(PyJSON(res.Counts), res.Verdict)
	}
	d := doc([]Citation{{Ref: "A1", URL: "https://consent.example/story", ClaimText: "Oviva said the market was selective."}}, "interactive_advisory")
	d.Budget.Fetches = 0
	if res := run(t, h, d); res.Verdict != "pass_with_unchecked" {
		t.Fatal(res.Verdict)
	}
}

func TestStrictPolicyHoldsOnUnchecked(t *testing.T) {
	d := doc([]Citation{{Ref: "A1", URL: articleURL, ClaimText: "Oviva said the market was selective."}}, "")
	d.Budget.Fetches = 0
	res := run(t, makeHost(t), d)
	if res.Verdict != "hold" || !strings.Contains(res.Counts.Get("reasons").([]any)[0].(string), "unchecked") {
		t.Fatal(res.Verdict, PyJSON(res.Counts))
	}
}

func TestACheckIsReusedForTheSameClaimAndPage(t *testing.T) {
	h := makeHost(t)
	c := Citation{Ref: "A1", URL: articleURL, ClaimText: "Oviva raised 60 million euros.", Quote: q("it had raised 60 million euros to extend")}
	run(t, h, doc([]Citation{c}, ""))
	res := run(t, h, doc([]Citation{c}, ""))
	if !strings.HasPrefix(res.Citations[0].Why, "Reused") || len(h.Store().(*MemoryStore).Checks) != 2 {
		t.Fatal(res.Citations[0].Why)
	}
}

func TestDeadlineMarksCitationsUnchecked(t *testing.T) {
	d := doc([]Citation{{Ref: "A1", URL: articleURL, ClaimText: "x."}}, "")
	d.Budget.DeadlineS = IntNum(0)
	res := run(t, makeHost(t), d)
	if res.Citations[0].Verdict != "unchecked" || len(res.Skipped) == 0 {
		t.Fatal(res.Citations[0].Verdict)
	}
}

func TestEventsAndExportBundle(t *testing.T) {
	h := makeHost(t)
	res := run(t, h, doc([]Citation{{Ref: "A1", URL: articleURL, ClaimText: "Oviva raised 60 million euros.",
		Quote: q("it had raised 60 million euros to extend")}}, ""))
	if _, err := RecordEvent(bg, h.Store(), *res.RunID, "approved", "user-7", "person", nil, q("ok"), nil); err != nil {
		t.Fatal(err)
	}
	b, _ := h.Store().RunBundle(bg, *res.RunID)
	if asInt64(b.Get("run").(*Obj).Get("id")) != *res.RunID || objStr(b.Get("events").([]any)[0].(*Obj), "kind") != "approved" ||
		len(b.Get("captures").([]any)) == 0 || len(b.Get("checks").([]any)) == 0 {
		t.Fatal(PyJSON(b))
	}
	if PyJSON(res) == "" {
		t.Fatal("not serialisable")
	}
}

func TestSecretsNeverReachStoredErrors(t *testing.T) {
	h := makeHost(t)
	t.Setenv("BRIGHTDATA_MCP_TOKEN", "sekrit-token-value-123")
	h.Pages["https://down.example/x"] = FakePage{Exception: &TransportError{"RuntimeError", "failed https://mcp?token=sekrit-token-value-123 x"}}
	res := run(t, h, doc([]Citation{{Ref: "A1", URL: "https://down.example/x", ClaimText: "x."}}, ""))
	b, _ := h.Store().RunBundle(bg, *res.RunID)
	if strings.Contains(PyJSON(b)+PyJSON(res), "sekrit-token-value-123") || Redact("a sekrit-token-value-123 b") != "a <redacted> b" {
		t.Fatal("leak")
	}
}

func TestDocsCoverEveryCheck(t *testing.T) {
	text := DocsMarkdown()
	for _, n := range []string{"identity", "liveness", "quality", "title", "passage", "datapoints", "paraphrase"} {
		if !strings.Contains(text, "### `"+n+"`") {
			t.Fatal(n)
		}
	}
	// the same text as Python's docs_gen.render (written by the parity step, when it ran)
	if py, err := os.ReadFile("/tmp/claude-1000/sourcecheck/docs_py.md"); err == nil && string(py) != text {
		t.Error("docs differ from Python's render()")
	}
}

func TestASentenceWithTwoCitationsIsJudgedAcrossBothPages(t *testing.T) {
	claim := "Oviva raised 60 million euros while the state allotted 900,000 rupees for clinics."
	res := run(t, makeHost(t), doc([]Citation{{Ref: "A1", URL: articleURL, ClaimText: claim, PrintedTitle: ovivaTitle},
		{Ref: "A2", URL: "https://hindutimes.example/clinics", ClaimText: claim}}, "open_web_research"))
	for _, c := range res.Citations {
		if c.Verdict != "unsupported" {
			t.Fatal(c.Verdict, c.Why)
		}
	}
	if len(res.Sentences) != 1 || res.Sentences[0].Verdict != "partial" || res.Verdict != "pass" {
		t.Fatal(PyJSON(res.Sentences))
	}
}

func TestSocialPostTitlesAreNotCompared(t *testing.T) {
	h := makeHost(t)
	h.Pages["https://www.linkedin.com/posts/oviva_funding"] = FakePage{Status: 200, HTML: h.Pages[articleURL].HTML}
	res := run(t, h, doc([]Citation{{Ref: "A1", URL: "https://www.linkedin.com/posts/oviva_funding", ClaimText: "Oviva raised 60 million euros.",
		PrintedTitle: q("Oviva: we raised money"), Quote: q("it had raised 60 million euros to extend")}}, "open_web_research"))
	if PyJSON(res.Counts.Get("outcomes").(*Obj).Get("title")) != `{"not_applicable": 1}` || res.Citations[0].Verdict != "verified" {
		t.Fatal(PyJSON(res.Counts), res.Citations[0].Verdict)
	}
}

func TestReplayReproducesAStoredRun(t *testing.T) {
	h := makeHost(t)
	res := run(t, h, doc([]Citation{
		{Ref: "A1", URL: articleURL, ClaimText: "Oviva raised 60 million euros.", Quote: q("it had raised 60 million euros to extend")},
		{Ref: "A2", URL: articleURL, ClaimText: "Oviva raised 90 million euros.", PrintedTitle: ovivaTitle},
		{Ref: "A3", URL: articleURL, ClaimText: "Oviva works with the National Health Service in England."},
	}, ""))
	ms := h.Store().(*MemoryStore)
	for _, row := range ms.Checks {
		if asInt64(row.Get("run_id")) != *res.RunID {
			continue
		}
		var cap *Capture
		for _, c := range ms.Captures {
			if eqID(row.Get("capture_id"), c.ID) {
				cap = c
			}
		}
		rec := &PageRecord{URL: objStr(row, "url"), CanonicalURL: deref(row.Get("canonical_url").(*string)), Capture: cap, CaptureID: cap.ID,
			PageTitle: cap.PageTitle, StoredTitle: ovivaTitle, Liveness: "live", Quality: cap.Quality, Identity: "known"}
		cit := Citation{Ref: objStr(row, "ref"), URL: objStr(row, "url"), ClaimText: objStr(row, "claim_text"),
			PrintedTitle: row.Get("printed_title").(*string), Quote: row.Get("quote").(*string)}
		fs := ReplayFindings(cit, rec)
		v, _ := VerdictFor(fs, rec, false)
		if v != row.Get("verdict") {
			t.Fatal(cit.Ref, v, row.Get("verdict"))
		}
		var stored, now []string
		for _, f := range row.Get("findings").([]any) {
			if o := f.(*Obj); objStr(o, "check") != "paraphrase" {
				stored = append(stored, objStr(o, "outcome"))
			}
		}
		for _, f := range fs {
			now = append(now, f.Outcome)
		}
		if !reflect.DeepEqual(stored, now) {
			t.Fatal(cit.Ref, stored, now)
		}
	}
}

// ---------------------------------------------------------------- methods

var cveExtra = "<p>The flaw is tracked as CVE-2026-85889, a CVSS 10.0 issue fixed in version 3.0.123 for $40 million.</p><p>Analysts said"

func cveHost(t *testing.T) (*FakeHost, *PageRecord) {
	h := makeHost(t)
	html := strings.Replace(page(t, "article_with_sidebar.html"), "<p>Analysts said", cveExtra, 1)
	h.Pages["https://healthwire.example/cve"] = FakePage{Status: 200, HTML: &html}
	return h, checkPage(t, h, "https://healthwire.example/cve", PageOpts{})
}

func TestRegexPatternsAreHardDatapoints(t *testing.T) {
	h, rec := cveHost(t)
	ok := check(h, Citation{Ref: "A1", URL: "https://healthwire.example/cve", ClaimText: "The flaw CVE-2026-85889 was fixed in version 3.0.123."}, rec, true)
	kinds := map[string]bool{}
	for _, x := range evList(findingOf(ok, "datapoints"), "found") {
		kinds[objStr(x, "kind")+"|"+objStr(x, "text")] = true
	}
	if !kinds["pattern|CVE-2026-85889"] || !kinds["pattern|3.0.123"] || ok.Verdict != "partial" {
		t.Fatal(kinds, ok.Verdict, ok.Why)
	}
	bad := check(h, Citation{Ref: "A2", URL: "https://healthwire.example/cve", ClaimText: "The flaw CVE-2026-85890 was fixed in version 3.0.124."}, rec, true)
	if bad.Verdict != "unsupported" || !strings.Contains(bad.Why, "CVE-2026-85890") {
		t.Fatal(bad.Verdict, bad.Why)
	}
}

func TestPolicyCanAddAPatternAndDisableAMethod(t *testing.T) {
	h, rec := cveHost(t)
	res := CheckCitation(bg, Citation{Ref: "A3", URL: "https://healthwire.example/cve", ClaimText: "Product PRD-9999 was recalled."}, rec, h, true, nil,
		O("product", `\bPRD-\d{4}\b`))
	found := false
	for _, x := range evList(findingOf(res, "datapoints"), "missing") {
		found = found || (objStr(x, "kind") == "pattern" && objStr(x, "text") == "PRD-9999")
	}
	if !found {
		t.Fatal(PyJSON(findingOf(res, "datapoints").Evidence))
	}
	res = CheckCitation(bg, Citation{Ref: "A4", URL: "https://healthwire.example/cve", ClaimText: "The flaw CVE-2026-85890 was fixed."}, rec, h, true,
		[]string{"exact_passage", "figures", "names", "dates"}, nil)
	d := findingOf(res, "datapoints")
	for _, x := range append(evList(d, "found"), evList(d, "missing")...) {
		if objStr(x, "kind") == "pattern" {
			t.Fatal("pattern datapoint")
		}
	}
	if PyJSON(d.Evidence.Get("validators")) != `["figures", "names", "dates"]` {
		t.Fatal(PyJSON(d.Evidence.Get("validators")))
	}
}

func withModel() []string { return append(append([]string{}, DefaultMethods...), "jev_paraphrase") }

func TestModelMethodIsASideReadingThatNeverChangesTheVerdict(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, articleURL, PageOpts{})
	cit := Citation{Ref: "A5", URL: articleURL, ClaimText: "Oviva said the market was selective."}
	plain := CheckCitation(bg, cit, rec, nil, false, nil, nil)
	if outcomes(plain)["paraphrase"] != "not_requested" || len(h.JevAnswers) != 0 {
		t.Fatal(outcomes(plain))
	}
	h.JevAnswers = append(h.JevAnswers, O("model", "jev-test", "answers", O("relation", O("choice", "supports",
		"probabilities", O("supports", 0.92, "contradicts", 0.02, "says_nothing", 0.06)), "src_0", O("noul", 0.9))))
	wm := CheckCitation(bg, cit, rec, h, false, withModel(), nil)
	para := findingOf(wm, "paraphrase")
	if para.Outcome != "supports" || wm.Verdict != plain.Verdict || wm.Verdict != "partial" || para.Evidence.Get("kind") != "model" ||
		para.Evidence.Get("chunk_text") == nil || para.Evidence.Get("probabilities").(*Obj).Get("supports") != 0.92 {
		t.Fatal(para.Outcome, wm.Verdict, PyJSON(para.Evidence))
	}
	h.JevAnswers = append(h.JevAnswers, nil)
	silent := CheckCitation(bg, cit, rec, h, false, withModel(), nil)
	if outcomes(silent)["paraphrase"] != "unchecked" || silent.Verdict != "partial" {
		t.Fatal(outcomes(silent))
	}
}

func TestAPolicyEnablesMethodsAndTheRunRecordsThem(t *testing.T) {
	h := makeHost(t)
	h.JevAnswers = append(h.JevAnswers, O("model", "jev-test", "answers", O("relation", O("choice", "says_nothing",
		"probabilities", O("says_nothing", 0.8)), "src_0", O("noul", 0.1))))
	pol := Policy{Name: "with_model", HoldOn: []string{"contradicted"}, Methods: withModel()}
	d := doc([]Citation{{Ref: "A1", URL: articleURL, ClaimText: "Oviva said the market was selective."}}, "")
	d.Policy = &pol
	res := run(t, h, d)
	if res.Versions.Get("method:jev_paraphrase") != "jev_paraphrase/1" || res.Citations[0].Verdict != "partial" {
		t.Fatal(PyJSON(res.Versions))
	}
	calls := h.Store().(*MemoryStore).Calls
	if len(calls) != 1 || calls[0].Get("tier") != "jev" || calls[0].Get("response").(*Obj).Get("outcome") != "says_nothing" {
		t.Fatal(len(calls))
	}
}

func TestMethodVersionsAndHash(t *testing.T) {
	if PyJSON(MethodVersions([]string{"figures"})) != `{"figures": "figures/1"}` || MethodsHash([]string{"figures"}) == MethodsHash([]string{"figures", "names"}) {
		t.Fatal("versions")
	}
}

func TestDefaultMethodsAreTheDeterministicSet(t *testing.T) {
	if !reflect.DeepEqual(Enabled(nil), DefaultMethods) || len(modelMethods(Enabled(nil))) != 0 {
		t.Fatal(Enabled(nil))
	}
}

// ---------------------------------------------------------------- enrichers

func sourceWarn() *Obj {
	return O("source", O("key", "source", "rating", "Mixed", "tone", "warn", "detail", "healthwire.example", "tag", "LEFT-CENTER",
		"reasons", []any{"Factual reporting: Mixed", "Bias: Left-Center", "Credibility: Low Credibility"}),
		"owner", O("key", "owner", "rating", "Known", "tone", "pass", "detail", "HW Media"), "in_corpus", true, "rated_by", "saas.example")
}

func TestReputationAndOriginLandOnThePageAndNotOnTheVerdict(t *testing.T) {
	h := makeHost(t)
	h.Reputations[articleURL] = sourceWarn()
	rec := checkPage(t, h, articleURL, PageOpts{})
	var rep Finding
	for _, f := range rec.Findings {
		if f.Check == "reputation" {
			rep = f
		}
	}
	if rec.Reputation != "warn" || rep.Evidence.Get("bias") != "LEFT-CENTER" || objStr(rep.Evidence.Get("owner").(*Obj), "detail") != "HW Media" {
		t.Fatal(rec.Reputation, PyJSON(rep.Evidence))
	}
	res := run(t, h, doc([]Citation{{Ref: "A1", URL: articleURL, ClaimText: "Oviva raised 60 million euros.",
		Quote: q("it had raised 60 million euros to extend")}}, "interactive_advisory"))
	if res.Citations[0].Verdict != "verified" || PyJSON(res.Counts.Get("reputation")) != `{"warn": 1}` || res.Verdict != "pass" {
		t.Fatal(res.Citations[0].Verdict, PyJSON(res.Counts))
	}
}

func TestPolicyCanHoldOnTheOutletRecordAndOnAIWrittenPages(t *testing.T) {
	h := makeHost(t)
	sw := sourceWarn()
	sw.Get("source").(*Obj).Set("tone", "fail").Set("rating", "Low")
	h.Reputations[articleURL] = sw
	c := []Citation{{Ref: "A1", URL: articleURL, ClaimText: "Oviva raised 60 million euros.", Quote: q("it had raised 60 million euros to extend")}}
	d := doc(c, "")
	d.Policy = &Policy{Name: "strict_sources", HoldOn: []string{"contradicted"}, HoldOnReputation: []string{"fail"}}
	res := run(t, h, d)
	if res.Citations[0].Verdict != "verified" || res.Verdict != "hold" || !strings.Contains(PyJSON(res.Counts.Get("reasons")), "outlet") {
		t.Fatal(res.Verdict, PyJSON(res.Counts))
	}
	h.Tells["Oviva raises funding for GLP-1 programme"] = O("verdict", "rewrite", "tell_count", int64(12), "words", int64(300),
		"tells_per_1000_words", 40.0, "by_type", O("em_dash", int64(12)))
	d.Policy = &Policy{Name: "no_ai_sources", HoldOn: []string{"contradicted"}, HoldOnOrigin: []string{"rewrite"}}
	fresh := DefaultBudget()
	fresh.Fresh = true
	d.Budget = fresh
	res = run(t, h, d)
	if res.Pages[0].Origin != "rewrite" || res.Verdict != "hold" {
		t.Fatal(res.Pages[0].Origin, res.Verdict, head(deref(res.Pages[0].Capture.BodyText), 40))
	}
}

func TestEnrichersSayUncheckedWhenTheHostHasNothing(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, "https://hindutimes.example/clinics", PageOpts{})
	for _, f := range rec.Findings {
		if f.Check == "reputation" && f.Outcome != "unchecked" {
			t.Fatal(f.Outcome)
		}
	}
	if rec.Origin != "unchecked" {
		t.Fatal(rec.Origin)
	}
	rec2 := checkPage(t, h, "https://hindutimes.example/clinics", PageOpts{Methods: []string{"exact_passage", "figures"}})
	for _, f := range rec2.Findings {
		if f.Check == "reputation" {
			t.Fatal("reputation ran")
		}
	}
	if rec2.Reputation != "not_requested" {
		t.Fatal(rec2.Reputation)
	}
}

// ---------------------------------------------------------------- urls, store, redaction, policy maths

func TestCanonicalStripsTrackingAndNormalisesHostButKeepsMeaningfulQuery(t *testing.T) {
	if a := Canonical("HTTPS://WWW.Example.com:443/a/b/?utm_source=x&id=7&fbclid=y#frag"); a != "https://www.example.com/a/b/?id=7" {
		t.Fatal(a)
	}
	if Canonical("http://example.com") != "http://example.com/" || Canonical("not a url at all") != "not a url at all" ||
		!SamePage("https://x.com/p?utm_medium=a", "https://x.com/p") {
		t.Fatal("canonical")
	}
}

func TestRegisteredDomainHandlesSecondLevelSuffixes(t *testing.T) {
	if RegisteredDomain("www.bbc.co.uk") != "bbc.co.uk" || RegisteredDomain("www.wsj.com") != "wsj.com" ||
		RegisteredDomain("news.example.com.au") != "example.com.au" {
		t.Fatal("domains")
	}
}

func TestGoogleWrappersAreRecognisedAndOpenedOffline(t *testing.T) {
	if !IsWrapper("https://news.google.com/rss/articles/CBMi") || !IsWrapper("https://www.google.com/url?q=https://example.com/x&sa=D") ||
		Unwrap("https://www.google.com/url?q=https://example.com/x&sa=D") != "https://example.com/x" ||
		Unwrap("https://example.com/plain") != "" || IsWrapper("https://example.com/plain") {
		t.Fatal("wrappers")
	}
}

func TestFetchGuardRefusesPrivateAndOddTargetsWithoutResolving(t *testing.T) {
	for _, u := range []string{"http://127.0.0.1/x", "http://10.0.0.5/x", "http://localhost/x", "ftp://example.com/x", "file:///etc/passwd"} {
		if ok, _ := FetchAllowed(bg, u, false); ok {
			t.Fatal(u)
		}
	}
	if ok, why := FetchAllowed(bg, "https://example.com/x", false); !ok || why != "" {
		t.Fatal(why)
	}
}

func TestPathChangedTellsHomeFromOtherFromSame(t *testing.T) {
	if PathChanged("https://x.com/news/story-1", "https://x.com/") != "home" || PathChanged("https://x.com/news/story-1", "https://x.com/news/story-2") != "other" ||
		PathChanged("https://x.com/news/story-1", "https://x.com/news/story-1?utm_source=a") != "" || PathChanged("https://x.com/news/story-1", "") != "" {
		t.Fatal("path_changed")
	}
}

func mkCap(canon, method, quality, fetched string, status *int, errS string, retry bool) *Capture {
	c := &Capture{URL: canon, CanonicalURL: canon, Method: method, FetchedAt: fetched, Quality: quality, Status: status, Retryable: retry}
	if errS != "" {
		c.Error = &errS
	}
	return c
}

func TestMemoryStoreLatestCaptureRespectsUsabilityAndAge(t *testing.T) {
	st := NewMemoryStore()
	st.AddCapture(bg, mkCap("https://x/1", "direct", "missing", "2026-10-25T10:00:00Z", ip(200), "", false))
	if c, _ := st.LatestCapture(bg, "https://x/1", 30*24*time.Hour, true); c != nil {
		t.Fatal("unusable returned")
	}
	st.AddCapture(bg, mkCap("https://x/1", "direct", "usable", "2020-01-01T00:00:00Z", ip(200), "", false))
	if c, _ := st.LatestCapture(bg, "https://x/1", 30*24*time.Hour, true); c != nil {
		t.Fatal("old returned")
	}
	c := mkCap("https://x/1", "direct", "usable", nowISO(), ip(200), "", false)
	st.AddCapture(bg, c)
	if got, _ := st.LatestCapture(bg, "https://x/1", 30*24*time.Hour, true); got == nil || *got.ID != *c.ID {
		t.Fatal("latest")
	}
}

func TestMemoryStoreRecentFailuresOnlyCountLastingRefusals(t *testing.T) {
	st := NewMemoryStore()
	now := nowISO()
	st.AddCapture(bg, mkCap("https://x/2", "direct", "missing", now, ip(403), "HTTP 403", false))
	st.AddCapture(bg, mkCap("https://x/2", "firecrawl", "missing", now, nil, "timeout", true))
	st.AddCapture(bg, mkCap("https://x/2", "stored", "missing", now, nil, "no stored text", false))
	if f, _ := st.RecentFailures(bg, "https://x/2", 7); !reflect.DeepEqual(f, map[string]string{"direct": "HTTP 403"}) {
		t.Fatal(f)
	}
}

func TestMemoryStoreRunsAreWrittenOnce(t *testing.T) {
	st := NewMemoryStore()
	rid, _ := st.StartRun(bg, O("site", "t", "caller", "t", "document_ref", "d", "trigger_kind", "cli"))
	if err := st.FinishRun(bg, rid, O("verdict", "pass")); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishRun(bg, rid, O("verdict", "hold")); err == nil {
		t.Fatal("second finish allowed")
	}
}

func TestMemoryStoreFindCheckMatchesClaimCaptureAndVersions(t *testing.T) {
	st := NewMemoryStore()
	five, six := int64(5), int64(6)
	st.AddCheck(bg, O("run_id", int64(1), "ref", "a", "url", "u", "claim_hash", "h", "capture_id", &five, "versions_hash", "v1", "verdict", "verified", "findings", []any{}))
	if r, _ := st.FindCheck(bg, "h", &five, "v1"); r == nil || r.Get("verdict") != "verified" {
		t.Fatal("find")
	}
	if r, _ := st.FindCheck(bg, "h", &five, "v2"); r != nil {
		t.Fatal("v2")
	}
	if r, _ := st.FindCheck(bg, "h", &six, "v1"); r != nil {
		t.Fatal("6")
	}
}

func TestRedactHidesEnvSecretsAndQueryTokens(t *testing.T) {
	t.Setenv("SOME_API_KEY", "abcdefghijklmnop")
	t.Setenv("OTHER_TOKEN", "zzzzzzzzzzzz")
	out := Redact("call to https://h/mcp?token=abc123xyz failed with abcdefghijklmnop and zzzzzzzzzzzz")
	if strings.Contains(out, "abcdefghijklmnop") || strings.Contains(out, "zzzzzzzzzzzz") || strings.Contains(out, "abc123xyz") ||
		strings.Count(out, "<redacted>") != 3 {
		t.Fatal(out)
	}
}

func TestDocumentVerdictFollowsThePolicy(t *testing.T) {
	strict, _ := defaultPolicy("customer_report_strict")
	v := func(p Policy, vs ...string) (string, []any) { a, _, r := DocumentVerdict(vs, p); return a, r }
	if a, _ := v(strict, "verified", "partial"); a != "pass" {
		t.Fatal(a)
	}
	if a, _ := v(strict, "verified", "unsupported"); a != "hold" {
		t.Fatal(a)
	}
	if a, _ := v(strict, "unchecked"); a != "hold" {
		t.Fatal(a)
	}
	adv := Policy{Name: "a", HoldOn: []string{"contradicted"}}
	if a, _ := v(adv, "unsupported", "unchecked"); a != "pass_with_unchecked" {
		t.Fatal(a)
	}
	half := 0.5
	share := Policy{Name: "s", HoldOn: []string{}, MinVerifiedShare: &half}
	a, r := v(share, "verified", "partial", "partial")
	if a != "hold" || !strings.Contains(PyJSON(r), "verified share 1/3 below 50%") {
		t.Fatal(a, r)
	}
}

func TestResolvePolicyPrefersTheStoreThenTheDefaultsThenFails(t *testing.T) {
	st := NewMemoryStore()
	st.Policies["tenant_strict"] = O("hold_on", []any{"unsupported"}, "unchecked_holds", false, "methods", []any{"exact_passage", "figures"})
	p, err := ResolvePolicy(bg, "tenant_strict", st)
	if err != nil || p.Name != "tenant_strict" || !reflect.DeepEqual(p.Methods, []string{"exact_passage", "figures"}) || p.UncheckedHolds {
		t.Fatal(p, err)
	}
	if p, _ := ResolvePolicy(bg, "interactive_advisory", st); !reflect.DeepEqual(p.HoldOn, []string{"contradicted"}) {
		t.Fatal(p)
	}
	if _, err := ResolvePolicy(bg, "no_such_policy", st); err == nil {
		t.Fatal("no error")
	}
}
