package sourcecheck

// From a fetched page to the text a passage may be found in (dixie/sourcecheck/extract.py): two trafilatura
// extractions per HTML page (precision for the body, recall for the full text), regions, the quality classes and
// the wall markers.

import (
	"html"
	"regexp"
	"strings"

	"dixie/internal/extract"
)

const (
	ExtractorVersion    = "1"
	MinChars            = 1500
	MinShortUsableChars = 500
	TruncationChars     = 64_500
)

// Qualities are the quality classes, in the documented order.
var Qualities = []string{"usable", "short_usable", "possibly_truncated", "short", "title_mismatch", "scrape_error",
	"consent_page", "navigation_page", "placeholder", "missing", "unchecked"}

var scrapeErrorRe = rx(`(?i)^\s*(?:failed to (?:fetch|scrape|retrieve)|error (?:fetching|scraping)|could not (?:fetch|retrieve)|` +
	`firecrawl (?:error|failed)|http error \d{3}|request failed|timed? ?out|access denied|403 forbidden|` +
	`404 not found|page not found|an error occurred)`)

var ConsentMarkers = []string{
	"before you continue to youtube", "before you continue to google", "we use cookies and data",
	"reject all", "accept all", "accept all cookies", "we use cookies", "uses cookies to",
	"cookies to improve your experience", "consent to the use of cookies", "bevor sie zu youtube weitergehen",
	"bevor sie zu google weitergehen", "wir verwenden cookies und daten", "alle ablehnen", "alle akzeptieren",
	"manage your cookie", "cookie settings", "privacy preference center",
}

var PlaceholderMarkers = []string{
	"enable javascript", "javascript is disabled", "javascript and cookies", "subscribe to continue reading",
	"sign in to continue", "log in to continue", "create a free account to", "please enable js",
	"your browser is not supported",
}

var paywallRes = []*pyRx{
	rx(`(?i)"isAccessibleForFree"\s*:\s*(?:"?false"?)`),
	rx(`(?i)\b(?:subscribe|sign in|log in|register)\s+to\s+(?:read|continue|keep reading|view)\b`),
	rx(`(?i)\bthis (?:article|content|story) is (?:for|available to|reserved for) (?:our )?(?:subscribers|members)\b`),
	rx(`(?i)\balready a subscriber\b`),
	rx(`(?i)\bunlock (?:this|full) (?:article|story|access)\b`),
	rx(`(?is)\bcontinue reading (?:with|by)\b.{0,40}\bsubscri`),
}

var botWallRes = []*pyRx{
	rx(`(?i)\bjust a moment\b`),
	rx(`(?i)\bchecking your browser\b`),
	rx(`(?i)\bverify(?:ing)? (?:that )?you are (?:a )?human\b`),
	rx(`(?i)\benable javascript and cookies to continue\b`),
	rx(`(?is)\baccess denied\b.{0,200}\bpermission\b`),
	rx(`(?i)px-captcha|_Incapsula_|distil_r_captcha|datadome|cf-chl|challenge-platform`),
	rx(`(?i)\bare you a robot\b`),
}

var notFoundRes = []*pyRx{
	rx(`(?i)\bpage (?:not found|doesn.t exist|does not exist|could not be found|cannot be found)\b`),
	rx(`(?is)\b404\b.{0,40}\b(?:not found|error)\b`),
	rx(`(?i)\bthe page you(?:'re| are) looking for\b`),
	rx(`(?i)\bthis (?:article|story|content) (?:is no longer available|has been removed|has expired)\b`),
	rx(`(?i)\bsorry, we can.t find that page\b`),
}

// PaywallDomains are publishers whose refusals are paywalls.
var PaywallDomains = setOf("wsj.com", "ft.com", "bloomberg.com", "economist.com", "theinformation.com", "sciencedirect.com",
	"nature.com", "link.springer.com", "onlinelibrary.wiley.com", "tandfonline.com", "ieee.org", "dl.acm.org")

var furnitureLineRes = []*pyRx{
	rx(`(?i)^\s*(?:advertisement|advertisements|sponsored(?: content)?|promoted|related(?: (?:articles|stories|news|posts|content))?|` +
		`read more|more from [\w ]+|you may also like|recommended(?: for you)?|most (?:read|popular)|trending(?: now)?|` +
		`share this(?: article)?|follow us|sign up(?: for our newsletter)?|subscribe(?: now| to our newsletter)?|` +
		`newsletter|comments?|tags?:?|topics?:?|copyright.*|all rights reserved.*)\s*[:.!]?\s*$`),
	rx(`(?i)^\s*(?:sponsored|advertisement|advertorial|promoted|paid (?:content|post|partnership)|partner content|` +
		`in partnership with|brought to you by)\b.*$`),
	rx(`(?i)^\s*(?:agree & join|join (?:linkedin|now)|sign in to (?:view|see|continue)|by clicking continue|` +
		`new to linkedin\?|already on linkedin\?|skip to main content|to view or add a comment|` +
		`explore topics|see who you know|log in to see|create your free account|welcome back)\b.*$`),
	rx(`(?i)^\s*(?:become an? [\w ]{2,30} member|want to bookmark|start your [\w ]{2,30} membership|join today|` +
		`already a member\??|already a subscriber\??|already have an account\??|log in\s*$|sign in\s*$|` +
		`subscribe (?:now|today)|get the [\w ]{2,30} newsletter|sign up (?:to|for) [\w ]{2,40} newsletter|` +
		`read more:|more about:|most popular|most read|recommended|watch more|listen to this article)\b.*$`),
}

var (
	tagRe = regexp.MustCompile(`<[^>]+>`)
	wsRe  = rx(`\s+`)
)

// Visible is extract.visible: tags out, entities read, whitespace collapsed.
func Visible(text string) string {
	if text == "" {
		return ""
	}
	return pyStrip(wsRe.sub(html.UnescapeString(tagRe.ReplaceAllString(text, " ")), " "))
}

// Extracted is extract_html's answer.
type Extracted struct {
	Title, Body, Full *string
	Extractor         string
	ExtractorVersion  string
	BodyError         string
	Error             string
}

var titleTagRe = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

// ExtractHTML is extract.extract_html: the body (precision), the full text (recall) and the title.
func ExtractHTML(page string) Extracted {
	out := Extracted{Extractor: "trafilatura", ExtractorVersion: extract.TrafilaturaVersion}
	body, title, ok := extract.TrafilaturaText(page, false)
	full, _, okFull := extract.TrafilaturaText(page, true)
	if !ok {
		body = ""
	}
	if !okFull {
		full = ""
	}
	if title == "" {
		if m := titleTagRe.FindStringSubmatch(page); m != nil {
			title = Visible(m[1])
		}
	}
	clean := func(s string) *string { return spOrNil(pyStrip(strings.ReplaceAll(s, "\x00", ""))) }
	out.Title = spOrNil(pyStrip(title))
	out.Body = clean(body)
	if full == "" {
		full = body
	}
	out.Full = clean(full)
	return out
}

// MarkRegions is extract.mark_regions: offsets of the title line, link-only lines and furniture lines.
func MarkRegions(text, title string) *Regions {
	reg := &Regions{Title: []Span{}, Links: []Span{}, Furniture: []Span{}}
	nt := NormLine(title)
	pos := 0
	for _, line := range strings.Split(text, "\n") {
		n := runeLen(line)
		s, e := pos, pos+n
		stripped := pyStrip(line)
		if stripped != "" {
			switch {
			case nt != "" && NormLine(line) == nt:
				reg.Title = append(reg.Title, Span{s, e})
			case strings.Contains(line, "](") && IsLinkOnlyLine(line):
				reg.Links = append(reg.Links, Span{s, e})
			case (runeLen(stripped) <= 80 && furnitureLineRes[0].has(stripped)) || furnitureLineRes[1].has(stripped) ||
				furnitureLineRes[2].has(stripped) || furnitureLineRes[3].has(stripped):
				reg.Furniture = append(reg.Furniture, Span{s, e})
			}
		}
		pos = e + 1
	}
	return reg
}

// BodyFromMarkdown is extract.body_from_markdown: the text with the marked regions blanked (offsets kept).
func BodyFromMarkdown(text, title string) (string, *Regions) {
	reg := MarkRegions(text, title)
	chars := []rune(text)
	for _, spans := range [][]Span{reg.Title, reg.Links, reg.Furniture} {
		for _, sp := range spans {
			for i := sp[0]; i < min(sp[1], len(chars)); i++ {
				if !isPySpace(chars[i]) {
					chars[i] = ' '
				}
			}
		}
	}
	return string(chars), reg
}

func containsAny(s string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// ConsentOrPlaceholder is extract.consent_or_placeholder.
func ConsentOrPlaceholder(text string) string {
	t := Visible(text)
	n := runeLen(t)
	if n < 40 {
		return "missing"
	}
	low := pyLower(t)
	lead := low
	if n > 600 {
		lead = head(low, 300)
	}
	if containsAny(lead, ConsentMarkers) && n <= 4000 {
		return "consent_page"
	}
	if containsAny(lead, PlaceholderMarkers) {
		return "placeholder"
	}
	return ""
}

var stopRe = rx(`[.!?。！？।](?:\s|$)`)

// IsHeadlineList is extract.is_headline_list.
func IsHeadlineList(text string) bool {
	t := Visible(text)
	if runeLen(t) < 400 {
		return false
	}
	words := len(pyFields(t))
	stops := len(stopRe.all(t))
	return float64(words)/float64(max(1, stops)) >= 150
}

var titleStop = setOf("the", "and", "for", "with", "that", "this", "from", "into", "over", "after", "about", "says", "said")

// TitleWordsMatched is extract.title_words_matched.
func TitleWordsMatched(title, text string) (int, int) {
	set := map[string]bool{}
	for _, w := range strings.Fields(Fold(title)) {
		if len(w) > 2 && !titleStop[w] {
			set[w] = true
		}
	}
	if len(set) == 0 {
		return 0, 0
	}
	ft := " " + Fold(text) + " "
	m := 0
	for w := range set {
		if strings.Contains(ft, " "+w+" ") {
			m++
		}
	}
	return m, len(set)
}

// Classify is extract.classify: one of Qualities for a stored or fetched text.
func Classify(text, title, summary string, cap int) string {
	t := pyStrip(text)
	if t == "" {
		return "missing"
	}
	if scrapeErrorRe.has(head(t, 200)) {
		return "scrape_error"
	}
	if summary != "" && pyJoinFields(t) == pyJoinFields(summary) {
		return "missing"
	}
	if junk := ConsentOrPlaceholder(t); junk != "" {
		return junk
	}
	if IsHeadlineList(t) {
		return "navigation_page"
	}
	n := runeLen(t)
	if n < MinShortUsableChars {
		return "short"
	}
	matched, total := TitleWordsMatched(title, t)
	if title != "" && total >= 2 && matched < min(3, total) {
		return "title_mismatch"
	}
	if n < MinChars {
		return "short_usable"
	}
	if n >= TruncationChars || (cap > 0 && n >= cap) {
		return "possibly_truncated"
	}
	return "usable"
}

// Markers is body_markers' answer: which wall a page shows ("" for none).
type Markers struct{ Paywall, BotWall, NotFound string }

// BodyMarkers is extract.body_markers.
func BodyMarkers(text string) Markers {
	var m Markers
	for _, x := range botWallRes {
		if loc := x.search(text); loc != nil {
			m.BotWall = head(text[loc[0]:loc[1]], 60)
			break
		}
	}
	for _, x := range paywallRes {
		if loc := x.search(text); loc != nil {
			m.Paywall = head(text[loc[0]:loc[1]], 60)
			break
		}
	}
	h := head(text, 3000)
	for _, x := range notFoundRes {
		if loc := x.search(h); loc != nil {
			m.NotFound = head(h[loc[0]:loc[1]], 60)
			break
		}
	}
	return m
}

// MarkupTells are tell types that describe markup, skipped by the AI-tells scan of a page.
var MarkupTells = setOf("markdown_formatting", "excessive_bold", "title_case_heading", "staccato_list", "curly_quotes",
	"foreign_script_artefact")

var (
	mdLinkPlain  = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	mdImage      = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	mdMark       = regexp.MustCompile("(?m)(\\*\\*|__|\\*|_|`+|^#{1,6}" + `[` + pySpaceCls + `]*|^>[` + pySpaceCls + `]?)`)
	mdTableLine  = regexp.MustCompile(`(?m)^[` + pySpaceCls + `]*\|?[` + pySpaceCls + `]*:?-{2,}:?[` + pySpaceCls + `]*(\|[` + pySpaceCls + `]*:?-{2,}:?[` + pySpaceCls + `]*)*\|?[` + pySpaceCls + `]*$`)
	mdPipe       = regexp.MustCompile(`[` + pySpaceCls + `]*\|[` + pySpaceCls + `]*`)
	mdBullet     = regexp.MustCompile(`(?m)^[` + pySpaceCls + `]*(?:[-*•]|\d+[.)])[` + pySpaceCls + `]+`)
	bareURL      = regexp.MustCompile(`https?://[^` + pySpaceCls + `]+`)
	spaceTabRuns = regexp.MustCompile(`[ \t]+`)
)

// ProseForTells is extract.prose_for_tells.
func ProseForTells(text string) string {
	t := mdImage.ReplaceAllString(text, "")
	t = mdLinkPlain.ReplaceAllString(t, "$1")
	t = mdTableLine.ReplaceAllString(t, "")
	t = mdPipe.ReplaceAllString(t, " ")
	t = mdBullet.ReplaceAllString(t, "")
	t = mdMark.ReplaceAllString(t, "")
	t = bareURL.ReplaceAllString(t, "")
	return pyStrip(spaceTabRuns.ReplaceAllString(t, " "))
}
