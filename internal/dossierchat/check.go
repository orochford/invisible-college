package dossierchat

// The source check of a filed answer's citations, run when it is added. No model is asked: a library citation is
// checked against the stored text of the page it names (the quote found with the source checker's passage
// matcher, else every figure and name of the sentence found on the page, folded as the checker folds), a web
// link through the source checker itself (sourcecheck.CheckCitations: stored text or the page fetched, then text
// matching). Each citation gets one of three verdicts:
//
//	verified   the quote, or every figure and name of the sentence, is on the cited page
//	mismatch   the quote, or a figure or name, is not there (or the page contradicts the title)
//	unchecked  nothing to match against: no stored text, an unreachable page, or nothing specific in the sentence

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/sourcecheck"
)

// CheckOpts are the check's settings.
type CheckOpts struct {
	Site     string                 // the source checker's site key (the database name)
	Host     *sourcecheck.DixieHost // nil = sourcecheck.NewDixieHost(pool, Site); tests give a local transport
	Deadline time.Duration          // for the web links (default 25 s)
	By       string                 // triggered_by of the source-check run
}

// RunCheck checks the citations and returns the verdicts to store.
func RunCheck(ctx context.Context, pool *pgxpool.Pool, cits []Citation, o CheckOpts) *Check {
	ch := &Check{CheckedAt: time.Now().UTC(), Verdicts: map[string]Verdict{}}
	var web []sourcecheck.CitationIn
	for _, c := range cits {
		switch c.Kind {
		case "doc":
			ch.Verdicts[c.Ref] = checkDoc(ctx, pool, c)
		case "url":
			if len(web) < sourcecheck.MaxCitations {
				web = append(web, sourcecheck.CitationIn{Ref: c.Ref, URL: c.URL, Claim: c.Claim, Title: c.Title, Quote: c.Quote})
			} else {
				ch.Verdicts[c.Ref] = Verdict{"unchecked", fmt.Sprintf("more than %d web links: not checked", sourcecheck.MaxCitations)}
			}
		}
	}
	if len(web) > 0 {
		if o.Deadline == 0 {
			o.Deadline = 25 * time.Second
		}
		by := o.By
		if by == "" {
			by = "dossier"
		}
		res, err := sourcecheck.CheckCitations(ctx, pool, o.Site, web, sourcecheck.CheckOpts{DocumentRef: "dossier", Trigger: "dossier",
			TriggeredBy: by, DeadlineS: sourcecheck.FloatNum(o.Deadline.Seconds()), Host: o.Host})
		if err != nil {
			for _, w := range web {
				ch.Verdicts[w.Ref] = Verdict{"unchecked", "the source check failed: " + err.Error()}
			}
		} else {
			ch.RunID = res.RunID
			for _, r := range res.Citations {
				ch.Verdicts[r.Ref] = webVerdict(r)
			}
			for _, w := range web {
				if _, ok := ch.Verdicts[w.Ref]; !ok {
					ch.Verdicts[w.Ref] = Verdict{"unchecked", "skipped by the source check"}
				}
			}
		}
	}
	return ch
}

// webVerdict folds the source checker's verdict into the three badges.
func webVerdict(r sourcecheck.CitationResult) Verdict {
	switch r.Verdict {
	case "verified":
		return Verdict{"verified", r.Why}
	case "unsupported", "contradicted":
		return Verdict{"mismatch", r.Why}
	case "partial":
		for _, f := range r.Findings {
			if f.Check == "passage" && f.Outcome == "found" { // the quote, in stored text only
				return Verdict{"verified", r.Why}
			}
		}
		for _, f := range r.Findings {
			if f.Check != "datapoints" {
				continue
			}
			if f.Outcome == "no_datapoints" {
				return Verdict{"unchecked", r.Why}
			}
			if f.Evidence != nil {
				for _, k := range []string{"missing", "outside_body"} {
					if l, _ := f.Evidence.Get(k).([]any); len(l) > 0 {
						return Verdict{"mismatch", r.Why}
					}
				}
			}
		}
		return Verdict{"verified", r.Why}
	}
	return Verdict{"unchecked", r.Why}
}

// pageText is the stored text of the cited page (by label, else the page number as index), or of the whole
// document when no page is cited; "" when there is none.
func pageText(ctx context.Context, pool *pgxpool.Pool, doc int64, page string) (string, string, error) {
	var title string
	if err := pool.QueryRow(ctx, "SELECT title FROM documents WHERE id=$1", doc).Scan(&title); err != nil {
		return "", "", nil
	}
	var text *string
	if page == "" {
		err := pool.QueryRow(ctx, "SELECT left(string_agg(text, E'\\n' ORDER BY idx), 4000000) FROM doc_pages WHERE document_id=$1",
			doc).Scan(&text)
		if err != nil || text == nil {
			return title, "", err
		}
		return title, *text, nil
	}
	err := pool.QueryRow(ctx, `SELECT text FROM doc_pages WHERE document_id=$1 AND (label=$2 OR (label IS NULL AND $2 ~ '^[0-9]+$'
		AND idx = $2::int - 1)) ORDER BY (label=$2) DESC NULLS LAST, idx LIMIT 1`, doc, page).Scan(&text)
	if err != nil || text == nil {
		return title, "", nil
	}
	return title, *text, nil
}

func checkDoc(ctx context.Context, pool *pgxpool.Pool, c Citation) Verdict {
	title, text, err := pageText(ctx, pool, c.Doc, c.Page)
	where := fmt.Sprintf("doc %d", c.Doc)
	if c.Page != "" {
		where += " p. " + c.Page
	}
	switch {
	case err != nil:
		return Verdict{"unchecked", "the page could not be read: " + err.Error()}
	case title == "":
		return Verdict{"unchecked", "the library has no " + fmt.Sprintf("doc %d", c.Doc)}
	case strings.TrimSpace(text) == "":
		return Verdict{"unchecked", "no stored text for " + where}
	}
	if utf8.RuneCountInString(strings.TrimSpace(c.Quote)) >= sourcecheck.MinQuoteChars {
		if sourcecheck.FindPassage(text, c.Quote, nil) != nil {
			return Verdict{"verified", "the quoted words are on " + where}
		}
		return Verdict{"mismatch", "the quoted words are not on " + where}
	}
	specs := Specifics(c.Claim)
	if len(specs) == 0 {
		return Verdict{"unchecked", "nothing specific in the sentence to match on " + where}
	}
	page := sourcecheck.Fold(text)
	var missing []string
	for _, s := range specs {
		if f := sourcecheck.Fold(s); f != "" && !strings.Contains(page, f) {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 {
		return Verdict{"mismatch", "not on " + where + ": " + strings.Join(missing[:min(6, len(missing))], ", ")}
	}
	return Verdict{"verified", "every figure and name of the sentence is on " + where}
}

var (
	reNum  = regexp.MustCompile(`\d[\d,.:/-]*\d|\d`)
	reWord = regexp.MustCompile(`[\p{Lu}][\p{L}\p{N}'’-]{2,}`)
)

// common capitalised words that are not names (as the dossier build's specifics leave them out)
var common = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`The This That These Those There Their They Then When Where Which While What Who Whom Whose
		Why How However Although Though Also And But For From With Without Into Onto Over Under After Before During Since Until
		Some Several Many Most Much More Other Another Each Every Both Either Neither One Two Three Four Five Its His Her Our
		Your According Report Reports Source Sources Page Pages Document Documents Library Here Yes Not None Note See Per Such
		Only Even Still Yet Thus Hence Therefore Meanwhile Later Earlier Today Yesterday January February March April May June
		July August September October November December Monday Tuesday Wednesday Thursday Friday Saturday Sunday`) {
		common[w] = true
	}
}

// Specifics are what a sentence asserts that a page must hold: its figures (years, dates, times, counts) and its
// capitalised words other than the first and common ones.
func Specifics(sentence string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, n := range reNum.FindAllString(sentence, -1) {
		add(strings.Trim(n, ".,:/-"))
	}
	first := true
	for _, loc := range reWord.FindAllStringIndex(sentence, -1) {
		w := strings.TrimRight(sentence[loc[0]:loc[1]], "'’-")
		w = strings.TrimSuffix(strings.TrimSuffix(w, "'s"), "’s")
		start := strings.TrimLeft(sentence[:loc[0]], " \"“*([") == ""
		if r, _ := utf8.DecodeLastRuneInString(sentence[:loc[0]]); loc[0] > 0 && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			continue // inside a word
		}
		if first && start {
			first = false
			continue
		}
		first = false
		if common[w] || afterStop(sentence[:loc[0]]) {
			continue
		}
		add(w)
	}
	return out
}

// afterStop: the word opens a new sentence inside the claim ("... done. Then").
func afterStop(before string) bool {
	b := strings.TrimRight(before, " \"“*([")
	return b != "" && strings.ContainsAny(b[len(b)-1:], ".!?")
}
