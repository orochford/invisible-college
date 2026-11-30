package dossierchat

// The "From research chats" section as the dossier's files carry it: Markdown appended to the .md (which the
// .html and the library document are made from), and a "chats" list in the .json. The Markdown keeps to what the
// dossier's renderer reads (headings up to ###, "- " lists, tables, **bold**, _italic_, links), so the answer's
// own headings become bold lines and its other list marks "- ".

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Heading opens the section; everything from it on is rewritten whenever the attachments change.
const Heading = "## From research chats"

const marker = "\n" + Heading + "\n"

// Base is a dossier's Markdown without the sections added after its generated part (the notes and additions, and
// the answers from research chats).
func Base(md string) string {
	cut := -1
	for _, m := range []string{itemsMarker, marker} {
		if strings.HasPrefix(md, m[1:]) {
			return ""
		}
		if i := strings.Index(md, m); i >= 0 && (cut < 0 || i < cut) {
			cut = i
		}
	}
	if cut >= 0 {
		return strings.TrimRight(md[:cut], "\n") + "\n"
	}
	return md
}

var (
	reHead   = regexp.MustCompile(`^\s{0,3}#{1,6}\s+(.*?)\s*#*\s*$`)
	reBullet = regexp.MustCompile(`^(\s*)[*+]\s+`)
	reFence  = regexp.MustCompile("^\\s*(```|~~~)")
	reQuote  = regexp.MustCompile(`^\s*>\s?`)
)

// AnswerMarkdown is the answer as the section shows it: citations linked, headings as bold lines, list marks "- ",
// code fences and quote marks dropped.
func AnswerMarkdown(a *Attachment) string {
	var doc int64
	if a.DocumentID != nil {
		doc = *a.DocumentID
	}
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(Linkify(a.Answer, doc), "\r\n", "\n"), "\n") {
		switch {
		case reFence.MatchString(l):
			continue
		case reHead.MatchString(l):
			l = "**" + strings.Trim(reHead.FindStringSubmatch(l)[1], "*") + "**"
		default:
			l = reQuote.ReplaceAllString(l, "")
			if m := reBullet.FindStringSubmatch(l); m != nil {
				l = "- " + strings.TrimSpace(l[len(m[0]):])
			} else if strings.HasPrefix(strings.TrimLeft(l, " "), "- ") {
				l = strings.TrimLeft(l, " ")
			}
		}
		out = append(out, l)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// Title is the attachment's heading: the question's first line, cut.
func Title(a *Attachment) string {
	q := strings.TrimSpace(a.Question)
	if q == "" {
		if a.Agent != "" {
			return "Answer from " + a.Agent
		}
		return "Answer"
	}
	q = strings.TrimSpace(strings.SplitN(q, "\n", 2)[0])
	q = strings.TrimLeft(q, "#> ")
	if r := []rune(q); len(r) > 140 {
		q = strings.TrimSpace(string(r[:139])) + "…"
	}
	return q
}

// When is the date shown for an attachment: when it was answered, else when it was added.
func When(a *Attachment) time.Time {
	if a.AnsweredAt != nil {
		return a.AnsweredAt.UTC()
	}
	return a.AddedAt.UTC()
}

// ChatHref is the link back to the conversation at the answer.
func ChatHref(a *Attachment) string {
	if a.ConversationID == nil {
		return ""
	}
	h := fmt.Sprintf("/chat?c=%d", *a.ConversationID)
	if n := len(a.MessageIDs); n > 0 {
		h += fmt.Sprintf("&m=%d", a.MessageIDs[n-1])
	}
	return h
}

// one line for the dossier renderer: no line breaks, no table pipes at the start
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	return strings.TrimLeft(s, "|#- ")
}

// Section is the Markdown appended to the dossier's .md ("" when nothing is attached).
func Section(atts []*Attachment) string {
	if len(atts) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(marker)
	fmt.Fprintf(&b, "\n_%d answer(s) filed from the chat. Each is a copy made when it was added; the citations were checked "+
		"against the pages they cite by text matching._\n", len(atts))
	for _, a := range atts {
		b.WriteString("\n### " + oneLine(Title(a)) + "\n\n")
		meta := []string{When(a).Format("2006-01-02")}
		if a.Agent != "" {
			meta = append(meta, a.Agent)
		}
		if a.AddedBy != "" && a.AddedBy != "you" {
			meta = append(meta, "filed by "+a.AddedBy)
		}
		if h := ChatHref(a); h != "" {
			meta = append(meta, "[the conversation]("+h+")")
		}
		b.WriteString("_" + strings.Join(meta, " · ") + "_\n\n")
		if q := oneLine(a.Question); q != "" && q != oneLine(Title(a)) {
			b.WriteString("**Question:** " + q + "\n\n")
		}
		b.WriteString(AnswerMarkdown(a) + "\n")
		if len(a.Citations) > 0 {
			b.WriteString("\n**Citations checked:**\n")
			for _, c := range a.Citations {
				label := c.Title
				if c.Kind == "doc" {
					label = "doc " + fmt.Sprint(c.Doc)
					if c.Page != "" {
						label += " p. " + c.Page
					}
				}
				if label == "" {
					label = c.URL
				}
				line := "- [" + strings.NewReplacer("[", "(", "]", ")").Replace(label) + "](" + c.Href + "): " + c.Verdict
				if c.Why != "" {
					line += " (" + oneLine(c.Why) + ")"
				}
				b.WriteString(line + "\n")
			}
		}
		if n := oneLine(a.Note); n != "" {
			b.WriteString("\n**Note:** " + n + "\n")
		}
	}
	return b.String()
}

// JSON is the "chats" list of the dossier's .json: plain values, in a fixed key order (key, value pairs).
func JSON(atts []*Attachment) [][][2]any {
	var out [][][2]any
	for _, a := range atts {
		var cits []any
		for _, c := range a.Citations {
			o := [][2]any{{"ref", c.Ref}, {"kind", c.Kind}}
			if c.Kind == "doc" {
				o = append(o, [2]any{"doc", c.Doc}, [2]any{"page", c.Page})
			} else {
				o = append(o, [2]any{"url", c.URL}, [2]any{"title", c.Title})
			}
			o = append(o, [2]any{"claim", c.Claim}, [2]any{"quote", c.Quote}, [2]any{"href", c.Href}, [2]any{"verdict", c.Verdict},
				[2]any{"why", c.Why})
			cits = append(cits, o)
		}
		var conv, answered any
		if a.ConversationID != nil {
			conv = *a.ConversationID
		}
		if a.AnsweredAt != nil {
			answered = a.AnsweredAt.UTC().Format(time.RFC3339)
		}
		mids := []any{}
		for _, m := range a.MessageIDs {
			mids = append(mids, m)
		}
		if cits == nil {
			cits = []any{}
		}
		out = append(out, [][2]any{{"id", a.ID}, {"question", a.Question}, {"answer", a.Answer}, {"agent", a.Agent},
			{"model", a.Model}, {"answered_at", answered}, {"added_at", a.AddedAt.UTC().Format(time.RFC3339)}, {"added_by", a.AddedBy},
			{"note", a.Note}, {"conversation_id", conv}, {"message_ids", mids}, {"citations", cits}})
	}
	return out
}
