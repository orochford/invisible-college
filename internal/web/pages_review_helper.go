package web

// The review helper (/review): a model reads one sighting of the review queue beside its page and suggests
// keep, fix or drop, with corrected values and a short reason that quotes the page. Nothing is applied by
// itself: the page shows the suggestion as a diff, and the person accepts it (through the review's own save
// path, POST /review/s/<id>/act with "ai": true, which records the model and what was taken), edits it, or
// ignores it.
//
// Fidelity: every proposed value comes with words copied from the page. The words must be on the page, and the
// value must be backed by them (its numbers, date parts and most of its words); a value that is not is shown
// flagged and left out of what accepting applies. A proposed quote must be in the stored page text, so a fix
// makes the quote findable.
//
// Model: the Extraction role (no fallback: with no model that can run, the button is disabled with the reason).
// When the stored text of a scanned page is poor, the page image is read with the Vision role first, and the
// suggestion is checked against that reading. Usage is recorded as llm_usage kind "review_helper".
//
// Suggestions are cached in review_suggestions (one row per sighting), keyed by a hash of the sighting's fields
// and the page text, so a fix or a re-read page makes the old suggestion stale. The queue can be ordered by the
// cached suggestions ("likely drops first") without changing anything.
//
//	GET  /review/s/helper              {ready, model, vision, reason}
//	GET  /review/s/<id>/suggest      {suggestion} (the cached one if still fresh, else null)
//	POST /review/s/<id>/suggest      {refresh?}: the cached one, or a new one (token, this site's origin, JSON)

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/llm"
	"dixie/internal/modelroles"
	"dixie/internal/paths"
)

const (
	rhRole        = "extraction"
	rhKind        = "review_helper"
	rhMaxTokens   = 4000
	rhVisionMax   = 4000
	rhPageChars   = 14000 // of the sighting's page sent to the model
	rhNextChars   = 3000  // of the next page (a report often runs on)
	rhWindowChars = 300   // around a value's evidence, where the value must be backed
)

// rhFields are the fields the helper may propose, in the order the page shows them, with their labels.
var rhFields = []struct{ K, Label string }{{"date", "date"}, {"time_of_day", "time"}, {"location", "place"},
	{"region", "region"}, {"country", "country"}, {"duration", "duration"}, {"shape", "shape"}, {"color", "colour"},
	{"witnesses", "witnesses"}, {"outcome", "outcome"}, {"summary", "summary"}, {"quote", "quote"}}

func rhLabel(k string) string {
	for _, f := range rhFields {
		if f.K == k {
			return f.Label
		}
	}
	return ""
}

// rhOutcomes are the outcome values extraction uses (clijobs sgOutcomes, without "unknown").
var rhOutcomes = []string{"unresolved", "resolved", "insufficient data", "under analysis", "hoax"}

// ── status ─────────────────────────────────────────────────────────────────────────────────────────────

type rhState struct {
	Ready  bool   `json:"ready"`
	Model  string `json:"model"`
	Vision bool   `json:"vision"`
	Reason string `json:"reason,omitempty"` // why the helper can't run, in plain words
}

// rhTable: the database has review_suggestions (a database not yet migrated, or a read-only preview of one,
// does not).
func (s *Server) rhTable(ctx context.Context) bool {
	var ok bool
	err := s.Pool.QueryRow(ctx, "SELECT to_regclass('review_suggestions') IS NOT NULL").Scan(&ok)
	return err == nil && ok
}

// rhResolve resolves a role's model, or says in plain words why it can't run.
func (s *Server) rhResolve(ctx context.Context, role string) (llm.ModelRef, string) {
	label := map[string]string{"extraction": "Extraction", "vision": "Reading images"}[role]
	ref, err := llm.Resolve(ctx, s.Pool, modelroles.Ref(role), "")
	if err != nil {
		var ru *llm.RoleUnsetError
		if errors.As(err, &ru) || strings.Contains(err.Error(), "has no model yet") {
			return ref, "The helper uses the " + label + " model, and none is set. Choose one in System → Models."
		}
		return ref, "The helper uses the " + label + " model, which can't be reached: " + clipText(err.Error(), 200)
	}
	if p := ModelProblem(ref); p != "" {
		return ref, "The helper uses the " + label + " model (" + ref.Model + "), which can't run here: " + p +
			". Choose another in System → Models."
	}
	return ref, ""
}

func (s *Server) rhStatus(ctx context.Context) rhState {
	if !s.rhTable(ctx) {
		return rhState{Reason: "This database hasn't been updated for the helper yet. Restart Invisible College to update it."}
	}
	ref, why := s.rhResolve(ctx, rhRole)
	if why != "" {
		return rhState{Model: ref.Model, Reason: why}
	}
	_, vwhy := s.rhResolve(ctx, "vision")
	return rhState{Ready: true, Model: ref.Model, Vision: vwhy == ""}
}

// ── what the model reads ────────────────────────────────────────────────────────────────────────────────

// rhInput is a sighting and the page the helper checks it against.
type rhInput struct {
	sg        grObj
	docID     int64
	page      *int64   // the page read (the sighting's, or the one its words were found on)
	label     string   // its label
	guessed   bool     // the sighting has no page; this one was found by its words
	read      []fxPage // the stored pages read: the page, and the start of the next
	readLabel []string
	basis     string
}

func rhStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

var rhWord4Re = regexp.MustCompile(`[\p{L}\p{N}]{4,}`)

// rhGuessPage is the page a sighting with no page is on: where its quote is, else the page with most of its
// words (as the page's own "found by searching" does).
func rhGuessPage(pages []fxPage, quote, location string) *int64 {
	if strings.TrimSpace(quote) != "" {
		if p, _, _, ok := fxLocate(pages, quote, nil); ok {
			return &p
		}
	}
	src := quote
	if strings.TrimSpace(src) == "" {
		src = location
	}
	words := rhWord4Re.FindAllString(strings.ToLower(src), -1)
	if len(words) > 12 {
		words = words[:12]
	}
	if len(words) == 0 {
		return nil
	}
	need := min(3, len(words))
	best, bestN := int64(-1), 0
	for _, p := range pages {
		t := fxNorm(p.Text)
		n := 0
		for _, w := range words {
			if strings.Contains(t, w) {
				n++
			}
		}
		if n >= need && n > bestN {
			best, bestN = p.Idx, n
		}
	}
	if best < 0 {
		return nil
	}
	return &best
}

func (s *Server) rhLoad(ctx context.Context, sid int64) (*rhInput, error) {
	sg, err := s.reviewSighting(ctx, sid)
	if err != nil {
		return nil, err
	}
	if sg == nil {
		return nil, reviewBad("no sighting %d", sid)
	}
	in := &rhInput{sg: sg}
	in.docID, _ = sg.get("document_id").(int64)
	// the sighting's page and the next (only when it has none are all the pages read, to find its words)
	var pages []fxPage
	labels := map[int64]string{}
	if p, ok := sg.get("page_idx").(int64); ok {
		rows, err := s.Pool.Query(ctx, "SELECT idx, coalesce(text, ''), coalesce(label, '') FROM doc_pages WHERE document_id=$1 AND idx >= $2 ORDER BY idx LIMIT 2",
			in.docID, p)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var pg fxPage
			var l string
			if err := rows.Scan(&pg.Idx, &pg.Text, &l); err != nil {
				rows.Close()
				return nil, err
			}
			pages, labels[pg.Idx] = append(pages, pg), l
		}
		rows.Close()
		if len(pages) > 0 && pages[0].Idx == p {
			in.page = &p
		} else {
			pages = nil
		}
	}
	if in.page == nil {
		all, err := s.fxPages(ctx, in.docID)
		if err != nil {
			return nil, err
		}
		if g := rhGuessPage(all, rhStr(sg.get("quote")), rhStr(sg.get("location"))); g != nil {
			in.page, in.guessed = g, true
			for i, pg := range all {
				if pg.Idx == *g {
					pages = all[i:min(i+2, len(all))]
				}
			}
			rows, err := s.Pool.Query(ctx, "SELECT idx, coalesce(label, '') FROM doc_pages WHERE document_id=$1 AND idx >= $2 ORDER BY idx LIMIT 2", in.docID, *g)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var i int64
				var l string
				if rows.Scan(&i, &l) == nil {
					labels[i] = l
				}
			}
			rows.Close()
		}
	}
	label := func(i int64) string {
		if l := labels[i]; l != "" {
			return l
		}
		return strconv.FormatInt(i+1, 10)
	}
	for i, pg := range pages {
		limit := rhPageChars
		if i > 0 {
			limit = rhNextChars
		}
		in.read = append(in.read, fxPage{pg.Idx, cutRunes(pg.Text, limit)})
		in.readLabel = append(in.readLabel, label(pg.Idx))
	}
	if len(in.read) > 0 {
		in.label = in.readLabel[0]
	}
	h := sha256.New()
	for _, f := range rhFields {
		fmt.Fprintf(h, "%s=%q\n", f.K, rhStr(sg.get(f.K)))
	}
	if in.page != nil {
		fmt.Fprintf(h, "page=%d\n", *in.page)
	}
	for _, p := range in.read {
		fmt.Fprintf(h, "[%d]%s\n", p.Idx, p.Text)
	}
	in.basis = hex.EncodeToString(h.Sum(nil))[:32]
	return in, nil
}

// rhPoorText: the stored text of a page is too thin or too garbled to check a sighting against (a scan whose
// OCR failed): fewer than 150 letters, or letters are under half of what isn't space, or most "words" are not.
func rhPoorText(t string) bool {
	letters, other, words, good := 0, 0, 0, 0
	for _, r := range t {
		switch {
		case unicode.IsLetter(r):
			letters++
		case !unicode.IsSpace(r):
			other++
		}
	}
	if letters < 150 || float64(letters) < 0.5*float64(letters+other) {
		return true
	}
	for _, w := range strings.Fields(t) {
		words++
		n := 0
		for _, r := range w {
			if unicode.IsLetter(r) {
				n++
			}
		}
		if n >= 2 && float64(n) >= 0.7*float64(len([]rune(w))) {
			good++
		}
	}
	return words > 0 && float64(good) < 0.5*float64(words)
}

// rhDocFile is the document's file on disk ("" when it is gone) and its sha256 key (for the render cache).
func (s *Server) rhDocFile(ctx context.Context, docID int64) (string, string) {
	var metaRaw *string
	if err := s.Pool.QueryRow(ctx, "SELECT meta::text FROM documents WHERE id=$1", docID).Scan(&metaRaw); err != nil || metaRaw == nil {
		return "", ""
	}
	meta, _ := grDecode([]byte(*metaRaw)).(grObj)
	op, _ := meta.get("original_path").(string)
	lp, _ := meta.get("library_path").(string)
	p := paths.ResolveDocFile(lp, op)
	if p == "" {
		return "", ""
	}
	if st, err := os.Stat(filepath.Clean(p)); err != nil || !st.Mode().IsRegular() {
		return "", ""
	}
	key, _ := meta.get("sha256").(string)
	return filepath.Clean(p), key
}

// ── the model calls ─────────────────────────────────────────────────────────────────────────────────────

var rhThinkRe = regexp.MustCompile(`(?s)^.*</think>\s*`)

// rhComplete is one user message to ref, recorded as kind review_helper. Hugging Face reasoning models are
// asked for low effort (as the batch jobs do), or they may think until the limit and answer nothing.
func (s *Server) rhComplete(ctx context.Context, ref llm.ModelRef, msg llm.Message, maxTokens int) (string, error) {
	var extra map[string]any
	if strings.HasPrefix(ref.Model, "huggingface/") {
		extra = map[string]any{"reasoning_effort": "low"}
	}
	res, err := s.chat().llmClient(s).Complete(ctx, ref, []llm.Message{msg}, llm.Options{Temperature: llm.Temp(0),
		MaxTokens: maxTokens, Extra: extra, Meta: llm.Meta{Kind: rhKind}})
	if err != nil {
		return "", err
	}
	return grStrip(rhThinkRe.ReplaceAllString(res.Text, "")), nil
}

// rhReadImage transcribes the page image with the vision model.
func (s *Server) rhReadImage(ctx context.Context, in *rhInput) (string, error) {
	ref, why := s.rhResolve(ctx, "vision")
	if why != "" {
		return "", errors.New(why)
	}
	path, key := s.rhDocFile(ctx, in.docID)
	if path == "" {
		return "", errors.New("the document's file is not on disk")
	}
	var img []byte
	switch suf := strings.ToLower(pySuffix(path)); {
	case suf == ".pdf":
		page, err := s.fxRenderPDF(ctx, path, *in.page, key)
		if err != nil {
			return "", err
		}
		if img, err = fxShrink(page, 2000); err != nil {
			return "", err
		}
	case reviewImageTypes[suf] && *in.page == 0:
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		if img, err = fxShrink(data, 1800); err != nil {
			return "", err
		}
	default:
		return "", errors.New("the document has no page image")
	}
	msg := llm.Message{Role: "user", Parts: []llm.Part{{Type: "text", Text: fxOCRPrompt},
		{Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(img)}}}}
	return s.rhComplete(ctx, ref, msg, rhVisionMax)
}

const rhPromptHead = `You are checking one sighting that was extracted automatically from a source document for a research database of UAP sightings. A person is reviewing it next to the page it came from. Compare the sighting's fields with the page and say whether to keep it as it is, fix it, or drop it.

- keep: the page reports this sighting and its fields agree with the page.
- fix: the page reports this sighting, but some fields are wrong or missing; give the corrected values.
- drop: the page does not report this sighting: it is not on this page, it is general discussion, a list, an index or contents entry, a passing mention with no details, or the extraction made it up.

Rules:
- Use only the page below. Never use outside knowledge and never guess.
- Every value you propose must be backed by words copied exactly from the page (its "evidence"). If you think a field is wrong but the page does not give the right value, do not propose one: say so in the reason.
- Propose only fields that are wrong or missing. Leave out fields that are right.
- Formats: date ISO style (YYYY, YYYY-MM or YYYY-MM-DD), as precise as the page allows; time_of_day like "21:30", "dusk" or "night"; location as written on the page; country as the modern country name in English; duration, shape, color and witnesses briefly, as the page says them; outcome one of: ` + "{outcomes}" + `; summary one sentence; quote 10 to 40 words copied exactly from the page that describe the sighting.
- If the quote is not on the page word for word, propose a quote that is.
- The reason is one or two plain sentences for the person, quoting the page.

Return only JSON:
{"verdict": "keep" | "fix" | "drop",
 "confidence": a number from 0 to 1,
 "reason": "one or two sentences that quote the page",
 "evidence": "the words of the page your reason rests on, copied exactly",
 "changes": [{"field": "date", "value": "1965-08-25", "evidence": "words copied exactly from the page"}]}
Fields you may change: date, time_of_day, location, region, country, duration, shape, color, witnesses, outcome, summary, quote.`

func rhPrompt(in *rhInput, texts []string, labels []string, viaImage bool) string {
	cur := grObj{}
	for _, f := range rhFields {
		var v any
		if x := rhStr(in.sg.get(f.K)); x != "" {
			v = x
		}
		cur = append(cur, grKV{f.K, v})
	}
	var b strings.Builder
	b.WriteString(strings.Replace(rhPromptHead, "{outcomes}", strings.Join(rhOutcomes, ", "), 1))
	b.WriteString("\n\nSIGHTING:\n")
	b.WriteString(pyDumpsC(cur, false))
	b.WriteString("\n\nPAGE:\n")
	for i, t := range texts {
		switch {
		case i == 0 && viaImage:
			fmt.Fprintf(&b, "[p. %s, read from the page image]\n", labels[i])
		case i == 0:
			fmt.Fprintf(&b, "[p. %s]\n", labels[i])
		default:
			fmt.Fprintf(&b, "\n[p. %s, the start of the next page]\n", labels[i])
		}
		b.WriteString(t)
		b.WriteString("\n")
	}
	return b.String()
}

// ── reading and checking the reply ──────────────────────────────────────────────────────────────────────

// rhRaw is the model's reply as it gave it.
type rhRaw struct {
	Verdict    string
	Confidence float64
	Reason     string
	Evidence   string
	Changes    []rhRawChange
}

type rhRawChange struct{ Field, Value, Evidence string }

var rhFenceRe = regexp.MustCompile("(?s)```[a-zA-Z]*\\s*(.*?)\\s*```")

// rhParse reads the reply: the first JSON object in it (code fences and text around it allowed). changes may
// also come as an object {field: {value, evidence}} or {field: value}.
func rhParse(reply string) (rhRaw, error) {
	t := strings.TrimSpace(rhThinkRe.ReplaceAllString(reply, ""))
	if m := rhFenceRe.FindStringSubmatch(t); m != nil {
		t = m[1]
	}
	i := strings.IndexByte(t, '{')
	if i < 0 {
		return rhRaw{}, errors.New("the model's answer has no JSON in it")
	}
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(t[i:]))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return rhRaw{}, errors.New("the model's answer is not valid JSON")
	}
	raw := rhRaw{Verdict: strings.ToLower(strings.TrimSpace(rhStr(m["verdict"]))), Reason: strings.TrimSpace(rhStr(m["reason"])),
		Evidence: strings.TrimSpace(rhStr(m["evidence"])), Confidence: 0.5}
	switch c := m["confidence"].(type) {
	case json.Number:
		if f, err := c.Float64(); err == nil {
			if f > 1 && f <= 100 {
				f /= 100
			}
			raw.Confidence = math.Max(0, math.Min(1, f))
		}
	case string:
		switch strings.ToLower(strings.TrimSpace(c)) {
		case "high":
			raw.Confidence = 0.9
		case "medium":
			raw.Confidence = 0.6
		case "low":
			raw.Confidence = 0.3
		default:
			if f, err := strconv.ParseFloat(strings.TrimSpace(c), 64); err == nil {
				raw.Confidence = math.Max(0, math.Min(1, f))
			}
		}
	}
	add := func(field string, v any) {
		c := rhRawChange{Field: strings.TrimSpace(field)}
		if o, ok := v.(map[string]any); ok {
			c.Value, c.Evidence = rhStr(o["value"]), rhStr(o["evidence"])
			if c.Field == "" {
				c.Field = strings.TrimSpace(rhStr(o["field"]))
			}
		} else {
			c.Value = rhStr(v)
		}
		c.Value, c.Evidence = strings.TrimSpace(c.Value), strings.TrimSpace(c.Evidence)
		raw.Changes = append(raw.Changes, c)
	}
	switch ch := m["changes"].(type) {
	case []any:
		for _, c := range ch {
			add("", c)
		}
	case map[string]any:
		keys := make([]string, 0, len(ch))
		for k := range ch {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			add(k, ch[k])
		}
	}
	return raw, nil
}

// rhChange is one proposed value as the page shows it.
type rhChange struct {
	Field     string `json:"field"`
	Label     string `json:"label"`
	Current   string `json:"current"`
	Value     string `json:"value"`
	Evidence  string `json:"evidence"`
	Supported bool   `json:"supported"`
	Note      string `json:"note,omitempty"` // why it is not supported, or a caution
}

// rhSuggestion is a checked suggestion.
type rhSuggestion struct {
	Verdict       string     `json:"verdict"` // keep, fix, drop, unsure
	ModelVerdict  string     `json:"model_verdict"`
	Confidence    float64    `json:"confidence"`
	Reason        string     `json:"reason"`
	Evidence      string     `json:"evidence"`
	EvidenceFound bool       `json:"evidence_found"`
	Changes       []rhChange `json:"changes"`
	Model         string     `json:"model"`
	UsedVision    bool       `json:"used_vision"`
	Note          string     `json:"note,omitempty"`
	PageIdx       *int64     `json:"page_idx"`
	PageLabel     string     `json:"page_label"`
	CreatedAt     string     `json:"created_at"`
}

// rhNorm is text as the checks compare it: lower case, curly quotes and dashes made plain, words broken across
// lines joined, runs of space made one.
func rhNorm(s string) string {
	s = strings.NewReplacer("’", "'", "‘", "'", "“", `"`, "”", `"`, "–", "-", "—", "-", "­", "", "ﬁ", "fi", "ﬂ", "fl").Replace(s)
	s = rhHyphenBreakRe.ReplaceAllString(s, "$1$2")
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

var rhHyphenBreakRe = regexp.MustCompile(`(\p{L})-\s*\n\s*(\p{L})`)

// rhFind is where evidence is in the (normalized) source: its first part's offset, or -1. Evidence elided with
// "..." must have its parts in order.
func rhFind(src, evidence string) (int, int) {
	e := rhNorm(evidence)
	e = strings.ReplaceAll(e, "…", "...")
	var parts []string
	for _, p := range strings.Split(e, "...") {
		if p = strings.Trim(p, ` "'`); p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return -1, 0
	}
	start, at := -1, 0
	for _, p := range parts {
		i := strings.Index(src[at:], p)
		if i < 0 {
			return -1, 0
		}
		if start < 0 {
			start = at + i
		}
		at += i + len(p)
	}
	return start, at
}

var (
	rhNumRe     = regexp.MustCompile(`\d+`)
	rhWordRe    = regexp.MustCompile(`\p{L}[\p{L}']*`)
	rhISODateRe = regexp.MustCompile(`^(\d{4})(?:-(\d{1,2})(?:-(\d{1,2}))?)?$`)
	rhClockRe   = regexp.MustCompile(`^(\d{1,2})[:.h](\d{2})\b`)
	rhNumWords  = map[string]string{"1": "one", "2": "two", "3": "three", "4": "four", "5": "five", "6": "six",
		"7": "seven", "8": "eight", "9": "nine", "10": "ten", "11": "eleven", "12": "twelve", "15": "fifteen",
		"20": "twenty", "30": "thirty", "45": "forty-five", "60": "sixty", "90": "ninety"}
	rhMonths = []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}
	rhStop   = map[string]bool{"the": true, "and": true, "of": true, "with": true, "near": true, "over": true,
		"from": true, "about": true, "into": true, "onto": true, "his": true, "her": true, "their": true, "its": true,
		"was": true, "were": true, "for": true, "by": true, "at": true, "on": true, "in": true, "to": true,
		"or": true, "an": true, "a": true, "as": true, "some": true, "approx": true, "approximately": true,
		"around": true, "unknown": true}
)

// rhHasNum: the number n is in src as a number of its own (leading zeros ignored), or as its word.
func rhHasNum(src string, n string) bool {
	want := strings.TrimLeft(n, "0")
	if want == "" {
		want = "0"
	}
	for _, m := range rhNumRe.FindAllString(src, -1) {
		got := strings.TrimLeft(m, "0")
		if got == "" {
			got = "0"
		}
		if got == want {
			return true
		}
	}
	if w, ok := rhNumWords[want]; ok && regexp.MustCompile(`\b`+regexp.QuoteMeta(w)+`\b`).MatchString(src) {
		return true
	}
	return false
}

// rhWordsBacked: most of value's words are in src (a word counts when src has its first letters: "hovering" ~
// "hovered"); at most a third may be missing, none of one or two.
func rhWordsBacked(value, src string) (bool, []string) {
	var missing []string
	counted := 0
	for _, w := range rhWordRe.FindAllString(rhNorm(value), -1) {
		w = strings.Trim(w, "'")
		if len([]rune(w)) < 2 || rhStop[w] {
			continue
		}
		counted++
		stem := w
		if r := []rune(w); len(r) > 5 {
			stem = string(r[:max(5, len(r)-3)])
		}
		if !strings.Contains(src, stem) {
			missing = append(missing, w)
		}
	}
	return counted == 0 || 3*len(missing) <= counted && (counted > 2 || len(missing) == 0), missing
}

// rhDateBacked: an ISO date's year, month and day are all in src (the month as a name or a number).
func rhDateBacked(m []string, src string) bool {
	year, mon, day := m[1], m[2], m[3]
	if !strings.Contains(src, year) && !regexp.MustCompile(`'`+year[2:]+`\b|\b\d{1,2}[/.-]\d{1,2}[/.-]`+year[2:]+`\b`).MatchString(src) {
		return false
	}
	if mon != "" {
		mi, _ := strconv.Atoi(mon)
		if mi < 1 || mi > 12 {
			return false
		}
		name := rhMonths[mi-1]
		if !regexp.MustCompile(`\b`+name).MatchString(src) && !regexp.MustCompile(`\b0?`+strconv.Itoa(mi)+`[/.-]\d{1,2}[/.-]\d{2,4}\b|\b\d{1,2}[/.-]0?`+strconv.Itoa(mi)+`[/.-]\d{2,4}\b|\b\d{4}-0?`+strconv.Itoa(mi)+`\b`).MatchString(src) {
			return false
		}
	}
	if day != "" {
		di, _ := strconv.Atoi(day)
		if !regexp.MustCompile(`\b0?` + strconv.Itoa(di) + `(st|nd|rd|th)?\b`).MatchString(src) {
			return false
		}
	}
	return true
}

// rhClockBacked: a time like 21:30 is in src as 21:30, 2130, 21.30 or 9:30 / 9.30 (p.m.); a full hour also as
// "9 p.m." or "9 pm".
func rhClockBacked(h, mm int, src string) bool {
	h12 := h % 12
	if h12 == 0 {
		h12 = 12
	}
	forms := []string{fmt.Sprintf(`\b0?%d[:.h ]?%02d\b`, h, mm), fmt.Sprintf(`\b0?%d[:.]%02d\b`, h12, mm)}
	if mm == 0 {
		forms = append(forms, fmt.Sprintf(`\b%d\s*(a\.?m|p\.?m|o'clock)`, h12), fmt.Sprintf(`\b%02d00\b`, h))
	}
	for _, f := range forms {
		if regexp.MustCompile(f).MatchString(src) {
			return true
		}
	}
	return false
}

var rhCountryNames = map[string][]string{
	"united states":  {"united states", "u.s.", "u. s.", "usa", "u.s.a", "america"},
	"united kingdom": {"united kingdom", "u.k.", "britain", "british", "england", "scotland", "wales", "northern ireland"},
}

// rhBacked says whether value (for field) is backed by src (the evidence and the page around it), and if not,
// why, in words for the person.
func rhBacked(field, value, src string) (bool, string) {
	v := rhNorm(value)
	switch field {
	case "outcome":
		for _, o := range rhOutcomes {
			if v == o {
				return true, ""
			}
		}
		return false, "not one of the outcomes the table uses"
	case "country":
		names := rhCountryNames[v]
		if names == nil {
			names = []string{v}
		}
		for _, n := range names {
			if regexp.MustCompile(`(^|[^\p{L}])` + regexp.QuoteMeta(n)).MatchString(src) {
				return true, ""
			}
		}
		return false, "the page doesn't name this country"
	case "date":
		if m := rhISODateRe.FindStringSubmatch(v); m != nil {
			if rhDateBacked(m, src) {
				return true, ""
			}
			return false, "the page doesn't give this date"
		}
	case "time_of_day":
		if m := rhClockRe.FindStringSubmatch(v); m != nil {
			h, _ := strconv.Atoi(m[1])
			mm, _ := strconv.Atoi(m[2])
			if h > 23 || mm > 59 || !rhClockBacked(h, mm, src) {
				return false, "the page doesn't give this time"
			}
			v = strings.TrimSpace(v[len(m[0]):])
			if v == "" {
				return true, ""
			}
		}
	}
	for _, n := range rhNumRe.FindAllString(v, -1) {
		if !rhHasNum(src, n) {
			return false, "the page doesn't give the number " + n
		}
	}
	if ok, missing := rhWordsBacked(v, src); !ok {
		return false, "the page doesn't say " + strings.Join(rhQuoteAll(missing), ", ")
	}
	return true, ""
}

func rhQuoteAll(ws []string) []string {
	out := make([]string, len(ws))
	for i, w := range ws {
		out[i] = "“" + w + "”"
	}
	return out
}

// rhCheck turns the model's reply into a suggestion: every change is checked against the page (texts: what the
// model read; stored: the stored text of those pages, where a proposed quote must be).
func rhCheck(raw rhRaw, sg grObj, texts []string, stored []fxPage, viaImage bool) rhSuggestion {
	src := rhNorm(strings.Join(texts, "\n"))
	out := rhSuggestion{ModelVerdict: raw.Verdict, Confidence: raw.Confidence, Reason: clipText(raw.Reason, 600),
		Evidence: clipText(raw.Evidence, 600), Changes: []rhChange{}}
	if raw.Evidence != "" {
		i, _ := rhFind(src, raw.Evidence)
		out.EvidenceFound = i >= 0
	}
	if !out.EvidenceFound {
		out.Confidence *= 0.5
	}
	seen := map[string]bool{}
	for _, c := range raw.Changes {
		f := strings.ToLower(c.Field)
		if f == "time" {
			f = "time_of_day"
		} else if f == "colour" {
			f = "color"
		} else if f == "place" {
			f = "location"
		}
		label := rhLabel(f)
		cur := rhStr(sg.get(f))
		if label == "" || seen[f] || c.Value == "" || rhNorm(c.Value) == rhNorm(cur) ||
			strings.EqualFold(c.Value, "null") || strings.EqualFold(c.Value, "none") {
			continue
		}
		seen[f] = true
		ch := rhChange{Field: f, Label: label, Current: cur, Value: clipText(c.Value, 600), Evidence: clipText(c.Evidence, 600)}
		switch f {
		case "quote":
			ch.Evidence = ""
			if _, _, _, ok := fxLocate(stored, c.Value, nil); ok {
				ch.Supported = true
			} else if viaImage {
				ch.Note = "these words come from the page image and aren't in the page's stored text; re-read the page first"
			} else {
				ch.Note = "these words aren't on the page"
			}
		case "summary":
			// a paraphrase: its numbers and most of its words must be on the page
			ch.Supported, ch.Note = rhBacked(f, c.Value, src)
		default:
			if c.Evidence == "" {
				ch.Note = "no words from the page were given for it"
				break
			}
			i, j := rhFind(src, c.Evidence)
			if i < 0 {
				ch.Note = "the words it quotes for it aren't on the page"
				break
			}
			window := rhNorm(c.Evidence) + " " + src[max(0, i-rhWindowChars):min(len(src), j+rhWindowChars)]
			ch.Supported, ch.Note = rhBacked(f, c.Value, window)
		}
		out.Changes = append(out.Changes, ch)
	}
	sort.SliceStable(out.Changes, func(a, b int) bool { return rhOrder(out.Changes[a].Field) < rhOrder(out.Changes[b].Field) })
	supported := 0
	for _, c := range out.Changes {
		if c.Supported {
			supported++
		}
	}
	switch raw.Verdict {
	case "keep", "fix", "drop":
		out.Verdict = raw.Verdict
	default:
		out.Verdict = "unsure"
	}
	switch {
	case out.Verdict == "drop":
		out.Changes = []rhChange{}
	case out.Verdict == "keep" && supported > 0:
		out.Verdict = "fix"
	case out.Verdict == "fix" && supported == 0:
		out.Verdict = "unsure"
		if len(out.Changes) > 0 {
			out.Note = "It proposed changes, but the page doesn't support any of them."
		} else {
			out.Note = "It said the sighting needs fixing but proposed no values the page gives."
		}
	}
	return out
}

func rhOrder(f string) int {
	for i, x := range rhFields {
		if x.K == f {
			return i
		}
	}
	return len(rhFields)
}

// ── making and keeping suggestions ──────────────────────────────────────────────────────────────────────

// rhStored is the cached suggestion for a sighting (nil = none), with its basis.
type rhStored struct {
	Basis   string
	Model   string
	Verdict string
	At      time.Time
	S       rhSuggestion
}

func (s *Server) rhGet(ctx context.Context, sid int64) (*rhStored, error) {
	var st rhStored
	var raw []byte
	err := s.Pool.QueryRow(ctx, "SELECT basis, model, verdict, created_at, suggestion::text FROM review_suggestions WHERE sighting_id=$1",
		sid).Scan(&st.Basis, &st.Model, &st.Verdict, &st.At, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &st.S); err != nil {
		return nil, err
	}
	return &st, nil
}

// rhLocks keeps one suggestion per sighting in the making at a time (a click and a "prepare ahead" for the same
// sighting share it); rhSlots caps the model calls in flight.
var (
	rhLocks sync.Map // rhKey -> *sync.Mutex
	rhSlots = make(chan struct{}, 3)
)

type rhKey struct {
	pool *pgxpool.Pool
	id   int64
}

// rhSuggest is the sighting's suggestion: the cached one when its basis still holds (and refresh is false),
// else a new one from the model, stored.
func (s *Server) rhSuggest(ctx context.Context, sid int64, refresh bool) (*rhSuggestion, error) {
	mu, _ := rhLocks.LoadOrStore(rhKey{s.Pool, sid}, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	in, err := s.rhLoad(ctx, sid)
	if err != nil {
		return nil, err
	}
	if !refresh {
		if st, err := s.rhGet(ctx, sid); err != nil {
			return nil, err
		} else if st != nil && st.Basis == in.basis {
			return &st.S, nil
		}
	}
	if in.page == nil || len(in.read) == 0 {
		return nil, reviewBad("This sighting has no page recorded, and its words aren't in the document, so the helper has nothing to check it against.")
	}
	ref, why := s.rhResolve(ctx, rhRole)
	if why != "" {
		return nil, reviewBad("%s", why)
	}
	select {
	case rhSlots <- struct{}{}:
		defer func() { <-rhSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	texts := make([]string, len(in.read))
	for i, p := range in.read {
		texts[i] = p.Text
	}
	viaImage, note := false, ""
	if rhPoorText(texts[0]) {
		view, _, _, _ := s.reviewDocView(ctx, in.docID)
		if view == "pdf" || view == "image" {
			if _, vwhy := s.rhResolve(ctx, "vision"); vwhy != "" {
				note = "The stored text of this page is poor, and no model for reading images can run, so the helper read only the text."
			} else if t, err := s.rhReadImage(ctx, in); err != nil {
				note = "The stored text of this page is poor, and reading the page image failed (" + clipText(rhErrText(err), 160) +
					"), so the helper read only the text."
			} else if !rhPoorText(t) {
				texts[0], viaImage = cutRunes(t, rhPageChars), true
				note = "The stored text of this page is poor, so the helper read the page image. Re-read the page from the document view before saving a new quote."
			}
		}
	}
	prompt := rhPrompt(in, texts, in.readLabel, viaImage)
	reply, err := s.rhComplete(ctx, ref, llm.User(prompt), rhMaxTokens)
	if err != nil {
		return nil, reviewBad("The model didn't answer: %s", clipText(rhErrText(err), 300))
	}
	raw, err := rhParse(reply)
	if err != nil {
		return nil, reviewBad("The model's answer couldn't be read (%s). Try again.", err.Error())
	}
	sug := rhCheck(raw, in.sg, texts, in.read, viaImage)
	if sug.Note == "" {
		sug.Note = note
	} else if note != "" {
		sug.Note = note + " " + sug.Note
	}
	if in.guessed && sug.Verdict == "drop" {
		// the page was only a guess: "it isn't on this page" says nothing about the sighting itself
		sug.Verdict, sug.Changes = "unsure", []rhChange{}
		sug.Note = "No page is recorded for this sighting, and it isn't on p. " + in.label + ", the page the helper " +
			"guessed from its words. Open the document to find where it comes from before you decide."
	} else if in.guessed && sug.Note == "" {
		sug.Note = "No page is recorded for this sighting; the helper read p. " + in.label + ", where its words were found."
	}
	sug.Model, sug.UsedVision, sug.PageIdx, sug.PageLabel = ref.Model, viaImage, in.page, in.label
	now := time.Now().UTC()
	sug.CreatedAt = now.Format(time.RFC3339)
	js, _ := json.Marshal(sug)
	if _, err := s.Pool.Exec(ctx, `INSERT INTO review_suggestions(sighting_id, basis, model, verdict, confidence, suggestion,
		used_vision, created_at) VALUES($1,$2,$3,$4,$5,$6::jsonb,$7,$8)
		ON CONFLICT (sighting_id) DO UPDATE SET basis=EXCLUDED.basis, model=EXCLUDED.model, verdict=EXCLUDED.verdict,
		confidence=EXCLUDED.confidence, suggestion=EXCLUDED.suggestion, used_vision=EXCLUDED.used_vision,
		created_at=EXCLUDED.created_at, decided_at=NULL, decided_action=NULL, decided_fields=NULL`,
		sid, in.basis, ref.Model, sug.Verdict, sug.Confidence, string(js), viaImage, now); err != nil {
		return nil, err
	}
	return &sug, nil
}

func rhErrText(err error) string {
	var ae *llm.APIError
	if errors.As(err, &ae) && ae.Hint != "" {
		return ae.Hint
	}
	return err.Error()
}

// rhDecision records, with the person's fix, ok or drop, that it followed the helper's suggestion: which
// fields were taken as suggested, which the person changed first, and which the person changed on their own.
// It is put in the fix's review_prev entry (as "ai") and on the suggestion row.
func rhDecision(st *rhStored, action string, fix grObj, now time.Time) grObj {
	sugg := map[string]string{}
	for _, c := range st.S.Changes {
		sugg[c.Field] = c.Value
	}
	accepted, edited, own := []any{}, []any{}, []any{}
	for _, kv := range fix {
		if kv.K == "year" || kv.K == "quote_located" {
			continue
		}
		v, ok := sugg[kv.K]
		switch {
		case !ok:
			own = append(own, kv.K)
		case grStrip(v) == grStrip(rhStr(kv.V)):
			accepted = append(accepted, kv.K)
		default:
			edited = append(edited, kv.K)
		}
	}
	return grObj{{"model", st.Model}, {"verdict", st.Verdict}, {"suggested_at", st.At.UTC().Format(time.RFC3339)},
		{"action", action}, {"accepted", accepted}, {"edited", edited}, {"own", own},
		{"approved_by", "person"}, {"approved_at", now.Format(time.RFC3339)}}
}

func (s *Server) rhRecordDecision(ctx context.Context, sid int64, d grObj, now time.Time) error {
	_, err := s.Pool.Exec(ctx, "UPDATE review_suggestions SET decided_at=$2, decided_action=$3, decided_fields=$4::jsonb WHERE sighting_id=$1",
		sid, now, d.get("action"), pyDumpsC(d, true))
	return err
}

// ── routes ──────────────────────────────────────────────────────────────────────────────────────────────

func rhJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Security-Policy", pyCSP)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// reviewHelperStatus is GET /review/s/helper.
func (s *Server) reviewHelperStatus(w http.ResponseWriter, r *http.Request) {
	if !newsIsGet(r) {
		s.notServed(w, r)
		return
	}
	rhJSON(w, http.StatusOK, s.rhStatus(r.Context()))
}

// reviewSuggestRoute is GET and POST /review/s/<id>/suggest.
func (s *Server) reviewSuggestRoute(w http.ResponseWriter, r *http.Request, sid int64) {
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !s.rhTable(ctx) {
			rhJSON(w, http.StatusOK, map[string]any{"suggestion": nil})
			return
		}
		in, err := s.rhLoad(ctx, sid)
		var bad *reviewBadRequest
		if errors.As(err, &bad) {
			rhJSON(w, http.StatusNotFound, map[string]string{"error": bad.msg})
			return
		}
		if err != nil {
			fxServerError(w, r, err)
			return
		}
		st, err := s.rhGet(ctx, sid)
		if err != nil {
			fxServerError(w, r, err)
			return
		}
		if st == nil || st.Basis != in.basis {
			rhJSON(w, http.StatusOK, map[string]any{"suggestion": nil, "stale": st != nil})
			return
		}
		rhJSON(w, http.StatusOK, map[string]any{"suggestion": st.S})
	case http.MethodPost:
		data := s.jsonPost(r)
		if data == nil {
			rhJSON(w, http.StatusForbidden, map[string]string{"error": anGuardMsg})
			return
		}
		if st := s.rhStatus(ctx); !st.Ready {
			rhJSON(w, http.StatusServiceUnavailable, map[string]string{"error": st.Reason})
			return
		}
		ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
		defer cancel()
		sug, err := s.rhSuggest(ctx, sid, anJtruthy(data.Get("refresh")))
		var bad *reviewBadRequest
		if errors.As(err, &bad) {
			rhJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": bad.msg})
			return
		}
		if err != nil {
			fxServerError(w, r, err)
			return
		}
		rhJSON(w, http.StatusOK, map[string]any{"suggestion": sug})
	default:
		fxMethodNotAllowed(w, "GET, POST")
	}
}
