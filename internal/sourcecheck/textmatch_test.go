package sourcecheck

// tests/sourcecheck/test_textmatch.py

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestFindPassageTiers(t *testing.T) {
	text := "Oviva said it had raised\n60 million euros to extend its [GLP-1](https://x) programme.\n"
	if p := FindPassage(text, "it had raised\n60 million euros", nil); p == nil || p.Match != "exact" {
		t.Fatalf("exact: %+v", p)
	}
	if p := FindPassage(text, "it had raised 60 million euros", nil); p == nil || p.Match != "whitespace" {
		t.Fatalf("whitespace: %+v", p)
	}
	p := FindPassage(text, "extend its GLP-1 programme", nil)
	if p == nil || p.Match != "markdown" || p.Quote != "extend its [GLP-1](https://x) programme" {
		t.Fatalf("markdown: %+v", p)
	}
	if p := FindPassage(text, "Oviva said it had RAISED 60 million", nil); p != nil {
		t.Fatalf("case: %+v", p)
	}
	if p := FindPassage("Oviva said “it had raised 60 million euros” today.", `Oviva said "it had raised 60 million euros"`, nil); p == nil || p.Match != "typographic" {
		t.Fatalf("typographic: %+v", p)
	}
	if FindPassage(text, "raised 70 million euros to extend", nil) != nil || FindPassage(text, "too short", nil) != nil {
		t.Fatal("false hit")
	}
}

func TestFindPassageSkipPrefersALaterOccurrence(t *testing.T) {
	text := "Headline about Oviva funding round\n\nBody: the headline about Oviva funding round was repeated here.\n"
	hit := FindPassage(text, "headline about Oviva funding round", func(p Passage) bool { return p.Start == 0 })
	if hit == nil || hit.Start <= 0 {
		t.Fatalf("%+v", hit)
	}
}

func TestFiguresAndValues(t *testing.T) {
	figs := FiguresIn("Oviva raised 60 million euros, treated 25,000 patients and 12 percent lost weight, up 30-40% [A3].")
	kinds := map[string]string{}
	for _, f := range figs {
		kinds[f.Raw] = f.Kind
	}
	if kinds["60 million"] != "n" || kinds["25,000"] == "" || kinds["12 percent"] != "pct" {
		t.Fatalf("%v", kinds)
	}
	hasRange := false
	for _, k := range kinds {
		hasRange = hasRange || strings.HasPrefix(k, "range_")
	}
	if !hasRange {
		t.Fatalf("no range: %v", kinds)
	}
	pool := ValuesIn("The company raised €60m and treated 25,000 patients; four in five lost 12% of weight, 30% to 40% more.")
	for _, f := range []Figure{{Value: 60e6, Kind: "n"}, {Value: 25000, Kind: "n"}, {Value: 80, Kind: "pct"}, {Lo: 30, Hi: 40, Kind: "range_pct"}} {
		if !ValueSupported(f, pool) {
			t.Errorf("not supported: %+v (%v)", f, pool)
		}
	}
	if ValueSupported(Figure{Value: 90e6, Kind: "n"}, pool) {
		t.Error("90m supported")
	}
}

func TestIndianUnitsAndYearsExempt(t *testing.T) {
	pool := ValuesIn("Rs 9 lakh for ten clinics serving 1.2 lakh residents, finishing by March 2027.")
	if !ValueSupported(Figure{Value: 900000, Kind: "n"}, pool) || !ValueSupported(Figure{Value: 120000, Kind: "n"}, pool) {
		t.Fatalf("%v", pool)
	}
	if f := FiguresIn("Construction finishes in 2027."); len(f) != 0 {
		t.Fatal(f)
	}
	if f := FiguresIn("Three clinics opened."); len(f) != 0 {
		t.Fatal(f)
	}
}

func TestNames(t *testing.T) {
	names := NamesIn("Chief executive Kai Eberhardt said Oviva and the NHS would hire 200 people in March.")
	for _, n := range []string{"Kai Eberhardt", "Oviva", "NHS"} {
		if !contains(names, n) {
			t.Errorf("missing %s in %v", n, names)
		}
	}
	if contains(names, "Chief") || contains(names, "March") {
		t.Errorf("%v", names)
	}
	body := Fold("Oviva's chief executive Kai Eberhardt told the NHS conference about Indian expansion.")
	if !NameSupported("Kai Eberhardt", body) || !NameSupported("India", body) || NameSupported("Sofina", body) {
		t.Fatal("name support")
	}
}

func TestDatesAndRelativeTimes(t *testing.T) {
	ds := DatesIn("The study was published on 10 September 2024 and updated in March 2026.")
	var sep, mar *DateIn
	for i := range ds {
		if strings.Contains(ds[i].Raw, "September") {
			sep = &ds[i]
		}
		if strings.Contains(ds[i].Raw, "March 2026") {
			mar = &ds[i]
		}
	}
	if sep == nil || mar == nil {
		t.Fatalf("%+v", ds)
	}
	body := "Published September 10, 2024. A March 2026 update followed."
	if !DateSupported(sep.Date, sep.HasDay, sep.Raw, body) || !DateSupported(mar.Date, mar.HasDay, mar.Raw, body) {
		t.Fatal("not supported")
	}
	if DateSupported(sep.Date, sep.HasDay, sep.Raw, "Published 12 September 2024.") {
		t.Fatal("wrong day supported")
	}
	if got := RelativeTimes("Earlier today the company said this week was busy."); !reflect.DeepEqual(got, []string{"Earlier today", "this week"}) {
		t.Fatal(got)
	}
}

func TestTitles(t *testing.T) {
	if o := TitleOutcome(TitleSimilarity("Oviva raises funding for GLP-1 programme", "Oviva raises funding for GLP-1 programme | Health Wire")); o != "match" {
		t.Fatal(o)
	}
	if o := TitleOutcome(TitleSimilarity("Oviva raises funding for GLP-1 programme", "Oviva secures €60m as investors back digital obesity care · Health Wire")); o != "partial" && o != "mismatch" {
		t.Fatal(o)
	}
	if o := TitleOutcome(TitleSimilarity("Noom cuts 300 jobs", "Oviva raises funding for GLP-1 programme")); o != "mismatch" {
		t.Fatal(o)
	}
}

func TestLinkOnlyLines(t *testing.T) {
	if !IsLinkOnlyLine("- [Noom cuts 300 jobs](https://x/a/1)") || !IsLinkOnlyLine("### [Story](https://x) | [Other](https://y)") {
		t.Fatal("link lines")
	}
	if IsLinkOnlyLine("Oviva said [in a statement](https://x) that it raised money.") {
		t.Fatal("prose")
	}
	if r := LinkOnlyRanges("text\n- [a](https://x)\nmore text"); !reflect.DeepEqual(r, []Span{{5, 21}}) {
		t.Fatal(r)
	}
}

func TestChunksAndRanking(t *testing.T) {
	var paras []string
	for i := 0; i < 12; i++ {
		w := "weather "
		if i == 7 {
			w = "funding "
		}
		paras = append(paras, "Paragraph "+strconv.Itoa(i)+" about "+strings.Repeat(w, 50))
	}
	chunks := ChunksOf(strings.Join(paras, "\n\n"), 600)
	if len(chunks) <= 3 {
		t.Fatal(len(chunks))
	}
	for _, c := range chunks {
		if runeLen(c) > 600 {
			t.Fatal("chunk too long")
		}
	}
	if r := RankChunks("Oviva funding round", chunks, 2); !strings.Contains(r[0].Text, "funding") {
		t.Fatal(r)
	}
}

func TestReportingDatesAndPublicationDate(t *testing.T) {
	want := time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC)
	if d := PublishedDate("2026-09-17 10:00:00+00"); d == nil || !d.Equal(want) {
		t.Fatal(d)
	}
	if d := PublishedDate("Wed, 17 Sep 2026 10:00:00 GMT"); d == nil || !sameDay(*d, want) {
		t.Fatal(d)
	}
	s := "Microsoft's AI chief warned of risks, in a statement reported on September 17 that referenced Anthropic."
	if !IsReportingDate(s, "September 17") || IsReportingDate("The attack happened on September 17.", "September 17") {
		t.Fatal("reporting date")
	}
}

func TestDatesBeforePunctuationAndWithoutAYear(t *testing.T) {
	var raws []string
	for _, d := range DatesIn("D3 Security announced Morpheus 2 on 17 September. Torq shipped on 14 September, positioning it well; " +
		"a study from September 2024 and one dated Sep. 3, 2026 followed.") {
		raws = append(raws, d.Raw)
	}
	for _, w := range []string{"17 September", "14 September", "September 2024", "Sep. 3, 2026"} {
		if !contains(raws, w) {
			t.Errorf("missing %q in %q", w, raws)
		}
	}
	if f := FiguresIn("D3 Security announced Morpheus 2 on 17 September."); len(f) != 0 {
		t.Fatal(f)
	}
	if !IsReportingDate("D3 Security announced Morpheus 2 on 17 September.", "17 September") ||
		!IsReportingDate("Torq shipped Auto Triage on 14 September, positioning it well.", "14 September") {
		t.Fatal("reporting")
	}
}

func TestReportingVerbWindowAllowsDotsAndLongObjects(t *testing.T) {
	for s, raw := range map[string]string{
		"Kai Security announced Thomas N. joined as VP Product Marketing on 18 September.":       "18 September",
		"Vigilbase announced Daniel Kabucho joined as Head of Sales for Africa on 14 September.": "14 September",
		"System Two announced Nightwatch for detections.ai Enterprise on 15 September.":          "15 September",
	} {
		if !IsReportingDate(s, raw) {
			t.Error(s)
		}
	}
}

func TestContentTermsMissingListsSubstitutedSpecifics(t *testing.T) {
	body := Fold("The flaw matters for aerospace, automotive and non-profits, officials said, calling it a matter of national development.")
	missing := ContentTermsMissing("The flaw matters for aerospace, automotive and transportation, a matter of national security.", body)
	if !contains(missing, "transportation") || contains(missing, "aerospace") {
		t.Fatal(missing)
	}
}

func TestUnicodeWordBoundary(t *testing.T) {
	// Python's \b sees é as a word character: "Vallée" is not the capitalised word "Vall".
	if n := NamesIn("Jacques Vallée met Hynek in Paris."); contains(n, "Vall") || !contains(n, "Hynek") {
		t.Fatal(n)
	}
}

func TestMonthYearDatesKeepTheirYear(t *testing.T) {
	// go-dateparser moved "February 2014" to 2012 when today was the 29th
	for s, want := range map[string]string{"February 2014": "2014-02-01", "Feb 2015": "2015-02-01", "April 2014": "2014-04-01"} {
		if d := ParseDate(s); d == nil || d.Format(time.DateOnly) != want {
			t.Errorf("%s: %v", s, d)
		}
	}
}
