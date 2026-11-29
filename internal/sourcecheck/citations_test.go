package sourcecheck

// tests/sourcecheck/test_citations.py

import (
	"strings"
	"testing"
)

func TestQuoteInBodyIsVerified(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, articleURL, PageOpts{})
	res := check(h, cite(articleURL, "Oviva raised 60 million euros.", sp("it had raised 60 million euros to extend its GLP-1 programme"), ovivaTitle), rec, false)
	o := outcomes(res)
	if res.Verdict != "verified" || o["passage"] != "found" || o["title"] != "match" || len(o) != 4 || o["paraphrase"] != "not_requested" {
		t.Fatalf("%s %v %s", res.Verdict, o, res.Why)
	}
}

func TestDatapointsAloneArePartialNeverVerified(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, articleURL, PageOpts{})
	res := check(h, cite(articleURL, "Oviva raised 60 million euros and has treated 25,000 patients, chief executive Kai Eberhardt said.", nil, ovivaTitle), rec, false)
	if outcomes(res)["datapoints"] != "all_found" || res.Verdict != "partial" || !strings.Contains(res.Why, "no quote") {
		t.Fatalf("%s %v %s %s", res.Verdict, outcomes(res), res.Why, findingOf(res, "datapoints").Why)
	}
	res = check(h, cite(articleURL, "Oviva denied it had raised 60 million euros for 25,000 patients.", nil, ovivaTitle), rec, false)
	if res.Verdict != "partial" {
		t.Fatal(res.Verdict, res.Why)
	}
}

func TestInventedFigureIsUnsupported(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, articleURL, PageOpts{})
	res := check(h, cite(articleURL, "Oviva raised 90 million euros and treated 300,000 patients.", nil, ovivaTitle), rec, false)
	if res.Verdict != "unsupported" || !strings.Contains(res.Why, "90 million") {
		t.Fatal(res.Verdict, res.Why)
	}
}

func TestAnInventedFigureBesideTrueOnesIsUnsupported(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, articleURL, PageOpts{})
	res := check(h, cite(articleURL, "Oviva raised 60 million euros and will hire 900 people.", nil, ovivaTitle), rec, false)
	if outcomes(res)["datapoints"] != "some_found" || res.Verdict != "unsupported" || !strings.Contains(res.Why, "900") {
		t.Fatal(res.Verdict, res.Why)
	}
}

func TestAMissingNameBesideTrueFiguresIsPartial(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, articleURL, PageOpts{})
	res := check(h, cite(articleURL, "Oviva raised 60 million euros in a round led by Sofina and Blackstone.", nil, ovivaTitle), rec, false)
	if outcomes(res)["datapoints"] != "some_found" || res.Verdict != "partial" || !strings.Contains(res.Why, "Blackstone") {
		t.Fatal(res.Verdict, res.Why)
	}
}

func TestFigureOnlyInAnAdvertDoesNotGround(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, "https://bd.example/md", PageOpts{})
	res := check(h, Citation{Ref: "A2", URL: "https://bd.example/md", ClaimText: "The programme has a 95 percent success rate.",
		Quote: sp("95 percent success rate")}, rec, true)
	if outcomes(res)["passage"] != "found_in_furniture" || res.Verdict != "unsupported" {
		t.Fatal(outcomes(res), res.Verdict)
	}
	res = check(h, Citation{Ref: "A3", URL: "https://bd.example/md", ClaimText: "Noom cut 300 jobs.",
		Quote: sp("Noom cuts 300 jobs in restructuring")}, rec, true)
	if outcomes(res)["passage"] != "found_in_links" || res.Verdict != "unsupported" {
		t.Fatal(outcomes(res), res.Verdict)
	}
}

func TestHeadlineIsNotEvidence(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, "https://bd.example/md", PageOpts{})
	res := check(h, Citation{Ref: "A4", URL: "https://bd.example/md", ClaimText: "Oviva raised funding.",
		Quote: sp("Oviva raises funding for GLP-1 programme")}, rec, true)
	if outcomes(res)["passage"] != "found_in_title" || res.Verdict != "unsupported" {
		t.Fatal(outcomes(res), res.Verdict)
	}
}

func TestATitleThatBelongsToNeitherPageNorRecordFails(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, articleURL, PageOpts{})
	res := check(h, Citation{Ref: "A5", URL: articleURL, ClaimText: "Oviva raised 60 million euros.",
		PrintedTitle: sp("Noom cuts 300 jobs in restructuring"), Quote: sp("it had raised 60 million euros to extend")}, rec, false)
	if outcomes(res)["title"] != "mismatch" || res.Verdict != "unsupported" {
		t.Fatal(outcomes(res), res.Verdict)
	}
}

func TestTheStoredTitleCountsWhenThePublisherRewroteTheHeadline(t *testing.T) {
	h := makeHost(t)
	url := "https://healthwire.example/rewritten"
	h.Articles[url] = &ArticleRef{ID: "art-3", URL: url, Title: ovivaTitle}
	rec := checkPage(t, h, url, PageOpts{})
	res := check(h, Citation{Ref: "A5b", URL: url, ClaimText: "Oviva raised 60 million euros.", PrintedTitle: ovivaTitle,
		Quote: sp("raised 60 million euros in a funding round led by Sofina")}, rec, false)
	if outcomes(res)["title"] != "match" || res.Verdict != "verified" {
		t.Fatal(outcomes(res), res.Verdict, res.Why)
	}
}

func TestIndianUnitsMatch(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, "https://hindutimes.example/clinics", PageOpts{})
	res := check(h, Citation{Ref: "A6", URL: "https://hindutimes.example/clinics",
		ClaimText: "The state allotted 900,000 rupees for clinics serving 120,000 residents."}, rec, true)
	if outcomes(res)["datapoints"] != "all_found" || res.Verdict != "partial" {
		t.Fatal(outcomes(res), res.Verdict, findingOf(res, "datapoints").Why)
	}
	res = check(h, Citation{Ref: "A6b", URL: "https://hindutimes.example/clinics", ClaimText: "Rs 9 lakh was allotted.",
		Quote: sp("allotted Rs 9 lakh for ten rural clinics")}, rec, true)
	if res.Verdict != "verified" {
		t.Fatal(res.Verdict, res.Why)
	}
}

func TestDeadPageIsUnreachable(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, "https://healthwire.example/gone", PageOpts{})
	if res := check(h, cite("https://healthwire.example/gone", "Anything at all.", nil, ovivaTitle), rec, false); res.Verdict != "unreachable" {
		t.Fatal(res.Verdict)
	}
}

func TestUnknownURLUnderStrictPolicyIsUnchecked(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, "https://hindutimes.example/clinics", PageOpts{})
	res := check(h, Citation{Ref: "A7", URL: "https://hindutimes.example/clinics", ClaimText: "Rs 9 lakh was allotted.",
		Quote: sp("allotted Rs 9 lakh for ten rural clinics")}, rec, false)
	if res.Verdict != "unchecked" || !strings.Contains(res.Why, "not one of our articles") {
		t.Fatal(res.Verdict, res.Why)
	}
}

func TestAMonthNotInTheArticleIsUnsupportedEvenIfItIsThePublicationMonth(t *testing.T) {
	h := makeHost(t)
	url := "https://healthwire.example/rewritten"
	h.Articles[url] = &ArticleRef{ID: "art-2", URL: url, Title: sp("Oviva secures €60m as investors back digital obesity care"),
		Published: sp("2026-03-12 09:00:00")}
	rec := checkPage(t, h, url, PageOpts{})
	res := check(h, Citation{Ref: "A9", URL: url, ClaimText: "Oviva raised 60 million euros in March 2026."}, rec, false)
	if res.Verdict != "unsupported" || !strings.Contains(res.Why, "March 2026") {
		t.Fatal(res.Verdict, res.Why)
	}
}

func TestAShortLinkLabelIsNotATitleMismatch(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, articleURL, PageOpts{})
	res := check(h, Citation{Ref: "A10", URL: articleURL, ClaimText: "Oviva raised 60 million euros.", PrintedTitle: sp("Health Wire"),
		Quote: sp("it had raised 60 million euros to extend")}, rec, false)
	if outcomes(res)["title"] != "label" || res.Verdict != "verified" {
		t.Fatal(outcomes(res), res.Verdict)
	}
}

func TestTheOutletsOwnNameIsAttributionNotAMissingDatapoint(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, articleURL, PageOpts{})
	res := check(h, Citation{Ref: "A11", URL: articleURL, PrintedTitle: sp("Health Wire"),
		ClaimText: "Oviva raised 60 million euros to extend its programme, Health Wire reported."}, rec, false)
	d := findingOf(res, "datapoints")
	if d.Outcome != "all_found" {
		t.Fatal(d.Outcome, d.Why)
	}
	ok := false
	for _, x := range evList(d, "found") {
		ok = ok || x.Get("via") == "attribution"
	}
	if !ok {
		t.Fatal(PyJSON(d.Evidence))
	}
}

func TestSameInputSameVerdictEveryTime(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, articleURL, PageOpts{})
	c := cite(articleURL, "Oviva raised 60 million euros and will hire 900 people.", nil, ovivaTitle)
	first := check(h, c, rec, false)
	for i := 0; i < 5; i++ {
		again := check(h, c, rec, false)
		if again.Verdict != first.Verdict || PyJSON(findingsPy(again.Findings)) != PyJSON(findingsPy(first.Findings)) {
			t.Fatal("not reproducible")
		}
	}
}

const ciqcRow = "| • **[CIQC](https://ciqc.berkeley.edu/)** (UC Berkeley) | _Renewed (~$30M)_ |"

func methodsOf(cs []*Capture) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Method)
	}
	return out
}

func TestQuoteInStoredTextCountsEvenWhenTheLiveExtractionDroppedIt(t *testing.T) {
	h := makeHost(t)
	h.Texts["art-1"] = strings.Replace(markdownPage, "Oviva, the digital weight-management company, said on Thursday that it had raised 60 million euros to extend its GLP-1 programme to the United Kingdom and Germany.", "", 1) + "\n" + ciqcRow + "\n"
	rec := checkPage(t, h, articleURL, PageOpts{})
	if rec.Capture.Method != "stored" || rec.Liveness != "live" || strings.Join(methodsOf(rec.Attempts), ",") != "stored,direct" {
		t.Fatal(rec.Capture.Method, rec.Liveness, methodsOf(rec.Attempts))
	}
	a := check(h, Citation{Ref: "A", URL: articleURL, ClaimText: "NSF renewed CIQC with about $30 million.", Quote: sp("(UC Berkeley) | _Renewed (~$30M)_")}, rec, false)
	pa := findingOf(a, "passage")
	if a.Verdict != "verified" || pa.Evidence.Get("text_source") != "record" || pa.Evidence.Get("capture_id") != *rec.Capture.ID {
		t.Fatal(a.Verdict, a.Why, PyJSON(pa.Evidence))
	}
	b := check(h, Citation{Ref: "B", URL: articleURL, ClaimText: "Oviva raised 60 million euros.", Quote: sp("it had raised 60 million euros to extend")}, rec, false)
	if b.Verdict != "verified" || findingOf(b, "passage").Evidence.Get("text_source") != "live:direct" {
		t.Fatal(b.Verdict, PyJSON(findingOf(b, "passage").Evidence))
	}
	c := check(h, Citation{Ref: "C", URL: articleURL, ClaimText: "Oviva raised 90 million euros.", Quote: sp("it had raised 90 million euros to extend")}, rec, false)
	if c.Verdict != "unsupported" || len(findingOf(c, "passage").Evidence.Get("captures_searched").([]any)) != 2 {
		t.Fatal(c.Verdict)
	}
}

func TestReusedLiveCaptureDoesNotDisplaceTheStoredRecord(t *testing.T) {
	h := makeHost(t)
	h.Texts["art-1"] = markdownPage + "\n" + ciqcRow + "\n"
	checkPage(t, h, articleURL, PageOpts{})
	ms := h.Store().(*MemoryStore)
	direct := func() int {
		n := 0
		for _, c := range ms.Captures {
			if c.Method == "direct" {
				n++
			}
		}
		return n
	}
	n := direct()
	rec2 := checkPage(t, h, articleURL, PageOpts{})
	if !rec2.FromCache || rec2.Liveness != "live" || rec2.Capture.Method != "stored" || strings.Join(methodsOf(rec2.Attempts), ",") != "stored,direct" {
		t.Fatal(rec2.FromCache, rec2.Liveness, rec2.Capture.Method, methodsOf(rec2.Attempts))
	}
	if direct() != n {
		t.Fatal("new fetch")
	}
	a := check(h, Citation{Ref: "A", URL: articleURL, ClaimText: "NSF renewed CIQC.", Quote: sp("(UC Berkeley) | _Renewed (~$30M)_")}, rec2, false)
	if a.Verdict != "verified" || findingOf(a, "passage").Evidence.Get("text_source") != "record" {
		t.Fatal(a.Verdict)
	}
}
