package dossierchat

// Freezing chat answers (the question, the answer's segments, the agent) and their citations: the chat's library
// citations ("[doc 12 p. 3]", "(doc 12: Title, p. 3)", "doc 12", and "[p. 3]" in a document's Ask panel, as
// webassets/chat.html reads them) become Markdown links into the reader, as the dossier's own links are; web links
// stay as they are and are read with the source checker's CitationsFromText.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/sourcecheck"
)

// webassets/chat.html CITE, and its "[p. 3]" form for a conversation on one document
var (
	reCite      = regexp.MustCompile(`(?i)\bdoc\.?\s+(\d{1,7})(?:(?::\s*[^()\[\]\n]{1,200}?)?\s*,?\s*(?:pp?\.|page)\s*([0-9A-Za-z][\w\-–]*))?`)
	rePageCite  = regexp.MustCompile(`\[pp?\.\s*([0-9A-Za-z][\w\-–]*)\]`)
	reCiteGroup = regexp.MustCompile(`[(\[]\s*((?:\x01\d+\x01[\s,;]*)+)[)\]]`)
	reHold      = regexp.MustCompile(`\x01(\d+)\x01`)
	reCode      = regexp.MustCompile("`[^`\n]+`")
	reCodeHold  = regexp.MustCompile("\x00(\\d+)\x00")
	reDocLink   = regexp.MustCompile(`\[(doc \d+(?: p\. [^\]]+)?)\]\((/doc/(\d+)(?:\?label=([^)\s]*))?)\)`)
	reMdLinkAny = regexp.MustCompile(`\[([^\]\n]+)\]\([^)\s]+\)`)
	reQuoted    = regexp.MustCompile(`[“"]([^”"\n]{12,300})[”"]`)
	reEmpty     = regexp.MustCompile(`[(\[]\s*[,;]?\s*[)\]]`)
	reListMark  = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+`)
	reLinkHold  = regexp.MustCompile(`\x02\d+\x02`)
)

type docRef struct {
	doc  int64
	page string
}

// Linkify turns the answer's library citations into Markdown links into the reader ([doc 12 p. 3](/doc/12?label=3));
// doc is the conversation's document, for its bare "[p. 3]" citations (0 = none).
func Linkify(answer string, doc int64) string {
	var codes []string
	s := reCode.ReplaceAllStringFunc(answer, func(m string) string {
		codes = append(codes, m)
		return fmt.Sprintf("\x00%d\x00", len(codes)-1)
	})
	var refs []docRef
	hold := func(d int64, page string) string {
		refs = append(refs, docRef{d, page})
		return fmt.Sprintf("\x01%d\x01", len(refs)-1)
	}
	var b strings.Builder
	last := 0
	for _, m := range reCite.FindAllStringSubmatchIndex(s, -1) {
		// not inside a Markdown link's text that is already a link
		if strings.HasPrefix(s[m[1]:], "](") {
			continue
		}
		d, _ := strconv.ParseInt(s[m[2]:m[3]], 10, 64)
		page := ""
		if m[4] >= 0 {
			page = s[m[4]:m[5]]
		}
		b.WriteString(s[last:m[0]])
		b.WriteString(hold(d, page))
		last = m[1]
	}
	b.WriteString(s[last:])
	s = b.String()
	if doc != 0 {
		s = rePageCite.ReplaceAllStringFunc(s, func(m string) string {
			return hold(doc, rePageCite.FindStringSubmatch(m)[1])
		})
	}
	// "[doc 1 p. 2; doc 3 p. 4]" and "(doc 12: Title, p. 3)": the brackets go, the citations stay
	s = reCiteGroup.ReplaceAllStringFunc(s, func(m string) string {
		inner := reCiteGroup.FindStringSubmatch(m)[1]
		return strings.Join(reHold.FindAllString(inner, -1), ", ")
	})
	s = reHold.ReplaceAllStringFunc(s, func(m string) string {
		i, _ := strconv.Atoi(reHold.FindStringSubmatch(m)[1])
		r := refs[i]
		return "[" + citeText(r) + "](" + docHref(r.doc, r.page) + ")"
	})
	return reCodeHold.ReplaceAllStringFunc(s, func(m string) string {
		i, _ := strconv.Atoi(reCodeHold.FindStringSubmatch(m)[1])
		return codes[i]
	})
}

func citeText(r docRef) string {
	if r.page == "" {
		return fmt.Sprintf("doc %d", r.doc)
	}
	return fmt.Sprintf("doc %d p. %s", r.doc, r.page)
}

func docHref(doc int64, page string) string {
	h := fmt.Sprintf("/doc/%d", doc)
	if page != "" {
		h += "?label=" + url.QueryEscape(page)
	}
	return h
}

// claimOf is a sentence without its citations and link markup.
func claimOf(sentence string) string {
	c := reDocLink.ReplaceAllString(reListMark.ReplaceAllString(sentence, ""), "")
	c = reMdLinkAny.ReplaceAllString(c, "$1")
	c = reEmpty.ReplaceAllString(c, "")
	c = strings.Join(strings.Fields(c), " ")
	c = strings.NewReplacer(" .", ".", " ,", ",", " ;", ";").Replace(c)
	return strings.TrimSpace(c)
}

// Citations are the answer's citations, as Linkify(answer, doc) links them: the library pages first (D1, D2,
// ...), then the web links (L1, ...), each with the sentence that cites it.
func Citations(answer string, doc int64) []Citation {
	linked := Linkify(answer, doc)
	var out []Citation
	seen := map[string]bool{}
	nd := 0
	// the links' "p. 12" would end a sentence: they are held out while the text is split
	var links []string
	held := reDocLink.ReplaceAllStringFunc(linked, func(m string) string {
		links = append(links, m)
		return fmt.Sprintf("\x02%d\x02", len(links)-1)
	})
	// every line its own paragraph: list items and headings are not one run-on sentence
	for _, sent := range sourcecheck.Sentences(strings.ReplaceAll(held, "\n", "\n\n")) {
		sent = reLinkHold.ReplaceAllStringFunc(sent, func(m string) string {
			i, _ := strconv.Atoi(strings.Trim(m, "\x02"))
			return links[i]
		})
		ms := reDocLink.FindAllStringSubmatch(sent, -1)
		if len(ms) == 0 {
			continue
		}
		claim := claimOf(sent)
		quote := ""
		if qs := reQuoted.FindAllStringSubmatch(sent, -1); len(qs) > 0 {
			quote = qs[len(qs)-1][1]
		}
		for _, m := range ms {
			d, _ := strconv.ParseInt(m[3], 10, 64)
			page, _ := url.QueryUnescape(m[4])
			key := m[2] + "\x00" + claim
			if seen[key] {
				continue
			}
			seen[key] = true
			nd++
			out = append(out, Citation{Ref: fmt.Sprintf("D%d", nd), Kind: "doc", Doc: d, Page: page, Claim: claim, Quote: quote,
				Href: m[2]})
		}
	}
	for i, c := range sourcecheck.CitationsFromText(reDocLink.ReplaceAllString(linked, ""), nil, 0) {
		out = append(out, Citation{Ref: fmt.Sprintf("L%d", i+1), Kind: "url", URL: c.URL, Title: c.Title, Claim: c.Claim, Href: c.URL})
	}
	return out
}

// ---------------------------------------------------------------- freezing from the chat

type msg struct {
	id      int64
	role    string
	content string
	agent   string
	model   string
	at      time.Time
}

// ErrNotAnswer: the message isn't an assistant answer.
var ErrNotAnswer = errors.New("that message is not an answer")

func conversation(ctx context.Context, q Querier, cid int64) ([]msg, *int64, error) {
	var doc *int64
	err := q.QueryRow(ctx, "SELECT document_id FROM conversations WHERE id=$1", cid).Scan(&doc)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, fmt.Errorf("no conversation %d", cid)
	}
	if err != nil {
		return nil, nil, err
	}
	rows, err := q.Query(ctx, `SELECT m.id, m.role, m.content, coalesce(a.name, ''), coalesce(m.model, ''), m.created_at FROM messages m
		LEFT JOIN agents a ON a.id=m.agent_id WHERE m.conversation_id=$1 ORDER BY m.id`, cid)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []msg
	for rows.Next() {
		var m msg
		if err := rows.Scan(&m.id, &m.role, &m.content, &m.agent, &m.model, &m.at); err != nil {
			return nil, nil, err
		}
		out = append(out, m)
	}
	return out, doc, rows.Err()
}

// turns splits a conversation into its prompts and replies: each user message and the assistant segments that
// follow it (reasoning, tool rows and notices are not part of the answer).
func turns(cid int64, doc *int64, msgs []msg) []*Attachment {
	var out []*Attachment
	var cur *Attachment
	var segs []string
	flush := func() {
		if cur != nil && len(segs) > 0 {
			cur.Answer = strings.Join(segs, "\n\n")
			out = append(out, cur)
		}
		cur, segs = nil, nil
	}
	for _, m := range msgs {
		switch m.role {
		case "user":
			flush()
			c := cid
			cur = &Attachment{ConversationID: &c, DocumentID: doc, Question: m.content, MessageIDs: []int64{m.id}}
		case "assistant":
			if strings.TrimSpace(m.content) == "" {
				continue
			}
			if cur == nil { // an answer with no prompt before it (an agent trigger's turn)
				c := cid
				cur = &Attachment{ConversationID: &c, DocumentID: doc}
			}
			segs = append(segs, m.content)
			cur.MessageIDs = append(cur.MessageIDs, m.id)
			cur.Agent, cur.Model = m.agent, m.model
			at := m.at
			cur.AnsweredAt = &at
		}
	}
	flush()
	return out
}

// FromMessage freezes the answer that assistant message mid belongs to (with its prompt).
func FromMessage(ctx context.Context, q Querier, mid int64) (*Attachment, error) {
	var cid int64
	var role string
	err := q.QueryRow(ctx, "SELECT conversation_id, role FROM messages WHERE id=$1", mid).Scan(&cid, &role)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("no message %d", mid)
	}
	if err != nil {
		return nil, err
	}
	if role != "assistant" {
		return nil, ErrNotAnswer
	}
	msgs, doc, err := conversation(ctx, q, cid)
	if err != nil {
		return nil, err
	}
	for _, t := range turns(cid, doc, msgs) {
		for _, id := range t.MessageIDs {
			if id == mid {
				return finish(t), nil
			}
		}
	}
	return nil, ErrNotAnswer
}

// FromConversation freezes every answered prompt of a conversation, in order.
func FromConversation(ctx context.Context, q Querier, cid int64) ([]*Attachment, error) {
	msgs, doc, err := conversation(ctx, q, cid)
	if err != nil {
		return nil, err
	}
	ts := turns(cid, doc, msgs)
	for _, t := range ts {
		finish(t)
	}
	return ts, nil
}

// LastAnswer freezes the conversation's latest answer (nil when it has none yet).
func LastAnswer(ctx context.Context, q Querier, cid int64) (*Attachment, error) {
	msgs, doc, err := conversation(ctx, q, cid)
	if err != nil {
		return nil, err
	}
	ts := turns(cid, doc, msgs)
	if len(ts) == 0 {
		return nil, nil
	}
	return finish(ts[len(ts)-1]), nil
}

// LastQuestion is the conversation's latest prompt and its message id ("" and 0 when there is none).
func LastQuestion(ctx context.Context, q Querier, cid int64) (string, int64, *int64, error) {
	msgs, doc, err := conversation(ctx, q, cid)
	if err != nil {
		return "", 0, nil, err
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].role == "user" {
			return msgs[i].content, msgs[i].id, doc, nil
		}
	}
	return "", 0, doc, nil
}

func finish(a *Attachment) *Attachment {
	var doc int64
	if a.DocumentID != nil {
		doc = *a.DocumentID
	}
	a.Citations = Citations(a.Answer, doc)
	return a
}

// Finish fills an attachment's citations from its answer (for an answer given as text, as add_to_dossier does).
func Finish(a *Attachment) *Attachment { return finish(a) }
