package sourcecheck

// tests/sourcecheck/conftest.py: the same fixture pages (read from tests/sourcecheck/pages) and fake host.

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

var bg = context.Background()

func page(t testing.TB, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "tests", "sourcecheck", "pages", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const (
	articleURL   = "https://healthwire.example/oviva-raises-funding?utm_source=newsletter"
	articleCanon = "https://healthwire.example/oviva-raises-funding"
)

const markdownPage = `# Oviva raises funding for GLP-1 programme

By Jane Reporter, 12 March 2026

Oviva, the digital weight-management company, said on Thursday that it had raised 60 million euros to extend its GLP-1 programme to the United Kingdom and Germany. The round was led by Sofina.

The company said the programme had treated 25,000 patients since 2024 and that patients lost 12 percent of their body weight on average after six months. Chief executive Kai Eberhardt said the money would fund 200 new hires.

Oviva works with the National Health Service in England, where it provides digital diabetes programmes. The NHS referred 40,000 people to such programmes last year, according to figures the company cited.

Analysts said the digital health market remained difficult. "Funding has become selective," said one investor who asked not to be named.

### Related stories

- [Noom cuts 300 jobs in restructuring](https://healthwire.example/a/1)
- [WeightWatchers files for bankruptcy protection](https://healthwire.example/a/2)

Advertisement

Sponsored: Lose 20 kilograms in 90 days with SlimFast Pro. 95 percent success rate.

Sign up for our newsletter
`

func htmlPage(t testing.TB, name string, status int, final string) FakePage {
	s := page(t, name)
	return FakePage{Status: status, HTML: &s, FinalURL: final}
}

// makeHost is conftest.make_host.
func makeHost(t testing.TB) *FakeHost {
	h := NewFakeHost()
	h.Articles[articleCanon] = &ArticleRef{ID: "art-1", URL: articleCanon, Title: sp("Oviva raises funding for GLP-1 programme"),
		Summary: sp("Oviva raised money."), MatchedBy: "uri"}
	h.Pages[articleURL] = htmlPage(t, "article_with_sidebar.html", 200, articleURL)
	h.Pages["https://healthwire.example/gone"] = htmlPage(t, "soft_404.html", 404, "")
	h.Pages["https://healthwire.example/soft"] = htmlPage(t, "soft_404.html", 200, "")
	h.Pages["https://ledger.example/exclusive"] = htmlPage(t, "paywall.html", 200, "")
	h.Pages["https://blocked.example/story"] = htmlPage(t, "bot_wall.html", 403, "")
	h.Pages["https://consent.example/story"] = htmlPage(t, "consent_wall.html", 200, "")
	h.Pages["https://hindutimes.example/clinics"] = htmlPage(t, "indian_units.html", 200, "")
	h.Pages["https://healthwire.example/rewritten"] = htmlPage(t, "rewritten_headline.html", 200, "")
	h.Pages["https://healthwire.example/old-path"] = htmlPage(t, "rewritten_headline.html", 200, "https://healthwire.example/")
	h.Pages["https://healthwire.example/moved"] = htmlPage(t, "rewritten_headline.html", 200, "https://healthwire.example/health/oviva-secures-60m")
	h.Pages["https://down.example/x"] = FakePage{Exception: &TransportError{"ConnectionError", "connection refused"}}
	md := markdownPage
	h.Pages["https://bd.example/md"] = FakePage{Status: 200, Markdown: &md}
	return h
}

func checkPage(t testing.TB, h Host, url string, o PageOpts) *PageRecord {
	t.Helper()
	rec, err := CheckPage(bg, url, h, o)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func outcomes(r CitationResult) map[string]string {
	m := map[string]string{}
	for _, f := range r.Findings {
		m[f.Check] = f.Outcome
	}
	return m
}

func findingOf(r CitationResult, check string) Finding {
	for _, f := range r.Findings {
		if f.Check == check {
			return f
		}
	}
	return Finding{}
}

func cite(url, claim string, quote, title *string) Citation {
	return Citation{Ref: "A1", URL: url, ClaimText: claim, PrintedTitle: title, Quote: quote}
}

var ovivaTitle = sp("Oviva raises funding for GLP-1 programme")

func check(h Host, c Citation, rec *PageRecord, openWeb bool) CitationResult {
	return CheckCitation(bg, c, rec, h, openWeb, nil, nil)
}

func evList(f Finding, k string) []*Obj {
	l, _ := f.Evidence.Get(k).([]any)
	var out []*Obj
	for _, x := range l {
		out = append(out, x.(*Obj))
	}
	return out
}
