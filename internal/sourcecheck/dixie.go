package sourcecheck

// Dixie's entry points (dixie/sourcecheck_host.py): check a list of citations or one page against the profile's
// database, citations from free text, and the compact summary the tools hand to models.

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// CitationIn is one citation as the tools pass it: {ref?, url, claim, title?, quote?}.
type CitationIn struct {
	Ref, URL, Claim, Title, Quote string
}

// CheckOpts are check_citations' keyword arguments.
type CheckOpts struct {
	Policy      string   // default open_web_research
	Methods     []string // nil: the policy's
	DocumentRef string   // default "dixie"
	Trigger     string   // default "tool"
	TriggeredBy string   // default "dixie"
	DeadlineS   Num      // default 90.0
	Host        *DixieHost
}

// CheckCitations is sourcecheck_host.check_citations: validate, then check the document.
func CheckCitations(ctx context.Context, pool *pgxpool.Pool, site string, cits []CitationIn, o CheckOpts) (*DocumentResult, error) {
	if len(cits) == 0 {
		return nil, fmt.Errorf("no citations to check")
	}
	if len(cits) > MaxCitations {
		return nil, fmt.Errorf("at most %d citations per check", MaxCitations)
	}
	for i, c := range cits {
		if !(strings.HasPrefix(c.URL, "http://") || strings.HasPrefix(c.URL, "https://")) || pyStrip(c.Claim) == "" {
			return nil, fmt.Errorf("citation %d: an http(s) url and a claim are required", i+1)
		}
	}
	if o.Policy == "" {
		o.Policy = DefaultPolicyName
	}
	if !contains(Policies, o.Policy) {
		return nil, fmt.Errorf("policy must be one of %s", strings.Join(Policies, ", "))
	}
	if o.DocumentRef == "" {
		o.DocumentRef = "dixie"
	}
	if o.Trigger == "" {
		o.Trigger = "tool"
	}
	if o.TriggeredBy == "" {
		o.TriggeredBy = "dixie"
	}
	if o.DeadlineS == (Num{}) {
		o.DeadlineS = FloatNum(90)
	}
	host := o.Host
	if host == nil {
		host = NewDixieHost(pool, site)
	}
	if err := EnsureSchema(ctx, pool); err != nil {
		return nil, err
	}
	var cs []Citation
	for i, c := range cits {
		ref := c.Ref
		if ref == "" {
			ref = fmt.Sprintf("C%d", i+1)
		}
		cit := Citation{Ref: ref, URL: pyStrip(c.URL), ClaimText: pyStrip(c.Claim)}
		if c.Title != "" {
			cit.PrintedTitle = sp(pyStrip(c.Title))
		}
		if c.Quote != "" {
			cit.Quote = sp(pyStrip(c.Quote))
		}
		cs = append(cs, cit)
	}
	pol, err := ResolvePolicy(ctx, o.Policy, host.Store())
	if err != nil {
		return nil, err
	}
	if len(o.Methods) > 0 {
		pol.Name += "+custom"
		pol.Methods = append([]string{}, o.Methods...)
	}
	b := DefaultBudget()
	b.DeadlineS = o.DeadlineS
	return CheckDocument(ctx, Document{Caller: "dixie", DocumentRef: o.DocumentRef, Site: site, Citations: cs, Policy: &pol,
		Budget: b, TriggerKind: o.Trigger, TriggeredBy: o.TriggeredBy}, host)
}

// CheckPageURL is sourcecheck_host.check_page_url.
func CheckPageURL(ctx context.Context, pool *pgxpool.Pool, site, url string, fresh bool, host *DixieHost) (*PageRecord, error) {
	if !(strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://")) {
		return nil, fmt.Errorf("an http(s) url is required")
	}
	if host == nil {
		host = NewDixieHost(pool, site)
	}
	if err := EnsureSchema(ctx, pool); err != nil {
		return nil, err
	}
	b := DefaultBudget()
	b.Fresh = fresh
	return CheckPage(ctx, url, host, PageOpts{Budget: &b})
}

// ---------------------------------------------------------------- citations from free text

var (
	linkRe         = regexp.MustCompile(`\[((?:[^\[\]\n]|\[[^\[\]\n]*\])+)\]\((https?://[^)` + pySpaceCls + `]+)\)`)
	headingLineRe  = regexp.MustCompile(`(?m)^#+.*$`)
	boldMarkRe     = regexp.MustCompile(`\*\*|__`)
	paraRe         = rx(`\n\s*\n`)
	parenCitesRe   = rx(`([.!?])\s*(\((?:\[[^\]]+\]\([^)]+\)[,;\s]*)+\))`)
	parenLinksRe   = rx(`\(\s*(?:\[[^\]\n]+\]\([^)\s]+\)[,;\s]*)+\)`)
	emptyParensRe  = rx(`\(\s*\)`)
	markTagRe      = rx(`\[(?:\d+(?:\s*,\s*\d+)*|FACT|INFERRED|HYPOTHESIS)\]`)
	spaceBeforePun = rx(`\s+([.,;])`)
)

func sentStart(r rune) bool {
	return r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(`"'*([`, r)
}

// splitSentences is re.split(r"(?<=[.!?])\s+(?=[A-Z0-9\"'*(\[])", para).
func splitSentences(para string) []string {
	r := []rune(para)
	var out []string
	last := 0
	for i := 1; i < len(r); i++ {
		if !isPySpace(r[i]) || !strings.ContainsRune(".!?", r[i-1]) {
			continue
		}
		j := i
		for j < len(r) && isPySpace(r[j]) {
			j++
		}
		if j < len(r) && sentStart(r[j]) {
			out = append(out, string(r[last:i]))
			last = j
			i = j
		}
	}
	return append(out, string(r[last:]))
}

// Sentences is sourcecheck_host.sentences.
func Sentences(text string) []string {
	text = headingLineRe.ReplaceAllString(text, "")
	text = boldMarkRe.ReplaceAllString(text, "")
	var out []string
	for _, para := range splitRx(paraRe, text) {
		para = pyJoinFields(para)
		if para == "" {
			continue
		}
		para = parenCitesRe.subFunc(para, func(s string, loc []int) string { return " " + grp(s, loc, 2) + grp(s, loc, 1) })
		for _, s := range splitSentences(para) {
			if pyStrip(s) != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// CitationsFromText is sourcecheck_host.citations_from_text: one citation per markdown link of every sentence.
func CitationsFromText(content string, ownHosts []string, maxCitations int) []CitationIn {
	if maxCitations <= 0 {
		maxCitations = MaxCitations
	}
	var out []CitationIn
	seen := map[string]bool{}
	for _, sent := range Sentences(content) {
		links := linkRe.FindAllStringSubmatch(sent, -1)
		if len(links) == 0 {
			continue
		}
		claim := parenLinksRe.sub(sent, "")
		claim = linkRe.ReplaceAllString(claim, "$1")
		claim = emptyParensRe.sub(claim, "")
		claim = markTagRe.sub(claim, "")
		claim = pyStrip(spaceBeforePun.subFunc(pyJoinFields(claim), func(s string, loc []int) string { return grp(s, loc, 1) }))
		if runeLen(claim) < 25 {
			continue
		}
		for _, l := range links {
			title, url := l[1], l[2]
			own := false
			for _, h := range ownHosts {
				if strings.HasSuffix(HostOf(url), h) {
					own = true
				}
			}
			if own || seen[url+"\x00"+claim] {
				continue
			}
			seen[url+"\x00"+claim] = true
			out = append(out, CitationIn{Ref: fmt.Sprintf("L%d", len(out)+1), URL: url, Claim: claim, Title: pyStrip(title)})
			if len(out) >= maxCitations {
				return out
			}
		}
	}
	return out
}

// ---------------------------------------------------------------- presentation

// VerdictMark is the mark render_markdown puts before a verdict.
var VerdictMark = map[string]string{"verified": "✅", "partial": "🟡", "unsupported": "❌", "unreachable": "⛔", "unchecked": "❔",
	"contradicted": "❌"}

var summaryKeep = setOf("quote", "match", "found", "missing", "outside_body", "printed", "page_title", "status", "final_url",
	"probabilities", "chunk_text")

// Summarize is sourcecheck_host.summarize: the compact shape tools return to models.
func Summarize(res *DocumentResult) *Obj {
	var pname any
	if res.Policy != nil {
		pname = res.Policy.Get("name")
	}
	sents := []any{}
	for _, s := range res.Sentences {
		sents = append(sents, O("claim", s.ClaimText, "verdict", s.Verdict, "why", s.Why))
	}
	cits := []any{}
	for _, c := range res.Citations {
		fs := []any{}
		for _, f := range c.Findings {
			if f.Check == "paraphrase" && f.Outcome == "not_requested" {
				continue
			}
			ev := &Obj{}
			if f.Evidence != nil {
				for i, k := range f.Evidence.Keys {
					if summaryKeep[k] {
						ev.Set(k, f.Evidence.Vals[i])
					}
				}
			}
			fs = append(fs, O("check", f.Check, "outcome", f.Outcome, "why", f.Why, "evidence", ev))
		}
		cits = append(cits, O("ref", c.Ref, "url", c.URL, "verdict", c.Verdict, "why", c.Why, "findings", fs))
	}
	pages := []any{}
	for _, p := range res.Pages {
		var via any
		if p.Capture != nil {
			via = p.Capture.Method
		}
		pages = append(pages, O("url", p.URL, "liveness", p.Liveness, "quality", p.Quality, "identity", p.Identity,
			"page_title", p.PageTitle, "fetched_via", via))
	}
	skipped := res.Skipped
	if skipped == nil {
		skipped = []any{}
	}
	return O("run_id", res.RunID, "verdict", res.Verdict, "policy", pname, "sentences", sents, "citations", cits, "pages", pages,
		"skipped", skipped)
}

// RenderMarkdown is sourcecheck_host.render_markdown.
func RenderMarkdown(res *DocumentResult) string {
	s := Summarize(res)
	lines := []string{fmt.Sprintf("**Source check: %s** · policy `%s` · run %s", pyStrOf(s.Get("verdict")), pyStrOf(s.Get("policy")),
		pyStrOf(s.Get("run_id"))), ""}
	for _, c := range s.Get("citations").([]any) {
		o := c.(*Obj)
		mark, ok := VerdictMark[objStr(o, "verdict")]
		if !ok {
			mark = "•"
		}
		lines = append(lines, fmt.Sprintf("- %s **%s** [%s] %s", mark, objStr(o, "verdict"), objStr(o, "ref"), objStr(o, "url")))
		lines = append(lines, "  "+objStr(o, "why"))
		for _, f := range o.Get("findings").([]any) {
			if fo := f.(*Obj); objStr(fo, "check") == "paraphrase" {
				lines = append(lines, "  _jev reading (not part of the verdict): "+objStr(fo, "outcome")+"_")
				break
			}
		}
	}
	pages := s.Get("pages").([]any)
	if len(pages) > 0 {
		order := []string{}
		by := map[string]*Obj{}
		for _, p := range pages {
			o := p.(*Obj)
			u := objStr(o, "url")
			if _, ok := by[u]; !ok {
				order = append(order, u)
			}
			by[u] = o
		}
		var parts []string
		for _, u := range order {
			p := by[u]
			via := objStr(p, "fetched_via")
			if via == "" {
				via = "-"
			}
			parts = append(parts, fmt.Sprintf("%s → %s, %s via %s", u, objStr(p, "liveness"), objStr(p, "quality"), via))
		}
		lines = append(lines, "", "Pages: "+strings.Join(parts, "; "))
	}
	return strings.Join(lines, "\n")
}
