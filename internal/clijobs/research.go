package clijobs

// `research` (cli.job_research, dixie/research.py run_research): plan, gather, read, write, verify, keep. The big
// model turns a topic into research questions and web queries; library passages and web results are gathered
// (web pages imported into the library, tagged for the report); the small model pulls claims with verbatim
// quotes from each source, located in the stored text and saved as highlights; the big model writes a cited
// report from those notes only; web citations are checked by the source checker; the report is saved to
// <workspace>/reports/ and into the library, and the graph is built from the highlights. Depth deep adds a
// round for the gaps. Also the agents' deep_research tool (Env.Research).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"dixie/internal/extract"
	"dixie/internal/llm"
	"dixie/internal/rag"
	sc "dixie/internal/sourcecheck"
)

// WebSearch is tools.web_search(ctx, query, max_results): DuckDuckGo's results as numbered text blocks. Set by
// internal/tools/webtools (the web_search tool's search); nil means no web search.
var WebSearch func(ctx context.Context, query string, maxResults int) (string, error)

// researchSearchDelay is the pause between web searches (DuckDuckGo throttles bursts); tests set it to 0.
var researchSearchDelay = time.Second

func init() {
	register(&Command{
		Name: "research",
		Opts: []Opt{Str("--depth", "standard").OneOf("quick", "standard", "deep"), Bool("--library-only"),
			appendStr("--tag").S("-t"), appendStr("--collection").S("-c"), Bool("--no-graph")},
		Pos: []Pos{{Dest: "topic", Rest: true}},
		Run: runResearch,
	})
}

type researchDepth struct{ questions, sources, perQuery, rounds int }

var researchDepths = map[string]researchDepth{"quick": {3, 6, 5, 1}, "standard": {5, 12, 6, 1}, "deep": {7, 20, 8, 2}}

var (
	researchPreferred = []string{".gov", ".mil", ".edu", "archives.", "congress.", "nasa.", "europa.eu", "who.int", "un.org",
		"reuters.", "apnews.", "bbc.", "nytimes.", "washingtonpost.", "theguardian.", "nature.com", "science.org",
		"arxiv.org", "jstor.", "wikipedia.org"}
	researchAvoid = []string{"youtube.com", "facebook.com", "instagram.com", "tiktok.com", "pinterest.", "x.com", "twitter.com",
		"linkedin.com", "amazon.", "quora.com"}
)

// ResearchOptions are research.ResearchOptions.
type ResearchOptions struct {
	Depth              string
	LibraryTags        []string
	LibraryCollections []int64
	Collection         string // where imported web sources and the report are kept
	UseWeb, UseLibrary bool
	PlanModel          string
	ReadModel          string
	WriteModel         string
	Graph, Verify      bool
	CreatedBy          string
}

// DefaultResearchOptions are ResearchOptions() as Python constructs it.
func DefaultResearchOptions() ResearchOptions {
	return ResearchOptions{Depth: "standard", Collection: "Research", UseWeb: true, UseLibrary: true, PlanModel: "big",
		ReadModel: "small", WriteModel: "big", Graph: true, Verify: true, CreatedBy: "research"}
}

type researchNote struct {
	Q                  int
	Claim, Quote, Page string
}

type researchSource struct {
	N      int
	DocID  int64
	Title  string
	URL    string // "" = none
	Origin string
	mu     sync.Mutex
	Notes  []researchNote
}

// ResearchResult is research.ResearchResult.
type ResearchResult struct {
	Topic, Report, Path string
	DocID               int64 // 0 = none
	Sources             []*researchSource
	Verification, Tag   string
}

func (r *ResearchResult) used() int {
	n := 0
	for _, s := range r.Sources {
		if len(s.Notes) > 0 {
			n++
		}
	}
	return n
}

// researchJSON is research._json: a leading <think> block and code fences removed, the outermost [...] or {...}
// parsed.
var (
	researchThinkRe = regexp.MustCompile(`(?i)^<think>[\s\S]*?</think>\s*`)
	researchFenceRe = regexp.MustCompile("(?m)^```(?:json)?|```$")
	researchJSONRe  = regexp.MustCompile(`[\[{][\s\S]*[\]}]`)
	researchThink2  = regexp.MustCompile(`^<think>[\s\S]*?</think>\s*`)
	researchDigits  = pyre(`\d+`)
	researchCiteRe  = pyre(`\[(\d+(?:\s*,\s*\d+)*)\]`)
	researchNumRe   = pyre(`^\d+\.\s*`)
)

func researchJSON(text string) (any, error) {
	t := researchThinkRe.ReplaceAllString(PyStrip(text), "")
	t = PyStrip(researchFenceRe.ReplaceAllString(PyStrip(t), ""))
	m := researchJSONRe.FindString(t)
	if m == "" {
		return nil, &PyError{"ValueError", "no JSON in reply"}
	}
	return pyLoads(m)
}

// researchGet is d.get(k) on a parsed reply; a reply that isn't an object fails as Python's .get would.
func researchGet(v any, k string) (any, error) {
	d, ok := v.(jdict)
	if !ok {
		return nil, &PyError{"AttributeError", fmt.Sprintf("'%s' object has no attribute 'get'", pyTypeName(v))}
	}
	return d.g(k), nil
}

// pyNetloc is urlparse(u).netloc: after the scheme, what follows "//" up to the path, query or fragment.
func pyNetloc(u string) string {
	if m := schemeRe.FindString(u); m != "" {
		u = u[len(m):]
	}
	if !strings.HasPrefix(u, "//") {
		return ""
	}
	rest := u[2:]
	if k := strings.IndexAny(rest, "/?#"); k >= 0 {
		rest = rest[:k]
	}
	return rest
}

// pyIterStrs is [str(x) for x in v] for a decoded JSON value: a list's items, a string's characters, an
// object's keys.
func pyIterStrs(v any) []string {
	switch x := v.(type) {
	case []any:
		out := make([]string, len(x))
		for i, e := range x {
			out[i] = jStr(e)
		}
		return out
	case string:
		var out []string
		for _, r := range x {
			out = append(out, string(r))
		}
		return out
	case jdict:
		out := make([]string, len(x))
		for i, kv := range x {
			out[i] = kv.K
		}
		return out
	}
	return nil
}

// researchRankURLs is research.rank_urls: primary and established sources first, social, video and shops left
// out, at most perDomain per site.
func researchRankURLs(results [][3]string, limit, perDomain int) [][3]string {
	score := func(item [3]string) int {
		host := PyLower(pyNetloc(item[1]))
		for _, p := range researchPreferred {
			if strings.Contains(host, p) {
				return 0
			}
		}
		return 1
	}
	sorted := append([][3]string(nil), results...)
	sort.SliceStable(sorted, func(i, j int) bool { return score(sorted[i]) < score(sorted[j]) })
	seen := map[string]bool{}
	per := map[string]int{}
	var out [][3]string
	for _, item := range sorted {
		u := strings.SplitN(item[1], "#", 2)[0]
		host := strings.TrimPrefix(PyLower(pyNetloc(u)), "www.")
		avoid := seen[u]
		for _, a := range researchAvoid {
			if strings.Contains(host, a) {
				avoid = true
			}
		}
		lu := PyLower(u)
		if avoid || strings.HasSuffix(lu, ".mp4") || strings.HasSuffix(lu, ".mp3") || strings.HasSuffix(lu, ".zip") {
			continue
		}
		if per[host] >= perDomain {
			continue
		}
		seen[u] = true
		per[host]++
		out = append(out, [3]string{item[0], u, item[2]})
		if len(out) >= limit {
			break
		}
	}
	return out
}

// researchParseSearch is research.parse_search: web_search's text as (title, url, snippet).
func researchParseSearch(text string) [][3]string {
	// re.split(r"\n(?=\d+\. )", text)
	var blocks []string
	start := 0
	for i := 0; i < len(text); i++ {
		if text[i] != '\n' {
			continue
		}
		j := i + 1
		for j < len(text) && text[j] >= '0' && text[j] <= '9' {
			j++
		}
		if j > i+1 && strings.HasPrefix(text[j:], ". ") {
			blocks = append(blocks, text[start:i])
			start = i + 1
		}
	}
	blocks = append(blocks, text[start:])
	var out [][3]string
	for _, b := range blocks {
		var lines []string
		for _, ln := range pySplitLines(PyStrip(b)) {
			lines = append(lines, PyStrip(ln))
		}
		if len(lines) >= 2 && strings.HasPrefix(lines[1], "http") {
			out = append(out, [3]string{researchNumRe.ReplaceAllString(lines[0], ""), lines[1], strings.Join(lines[2:], " ")})
		}
	}
	return out
}

const researchPlanPrompt = `You are planning a research report.
Topic: {topic}
{library}
Write {n} research questions that together answer the topic well (who, what, when, evidence, competing
explanations, open issues), and {q} web search queries likely to find primary sources (official documents,
hearings, reports) and serious reporting. Return JSON only:
{"title": "...", "questions": ["..."], "queries": ["..."]}`

const researchReadPrompt = `Research questions:
{questions}

Source [{n}]: "{title}"
{text}

From this source only, extract up to {k} notes that help answer the questions. Each note: the question
number, a one-sentence claim in your words, and a VERBATIM quote of 1-3 sentences copied exactly from the
source text that supports it, plus the page label shown in [page ...] markers if any. Skip anything the
source does not say. Return JSON only:
{"notes": [{"q": 1, "claim": "...", "quote": "...", "page": "..."}]}`

const researchWritePrompt = `Write a research report in Markdown on: {topic}

Use ONLY the numbered notes below. Cite every factual sentence with the source number in square brackets,
e.g. "... in 2004 [3]." Put short verbatim quotes in double quotes where they matter. Mark each claim
[FACT] (stated by a source), [INFERRED] (follows necessarily from facts) or [HYPOTHESIS] (needs verification;
add "(basis: ...)"). Where sources disagree, say so and cite both. Do not invent sources, numbers or quotes.

Structure:
# {title}
_One-line scope and date of this report._
## Summary  (5-8 bullets)
## <one section per research question, as a heading in your words>
## Where sources disagree
## Timeline  (only if the notes contain dates; "- YYYY-MM-DD: event [n]")
## Gaps and open questions
(no Sources section: it is added automatically)

Research questions:
{questions}

Sources:
{sources}

Notes:
{notes}`

const researchGapsPrompt = `Here is a draft research report on "{topic}". List what is missing or weakly supported, as up to
{q} web search queries that would fill the gaps (primary sources preferred). Return JSON only:
{"queries": ["..."]}

{report}`

// fill is str.format over named fields ({{ and }} are not used by these prompts outside the JSON examples,
// which are written with single braces here).
func fill(tmpl string, kv ...string) string { return strings.NewReplacer(kv...).Replace(tmpl) }

func researchNumbered(qs []string) string {
	lines := make([]string, len(qs))
	for i, q := range qs {
		lines[i] = fmt.Sprintf("%d. %s", i+1, q)
	}
	return strings.Join(lines, "\n")
}

// Research is research.run_research.
func (e *Env) Research(ctx context.Context, topic string, o ResearchOptions, taskID int) (*ResearchResult, error) {
	cfg, ok := researchDepths[o.Depth]
	if !ok {
		cfg = researchDepths["standard"]
	}
	slug := slugify(topic, 48)
	tag := Trunc("research-"+slug, 60)
	meta := llm.Meta{Kind: "research", Agent: o.CreatedBy, TaskID: taskID}
	planRef, err := e.resolve(ctx, o.PlanModel)
	if err != nil {
		return nil, err
	}
	readRef, err := e.resolve(ctx, o.ReadModel)
	if err != nil {
		return nil, err
	}
	writeRef, err := e.resolve(ctx, o.WriteModel)
	if err != nil {
		return nil, err
	}
	model := e.model()
	ask := func(ref llm.ModelRef, prompt string, temp float64, maxTokens int) (string, error) {
		res, err := model.Complete(ctx, ref, []llm.Message{llm.User(prompt)}, llm.Options{Temperature: llm.Temp(temp),
			MaxTokens: maxTokens, Meta: meta})
		return res.Text, err
	}
	home, err := e.ensureCollectionDesc(ctx, o.Collection, "research", "Research reports and the web sources they imported", "")
	if err != nil {
		return nil, err
	}
	filters := rag.Options{Tags: o.LibraryTags, Collections: o.LibraryCollections}
	search := func(q string, k int) ([]rag.Chunk, error) {
		f := filters
		f.TopK = k
		res, err := rag.Search(ctx, e.Pool, e.embedder(), q, f)
		return res.Chunks, err
	}
	// 1. plan
	libHint := ""
	if o.UseLibrary {
		if hits, err := search(topic, 8); err == nil {
			var titles []string
			seen := map[string]bool{}
			for _, c := range hits {
				if !seen[c.DocumentTitle] {
					seen[c.DocumentTitle] = true
					titles = append(titles, c.DocumentTitle)
				}
			}
			if len(titles) > 8 {
				titles = titles[:8]
			}
			if len(titles) > 0 {
				libHint = "The library already holds: " + strings.Join(titles, "; ")
			}
		}
	}
	e.Sayf("planning (%s)…", o.Depth)
	raw, err := ask(planRef, fill(researchPlanPrompt, "{topic}", topic, "{library}", libHint, "{n}", fmt.Sprint(cfg.questions),
		"{q}", fmt.Sprint(cfg.questions+3)), 0.3, 1500)
	if err != nil {
		return nil, err
	}
	var plan any = jdict{}
	if v, err := researchJSON(raw); err == nil { // a reply that isn't JSON: {} (Python's except ValueError)
		plan = v
	}
	pq, err := researchGet(plan, "questions")
	if err != nil {
		return nil, err
	}
	questions := pyIterStrs(pq)
	if !jTruthy(pq) {
		questions = []string{topic}
	}
	questions = questions[:min(len(questions), cfg.questions)]
	pqs, _ := researchGet(plan, "queries")
	queries := pyIterStrs(pqs)
	if !jTruthy(pqs) {
		queries = []string{topic}
	}
	queries = queries[:min(len(queries), cfg.questions+3)]
	pt, _ := researchGet(plan, "title")
	title := topic
	if jTruthy(pt) {
		title = jStr(pt)
	}
	e.Say("questions:\n" + researchNumbered(questions))

	var sources []*researchSource
	byDoc := map[int64]*researchSource{}
	addSource := func(docID int64, t, u, origin string) *researchSource {
		if s := byDoc[docID]; s != nil {
			return s
		}
		s := &researchSource{N: len(sources) + 1, DocID: docID, Title: t, URL: u, Origin: origin}
		sources = append(sources, s)
		byDoc[docID] = s
		return s
	}
	gather := func(qs []string, budget int) ([]*researchSource, error) {
		var fresh []*researchSource
		if o.UseLibrary {
			for _, q := range questions {
				hits, err := search(q, 4)
				if err != nil {
					e.Sayf("library search failed: %s", excName(err))
					break
				}
				for _, c := range hits {
					if byDoc[c.DocumentID] != nil || !(c.Score > 0.35) {
						continue
					}
					var u *string
					if err := e.Pool.QueryRow(ctx, "SELECT url FROM documents WHERE id=$1", c.DocumentID).Scan(&u); err != nil && !isNoRows(err) {
						return nil, err
					}
					fresh = append(fresh, addSource(c.DocumentID, c.DocumentTitle, strp(u), "library"))
				}
			}
		}
		if o.UseWeb && budget > 0 {
			var found [][3]string
			for _, q := range qs {
				var text string
				var err error
				if WebSearch == nil {
					err = &PyError{"RuntimeError", "no web search"}
				} else {
					text, err = WebSearch(ctx, q, cfg.perQuery)
				}
				if err != nil {
					e.Sayf("search '%s' failed: %s", q, excName(err))
				} else {
					found = append(found, researchParseSearch(text)...)
				}
				if researchSearchDelay > 0 {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(researchSearchDelay):
					}
				}
			}
			known := map[string]bool{}
			for _, s := range sources {
				if s.URL != "" {
					known[s.URL] = true
				}
			}
			var picks [][3]string
			for _, p := range researchRankURLs(found, budget*2, 2) {
				if !known[p[1]] {
					picks = append(picks, p)
				}
			}
			type fetched struct {
				id   int64
				t, u string
				ok   bool
			}
			got := make([]fetched, len(picks))
			sem := make(chan struct{}, 3)
			var wg sync.WaitGroup
			for i, p := range picks {
				wg.Add(1)
				go func(i int, p [3]string) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					id, _, t, err := e.ingestTarget(ctx, p[1], []string{tag}, o.CreatedBy, &home.ID)
					if err != nil || id == 0 {
						return
					}
					if t == "" {
						t = p[0]
					}
					got[i] = fetched{id, t, p[1], true}
				}(i, p)
			}
			wg.Wait()
			n := 0
			for _, g := range got {
				if !g.ok || n >= budget {
					continue
				}
				n++
				fresh = append(fresh, addSource(g.id, g.t, g.u, "web"))
			}
			e.Sayf("web: %d source(s) imported from %d candidates", n, len(picks))
		}
		return fresh, nil
	}
	qtext := researchNumbered(questions)
	read := func(batch []*researchSource) error {
		sem := make(chan struct{}, 3)
		var wg sync.WaitGroup
		var mu sync.Mutex
		var firstErr error
		for _, s := range batch {
			wg.Add(1)
			go func(s *researchSource) {
				defer wg.Done()
				if err := e.researchReadOne(ctx, s, readRef, ask, qtext, tag, o.CreatedBy, sem); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
				}
			}(s)
		}
		wg.Wait()
		if firstErr != nil {
			return firstErr
		}
		n := 0
		for _, s := range batch {
			n += len(s.Notes)
		}
		e.Sayf("read %d source(s): %d located quote(s)", len(batch), n)
		return nil
	}
	write := func() (string, error) {
		var srcLines, noteLines []string
		used, nn := 0, 0
		for _, s := range sources {
			if len(s.Notes) == 0 {
				continue
			}
			used++
			where := " — library doc " + fmt.Sprint(s.DocID)
			if s.URL != "" {
				where = " — " + s.URL
			}
			srcLines = append(srcLines, fmt.Sprintf("[%d] %s%s", s.N, s.Title, where))
			for _, n := range s.Notes {
				nn++
				noteLines = append(noteLines, fmt.Sprintf("[%d] (Q%d, p. %s) %s | \"%s\"", s.N, n.Q, n.Page, n.Claim, n.Quote))
			}
		}
		e.Sayf("writing from %d note(s) across %d source(s)…", nn, used)
		return ask(writeRef, fill(researchWritePrompt, "{topic}", topic, "{title}", title, "{questions}", qtext,
			"{sources}", strings.Join(srcLines, "\n"), "{notes}", Trunc(strings.Join(noteLines, "\n"), 60000)), 0.3, 6000)
	}
	// 2-4. gather, read, write; deep adds a gap round
	batch, err := gather(queries, cfg.sources)
	if err != nil {
		return nil, err
	}
	if err := read(batch); err != nil {
		return nil, err
	}
	anyNotes := false
	for _, s := range sources {
		anyNotes = anyNotes || len(s.Notes) > 0
	}
	if !anyNotes {
		return nil, &PyError{"RuntimeError", "no usable sources: nothing found or nothing quotable (try another topic wording, " +
			"or --library-only with a tag that has documents)"}
	}
	report, err := write()
	if err != nil {
		return nil, err
	}
	for r := 0; r < cfg.rounds-1; r++ {
		var extra []string
		if raw, err := ask(planRef, fill(researchGapsPrompt, "{topic}", topic, "{q}", "4", "{report}", Trunc(report, 20000)), 0.3, 800); err == nil {
			if v, err := researchJSON(raw); err == nil {
				if q, err := researchGet(v, "queries"); err == nil {
					extra = pyIterStrs(q)
					if !jTruthy(q) {
						extra = nil
					}
					extra = extra[:min(len(extra), 4)]
				}
			}
		}
		if len(extra) == 0 {
			break
		}
		e.Say("second round for gaps: " + strings.Join(extra, "; "))
		batch, err := gather(extra, max(4, cfg.sources/2))
		if err != nil {
			return nil, err
		}
		if err := read(batch); err != nil {
			return nil, err
		}
		if report, err = write(); err != nil {
			return nil, err
		}
	}
	report = researchThink2.ReplaceAllString(PyStrip(report), "")
	// [n] citations become links where the source has a URL, so the source checker can verify them
	urls := map[int]string{}
	for _, s := range sources {
		if s.URL != "" {
			urls[s.N] = s.URL
		}
	}
	report = researchLinkCitations(report, urls)
	var used []*researchSource
	for _, s := range sources {
		if len(s.Notes) > 0 {
			used = append(used, s)
		}
	}
	var lines []string
	for _, s := range used {
		u := ""
		if s.URL != "" {
			u = " — <" + s.URL + ">"
		}
		lines = append(lines, fmt.Sprintf("%d. %s%s (library doc %d, %d quote(s) highlighted, tag #%s)", s.N, s.Title, u, s.DocID,
			len(s.Notes), tag))
	}
	report += "\n\n## Sources\n" + strings.Join(lines, "\n")
	// 5. verify
	verification := ""
	anyURL := false
	for _, s := range used {
		anyURL = anyURL || s.URL != ""
	}
	if o.Verify && anyURL {
		e.Say("checking citations…")
		verification = e.verifyReport(ctx, report, o.CreatedBy)
		report += "\n\n## Verification\n" + verification + "\n\nVerified means the quoted words were found on the cited page; " +
			"partial means the claim's names, figures or dates were found without a quote; unsupported means neither was found."
	}
	// 6. keep
	outDir := filepath.Join(e.Workspace, "reports")
	if err := os.MkdirAll(outDir, 0o777); err != nil {
		return nil, err
	}
	now := time.Now()
	path := filepath.Join(outDir, slug+"-"+now.Format("20060102-1504")+".md")
	if err := os.WriteFile(path, []byte(report), 0o666); err != nil {
		return nil, err
	}
	src := &extract.Source{Title: "Report: " + title, Kind: "report", Pages: []extract.Page{{Label: "report", Text: report}},
		Published: now.Format("2006-01-02"), Meta: map[string]any{"topic": topic, "depth": o.Depth, "sources": len(used), "path": path}}
	docID, _, err := e.ingestSource(ctx, src, "report:"+filepath.Base(path), normalizeTags([]string{tag, "report"}), o.CreatedBy, &home.ID)
	if err != nil {
		return nil, err
	}
	if o.Graph {
		e.Say("building the graph from the highlighted quotes…")
		for _, s := range used {
			e.graphExtractTool(ctx, s.DocID, "marks", 1, 5, o.ReadModel, o.CreatedBy) // a failure is the tool's output, as tools.execute returns it
		}
	}
	msg := "report saved: " + path
	if docID != 0 {
		msg += fmt.Sprintf(" (library doc %d)", docID)
	}
	e.Say(msg)
	return &ResearchResult{Topic: topic, Report: report, Path: path, DocID: docID, Sources: sources, Verification: verification, Tag: tag}, nil
}

// researchLinkCitations is the re.sub(r"\[(\d+(?:\s*,\s*\d+)*)\](?!\()", link, report) step.
func researchLinkCitations(report string, urls map[int]string) string {
	var b strings.Builder
	last := 0
	for _, m := range researchCiteRe.FindAllStringSubmatchIndex(report, -1) {
		if m[1] < len(report) && report[m[1]] == '(' {
			continue
		}
		b.WriteString(report[last:m[0]])
		var parts []string
		for _, x := range researchDigits.FindAllString(report[m[2]:m[3]], -1) {
			n := atoiPy(x)
			if u, ok := urls[n]; ok {
				parts = append(parts, fmt.Sprintf("[[%d]](%s)", n, u))
			} else {
				parts = append(parts, fmt.Sprintf("[%d]", n))
			}
		}
		b.WriteString(strings.Join(parts, " "))
		last = m[1]
	}
	b.WriteString(report[last:])
	return b.String()
}

// researchReadOne is run_research's read().one: the source's pages to the small model, its notes' quotes located
// and saved as highlights.
func (e *Env) researchReadOne(ctx context.Context, s *researchSource, ref llm.ModelRef,
	ask func(llm.ModelRef, string, float64, int) (string, error), qtext, tag, createdBy string, sem chan struct{}) error {
	pages, err := e.getPages(ctx, s.DocID)
	if err != nil {
		return err
	}
	var text strings.Builder
	n := 0
	for _, p := range pages {
		piece := "\n[page " + p.Label + "]\n" + p.Text
		text.WriteString(piece)
		n += runeLen(piece)
		if n > 24000 {
			break
		}
	}
	sem <- struct{}{}
	out, err := ask(ref, fill(researchReadPrompt, "{questions}", qtext, "{n}", fmt.Sprint(s.N), "{title}", s.Title,
		"{text}", Trunc(text.String(), 24000), "{k}", "8"), 0.1, 2500)
	var nv any
	if err == nil {
		var v any
		if v, err = researchJSON(out); err == nil {
			nv, err = researchGet(v, "notes")
		}
	}
	<-sem
	if err != nil {
		return nil // the source gives no notes (Python's except: return)
	}
	var notes []any
	if jTruthy(nv) {
		switch x := nv.(type) {
		case []any:
			notes = x
		case string, jdict: // iterated as characters or keys, each a str without .get
			return &PyError{"AttributeError", "'str' object has no attribute 'get'"}
		default:
			return &PyError{"TypeError", fmt.Sprintf("'%s' object is not iterable", pyTypeName(nv))}
		}
	}
	for _, raw := range notes {
		note, ok := raw.(jdict)
		if !ok {
			return &PyError{"AttributeError", fmt.Sprintf("'%s' object has no attribute 'get'", pyTypeName(raw))}
		}
		quote := PyStrip(jOrStr(note.g("quote")))
		if runeLen(quote) < 12 {
			continue
		}
		idx, start, end, found := locateQuote(pages, quote, nil)
		if !found {
			continue
		}
		var body, label string
		for _, p := range pages {
			if p.Idx == idx {
				body, label = p.Text, p.Label
				break
			}
		}
		exact := string([]rune(body)[start:end])
		q := 0
		if v := note.g("q"); jTruthy(v) {
			if n, ok := jInt(v); ok {
				q = n
			}
		}
		claim := Trunc(jOrStr(note.g("claim")), 400)
		s.mu.Lock()
		dup := false
		for _, n := range s.Notes {
			if n.Quote == exact {
				dup = true
			}
		}
		if !dup {
			s.Notes = append(s.Notes, researchNote{q, claim, exact, label})
		}
		s.mu.Unlock()
		if dup {
			continue
		}
		var exists bool
		if err := e.Pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM (SELECT quote FROM annotations WHERE document_id=$1 AND $2 = ANY(tags) "+
			"ORDER BY page_idx, start_offset NULLS LAST, id LIMIT 500) a WHERE quote=$3)", s.DocID, normalizeTags([]string{tag})[0], exact).
			Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		tags := []string{tag}
		if q != 0 {
			tags = append(tags, fmt.Sprintf("q%d", q))
		}
		if _, err := e.Pool.Exec(ctx, "INSERT INTO annotations(document_id,page_idx,start_offset,end_offset,quote,note,kind,tags,created_by,"+
			"embedding) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)", s.DocID, idx, start, end, exact, claim, "highlight",
			normalizeTags(tags), createdBy, nil); err != nil {
			return err
		}
	}
	return nil
}

// verifyReport is research.verify_report: the report's linked citations checked; a short summary with the weak
// ones listed.
func (e *Env) verifyReport(ctx context.Context, report, who string) string {
	cits := sc.CitationsFromText(report, nil, 0)
	if len(cits) == 0 {
		return "(no linked citations to check)"
	}
	site := e.Pool.Config().ConnConfig.Database
	res, err := sc.CheckCitations(ctx, e.Pool, site, cits, sc.CheckOpts{DocumentRef: "report:" + who, TriggeredBy: who,
		Trigger: "research", DeadlineS: sc.FloatNum(240)})
	if err != nil {
		return fmt.Sprintf("(citation check failed: %s)", researchExc(err))
	}
	s := sc.Summarize(res)
	var order []string
	counts := map[string]int{}
	citsOut, _ := s.Get("citations").([]any)
	for _, c := range citsOut {
		v := jStr(c.(*sc.Obj).Get("verdict"))
		if _, ok := counts[v]; !ok {
			order = append(order, v)
		}
		counts[v]++
	}
	sort.SliceStable(order, func(i, j int) bool { return counts[order[i]] > counts[order[j]] })
	var parts []string
	for _, k := range order {
		parts = append(parts, fmt.Sprintf("%s %d", k, counts[k]))
	}
	first := ""
	if len(cits) >= sc.MaxCitations {
		first = "; first 60 checked"
	}
	lines := []string{fmt.Sprintf("**Citation check:** %s · %s (of %d linked sentences%s)", jStr(s.Get("verdict")),
		strings.Join(parts, ", "), len(cits), first)}
	for _, c := range citsOut {
		co := c.(*sc.Obj)
		v := jStr(co.Get("verdict"))
		if v != "unsupported" && v != "unreachable" {
			continue
		}
		claim := ""
		for _, x := range cits {
			if x.Ref == jStr(co.Get("ref")) {
				claim = x.Claim
				break
			}
		}
		mark, ok := sc.VerdictMark[v]
		if !ok {
			mark = "•"
		}
		lines = append(lines, fmt.Sprintf("- %s %s: \"%s\" → %s", mark, v, Trunc(claim, 140), jStr(co.Get("url"))))
	}
	return strings.Join(lines[:min(25, len(lines))], "\n")
}

// researchExc is f"{type(exc).__name__}: {exc}" for the source checker's errors (its ValueErrors).
func researchExc(err error) string {
	var pe *PyError
	if errors.As(err, &pe) {
		return pe.Error()
	}
	return "ValueError: " + err.Error()
}

// runResearch is cli.job_research: a task on the board for the run, the collections by name, then the run.
func runResearch(ctx context.Context, env *Env, a Args) (any, error) {
	words := a.Strs("topic")
	if len(words) == 0 {
		return nil, &ArgError{"dixie research", "the following arguments are required: topic"}
	}
	o := DefaultResearchOptions()
	o.Depth = a.Str("depth")
	o.LibraryTags = a.Strs("tag")
	o.UseWeb = !a.Bool("library_only")
	o.Graph = !a.Bool("no_graph")
	_, err := env.ResearchJob(ctx, strings.Join(words, " "), o, a.Strs("collection"))
	return nil, err // the ResearchResult isn't a dict: the job's result is null, as in Python
}

// ResearchJob is job_research: the board task (in progress, then review or failed), then the run.
func (e *Env) ResearchJob(ctx context.Context, topic string, o ResearchOptions, collections []string) (*ResearchResult, error) {
	var taskID int
	if err := e.Pool.QueryRow(ctx, "INSERT INTO tasks(title,description,agent_id,status,position) VALUES($1,$2,$3,$4,"+
		"(SELECT coalesce(max(position),0)+1 FROM tasks WHERE status=$4)) RETURNING id", Trunc("Research: "+topic, 120),
		"depth "+o.Depth, nil, "in_progress").Scan(&taskID); err != nil {
		return nil, err
	}
	for _, name := range collections {
		c, err := e.getCollection(ctx, name)
		if err != nil {
			return nil, err
		}
		if c == nil {
			return nil, valueError("no collection '%s'", name)
		}
		o.LibraryCollections = append(o.LibraryCollections, c.ID)
	}
	res, err := e.Research(ctx, topic, o, taskID)
	if err != nil {
		if _, uerr := e.Pool.Exec(context.WithoutCancel(ctx), "UPDATE tasks SET result=$2, updated_at=now() WHERE id=$1", taskID,
			"failed: "+researchErrText(err)); uerr != nil {
			return nil, uerr
		}
		return nil, err
	}
	result := fmt.Sprintf("Report: %s\nLibrary doc %s, %d sources, tag #%s\n%s", res.Path, pyIntOrNone(res.DocID), res.used(), res.Tag,
		res.Verification)
	if _, err := e.Pool.Exec(ctx, "UPDATE tasks SET status='review', result=$2, updated_at=now() WHERE id=$1", taskID, result); err != nil {
		return nil, err
	}
	return res, nil
}

func pyIntOrNone(n int64) string {
	if n == 0 {
		return "None"
	}
	return fmt.Sprint(n)
}

// researchErrText is f"{type(exc).__name__}: {exc}".
func researchErrText(err error) string {
	var pe *PyError
	if errors.As(err, &pe) {
		return pe.Error()
	}
	return pyExc(err)
}
