package chronicle

// The model pass over a day's items, and the checks that keep a model-written row to what its items say.

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// FidelityRules are the rules every chronicle prompt ends with.
const FidelityRules = "Rules for every text you write: use only what the numbered items say; never add facts, names, " +
	"numbers or dates that are not in them; say what happened in plain, short sentences; no opinions, no guesses, " +
	"no words like 'significant', 'notable', 'mysterious' or 'groundbreaking'; a claim made in an item is written " +
	"as a claim ('X said …'), not as a fact."

func dayPrompt(scope string, day time.Time, items []item, known []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You keep a dated chronicle of concrete developments for %q (UAP, anomalous phenomena and related research).\n\n", scope)
	fmt.Fprintf(&b, "Items that arrived on %s:\n", day.Format(time.DateOnly))
	for i, it := range items {
		fmt.Fprintf(&b, "[%d] %s\n", i+1, cut(it.text, 420))
	}
	b.WriteString("\nTitles already in the chronicle from the last two weeks:\n")
	if len(known) == 0 {
		b.WriteString("(none yet)\n")
	}
	for _, t := range known {
		b.WriteString("- " + t + "\n")
	}
	fmt.Fprintf(&b, `
Find at most %d concrete developments in these items. A development is something that happened: a release of
documents, a hearing, a statement, a report published, a case closed or reopened, a sighting reported, an
appointment, a dispute. A theme or a mood is not a development.
- If a development continues one of the titles above, use that title exactly, and include it only when these
  items add something new.
- title: factual and specific, at most 100 characters.
- description: one or two sentences saying what happened, taken only from the items you cite.
- items: the numbers of the items it comes from (at least one).
%s

Answer with a JSON array only (no other text), each element {"title": "...", "description": "...",
"significance": "low|medium|high|critical", "entities": ["names of people, organisations, programmes"],
"items": [1, 2]}. Answer [] when nothing concrete happened.`, maxDevelopments, FidelityRules)
	return b.String()
}

type devReply struct {
	Title        string   `json:"title"`
	Description  string   `json:"description"`
	Significance string   `json:"significance"`
	Entities     []string `json:"entities"`
	Items        []any    `json:"items"`
}

// extract asks the model for the day's developments and keeps the ones that pass the checks.
func extract(ctx context.Context, m Model, scope string, day time.Time, items []item, known []string) ([]*Event, error) {
	reply, err := m.Ask(ctx, dayPrompt(scope, day, items, known))
	if err != nil {
		return nil, err
	}
	var got []devReply
	if !parseJSON(reply, &got) {
		var one struct {
			Developments []devReply `json:"developments"`
		}
		if !parseJSON(reply, &one) {
			return nil, fmt.Errorf("the model's answer is not a JSON list")
		}
		got = one.Developments
	}
	var out []*Event
	for _, d := range got {
		if len(out) == maxDevelopments {
			break
		}
		e := checked(d, items, knownSet(known), day)
		if e == nil {
			continue
		}
		e.Model = m.Label()
		out = append(out, e)
	}
	return out, nil
}

func knownSet(ts []string) map[string]string {
	out := map[string]string{}
	for _, t := range ts {
		out[normTitle(t)] = t
	}
	return out
}

// itemIndexes reads the cited item numbers (1-based in the prompt) that exist.
func itemIndexes(raw []any, n int) []int {
	var out []int
	seen := map[int]bool{}
	for _, v := range raw {
		var i int
		switch x := v.(type) {
		case float64:
			i = int(x)
		case string:
			fmt.Sscanf(strings.Trim(x, "[] "), "%d", &i)
		}
		if i >= 1 && i <= n && !seen[i] {
			seen[i] = true
			out = append(out, i-1)
		}
	}
	return out
}

// checked turns a model's development into a row, or nil when it fails a check: no cited item, an empty title, or
// words and numbers its cited items do not contain (an invented fact).
func checked(d devReply, items []item, known map[string]string, day time.Time) *Event {
	title := cut(strings.Join(strings.Fields(d.Title), " "), 120)
	desc := cut(strings.Join(strings.Fields(d.Description), " "), 600)
	idx := itemIndexes(d.Items, len(items))
	if title == "" || len(idx) == 0 {
		return nil
	}
	if k, ok := known[normTitle(title)]; ok {
		title = k // the exact stored spelling, so the hash matches
	}
	var src strings.Builder
	var ev []Evidence
	for _, i := range idx {
		src.WriteString(items[i].text + " " + items[i].ev.Title + "\n")
		ev = append(ev, items[i].ev)
	}
	source := strings.ToLower(src.String())
	if !grounded(title+" "+desc, source, day) {
		return nil
	}
	sig := strings.ToLower(strings.TrimSpace(d.Significance))
	if _, ok := sigOrder[sig]; !ok {
		sig = "medium"
	}
	var ents []string
	for _, e := range d.Entities {
		e = strings.TrimSpace(e)
		if e != "" && len(ents) < 10 && strings.Contains(source, strings.ToLower(e)) { // only names the items contain
			ents = append(ents, cut(e, 80))
		}
	}
	return &Event{Type: "development", Title: title, Description: desc, Significance: sig, Entities: ents, Evidence: ev,
		NItems: len(ev), Source: "model"}
}

var (
	numRe  = regexp.MustCompile(`\d[\d,.]*\d|\d`)
	wordRe = regexp.MustCompile(`[\p{L}][\p{L}'’-]{4,}`)
)

// stop words a description may use without the items containing them
var common = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`about above after again against among another before being below between
		during each every first further having other their there these those through under until where which while
		would could should still since said says saying stated states announced announces reported reports report
		reporting published publishes release released releases releasing documents document files video videos
		image images photos new latest called named include includes including added according officials official
		sighting sightings object objects lights light witness witnesses described describes describing statement
		hearing hearings congress government department military people public record records claim claims claimed
		group groups members member office program programme programs people's former later earlier recent today
		yesterday week month months years year number several various multiple items article articles news story
		stories update updates following follows based shows showed show seen spotted observed footage case cases
		investigation investigations investigated unidentified anomalous phenomena aerial`) {
		common[w] = true
	}
}

// grounded: every number in the text (other than the day's own date parts) is in the source, and most of its
// longer words are too.
func grounded(text, source string, day time.Time) bool {
	low := strings.ToLower(text)
	allowed := map[string]bool{day.Format("2006"): true, day.Format("2"): true, day.Format("02"): true,
		day.Format("1"): true, day.Format("01"): true}
	for _, n := range numRe.FindAllString(low, -1) {
		n = strings.TrimRight(n, ".,")
		if allowed[n] {
			continue
		}
		if !strings.Contains(source, n) && !strings.Contains(source, strings.ReplaceAll(n, ",", "")) {
			return false
		}
	}
	words := wordRe.FindAllString(low, -1)
	if len(words) == 0 {
		return true
	}
	missing, counted := 0, 0
	for _, w := range words {
		w = strings.Trim(w, "'’-")
		if common[w] || len(w) < 5 {
			continue
		}
		counted++
		stem := w
		if len(stem) > 6 {
			stem = stem[:len(stem)-2] // "hearings" ~ "hearing", "released" ~ "releas"
		}
		if !strings.Contains(source, stem) {
			missing++
		}
	}
	return counted == 0 || float64(missing) <= 0.34*float64(counted)
}
