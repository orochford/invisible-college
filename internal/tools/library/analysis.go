package library

// entity_timeline (dixie/timelines.py) and disputes (dixie/disputes.py).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"dixie/internal/web"
)

func init() {
	add("entity_timeline", params("", "entity!", "limit", "**"), entityTimelineTool)
	add("disputes", params("disputes_tool", "query", "id", "limit"), disputesTool)
}

// tlResolve is timelines.resolve.
func (t *tc) tlResolve(ctx context.Context, ref string) (int64, error) {
	e, err := t.g().resolve(ctx, ref, nil)
	if err != nil {
		return 0, err
	}
	if e != nil {
		return e.ID, nil
	}
	var id int64
	err = t.db().QueryRow(ctx, "SELECT e.id FROM entities e WHERE e.name ILIKE '%' || $1 || '%' AND e.type IN "+
		"('person','org','program') ORDER BY (SELECT count(*) FROM relations r WHERE r.src_id=e.id "+
		"OR r.dst_id=e.id) DESC LIMIT 1", strings.TrimFunc(ref, pyIsSpace)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, toolErr("no entity matches %s", pyRepr(ref))
	}
	return id, err
}

var confidenceOrder = []string{"explicit", "case", "quote", "source"}

func confIndex(k string) int {
	for i, c := range confidenceOrder {
		if c == k {
			return i
		}
	}
	return len(confidenceOrder) // list.index raises in Python; such a basis does not occur
}

// describeTimeline is timelines.describe.
func describeTimeline(tl *web.Timeline, limit int) string {
	head := fmt.Sprintf("%s [%s] (entity %d): %d dated fact(s)", tl.Name, tl.Type, tl.ID, len(tl.Facts))
	if len(tl.Active) == 2 {
		head += fmt.Sprintf(", active %d–%d", tl.Active[0], tl.Active[1])
	}
	if len(tl.Undated) > 0 {
		n := 0
		for _, c := range tl.Undated {
			n += c.N
		}
		head += fmt.Sprintf("; %d link(s) with no date found", n)
	}
	lines := []string{head}
	if len(tl.Counts) > 0 {
		cs := append([]web.KeyCount(nil), tl.Counts...)
		sort.SliceStable(cs, func(i, j int) bool { return confIndex(cs[i].Key) < confIndex(cs[j].Key) })
		parts := make([]string, len(cs))
		for i, c := range cs {
			parts[i] = fmt.Sprintf("%s %d", c.Key, c.N)
		}
		lines = append(lines, "dates from: "+strings.Join(parts, ", "))
	}
	for _, w := range tl.Warnings {
		lines = append(lines, "WARNING "+w.Kind+": "+w.Detail)
		for i, f := range w.Facts {
			if i == 4 {
				break
			}
			lines = append(lines, fmt.Sprintf("    %d  %s", f.Start, f.Text))
		}
	}
	firmBasis := func(f web.TimelineFact) bool { return f.Basis == "explicit" || f.Basis == "case" }
	facts := tl.Facts
	if len(facts) > limit {
		var firm []web.TimelineFact
		for _, f := range facts {
			if firmBasis(f) {
				firm = append(firm, f)
			}
		}
		if len(firm) >= limit/2 {
			facts = firm
		}
		facts = facts[:min(limit, len(facts))]
		all := len(facts) > 0
		for _, f := range facts {
			all = all && firmBasis(f)
		}
		note := ""
		if all {
			note = ", firmly dated only"
		}
		lines = append(lines, fmt.Sprintf("(first %d shown%s)", len(facts), note))
	}
	for _, f := range facts {
		when := fmt.Sprint(f.Start)
		if f.End != f.Start {
			when += fmt.Sprintf("–%d", f.End)
		}
		src := ""
		if deref(f.DocTitle) != "" {
			pg := deref(f.PageLabel)
			if pg == "" {
				if f.PageIdx != nil {
					pg = fmt.Sprint(*f.PageIdx)
				} else {
					pg = "None"
				}
			}
			src = " — " + cut(*f.DocTitle, 50) + ", p." + pg
		}
		lines = append(lines, fmt.Sprintf("%*s  [%s, %s] %s%s", 9, when, f.Category, f.Basis, cut(f.Text, 110), src))
	}
	return strings.Join(lines, "\n")
}

func entityTimelineTool(ctx context.Context, t *tc, a *Args) (string, error) {
	ent, err := a.Str("entity", "")
	if err != nil {
		return "", err
	}
	limit, err := a.Int("limit", 40)
	if err != nil {
		return "", err
	}
	refs := []string{ent}
	if raw, ok := a.vals["with"]; ok && truthy(raw) {
		for _, x := range strings.Split(rawStr(raw), ",") {
			if x = strings.TrimFunc(x, pyIsSpace); x != "" {
				refs = append(refs, x)
			}
		}
	}
	if limit == 0 {
		limit = 40
	}
	lim := int(max(5, min(limit, 200)))
	parts := make([]string, 0, len(refs))
	for _, r := range refs {
		id, err := t.tlResolve(ctx, r)
		if err != nil {
			return "", err
		}
		tl, err := web.EntityTimeline(ctx, t.db(), id)
		if err != nil {
			return "", err
		}
		parts = append(parts, describeTimeline(tl, lim))
	}
	return strings.Join(parts, "\n\n"), nil
}

// collapseSpace is re.sub(r"\s+", " ", s).
func collapseSpace(s string) string {
	var b strings.Builder
	in := false
	for _, r := range s {
		if pyIsSpace(r) {
			if !in {
				b.WriteByte(' ')
			}
			in = true
			continue
		}
		in = false
		b.WriteRune(r)
	}
	return b.String()
}

func orQ(p *int64) string {
	if p == nil || *p == 0 {
		return "?"
	}
	return fmt.Sprint(*p)
}

func disputesTool(ctx context.Context, t *tc, a *Args) (string, error) {
	query, err := a.Str("query", "")
	if err != nil {
		return "", err
	}
	id, err := a.Int("id", 0)
	if err != nil {
		return "", err
	}
	limit, err := a.Int("limit", 20)
	if err != nil {
		return "", err
	}
	if id != 0 {
		return disputeOne(ctx, t, id)
	}
	if limit == 0 {
		limit = 20
	}
	var args []any
	where := ""
	if q := strings.TrimFunc(query, pyIsSpace); q != "" {
		args = append(args, "%"+q+"%")
		where = "WHERE (d.title ILIKE $1 OR EXISTS (SELECT 1 FROM dispute_positions p WHERE p.dispute_id=d.id AND p.label ILIKE $1)) "
	}
	args = append(args, max(1, min(limit, 100)), 0)
	rows, err := t.db().Query(ctx, fmt.Sprintf("SELECT d.id, d.title, d.kind, d.first_year, d.last_year, d.live FROM disputes d %s"+
		"ORDER BY d.activity DESC, d.n_sources DESC LIMIT $%d OFFSET $%d", where, len(args)-1, len(args)), args...)
	if err != nil {
		return "", err
	}
	type drow struct {
		id          int64
		title, kind string
		first, last *int64
		live        bool
	}
	ds, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (drow, error) {
		var x drow
		return x, r.Scan(&x.id, &x.title, &x.kind, &x.first, &x.last, &x.live)
	})
	if err != nil {
		return "", err
	}
	if len(ds) == 0 {
		return "No disputes match. (Run `invisible-college disputes --rebuild` if none were built yet.)", nil
	}
	ids := make([]int64, len(ds))
	for i, d := range ds {
		ids[i] = d.id
	}
	prow, err := t.db().Query(ctx, "SELECT dispute_id, n_sources FROM dispute_positions WHERE dispute_id = ANY($1::int[]) "+
		"ORDER BY dispute_id, idx", ids)
	if err != nil {
		return "", err
	}
	sides := map[int64][]string{}
	for prow.Next() {
		var did, n int64
		if err := prow.Scan(&did, &n); err != nil {
			prow.Close()
			return "", err
		}
		sides[did] = append(sides[did], fmt.Sprint(n))
	}
	prow.Close()
	if err := prow.Err(); err != nil {
		return "", err
	}
	out := make([]string, len(ds))
	for i, d := range ds {
		live := ""
		if d.live {
			live = ", live"
		}
		out[i] = fmt.Sprintf("[%d] %s — %s, sources %s, %s–%s%s", d.id, cut(d.title, 110), d.kind, strings.Join(sides[d.id], " vs "),
			orQ(d.first), orQ(d.last), live)
	}
	return strings.Join(out, "\n"), nil
}

// disputeOne is disputes.get + describe.
func disputeOne(ctx context.Context, t *tc, id int64) (string, error) {
	var kind, title string
	var nSources int64
	var first, last *int64
	var live bool
	var community *string
	err := t.db().QueryRow(ctx, "SELECT kind, title, n_sources, first_year, last_year, live, community FROM disputes WHERE id=$1", id).
		Scan(&kind, &title, &nSources, &first, &last, &live, &community)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", toolErr("no dispute %d", id)
	}
	if err != nil {
		return "", err
	}
	state := "quiet since " + orQ(last)
	if live {
		state = "still live"
	}
	head := fmt.Sprintf("Dispute %d (%s): %s\n%d source(s) · %s–%s · %s", id, kind, title, nSources, orQ(first), orQ(last), state)
	if deref(community) != "" {
		head += " · topic: " + *community
	}
	lines := []string{head}
	type pos struct {
		id, n         int64
		stance, label string
		ind           *int64
		first, last   *int64
		summary       string
	}
	prow, err := t.db().Query(ctx, "SELECT id, stance, label, n_sources, independent, first_year, last_year, summary::text "+
		"FROM dispute_positions WHERE dispute_id=$1 ORDER BY idx", id)
	if err != nil {
		return "", err
	}
	ps, err := pgx.CollectRows(prow, func(r pgx.CollectableRow) (pos, error) {
		var p pos
		return p, r.Scan(&p.id, &p.stance, &p.label, &p.n, &p.ind, &p.first, &p.last, &p.summary)
	})
	if err != nil {
		return "", err
	}
	type ass struct {
		pos                  int64
		actor, author, title *string
		quote                string
		year, doc, page      *int64
	}
	arow, err := t.db().Query(ctx, "SELECT position_id, actor, author, title, quote, year, document_id, page_idx "+
		"FROM dispute_assertions WHERE dispute_id=$1 ORDER BY year NULLS LAST, n", id)
	if err != nil {
		return "", err
	}
	as, err := pgx.CollectRows(arow, func(r pgx.CollectableRow) (ass, error) {
		var x ass
		return x, r.Scan(&x.pos, &x.actor, &x.author, &x.title, &x.quote, &x.year, &x.doc, &x.page)
	})
	if err != nil {
		return "", err
	}
	byP := map[int64][]ass{}
	for _, x := range as {
		byP[x.pos] = append(byP[x.pos], x)
	}
	for i, p := range ps {
		lines = append(lines, fmt.Sprintf("\nPosition %d [%s]: %s", i+1, p.stance, p.label))
		ind := "?"
		if p.ind != nil {
			ind = fmt.Sprint(*p.ind)
		}
		what := "independent"
		if p.stance == "outcome" {
			what = "collection(s)"
		}
		lines = append(lines, fmt.Sprintf("  %d source(s), %s %s, %s–%s", p.n, ind, what, orQ(p.first), orQ(p.last)))
		var sum []json.RawMessage
		json.Unmarshal([]byte(p.summary), &sum)
		for _, s := range sum {
			var o struct {
				Text    any `json:"text"`
				Verdict any `json:"verdict"`
			}
			json.Unmarshal(s, &o)
			line := "  · " + pyStrJSON(o.Text)
			if v, _ := o.Verdict.(string); v == "partial" {
				line += " (partly verified)"
			}
			lines = append(lines, line)
		}
		for j, x := range byP[p.id] {
			if j == 4 {
				break
			}
			who := deref(x.actor)
			if who == "" {
				who = deref(x.author)
			}
			if who == "" {
				who = "?"
			}
			tt := deref(x.title)
			if tt == "" {
				tt = "?"
			}
			page := int64(0)
			if x.page != nil {
				page = *x.page
			}
			lines = append(lines, fmt.Sprintf("  - %s %s in \"%s\" [doc %s, page %d]: \"%s\"", orQ(x.year), who, tt,
				pyIntOrNone(x.doc), page+1, cut(collapseSpace(x.quote), 180)))
		}
	}
	return strings.Join(lines, "\n"), nil
}

func pyIntOrNone(p *int64) string {
	if p == nil {
		return "None"
	}
	return fmt.Sprint(*p)
}
