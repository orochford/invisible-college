package sourcecheck

// tests/sourcecheck/test_pages.py, test_extract.py, test_fetchers_routes.py and the extraction half of
// test_cli_and_extract_more.py

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestLiveArticleIsKnownLiveAndUsable(t *testing.T) {
	h := makeHost(t)
	rec := checkPage(t, h, articleURL, PageOpts{})
	if rec.CanonicalURL != articleCanon || rec.Identity != "known" || rec.ArticleID != "art-1" || rec.Liveness != "live" {
		t.Fatal(rec.CanonicalURL, rec.Identity, rec.ArticleID, rec.Liveness)
	}
	if rec.Quality != "usable" && rec.Quality != "short_usable" {
		t.Fatal(rec.Quality)
	}
	if !strings.HasPrefix(deref(rec.PageTitle), "Oviva raises funding") || rec.CaptureID == nil {
		t.Fatal(deref(rec.PageTitle))
	}
	if m := methodsOf(h.Store().(*MemoryStore).Captures); strings.Join(m, ",") != "stored,direct" {
		t.Fatal(m)
	}
}

func TestStoredTextIsUsedWhenUsable(t *testing.T) {
	h := makeHost(t)
	h.Texts["art-1"] = "Oviva raises funding for GLP-1 programme\n\n" + strings.Repeat("Oviva said it had raised 60 million euros. ", 60)
	rec := checkPage(t, h, articleURL, PageOpts{})
	if rec.Attempts[0].Method != "stored" || rec.Attempts[0].Quality != "usable" || rec.Liveness != "live" {
		t.Fatal(rec.Attempts[0].Quality, rec.Liveness)
	}
	if strings.Join(methodsOf(rec.Attempts), ",") != "stored,direct" {
		t.Fatal(methodsOf(rec.Attempts))
	}
}

func Test404IsDead(t *testing.T) {
	rec := checkPage(t, makeHost(t), "https://healthwire.example/gone", PageOpts{})
	if rec.Liveness != "dead" || rec.Identity != "unknown" || rec.Usable() {
		t.Fatal(rec.Liveness, rec.Identity)
	}
}

func TestSoft404(t *testing.T) {
	if l := checkPage(t, makeHost(t), "https://healthwire.example/soft", PageOpts{}).Liveness; l != "soft_404" {
		t.Fatal(l)
	}
}

func TestPaywallBotWallConsent(t *testing.T) {
	h := makeHost(t)
	if l := checkPage(t, h, "https://ledger.example/exclusive", PageOpts{}).Liveness; l != "paywall" {
		t.Fatal(l)
	}
	if l := checkPage(t, h, "https://blocked.example/story", PageOpts{}).Liveness; l != "blocked" {
		t.Fatal(l)
	}
	rec := checkPage(t, h, "https://consent.example/story", PageOpts{})
	if rec.Quality != "consent_page" || rec.Usable() {
		t.Fatal(rec.Quality)
	}
}

func TestRedirects(t *testing.T) {
	h := makeHost(t)
	if l := checkPage(t, h, "https://healthwire.example/old-path", PageOpts{}).Liveness; l != "redirect_home" {
		t.Fatal(l)
	}
	rec := checkPage(t, h, "https://healthwire.example/moved", PageOpts{})
	if rec.Liveness != "moved" || !strings.HasSuffix(deref(rec.FinalURL), "/health/oviva-secures-60m") {
		t.Fatal(rec.Liveness)
	}
}

func TestConnectionFailureIsUnreachableNotDead(t *testing.T) {
	rec := checkPage(t, makeHost(t), "https://down.example/x", PageOpts{})
	if rec.Liveness != "unreachable" || !strings.Contains(rec.Attempts[len(rec.Attempts)-1].errStr(), "connection refused") {
		t.Fatal(rec.Liveness)
	}
}

func TestSSRFGuardRefusesWithoutARequest(t *testing.T) {
	f := DirectFetcher{Transport: func(context.Context, string, float64, int) (Response, error) {
		t.Fatal("a request was made")
		return Response{}, nil
	}}
	cap := f.Fetch(bg, "http://127.0.0.1:8001/x", FetchOpts{Timeout: 1, MaxBytes: 100})
	if !strings.HasPrefix(cap.errStr(), "not fetched") || cap.Status != nil {
		t.Fatal(cap.errStr())
	}
	cap = f.Fetch(bg, "file:///etc/passwd", FetchOpts{Timeout: 1, MaxBytes: 100})
	if !strings.Contains(cap.errStr(), "scheme") {
		t.Fatal(cap.errStr())
	}
}

func TestCaptureIsReusedWithinTTL(t *testing.T) {
	h := makeHost(t)
	rec1 := checkPage(t, h, articleURL, PageOpts{})
	ms := h.Store().(*MemoryStore)
	n := len(ms.Captures)
	rec2 := checkPage(t, h, articleURL, PageOpts{})
	if !rec2.FromCache || *rec2.CaptureID != *rec1.CaptureID || len(ms.Captures) != n {
		t.Fatal(rec2.FromCache, len(ms.Captures), n)
	}
	fresh := true
	rec3 := checkPage(t, h, articleURL, PageOpts{Fresh: &fresh})
	if rec3.FromCache || len(ms.Captures) <= n {
		t.Fatal("fresh reused")
	}
}

func TestFetchBudgetSpentIsUnchecked(t *testing.T) {
	rec := checkPage(t, makeHost(t), "https://healthwire.example/soft", PageOpts{TakeFetch: func() bool { return false }})
	if rec.Liveness != "unchecked" {
		t.Fatal(rec.Liveness)
	}
	ok := false
	for _, a := range rec.Attempts {
		ok = ok || strings.HasPrefix(a.errStr(), "budget")
	}
	if !ok {
		t.Fatal("no budget attempt")
	}
}

func TestMarkdownRouteMarksRegions(t *testing.T) {
	rec := checkPage(t, makeHost(t), "https://bd.example/md", PageOpts{})
	if deref(rec.Capture.Extractor) != "markdown" || len(rec.Capture.Regions.Links) == 0 || len(rec.Capture.Regions.Furniture) == 0 {
		t.Fatal(deref(rec.Capture.Extractor))
	}
	if rec.Quality != "usable" && rec.Quality != "short_usable" {
		t.Fatal(rec.Quality)
	}
}

func TestBlueskyRouteReadsThePostTextAndAppliesOnlyToBsky(t *testing.T) {
	h := makeHost(t)
	url := "https://bsky.app/profile/huntbase.bsky.social/post/3mivn5ah5n32e"
	bsky := BlueskyFetcher{Transport: func(ctx context.Context, u string, timeout float64) (*Obj, error) {
		return O("status", int64(200), "thread", O("post", O("author", O("handle", "huntbase.bsky.social", "displayName", "Huntbase"),
			"record", O("text", "Nation state group TA416 changed attack approaches multiple times per campaign and stayed hidden for 600+ days."),
			"embed", O("external", O("title", "Huntbase blog", "description", "Persistent threat hunting."))))), nil
	}}
	if !bsky.Applies(url) || bsky.Applies("https://example.com/x") {
		t.Fatal("applies")
	}
	h.FetchersFn = func() []Fetcher { return []Fetcher{StoredFetcher{Host: h}, bsky} }
	rec := checkPage(t, h, url, PageOpts{})
	if rec.Capture.Method != "bluesky" || rec.Quality != "short_usable" || !strings.Contains(deref(rec.Capture.BodyText), "TA416") ||
		!strings.Contains(deref(rec.Capture.FullText), "Huntbase blog") || !strings.HasPrefix(deref(rec.PageTitle), "Huntbase:") {
		t.Fatal(rec.Capture.Method, rec.Quality)
	}
}

// ---------------------------------------------------------------- extract

func TestArticleExtractsBodyAndTitle(t *testing.T) {
	got := ExtractHTML(page(t, "article_with_sidebar.html"))
	if !strings.HasPrefix(deref(got.Title), "Oviva raises funding") || !strings.Contains(deref(got.Body), "60 million euros") ||
		strings.Contains(deref(got.Body), "SlimFast") {
		t.Fatalf("%q\n%q", deref(got.Title), deref(got.Body))
	}
	if q := Classify(deref(got.Body), deref(got.Title), "", 0); q != "short_usable" && q != "usable" {
		t.Fatal(q)
	}
}

func TestJunkPagesAreClassified(t *testing.T) {
	cl := func(s string) string { return Classify(s, "", "", 0) }
	if q := cl(deref(ExtractHTML(page(t, "consent_wall.html")).Full)); q != "consent_page" {
		t.Fatal(q)
	}
	if q := cl(deref(ExtractHTML(page(t, "bot_wall.html")).Full)); q != "placeholder" {
		t.Fatal(q)
	}
	if cl("Failed to fetch article content: HTTP 403") != "scrape_error" || Classify("A summary.", "", "A summary.", 0) != "missing" ||
		cl(strings.Repeat("x", 300)) != "short" || cl(strings.Repeat("Headline one\nHeadline two\nHeadline three\n", 60)) != "navigation_page" {
		t.Fatal("classes")
	}
}

func TestTitleMismatchClass(t *testing.T) {
	text := strings.Repeat("This long page talks about shipping containers and port logistics in detail. ", 20)
	if q := Classify(text, "Oviva raises funding for GLP-1 programme", "", 0); q != "title_mismatch" {
		t.Fatal(q)
	}
}

func TestMarkers(t *testing.T) {
	if BodyMarkers(deref(ExtractHTML(page(t, "paywall.html")).Full)).Paywall == "" ||
		BodyMarkers(deref(ExtractHTML(page(t, "bot_wall.html")).Full)).BotWall == "" ||
		BodyMarkers(deref(ExtractHTML(page(t, "soft_404.html")).Full)).NotFound == "" {
		t.Fatal("markers")
	}
}

func TestMarkdownRegionsBlankLinksTitleAndFurniture(t *testing.T) {
	body, reg := BodyFromMarkdown(markdownPage, "Oviva raises funding for GLP-1 programme")
	if len(reg.Title) == 0 || len(reg.Links) == 0 || len(reg.Furniture) == 0 {
		t.Fatal(reg)
	}
	if strings.Contains(body, "Noom cuts 300 jobs") || strings.Contains(body, "Advertisement") || !strings.Contains(body, "60 million euros") ||
		runeLen(body) != runeLen(markdownPage) {
		t.Fatal("body")
	}
}

func TestClassifyEdgeCases(t *testing.T) {
	prose := "The company said it had raised money and would hire people in several cities. "
	p30 := strings.Repeat(prose, 30)
	if Classify(strings.Repeat("x", 70000), "", "", 0) != "possibly_truncated" || Classify(p30, "", "", 2000) != "possibly_truncated" ||
		Classify(p30, "Company raised money in several cities", "", 0) != "usable" ||
		Classify(p30, "Parliament votes on fisheries budget", "", 0) != "title_mismatch" ||
		Classify(p30, "", pyStrip(p30), 0) != "missing" ||
		Classify(strings.Repeat("Please enable JavaScript to view this page. ", 3), "", "", 0) != "placeholder" {
		t.Fatal("edge cases")
	}
}

func TestMarkRegionsFlagsFurnitureAndLoginWalls(t *testing.T) {
	text := "Headline here\n\nReal paragraph of the article that says things.\n\nAdvertisement\n\n" +
		"Sponsored: buy this product now for 95 percent off.\n\n- [Other story](https://x/a)\n\n" +
		"Agree & Join LinkedIn\nBy clicking Continue to join or sign in, you agree to LinkedIn's User Agreement\n"
	reg := MarkRegions(text, "Headline here")
	if len(reg.Title) != 1 || len(reg.Links) != 1 {
		t.Fatal(reg)
	}
	var furn []string
	for _, s := range reg.Furniture {
		furn = append(furn, rslice(text, s[0], s[1]))
	}
	for _, p := range []string{"Advertisement", "Sponsored", "Agree & Join", "By clicking Continue"} {
		ok := false
		for _, f := range furn {
			ok = ok || strings.HasPrefix(f, p)
		}
		if !ok {
			t.Fatal(p, furn)
		}
	}
}

func TestBodyMarkersDetectEachWall(t *testing.T) {
	if BodyMarkers("Checking your browser before accessing").BotWall == "" || BodyMarkers("Subscribe to continue reading this story").Paywall == "" ||
		BodyMarkers("The page you are looking for cannot be found").NotFound == "" ||
		BodyMarkers("A plain article about pricing with nothing special.") != (Markers{}) {
		t.Fatal("walls")
	}
}

func TestTellsScanReadsProseNotMarkup(t *testing.T) {
	md := "# **Big** headline\n\n| • **[CIQC](https://ciqc.berkeley.edu/)** (UC Berkeley) | _Renewed (~$30M)_ |\n|---|---|\n" +
		"- [Related story](https://x.example/a)\n> The lab said it would open in 2027. See https://x.example/b for details.\n" +
		"![logo](https://x.example/l.png)\n"
	prose := ProseForTells(md)
	for _, bad := range []string{"https://", "|", "**", "!["} {
		if strings.Contains(prose, bad) {
			t.Fatalf("%q in %q", bad, prose)
		}
	}
	for _, good := range []string{"CIQC (UC Berkeley) Renewed (~$30M)", "Related story", "The lab said it would open in 2027."} {
		if !strings.Contains(prose, good) {
			t.Fatalf("%q not in %q", good, prose)
		}
	}
	for _, k := range []string{"markdown_formatting", "excessive_bold", "curly_quotes", "foreign_script_artefact"} {
		if !MarkupTells[k] {
			t.Fatal(k)
		}
	}
}

// ---------------------------------------------------------------- routes

func callable(name string, fn func(ctx context.Context, url string) (CallResult, error)) CallableFetcher {
	return CallableFetcher{RouteName: name, Fn: fn}
}

func TestABlockedDirectFetchEscalatesToTheNextRoute(t *testing.T) {
	h := makeHost(t)
	var calls []string
	html := page(t, "article_with_sidebar.html")
	fc := callable("firecrawl", func(ctx context.Context, u string) (CallResult, error) {
		calls = append(calls, u)
		return CallResult{Status: ip(200), HTML: &html}, nil
	})
	h.FetchersFn = func() []Fetcher { return []Fetcher{StoredFetcher{Host: h}, h.Direct(), fc} }
	rec := checkPage(t, h, "https://blocked.example/story", PageOpts{})
	var live []string
	for _, a := range rec.Attempts {
		if a.Method != "stored" {
			live = append(live, a.Method)
		}
	}
	if strings.Join(calls, ",") != "https://blocked.example/story" || strings.Join(live, ",") != "direct,firecrawl" ||
		rec.Capture.Method != "firecrawl" || rec.Liveness != "live" || (rec.Quality != "usable" && rec.Quality != "short_usable") {
		t.Fatal(calls, live, rec.Liveness, rec.Quality)
	}
}

func TestA404StopsTheChain(t *testing.T) {
	h := makeHost(t)
	called := false
	fc := callable("firecrawl", func(ctx context.Context, u string) (CallResult, error) { called = true; return CallResult{}, nil })
	h.FetchersFn = func() []Fetcher { return []Fetcher{StoredFetcher{Host: h}, h.Direct(), fc} }
	if rec := checkPage(t, h, "https://healthwire.example/gone", PageOpts{}); called || rec.Liveness != "dead" {
		t.Fatal(called, rec.Liveness)
	}
}

func TestAnUnconfiguredRouteIsSkippedAndARefusedBudgetIsUnchecked(t *testing.T) {
	h := makeHost(t)
	h.DeniedProviders["brightdata_web"] = "daily budget spent"
	never := CallableFetcher{RouteName: "firecrawl", IsAvailable: func() bool { return false },
		Fn: func(ctx context.Context, u string) (CallResult, error) { t.Fatal("called"); return CallResult{}, nil }}
	bd := CallableFetcher{RouteName: "brightdata", Provider: "brightdata_web", Host: h,
		Fn: func(ctx context.Context, u string) (CallResult, error) {
			t.Fatal("budget should stop this")
			return CallResult{}, nil
		}}
	h.FetchersFn = func() []Fetcher { return []Fetcher{StoredFetcher{Host: h}, h.Direct(), never, bd} }
	rec := checkPage(t, h, "https://blocked.example/story", PageOpts{})
	found := false
	for _, a := range rec.Attempts {
		if a.Method == "firecrawl" {
			t.Fatal("firecrawl ran")
		}
		if a.Method == "brightdata" && a.Quality == "unchecked" && strings.HasPrefix(a.errStr(), "budget: daily budget") {
			found = true
		}
	}
	if !found {
		t.Fatal("no refused attempt")
	}
}

func TestARouteErrorAndAMarkdownRoute(t *testing.T) {
	h := makeHost(t)
	fc := callable("firecrawl", func(ctx context.Context, u string) (CallResult, error) {
		return CallResult{Error: "firecrawl returned no page", Retryable: true}, nil
	})
	md := "# Oviva raises funding\n\n" + strings.Repeat("Oviva said it had raised 60 million euros to extend its programme. ", 20)
	bd := callable("brightdata", func(ctx context.Context, u string) (CallResult, error) {
		return CallResult{Markdown: &md, Cap: 65000}, nil
	})
	h.FetchersFn = func() []Fetcher { return []Fetcher{StoredFetcher{Host: h}, h.Direct(), fc, bd} }
	rec := checkPage(t, h, "https://blocked.example/story", PageOpts{})
	var live []string
	for _, a := range rec.Attempts {
		if a.Method != "stored" {
			live = append(live, a.Method)
		}
	}
	if strings.Join(live, ",") != "direct,firecrawl,brightdata" || rec.Capture.Method != "brightdata" || deref(rec.Capture.Extractor) != "markdown" || !rec.Usable() {
		t.Fatal(live, rec.Capture.Method)
	}
}

func TestNextRouteRules(t *testing.T) {
	c := &Capture{Status: ip(403), Quality: "missing"}
	if !NextRouteMayHelp(c) {
		t.Fatal("403")
	}
	c.Status = ip(404)
	if NextRouteMayHelp(c) {
		t.Fatal("404")
	}
	c.Status, c.Quality = ip(200), "usable"
	if NextRouteMayHelp(c) {
		t.Fatal("usable")
	}
}

func TestTransportErrorNames(t *testing.T) {
	if n, _ := errName(context.DeadlineExceeded); n != "ReadTimeout" {
		t.Fatal(n)
	}
	if n, _ := errName(errors.New("x")); n != "TransportError" {
		t.Fatal(n)
	}
}
