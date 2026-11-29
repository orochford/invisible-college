package sourcecheck

// The checks (dixie/sourcecheck/checks.py), the citation verdict (citations.py) and the version registry. Every
// finding's why and evidence are built in Python's order and wording: they are stored, and a reused check is
// compared by its stored findings.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// CheckInfo is one registered check.
type CheckInfo struct {
	Name, Version, Layer, Description string
	Outcomes                          *Obj
}

func (c CheckInfo) version() string { return c.Name + "/" + c.Version }

func qualityOutcomes() *Obj {
	o := &Obj{}
	for _, q := range Qualities {
		o.Set(q, q)
	}
	return o
}

// Checks is the registry (REGISTRY), in definition order.
var Checks = []CheckInfo{
	{"identity", "1", "page", "Whether the URL is one of our articles, after redirect wrappers are opened and the URL is put in canonical form.", O(
		"known", "the canonical URL is an article we hold",
		"known_via_alias", "a stored alias or variant of the URL is an article we hold",
		"unknown", "no article of ours has this URL",
		"redirect_wrapper", "a Google News or google.com/url wrapper that could not be opened offline")},
	{"liveness", "2", "page", "Whether the page answers now, and whether the answer is the article. Paywall, blocked and unreachable are not dead: the link may open fine for a reader.", O(
		"live", "2xx and the page is an article", "dead", "404, 410, or 5xx twice",
		"soft_404", "200 but the page says the content is gone",
		"moved", "redirected to a different path", "redirect_home", "redirected to the site's front page",
		"paywall", "401/402/403/451 from a paywalled publisher, or a paywall marker in the page",
		"blocked", "a bot wall or a 429", "unreachable", "timeout, TLS or connection failure",
		"stored_only", "no fetch ran; only stored text was read")},
	{"quality", "1", "page", "What kind of text we hold for the page, and whether it may ground a passage. Only usable, short_usable and possibly_truncated may.", qualityOutcomes()},
	{"reputation", "1", "page", "What kind of outlet the page belongs to, from its Media Bias/Fact Check record through the saas trust service: factual reporting, bias, credibility, and the owner. About the source, not the sentence; it never changes a citation verdict. A policy may hold a document on it.", O(
		"pass", "high or very high factual reporting, or high credibility",
		"warn", "mixed factual reporting or medium credibility",
		"fail", "low or very low factual reporting, or low credibility",
		"neutral", "no Media Bias/Fact Check record for this outlet: not measured, never clean",
		"unchecked", "the trust service was not configured or did not answer",
		"not_requested", "the mbfc_reputation method is not enabled")},
	{"origin", "1", "page", "Whether the cited page itself reads as AI-written, by the house AI-tells rules over the article body: tells per thousand words, by type. About the source, not the sentence; never changes a citation verdict.", O(
		"clean", "no or almost no tells per thousand words", "acceptable", "a few tells per thousand words",
		"rewrite", "dense with tells: the page reads as AI-written",
		"unchecked", "no body text, or the detector is not installed", "not_requested", "the ai_tells method is not enabled")},
	{"title", "4", "citation", "Whether the title the output prints matches the page's own title. Publishers rewrite headlines, so partial is not a failure on its own.", O(
		"match", "same headline after folding and suffix removal", "partial", "related headline",
		"mismatch", "a different headline", "no_page_title", "the page gave no title",
		"no_printed_title", "the output printed no title for this source",
		"label", "the output printed a short label (an outlet name, 'source'), not a headline",
		"not_applicable", "a social post: the page title is the platform's, not a headline")},
	{"passage", "4", "citation", "Whether the quote the output attributes to the page is in the page's main body, as written: every character of every word, case included. Only a line break for a space, markup around the same words, or a typographic quote or dash for a straight one is forgiven. A hit only in the headline, a link list or outside the body is reported and does not ground. Whether a paraphrase is faithful is not this check's question.", O(
		"found", "exact text in the body, case included (match kind recorded: exact, whitespace, markdown, typographic)",
		"found_outside_body", "in the page but not in the article body",
		"found_in_title", "the quote is the headline", "found_in_links", "the quote is in a link list",
		"found_in_furniture", "the quote is in a furniture line (related, advertisement, share)",
		"not_found", "not in the page", "no_quote", "the citation carries no quote",
		"unchecked", "no usable page text")},
	{"datapoints", "10", "citation", "Whether every figure, name and date the sentence asserts is in the page's main body. Numbers are normalised on both sides; names may appear as a word form; dates match by day when the sentence gives one.", O(
		"all_found", "every datapoint is in the body", "some_found", "some are, some are not",
		"none_found", "none of them is", "no_datapoints", "the sentence asserts no checkable specific",
		"unchecked", "no usable page text")},
	{"paraphrase", "1", "citation", "A model's side reading, only when a policy enables a model method (``jev_paraphrase``). Says whether the body states the claim in other words, with the chunk and the probabilities recorded. Never part of the verdict: ``citations.verdict_for`` does not read it. For the reader and for routing by policy.", O(
		"supports", "the model reads a body chunk as stating the claim with its specifics",
		"contradicts", "the model reads a body chunk as giving a different account",
		"says_nothing", "the model finds no chunk that addresses the claim",
		"unchecked", "the model did not answer", "not_requested", "no model method is enabled by the policy")},
}

func checkVersion(name string) string {
	for _, c := range Checks {
		if c.Name == name {
			return c.version()
		}
	}
	return name + "/?"
}

func finding(check, outcome, why string, ev ...any) Finding {
	return Finding{Check: check, Version: checkVersion(check), Outcome: outcome, Why: why, Evidence: O(ev...), Cost: &Obj{}}
}

// VersionsHash is checks.versions_hash(methods=...).
func VersionsHash(methods []string) string {
	var parts []string
	for _, c := range Checks {
		parts = append(parts, c.version())
	}
	sort.Strings(parts)
	mv := MethodVersions(Enabled(methods))
	for i, k := range mv.Keys {
		parts = append(parts, k+"="+mv.Vals[i].(string))
	}
	h := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(h[:])
}

// AllVersions is checks.all_versions(methods).
func AllVersions(methods []string) *Obj {
	names := make([]string, 0, len(Checks))
	for _, c := range Checks {
		names = append(names, c.Name)
	}
	sort.Strings(names)
	o := &Obj{}
	for _, n := range names {
		o.Set(n, checkVersion(n))
	}
	mv := MethodVersions(Enabled(methods))
	for i, k := range mv.Keys {
		o.Set("method:"+k, mv.Vals[i])
	}
	return o
}

func strOrNone(p *string) string {
	if p == nil {
		return "None"
	}
	return *p
}

func idAny(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// pyStrAny is str(x) of an article id.
func pyStrAny(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return "None"
	}
	return fmt.Sprint(v)
}

// ---------------------------------------------------------------- page layer

func checkIdentity(rec *PageRecord, art *ArticleRef, wrapperUnopened bool) Finding {
	switch {
	case wrapperUnopened:
		return finding("identity", "redirect_wrapper", "The URL is a redirect wrapper and the target could not be read from it.")
	case art == nil:
		return finding("identity", "unknown", "No article of ours has this URL.", "canonical_url", rec.CanonicalURL)
	case art.MatchedBy == "" || art.MatchedBy == "uri":
		return finding("identity", "known", "The URL is an article we hold.", "article_id", pyStrAny(art.ID))
	}
	return finding("identity", "known_via_alias", "The URL matched an article through its "+art.MatchedBy+".",
		"article_id", pyStrAny(art.ID), "matched_by", art.MatchedBy)
}

func checkLiveness(rec *PageRecord, attempts []*Capture) Finding {
	var fetched []*Capture
	for _, a := range attempts {
		if a.Method != "stored" && (a.Status != nil || a.errStr() != "") {
			fetched = append(fetched, a)
		}
	}
	if len(fetched) == 0 {
		return finding("liveness", "stored_only", "No live fetch ran for this page; the stored text was used.")
	}
	var best *Capture
	for _, a := range fetched {
		if a.Status != nil && UsableQualities[a.Quality] {
			best = a
			break
		}
	}
	if best == nil {
		for _, a := range fetched {
			if a.Status != nil {
				best = a
				break
			}
		}
	}
	if best == nil {
		best = fetched[len(fetched)-1]
	}
	text := best.full()
	if text == "" {
		text = best.body()
	}
	var mk Markers
	if text != "" {
		mk = BodyMarkers(text)
	}
	fu := deref(best.FinalURL)
	if fu == "" {
		fu = best.URL
	}
	domain := RegisteredDomain(HostOf(fu))
	var status any
	if best.Status != nil {
		status = *best.Status
	}
	ev := []any{"status", status, "final_url", best.FinalURL, "method", best.Method, "error", best.Error}
	f := func(outcome, why string) Finding { return finding("liveness", outcome, why, ev...) }
	if best.Status == nil {
		if best.Quality == "unchecked" && strings.HasPrefix(best.errStr(), "budget") {
			return f("unchecked", "No fetch ran: "+strOrNone(best.Error)+".")
		}
		return f("unreachable", "The page did not answer: "+strOrNone(best.Error)+".")
	}
	st := *best.Status
	switch {
	case st == 404 || st == 410:
		return f("dead", fmt.Sprintf("The page answers HTTP %d.", st))
	case st >= 500:
		n := 0
		for _, a := range fetched {
			if a.Status != nil && *a.Status >= 500 {
				n++
			}
		}
		if n >= 2 {
			return f("dead", fmt.Sprintf("The server answers HTTP %d.", st))
		}
		return f("unreachable", fmt.Sprintf("The server answers HTTP %d.", st))
	case st == 401 || st == 402 || st == 403 || st == 451:
		if PaywallDomains[domain] || st == 402 || mk.Paywall != "" {
			return f("paywall", fmt.Sprintf("HTTP %d from a paywalled publisher.", st))
		}
		bot := ""
		if mk.BotWall != "" {
			bot = " with a bot check"
		}
		return f("blocked", fmt.Sprintf("HTTP %d: the site refused this client%s.", st, bot))
	case st == 429:
		return f("blocked", "HTTP 429: rate limited.")
	case mk.BotWall != "":
		return f("blocked", fmt.Sprintf("A bot check was served with HTTP %d (%s).", st, PyRepr(mk.BotWall)))
	case mk.NotFound != "":
		return f("soft_404", fmt.Sprintf("The page answers HTTP %d but says the content is gone (%s).", st, PyRepr(mk.NotFound)))
	}
	if (best.Quality == "missing" || best.Quality == "short" || best.Quality == "navigation_page") && runeLen(text) < 400 {
		pt := pyLower(deref(best.PageTitle))
		if strings.Contains(pt, "not found") || strings.Contains(pt, "404") || strings.Contains(pt, "error") {
			return f("soft_404", "The page answers HTTP 200 with almost no text and an error title.")
		}
	}
	switch PathChanged(best.URL, fu) {
	case "home":
		return f("redirect_home", "The URL now lands on "+strOrNone(best.FinalURL)+".")
	case "other":
		return f("moved", "The URL redirects to a different page: "+strOrNone(best.FinalURL)+".")
	}
	if mk.Paywall != "" {
		return f("paywall", fmt.Sprintf("The page carries a paywall marker (%s).", PyRepr(mk.Paywall)))
	}
	if PaywallDomains[domain] && !UsableQualities[best.Quality] {
		return f("paywall", "A paywalled publisher answered without the article text.")
	}
	if UsableQualities[best.Quality] {
		return f("live", fmt.Sprintf("The page answers HTTP %d and holds article text.", st))
	}
	return f("live", fmt.Sprintf("The page answers HTTP %d.", st))
}

func checkQuality(cap *Capture) Finding {
	if cap == nil {
		return finding("quality", "missing", "No text was obtained for this page from any route.")
	}
	var why string
	switch cap.Quality {
	case "usable":
		why = "Full article text is held."
	case "short_usable":
		why = fmt.Sprintf("A short original (%d characters) that matches the title is held; it can ground a narrow claim.", cap.Chars)
	case "possibly_truncated":
		why = "Article text is held but its end may be missing."
	case "short":
		why = fmt.Sprintf("Only %d characters of text are held, too little to ground anything.", cap.Chars)
	case "title_mismatch":
		why = "The text does not carry the article's title words; it may be another page."
	case "scrape_error":
		why = "The stored text is a scraper error message, not the page."
	case "consent_page":
		why = "The text is a cookie consent page."
	case "navigation_page":
		why = "The text is a navigation or headline-list page."
	case "placeholder":
		why = "The text is a sign-in or enable-JavaScript placeholder."
	case "missing":
		why = cap.errStr()
		if why == "" {
			why = "No article text was found."
		}
	case "unchecked":
		why = cap.errStr()
		if why == "" {
			why = "The text could not be examined."
		}
	default:
		why = cap.Quality
	}
	return finding("quality", cap.Quality, why, "method", cap.Method, "chars", cap.Chars, "capture_id", idAny(cap.ID),
		"extractor", cap.Extractor)
}

func objStr(o *Obj, k string) string {
	s, _ := o.Get(k).(string)
	return s
}

func checkReputation(data *Obj, err error) Finding {
	if err != nil {
		return finding("reputation", "unchecked", "The trust service did not answer: "+err.Error()+".")
	}
	if data == nil {
		return finding("reputation", "unchecked", "The saas trust service is not configured on this site or did not answer.")
	}
	if e := data.Get("error"); e != nil && e != "" {
		return finding("reputation", "unchecked", "The trust service did not answer: "+pyStrOf(e)+".")
	}
	src, _ := data.Get("source").(*Obj)
	if src == nil {
		src = &Obj{}
	}
	tone := objStr(src, "tone")
	if tone != "pass" && tone != "warn" && tone != "fail" && tone != "neutral" {
		tone = "neutral"
	}
	var reasons []string
	rl, _ := src.Get("reasons").([]any)
	for _, r := range rl {
		reasons = append(reasons, pyStrOf(r))
	}
	rs := strings.Join(reasons, "; ")
	detail := objStr(src, "detail")
	if detail == "" {
		detail = "The outlet"
	}
	or := func(a, b string) string {
		if a != "" {
			return a
		}
		return b
	}
	why := map[string]string{
		"pass":    detail + ": " + or(rs, "rated well by Media Bias/Fact Check") + ".",
		"warn":    detail + ": " + or(rs, "mixed record") + ".",
		"fail":    detail + ": " + or(rs, "poor factual record") + ".",
		"neutral": detail + " has no Media Bias/Fact Check rating; not measured, not clean.",
	}[tone]
	return finding("reputation", tone, why, "outlet", src.Get("detail"), "rating", src.Get("rating"), "bias", src.Get("tag"),
		"reasons", src.Get("reasons"), "owner", data.Get("owner"), "rated_by", data.Get("rated_by"), "in_corpus", data.Get("in_corpus"))
}

func checkOrigin(data *Obj, err error) Finding {
	if err != nil {
		return finding("origin", "unchecked", "The detector did not answer: "+err.Error()+".")
	}
	if data == nil {
		return finding("origin", "unchecked", "The AI-tells detector is not installed on this site, or the page has no body text.")
	}
	if e := data.Get("error"); e != nil && e != "" {
		return finding("origin", "unchecked", "The detector did not answer: "+pyStrOf(e)+".")
	}
	v := objStr(data, "verdict")
	if v != "clean" && v != "acceptable" && v != "rewrite" {
		v = "unchecked"
	}
	num := func(k string, def any) string {
		x := data.Get(k)
		if x == nil {
			x = def
		}
		if s, ok := x.(string); ok {
			return s
		}
		if x == nil {
			return "None"
		}
		return PyJSON(x)
	}
	tc, w := num("tell_count", int64(0)), num("words", int64(0))
	why := map[string]string{
		"clean":      tc + " AI tells in " + w + " words; reads as human-written.",
		"acceptable": tc + " AI tells in " + w + " words (" + num("tells_per_1000_words", nil) + " per thousand).",
		"rewrite":    tc + " AI tells in " + w + " words (" + num("tells_per_1000_words", nil) + " per thousand); the page reads as AI-written.",
		"unchecked":  "The detector gave no verdict.",
	}[v]
	return finding("origin", v, why, "tell_count", data.Get("tell_count"), "words", data.Get("words"),
		"tells_per_1000_words", data.Get("tells_per_1000_words"), "by_type", data.Get("by_type"))
}

// ---------------------------------------------------------------- citation layer

var postPlatforms = setOf("linkedin.com", "x.com", "twitter.com", "bsky.app", "reddit.com", "facebook.com",
	"threads.net", "mastodon.social", "youtube.com", "tiktok.com", "instagram.com")

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}

func checkTitle(cit Citation, rec *PageRecord) Finding {
	if postPlatforms[RegisteredDomain(HostOf(firstNonEmpty(deref(rec.FinalURL), rec.CanonicalURL, cit.URL)))] {
		return finding("title", "not_applicable", "A social post has no headline of its own to compare.")
	}
	printed := deref(cit.PrintedTitle)
	if pyStrip(printed) == "" {
		return finding("title", "no_printed_title", "The output prints no title for this source.")
	}
	var cands []string
	for _, t := range []*string{rec.PageTitle, rec.StoredTitle} {
		if t != nil && pyStrip(*t) != "" {
			cands = append(cands, *t)
		}
	}
	if len(cands) == 0 {
		return finding("title", "no_page_title", "Neither the page nor our record gave a title to compare with.")
	}
	rank := map[string]int{"match": 0, "partial": 1, "mismatch": 2}
	bestOut, bestCand := "", ""
	var bestSim TitleSim
	for _, c := range cands {
		sim := TitleSimilarity(printed, c)
		out := TitleOutcome(sim)
		if bestOut == "" || rank[out] < rank[bestOut] {
			bestOut, bestSim, bestCand = out, sim, c
		}
	}
	if bestOut != "match" && len(pyFields(printed)) <= 3 {
		return finding("title", "label", "The output prints a short label for this source, not its headline.",
			"printed", printed, "page_title", rec.PageTitle)
	}
	why := map[string]string{
		"match":    "The printed title is the article's title.",
		"partial":  "The printed title is related to the article's title but not the same.",
		"mismatch": "The printed title is neither the page's headline nor the title we hold for this article.",
	}[bestOut]
	ev := []any{"printed", printed, "page_title", rec.PageTitle, "stored_title", rec.StoredTitle, "matched_against", bestCand,
		"ratio", bestSim.Ratio, "jaccard", bestSim.Jaccard}
	if bestSim.Contained != nil {
		ev = append(ev, "contained", *bestSim.Contained)
	}
	return finding("title", bestOut, why, ev...)
}

func strsAny(xs []string) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

func checkPassage(cit Citation, rec *PageRecord, methods []string) Finding {
	q := pyStrip(deref(cit.Quote))
	if runeLen(q) < MinQuoteChars {
		return finding("passage", "no_quote", "The citation carries no quote of at least 20 characters.")
	}
	if rec.Capture == nil || !rec.Usable() {
		return finding("passage", "unchecked", "No usable page text to look in.")
	}
	cands := []*Capture{rec.Capture}
	for _, a := range rec.Attempts {
		if a != rec.Capture && UsableQualities[a.Quality] && (a.full() != "" || a.body() != "") {
			cands = append(cands, a)
		}
	}
	finders := deterministicFinders(Enabled(methods))
	pageTitle := deref(rec.PageTitle)
	var hit *Passage
	var used string
	cap := rec.Capture
	var full string
	var fullR []rune
	var titleR, linkR, furnR []Span
	for _, cap = range cands {
		full = cap.full()
		if full == "" {
			full = cap.body()
		}
		fullR = []rune(full)
		reg := cap.Regions
		if reg == nil {
			reg = &Regions{}
		}
		titleR, linkR, furnR = reg.Title, reg.Links, reg.Furniture
		skip := func(p Passage) bool {
			return Overlaps(p.Start, p.End, titleR) || Overlaps(p.Start, p.End, linkR) || Overlaps(p.Start, p.End, furnR) ||
				IsTitleLine(fullR, p.Start, p.End, pageTitle, p.Quote)
		}
		for _, name := range finders {
			if name == "exact_passage" {
				hit = FindPassage(full, q, skip)
			}
			if hit != nil {
				used = name
				break
			}
		}
		if hit != nil {
			break
		}
	}
	if hit == nil {
		var ids []any
		for _, c := range cands {
			ids = append(ids, idAny(c.ID))
		}
		return finding("passage", "not_found", "The quote is not in the page.", "quote", head(q, 200), "finders", strsAny(finders),
			"captures_searched", ids)
	}
	s, e := hit.Start, hit.End
	src := "record"
	if cap != rec.Capture {
		src = "live:" + cap.Method
	}
	ev := []any{"start", s, "end", e, "match", hit.Match, "quote", head(hit.Quote, 500), "capture_id", idAny(cap.ID), "finder", used,
		"text_source", src}
	switch {
	case Overlaps(s, e, titleR) || IsTitleLine(fullR, s, e, pageTitle, hit.Quote):
		return finding("passage", "found_in_title", "The quote is the page's headline, not its body.", ev...)
	case Overlaps(s, e, linkR):
		return finding("passage", "found_in_links", "The quote sits in a list of links (related stories), not the body.", ev...)
	case Overlaps(s, e, furnR):
		return finding("passage", "found_in_furniture", "The quote sits in page furniture, not the body.", ev...)
	}
	body := cap.body()
	if deref(cap.Extractor) == "trafilatura" && body != "" && FindPassage(body, q, nil) == nil {
		return finding("passage", "found_outside_body", "The quote is on the page but outside the article body.", ev...)
	}
	return finding("passage", "found", "The quote is in the article body ("+hit.Match+" match).", ev...)
}

var hardKinds = setOf("figure", "date", "pattern")

func dpEntry(d Datapoint, name string) *Obj {
	o := O("kind", d.Kind, "text", d.Text, "method", name)
	if d.Via != "" && d.Via != "body" {
		o.Set("via", d.Via)
	}
	if d.Note != "" {
		o.Set("note", d.Note)
	}
	return o
}

func checkDatapoints(cit Citation, rec *PageRecord, methods []string, patterns *Obj) Finding {
	cap := rec.Capture
	if cap == nil || !rec.Usable() {
		return finding("datapoints", "unchecked", "No usable page text to look in.")
	}
	body := firstNonEmpty(cap.body(), cap.full())
	full := firstNonEmpty(cap.full(), body)
	fbody := Fold(body)
	vc := validateCtx{PrintedTitle: deref(cit.PrintedTitle), Host: HostOf(firstNonEmpty(deref(rec.FinalURL), rec.CanonicalURL, cit.URL)),
		Published: deref(rec.Published), Patterns: patterns}
	validators := deterministicValidators(Enabled(methods))
	found, missing, outside := []any{}, []any{}, []any{}
	for _, name := range validators {
		for _, d := range validate(name, cit.ClaimText, body, full, vc) {
			e := dpEntry(d, name)
			switch {
			case d.Found:
				found = append(found, e)
			case d.Via == "full_text":
				outside = append(outside, e)
			default:
				missing = append(missing, e)
			}
		}
	}
	relative := RelativeTimes(cit.ClaimText)
	terms := ContentTermsMissing(cit.ClaimText, fbody)
	ev := []any{"found", found, "missing", missing, "outside_body", outside, "relative_time", strsAny(relative),
		"terms_missing", strsAny(terms), "capture_id", idAny(cap.ID), "validators", strsAny(validators)}
	total := len(found) + len(missing) + len(outside)
	if total == 0 {
		return finding("datapoints", "no_datapoints", "The sentence asserts no figure, name or date to check.", ev...)
	}
	if len(missing) == 0 && len(outside) == 0 {
		note := ""
		if len(terms) > 0 {
			var rs []string
			for _, t := range terms[:min(3, len(terms))] {
				rs = append(rs, PyRepr(t))
			}
			note = " The body does not use the words " + strings.Join(rs, ", ") + "."
		}
		return finding("datapoints", "all_found", fmt.Sprintf("All %d datapoints are in the article body.%s", total, note), ev...)
	}
	gaps := append(append([]any{}, missing...), outside...)
	if len(gaps) > 4 {
		gaps = gaps[:4]
	}
	if len(found) == 0 {
		var parts []string
		for _, g := range gaps {
			o := g.(*Obj)
			parts = append(parts, objStr(o, "kind")+" "+PyRepr(objStr(o, "text")))
		}
		return finding("datapoints", "none_found", "None of the sentence's datapoints is in the article body ("+strings.Join(parts, "; ")+").", ev...)
	}
	var parts []string
	for i, g := range gaps {
		o := g.(*Obj)
		p := objStr(o, "kind") + " " + PyRepr(objStr(o, "text"))
		if i >= len(missing) || inOutside(o, outside) {
			p += " (outside the body)"
		}
		parts = append(parts, p)
	}
	return finding("datapoints", "some_found", fmt.Sprintf("%d of %d datapoints are in the body; not found: %s.", len(found), total,
		strings.Join(parts, "; ")), ev...)
}

// inOutside is `m in outside` (dict equality).
func inOutside(o *Obj, outside []any) bool {
	for _, x := range outside {
		if PyJSON(x) == PyJSON(o) {
			return true
		}
	}
	return false
}

func checkParaphrase(ctx context.Context, cit Citation, rec *PageRecord, methods []string, host Host) Finding {
	names := modelMethods(Enabled(methods))
	if len(names) == 0 {
		return finding("paraphrase", "not_requested", "No model method is enabled by the policy.")
	}
	if rec.Capture == nil || !rec.Usable() {
		return finding("paraphrase", "unchecked", "No usable page text for a model to read.")
	}
	name := names[0]
	reading := jevRead(ctx, host, cit.ClaimText, firstNonEmpty(rec.Capture.body(), rec.Capture.full()))
	ev := &Obj{}
	for i, k := range reading.Keys {
		if k != "response" && k != "outcome" {
			ev.Set(k, reading.Vals[i])
		}
	}
	m, _ := method(name)
	ev.Set("method", name+"/"+m.Version)
	ev.Set("kind", "model")
	out := objStr(reading, "outcome")
	if out == "" {
		out = "unchecked"
	}
	pstr := ""
	if probs, ok := reading.Get("probabilities").(*Obj); ok && probs.Has(out) {
		pstr = fmt.Sprintf(" (p=%.2f)", toFloat(probs.Get(out)))
	}
	errs := objStr(reading, "error")
	if errs == "" {
		errs = "no reading"
	}
	why := map[string]string{
		"supports":     "A model reads the body as stating this claim" + pstr + "; side reading, not part of the verdict.",
		"contradicts":  "A model reads the body as giving a different account" + pstr + "; side reading, not part of the verdict.",
		"says_nothing": "A model finds no chunk of the body that addresses the claim; side reading, not part of the verdict.",
		"unchecked":    "The model did not answer: " + errs + ".",
	}[out]
	return Finding{Check: "paraphrase", Version: checkVersion("paraphrase"), Outcome: out, Why: why, Evidence: ev, Cost: &Obj{}}
}

// ---------------------------------------------------------------- the citation verdict

var gone = setOf("dead", "soft_404", "redirect_home")

// VerdictFor is citations.verdict_for: the citation verdict from the code checks alone.
func VerdictFor(findings []Finding, rec *PageRecord, allowOpenWeb bool) (string, string) {
	by := map[string]Finding{}
	for _, f := range findings {
		by[f.Check] = f
	}
	live, quality, identity := rec.Liveness, rec.Quality, rec.Identity
	if !rec.Usable() {
		if quality == "unchecked" || live == "unchecked" {
			return "unchecked", "The page could not be checked (fetch budget or deadline spent, or a route refused)."
		}
		if gone[live] {
			return "unreachable", "The page is " + strings.ReplaceAll(live, "_", " ") + " and no usable text is held."
		}
		return "unreachable", "No usable text could be obtained (page " + live + ", text " + quality + ")."
	}
	if identity == "unknown" && !allowOpenWeb {
		return "unchecked", "The URL is not one of our articles and this policy does not check open-web sources."
	}
	p, hasP := by["passage"]
	d, hasD := by["datapoints"]
	t, hasT := by["title"]
	titleBad := hasT && t.Outcome == "mismatch"
	stale := rec.Capture != nil && rec.Capture.Method == "stored" && live == "stored_only"
	passageOK := hasP && p.Outcome == "found"
	passageMissing := hasP && (p.Outcome == "not_found" || p.Outcome == "found_in_title" || p.Outcome == "found_in_links" ||
		p.Outcome == "found_outside_body" || p.Outcome == "found_in_furniture")
	var gaps []*Obj
	if hasD {
		for _, k := range []string{"missing", "outside_body"} {
			l, _ := d.Evidence.Get(k).([]any)
			for _, g := range l {
				if o, ok := g.(*Obj); ok {
					gaps = append(gaps, o)
				}
			}
		}
	}
	var hard []*Obj
	for _, g := range gaps {
		if hardKinds[objStr(g, "kind")] {
			hard = append(hard, g)
		}
	}
	if titleBad {
		return "unsupported", "The printed title is neither the page's headline nor the title we hold for this article."
	}
	if passageOK {
		if stale {
			return "partial", "The quote is in stored text only; the page was not fetched."
		}
		return "verified", "The body carries the quote."
	}
	if passageMissing {
		return "unsupported", "The quote attributed to the page is not in its body."
	}
	if !hasD || d.Outcome == "unchecked" {
		return "unchecked", "The datapoints could not be checked."
	}
	if len(hard) > 0 {
		var parts []string
		for _, g := range hard[:min(4, len(hard))] {
			parts = append(parts, objStr(g, "kind")+" "+PyRepr(objStr(g, "text")))
		}
		return "unsupported", "The body does not carry a figure or date the sentence asserts (" + strings.Join(parts, "; ") + ")."
	}
	if d.Outcome == "no_datapoints" {
		return "partial", "No quote and nothing checkable in the sentence; the page is live and holds the article."
	}
	if len(gaps) > 0 {
		var parts []string
		for _, g := range gaps[:min(4, len(gaps))] {
			parts = append(parts, "name "+PyRepr(objStr(g, "text")))
		}
		return "partial", "The sentence's figures and dates are in the body but a name is not (" + strings.Join(parts, "; ") + ")."
	}
	return "partial", "Every figure, name and date is in the body; no quote was given to verify the wording."
}

// CheckCitation is citations.check_citation: title, passage, datapoints and the side reading, then the verdict.
func CheckCitation(ctx context.Context, cit Citation, rec *PageRecord, host Host, allowOpenWeb bool, methods []string,
	patterns *Obj) CitationResult {
	findings := []Finding{checkTitle(cit, rec), checkPassage(cit, rec, methods), checkDatapoints(cit, rec, methods, patterns),
		checkParaphrase(ctx, cit, rec, methods, host)}
	verdict, why := VerdictFor(findings, rec, allowOpenWeb)
	ch := cit.ClaimHash()
	cu := rec.CanonicalURL
	return CitationResult{Ref: cit.Ref, URL: cit.URL, CanonicalURL: &cu, ArticleID: rec.ArticleID, CaptureID: rec.CaptureID,
		Verdict: verdict, Findings: findings, ClaimHash: &ch, Why: why}
}

// ReplayFindings are the three code checks the replay re-runs.
func ReplayFindings(cit Citation, rec *PageRecord) []Finding {
	return []Finding{checkTitle(cit, rec), checkPassage(cit, rec, nil), checkDatapoints(cit, rec, nil, nil)}
}

// DocsMarkdown is docs_gen.render: docs/SOURCE_CHECKS.md from the registry.
func DocsMarkdown() string {
	lines := []string{"# Source checks: reference", "",
		"Generated by `python -m dixie.sourcecheck docs` from `app/sourcecheck/checks.py`. Pipeline " + Version +
			", result schema " + SchemaVersion + ". Do not edit by hand.", "",
		"Each check has a version. A finding records the version that produced it, and every citation row hashes " +
			"the set of versions in force, so a verdict from before a rule change stays recognisable.", ""}
	sorted := append([]CheckInfo{}, Checks...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	for _, layer := range [][2]string{{"page", "Page layer (one URL)"}, {"citation", "Citation layer (one claim against one page)"}} {
		lines = append(lines, "## "+layer[1], "")
		for _, c := range sorted {
			if c.Layer != layer[0] {
				continue
			}
			lines = append(lines, "### `"+c.Name+"` ("+c.version()+")", "", c.Description, "", "| Outcome | Means |", "|---|---|")
			for i, o := range c.Outcomes.Keys {
				lines = append(lines, "| `"+o+"` | "+c.Outcomes.Vals[i].(string)+" |")
			}
			lines = append(lines, "")
		}
	}
	lines = append(lines, "## Methods (finders and validators the checks run)", "",
		"A policy names the methods it enables in `methods`; empty means the default set ("+strings.Join(DefaultMethods, ", ")+
			"). A `model` method's reading is recorded as the `paraphrase` finding and never enters the verdict. An `enricher` "+
			"says something about the source (the outlet's record, whether the page reads as AI-written); it never enters a "+
			"citation verdict, and a policy may hold a document on it.", "",
		"| Method | Role | Kind | What it does |", "|---|---|---|---|")
	ms := append([]Method{}, Methods...)
	sort.Slice(ms, func(i, j int) bool { return ms[i].Name < ms[j].Name })
	for _, m := range ms {
		lines = append(lines, "| `"+m.Name+"` ("+m.version()+") | "+m.Role+" | "+m.Kind+" | "+m.Description+" |")
	}
	lines = append(lines, "", "## Citation verdicts", "", "| Verdict | Means |", "|---|---|",
		"| `verified` | the quoted passage is in the article body as written |",
		"| `partial` | no quote, but every figure, name, date and pattern is in the body; or a name is missing; or only stored text was read |",
		"| `unsupported` | the title belongs to another article; the quote is not in the body; or a figure, date or pattern is missing |",
		"| `unreachable` | no usable body from any route |",
		"| `unchecked` | a required check could not run; never a pass |", "")
	return strings.Join(lines, "\n")
}
