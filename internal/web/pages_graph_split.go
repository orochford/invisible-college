package web

// Splitting a bad merge from the entity page, the POSTs of dixie/web_graph.py:
//
//	POST /graph/entity/<id>/split/suggest  the model sorts the entity's aliases (graph_audit.plan_fix)
//	POST /graph/entity/<id>/split/preview  what a plan would do, changing nothing (clean_plan, preview_plan)
//	POST /graph/entity/<id>/split/apply    {..., confirm: true}: back up the graph, then carry out the plan
//	                                       (apply_plan: split_entity per group, then drop the descriptions)
//
// The SQL is graph_audit's and graph.GraphStore's (find, get, upsert). The backup before applying is the one
// graph_clean.backup_graph writes (<workspace>/graph/backup-before-websplit-<local time>.json.gz, gzipped JSON
// {"entities": [...], "relations": [...], "evidence": [...]}, every column of every row), here built with
// row_to_json, so timestamps are ISO with a "T" and attrs is an object where Python wrote its text; backup.
// restore_graph reads both. One split runs at a time (409 otherwise).

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/llm"
)

var gsLock sync.Mutex

var gsPronouns = grSet("he", "she", "him", "her", "it", "they", "we", "i", "me", "us", "them", "my", "his", "hers", "you")

// gsFixPrompt is graph_audit.FIX_PROMPT with {name}, {type}, {desc} and {names} to fill.
const gsFixPrompt = `An entity in a UAP/UFO research graph has collected names through bad merges. Sort its numbered names.

Entity: "{name}" (type {type}){desc}
{names}

Reply with JSON only, using the numbers:
{"keep": [numbers that are this entity: spelling variants, initials, titles, pen names, birth or married names],
  "groups": [{"name": "<best full name>", "type": "person|org|program|place|event|artifact|document|concept",
              "ids": [numbers that are one other specific person or thing]}],
  "drop": [numbers that are pronouns, roles or descriptions naming nobody in particular]}
Leave out any number you are unsure about; it stays with the entity. Decide quickly from what you know of the
UAP literature (John Keel was born Alva John Kiehl; Jacques Vallée wrote as Jérôme Sériel). Citations such as
"Keel, 1971a" are the author: keep. If the entity's own name is a description covering many different things
(e.g. "U.S. Navy F/A-18F pilot"), keep only names that are that description and group each specific one.`

// gsEntity is web_graph.entity's id, name, type and aliases.
type gsEntity struct {
	ID      int64
	Name    string
	Type    string
	Aliases []string
}

func (s *Server) gsGetEntity(ctx context.Context, q pgxQuerier, id int64) (*gsEntity, error) {
	var e gsEntity
	err := q.QueryRow(ctx, "SELECT id, name, type, aliases FROM entities WHERE id=$1", id).Scan(&e.ID, &e.Name, &e.Type, &e.Aliases)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if e.Aliases == nil {
		e.Aliases = []string{}
	}
	return &e, nil
}

type pgxQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// gsValueError is a Python ValueError: preview/apply answer it with 400, suggest with 502.
type gsValueError struct{ msg string }

func (e *gsValueError) Error() string { return e.msg }

func gsErr(f string, a ...any) error { return &gsValueError{fmt.Sprintf(f, a...)} }

// gsIter is `for n in names or []` over a decoded JSON value: a list's items, a string's characters, an
// object's keys.
func gsIter(v any) ([]any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case []any:
		return x, nil
	case string:
		var out []any
		for _, r := range x {
			out = append(out, string(r))
		}
		return out, nil
	case grObj:
		var out []any
		for _, kv := range x {
			out = append(out, kv.K)
		}
		return out, nil
	case *anObj:
		var out []any
		for _, k := range x.Keys {
			out = append(out, k)
		}
		return out, nil
	case bool:
		if !x {
			return nil, nil
		}
	case json.Number:
		if !anJtruthy(x) {
			return nil, nil
		}
	}
	return nil, fmt.Errorf("TypeError: '%s' object is not iterable", reviewTypeName(v))
}

func gsGet(v any, k string) (any, error) {
	switch x := v.(type) {
	case grObj:
		return x.get(k), nil
	case *anObj:
		return x.Get(k), nil
	}
	return nil, fmt.Errorf("AttributeError: '%s' object has no attribute 'get'", reviewTypeName(v))
}

// gsJSONObject is graph_tools._json_object: the JSON object in a model's reply (after a <think> block and code
// fences).
var (
	gsThinkRe = regexp.MustCompile(`(?i)^<think>[\s\S]*?</think>\s*`)
	gsFenceRe = regexp.MustCompile("(?m)^```(?:json)?|```$")
	gsObjRe   = regexp.MustCompile(`\{[\s\S]*\}`)
)

func gsJSONObject(text string) (grObj, error) {
	t := gsThinkRe.ReplaceAllString(grStrip(text), "")
	t = grStrip(gsFenceRe.ReplaceAllString(grStrip(t), ""))
	m := gsObjRe.FindString(t)
	if m == "" {
		return nil, gsErr("no JSON object in the model's reply")
	}
	v := grDecode([]byte(m))
	o, ok := v.(grObj)
	if !ok {
		return nil, fmt.Errorf("JSONDecodeError: the model's reply is not valid JSON")
	}
	return o, nil
}

// gsTransient is llm._transient: server errors, rate limits, timeouts and connection errors.
func gsTransient(err error) bool {
	var ae *llm.APIError
	if errors.As(err, &ae) {
		return ae.Status >= 500 || ae.Status == 429
	}
	var ce *llm.ConnError
	return errors.As(err, &ce) || errors.Is(err, context.DeadlineExceeded)
}

// gsRetryBase is the first wait of plan_fix's retry (llm._retry(attempts=3, base=10)); tests shorten it.
var gsRetryBase = 10 * time.Second

// gsPlanFix is graph_audit.plan_fix(repo, id, model="small", batch=60).
func (s *Server) gsPlanFix(ctx context.Context, id int64) (grObj, error) {
	return s.gsPlanFixModel(ctx, id, "small")
}

// gsPlanFixModel is plan_fix with its model argument (graph-audit --fix --model).
func (s *Server) gsPlanFixModel(ctx context.Context, id int64, model string) (grObj, error) {
	var e gsEntity
	var desc string
	err := s.Pool.QueryRow(ctx, "SELECT id, name, type, aliases, description FROM entities WHERE id=$1", id).
		Scan(&e.ID, &e.Name, &e.Type, &e.Aliases, &desc)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, gsErr("no entity %d", id)
	}
	if err != nil {
		return nil, err
	}
	var autoDrop, rest []string
	for _, a := range e.Aliases {
		if gsPronouns[strings.ToLower(a)] {
			autoDrop = append(autoDrop, a)
		}
	}
	for _, a := range e.Aliases {
		in := false
		for _, d := range autoDrop {
			in = in || d == a
		}
		if !in {
			rest = append(rest, a)
		}
	}
	ref, err := llm.Resolve(ctx, s.Pool, model, "")
	if err != nil {
		return nil, err
	}
	keep := []any{}
	drop := []any{}
	for _, d := range autoDrop {
		drop = append(drop, d)
	}
	type group struct {
		name    string
		typ     any
		aliases []any
	}
	var groups []*group
	byKey := map[string]*group{}
	descText := ""
	if desc != "" {
		descText = ", described as: " + cutRunes(desc, 300)
	}
	const batch = 60
	for i := 0; i < len(rest); i += batch {
		chunk := rest[i:min(i+batch, len(rest))]
		var lines []string
		for n, a := range chunk {
			lines = append(lines, strconv.Itoa(n+1)+". "+a)
		}
		prompt := strings.NewReplacer("{name}", e.Name, "{type}", e.Type, "{desc}", descText,
			"{names}", strings.Join(lines, "\n")).Replace(gsFixPrompt)
		var raw string
		wait := gsRetryBase
		for attempt := 0; ; attempt++ {
			res, err := s.chat().llmClient(s).Complete(ctx, ref, []llm.Message{llm.User(prompt)},
				llm.Options{Temperature: llm.Temp(0), MaxTokens: 24000, Meta: llm.Meta{Kind: "graph_fix"}})
			if err == nil {
				raw = res.Text
				break
			}
			if attempt == 2 || !gsTransient(err) {
				return nil, err
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
			wait *= 2
		}
		if grStrip(raw) == "" {
			return nil, gsErr("the model used its whole budget thinking and gave no answer")
		}
		ans, err := gsJSONObject(raw)
		if err != nil {
			return nil, err
		}
		valid := map[string]string{}
		var validOrder []string
		for _, a := range chunk {
			k := strings.ToLower(a)
			if _, ok := valid[k]; !ok {
				validOrder = append(validOrder, k)
			}
			valid[k] = a
		}
		seen := map[string]bool{}
		take := func(v any) ([]any, error) {
			names, err := gsIter(v)
			if err != nil {
				return nil, err
			}
			out := []any{}
			for _, n := range names {
				var k string
				ok := false
				idx, isInt := int64(0), false
				switch x := n.(type) {
				case bool:
					idx, isInt = 0, true
					if x {
						idx = 1
					}
				case json.Number:
					if i, err := x.Int64(); err == nil {
						idx, isInt = i, true
					}
				case string:
					if grIsDigits(x) {
						if i, err := strconv.ParseInt(x, 10, 64); err == nil {
							idx, isInt = i, true
						}
					}
				}
				if isInt {
					if 1 <= idx && idx <= int64(len(chunk)) {
						k, ok = strings.ToLower(chunk[idx-1]), true
					}
				} else {
					k, ok = strings.ToLower(anPyStr(n)), true
				}
				if !ok {
					continue
				}
				if a, in := valid[k]; in && !seen[k] {
					seen[k] = true
					out = append(out, a)
				}
			}
			return out, nil
		}
		got, err := take(ans.get("keep"))
		if err != nil {
			return nil, err
		}
		keep = append(keep, got...)
		if got, err = take(ans.get("drop")); err != nil {
			return nil, err
		}
		drop = append(drop, got...)
		glist, err := gsIter(func() any {
			if v := ans.get("groups"); grTruthy(v) {
				return v
			}
			return nil
		}())
		if err != nil {
			return nil, err
		}
		for _, g := range glist {
			ids, err := gsGet(g, "ids")
			if err != nil {
				return nil, err
			}
			if !grTruthy(ids) {
				ids, _ = gsGet(g, "aliases")
			}
			names, err := take(ids)
			if err != nil {
				return nil, err
			}
			nv, _ := gsGet(g, "name")
			gname := ""
			if grTruthy(nv) {
				gname = grStrip(anPyStr(nv))
			}
			if len(names) == 0 || gname == "" {
				continue
			}
			key := grFold(gname)
			slot := byKey[key]
			if slot == nil {
				tv, _ := gsGet(g, "type")
				if !grTruthy(tv) {
					tv = e.Type
				}
				slot = &group{name: gname, typ: tv}
				byKey[key] = slot
				groups = append(groups, slot)
			}
			slot.aliases = append(slot.aliases, names...)
		}
		for _, k := range validOrder { // anything unanswered stays put
			if !seen[k] {
				keep = append(keep, valid[k])
			}
		}
	}
	sort.SliceStable(groups, func(i, j int) bool { return len(groups[i].aliases) > len(groups[j].aliases) })
	gout := []any{}
	for _, g := range groups {
		gout = append(gout, grObj{{"name", g.name}, {"type", g.typ}, {"aliases", g.aliases}})
	}
	return grObj{{"id", e.ID}, {"name", e.Name}, {"type", e.Type}, {"keep", keep}, {"groups", gout}, {"drop", drop}}, nil
}

// gsPlan is a checked plan (clean_plan's result).
type gsPlan struct {
	ID     int64
	Name   string
	Type   string
	Keep   []string
	Groups []gsGroup
	Drop   []string
}

type gsGroup struct {
	Name    string
	Type    string
	Aliases []string
}

// gsCleanPlan is graph_audit.clean_plan: a plan sent from the page checked against the entity (only its own
// aliases, each in one place, groups with a name).
func gsCleanPlan(e *gsEntity, plan *anObj) (*gsPlan, error) {
	have := map[string]string{}
	for _, a := range e.Aliases {
		have[strings.ToLower(a)] = a
	}
	seen := map[string]bool{}
	take := func(v any) ([]string, error) {
		names, err := gsIter(v)
		if err != nil {
			return nil, err
		}
		var out []string
		for _, n := range names {
			k := strings.ToLower(anPyStr(n))
			if _, ok := have[k]; !ok {
				return nil, gsErr("'%s' is not a name of entity %d", anPyStr(n), e.ID)
			}
			if seen[k] {
				return nil, gsErr("'%s' is in two places", anPyStr(n))
			}
			seen[k] = true
			out = append(out, have[k])
		}
		return out, nil
	}
	p := &gsPlan{ID: e.ID, Name: e.Name, Type: e.Type, Keep: []string{}, Groups: []gsGroup{}, Drop: []string{}}
	gv := plan.Get("groups")
	if !anJtruthy(gv) {
		gv = nil
	}
	glist, err := gsIter(gv)
	if err != nil {
		return nil, err
	}
	for _, g := range glist {
		nv, err := gsGet(g, "name")
		if err != nil {
			return nil, err
		}
		name := ""
		if anJtruthy(nv) {
			name = cutRunes(strings.Join(pyFields(anPyStr(nv)), " "), 200)
		}
		av, _ := gsGet(g, "aliases")
		aliases, err := take(av)
		if err != nil {
			return nil, err
		}
		if len(aliases) == 0 {
			continue
		}
		if name == "" {
			return nil, gsErr("every group needs a name")
		}
		if strings.ToLower(name) == strings.ToLower(e.Name) {
			return nil, gsErr("a group can't be named '%s' itself", e.Name)
		}
		tv, _ := gsGet(g, "type")
		gtype := e.Type
		if anJtruthy(tv) {
			gtype = anPyStr(tv)
		}
		if gtype = cutRunes(strings.ToLower(grStrip(gtype)), 30); gtype == "" {
			gtype = e.Type
		}
		p.Groups = append(p.Groups, gsGroup{name, gtype, aliases})
	}
	dv := plan.Get("drop")
	if !anJtruthy(dv) {
		dv = nil
	}
	if p.Drop, err = take(dv); err != nil {
		return nil, err
	}
	if p.Drop == nil {
		p.Drop = []string{}
	}
	for _, a := range e.Aliases {
		if !seen[strings.ToLower(a)] {
			p.Keep = append(p.Keep, a)
		}
	}
	return p, nil
}

// gsMentions is graph_audit._mentions: one of the names (3+ characters) as a whole word in the text, ignoring
// case (a "word" boundary is any character other than a-z).
func gsMentions(text string, names []string) bool {
	low := strings.ToLower(text)
	for _, n := range names {
		if grLen(n) < 3 {
			continue
		}
		needle := strings.ToLower(n)
		if needle == "" {
			continue
		}
		for from := 0; from <= len(low); {
			i := strings.Index(low[from:], needle)
			if i < 0 {
				break
			}
			i += from
			j := i + len(needle)
			before := i == 0 || !(low[i-1] >= 'a' && low[i-1] <= 'z')
			after := j >= len(low) || !(low[j] >= 'a' && low[j] <= 'z')
			if before && after {
				return true
			}
			_, size := firstRune(low[i:])
			from = i + size
		}
	}
	return false
}

func firstRune(s string) (rune, int) {
	for _, r := range s {
		return r, len(string(r))
	}
	return 0, 1
}

// gsKey is graph.entity_key: lower case, letters and digits only.
func gsKey(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func gsNorm(s string) string { return strings.Join(pyFields(s), " ") }

func gsContains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// gsFind is GraphStore.find: an exact (case-insensitive) match on name or alias within the type (any type when
// typ is nil), else the same letters and digits; exclude (>0) leaves out one entity (preview_plan's lookup).
func gsFind(ctx context.Context, q pgxQuerier, name string, typ *string, exclude int64) (*gsEntity, error) {
	name = gsNorm(name)
	var e gsEntity
	err := q.QueryRow(ctx, "SELECT e.id, e.name, e.type, e.aliases FROM entities e WHERE e.id <> $3 AND ($2::text IS NULL OR e.type=$2) AND "+
		"(lower(e.name)=lower($1) OR lower($1) = ANY(SELECT lower(a) FROM unnest(e.aliases) a)) "+
		"ORDER BY (lower(e.name)=lower($1)) DESC, e.id LIMIT 1", name, typ, exclude).Scan(&e.ID, &e.Name, &e.Type, &e.Aliases)
	if err == nil {
		return &e, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	key := gsKey(name)
	if len(key) < 4 {
		return nil, nil
	}
	err = q.QueryRow(ctx, "SELECT e.id, e.name, e.type, e.aliases FROM entities e WHERE e.id <> $3 AND ($2::text IS NULL OR e.type=$2) AND "+
		"lower(regexp_replace(e.name, '[^a-zA-Z0-9]', '', 'g'))=$1 ORDER BY e.id LIMIT 1", key, typ, exclude).
		Scan(&e.ID, &e.Name, &e.Type, &e.Aliases)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// gsPreview is graph_audit.preview_plan.
func (s *Server) gsPreview(ctx context.Context, p *gsPlan) (grObj, error) {
	var name string
	var aliases []string
	err := s.Pool.QueryRow(ctx, "SELECT name, aliases FROM entities WHERE id=$1", p.ID).Scan(&name, &aliases)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, gsErr("no entity %d", p.ID)
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.Pool.Query(ctx, "SELECT quote FROM evidence WHERE entity_id=$1 AND quote <> ''", p.ID)
	if err != nil {
		return nil, err
	}
	evs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	rows, err = s.Pool.Query(ctx, "SELECT r.id, v.quote FROM relations r JOIN evidence v ON v.relation_id=r.id "+
		"WHERE (r.src_id=$1 OR r.dst_id=$1) AND r.src_id <> r.dst_id AND v.quote <> ''", p.ID)
	if err != nil {
		return nil, err
	}
	rels := map[int64][]string{}
	var relOrder []int64
	for rows.Next() {
		var id int64
		var q string
		if err := rows.Scan(&id, &q); err != nil {
			rows.Close()
			return nil, err
		}
		if _, ok := rels[id]; !ok {
			relOrder = append(relOrder, id)
		}
		rels[id] = append(rels[id], q)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var total int64
	if err := s.Pool.QueryRow(ctx, "SELECT count(*) FROM relations WHERE src_id=$1 OR dst_id=$1", p.ID).Scan(&total); err != nil {
		return nil, err
	}
	out := []any{}
	evLeft := evs
	relLeft := map[int64]bool{}
	for _, id := range relOrder {
		relLeft[id] = true
	}
	var relSum int64
	for _, g := range p.Groups {
		moving := []string{}
		for _, a := range g.Aliases {
			if gsContains(aliases, a) {
				moving = append(moving, a)
			}
		}
		lowName := strings.ToLower(g.Name)
		inAliases := false
		for _, a := range aliases {
			inAliases = inAliases || strings.ToLower(a) == lowName
		}
		if inAliases && !gsContains(moving, g.Name) {
			for _, a := range aliases {
				if strings.ToLower(a) == lowName {
					moving = append(moving, a)
					break
				}
			}
		}
		var left []string
		for _, a := range aliases {
			if !gsContains(moving, a) {
				left = append(left, a)
			}
		}
		aliases = left
		staying := append([]string{name}, aliases...)
		var target any
		cands := []string{g.Name}
		for _, a := range moving {
			if a != g.Name {
				cands = append(cands, a)
			}
		}
		typ := g.Type
		for _, n := range cands {
			f, err := gsFind(ctx, s.Pool, n, &typ, p.ID)
			if err != nil {
				return nil, err
			}
			if f != nil {
				target = grObj{{"id", f.ID}, {"name", f.Name}, {"type", f.Type}}
				break
			}
		}
		goes := func(q string) bool { return gsMentions(q, moving) && !gsMentions(q, staying) }
		var nEv int64
		var keepEv []string
		for _, q := range evLeft {
			if goes(q) {
				nEv++
			} else {
				keepEv = append(keepEv, q)
			}
		}
		evLeft = keepEv
		var gone int64
		for _, id := range relOrder {
			if !relLeft[id] {
				continue
			}
			any1, none := false, true
			for _, q := range rels[id] {
				any1 = any1 || gsMentions(q, moving)
				none = none && !gsMentions(q, staying)
			}
			if any1 && none {
				delete(relLeft, id)
				gone++
			}
		}
		relSum += gone
		out = append(out, grObj{{"name", g.Name}, {"type", g.Type}, {"aliases", moving}, {"joins", target},
			{"relations", gone}, {"evidence", nEv}})
	}
	return grObj{{"groups", out}, {"drop", p.Drop}, {"keep", p.Keep}, {"relations_total", total},
		{"relations_staying", total - relSum}, {"evidence_total", int64(len(evs))}, {"evidence_staying", int64(len(evLeft))}}, nil
}

// gsDedupe is graph._dedupe: case-insensitive de-duplication keeping the first spelling, without exclude.
func gsDedupe(names []string, exclude string) []string {
	seen := map[string]bool{}
	if exclude != "" {
		seen[strings.ToLower(exclude)] = true
	}
	out := []string{}
	for _, n := range names {
		if n != "" && !seen[strings.ToLower(n)] {
			seen[strings.ToLower(n)] = true
			out = append(out, n)
		}
	}
	return out
}

// gsUpsert is GraphStore.upsert(name, type, aliases, description, created_by): the entity with that name (or
// one of the aliases) in the type, gaining the aliases, or a new one. Returns (id, name, created).
func (s *Server) gsUpsert(ctx context.Context, name, typ string, aliases []string, desc, by string) (int64, string, bool, error) {
	name = gsNorm(name)
	typ = strings.ToLower(grStrip(typ))
	if typ == "" {
		typ = "concept"
	}
	if name == "" {
		return 0, "", false, gsErr("entity name is empty")
	}
	var al []string
	for _, a := range aliases {
		if n := gsNorm(a); n != "" && strings.ToLower(n) != strings.ToLower(name) {
			al = append(al, n)
		}
	}
	existing, err := gsFind(ctx, s.Pool, name, &typ, 0)
	if err != nil {
		return 0, "", false, err
	}
	for _, a := range al {
		if existing != nil {
			break
		}
		if existing, err = gsFind(ctx, s.Pool, a, &typ, 0); err != nil {
			return 0, "", false, err
		}
	}
	if existing != nil {
		merged := gsDedupe(append(append(append([]string{}, existing.Aliases...), al...), name), existing.Name)
		if _, err := s.Pool.Exec(ctx, "UPDATE entities SET aliases=$2, description=CASE WHEN description='' THEN $3 ELSE description END, "+
			"attrs = attrs || $4::jsonb, updated_at=now() WHERE id=$1", existing.ID, merged, desc, "{}"); err != nil {
			return 0, "", false, err
		}
		var n string
		if err := s.Pool.QueryRow(ctx, "SELECT name FROM entities WHERE id=$1", existing.ID).Scan(&n); err != nil {
			return 0, "", false, err
		}
		return existing.ID, n, false, nil
	}
	var id int64
	if err := s.Pool.QueryRow(ctx, "INSERT INTO entities(name,type,aliases,description,created_by,attrs) VALUES($1,$2,$3,$4,$5,$6::jsonb) "+
		"RETURNING id", name, typ, gsDedupe(al, name), desc, by, "{}").Scan(&id); err != nil {
		return 0, "", false, err
	}
	return id, name, true, nil
}

// gsSplitEntity is graph_audit.split_entity: move aliases out of the entity into a new one (or an existing one
// with that name), with the links and quotes whose quotes name only the moved aliases.
func (s *Server) gsSplitEntity(ctx context.Context, id int64, aliases []string, newName, newType string) (grObj, error) {
	e, err := s.gsGetEntity(ctx, s.Pool, id)
	if err != nil {
		return nil, err
	}
	if e == nil {
		return nil, gsErr("no entity %d", id)
	}
	have := map[string]string{}
	for _, a := range e.Aliases {
		have[strings.ToLower(a)] = a
	}
	var moving []string
	for _, a := range aliases {
		if h, ok := have[strings.ToLower(a)]; ok {
			moving = append(moving, h)
		}
	}
	if newName != "" {
		if h, ok := have[strings.ToLower(newName)]; ok && !gsContains(moving, newName) {
			moving = append(moving, h)
		}
	}
	if len(moving) == 0 {
		return nil, gsErr("none of those are aliases of entity %d (%s)", id, e.Name)
	}
	target := newName
	if target == "" {
		for _, m := range moving {
			if grLen(m) > grLen(target) {
				target = m
			}
		}
	}
	staying := []string{e.Name}
	for _, a := range e.Aliases {
		if !gsContains(moving, a) {
			staying = append(staying, a)
		}
	}
	if _, err := s.Pool.Exec(ctx, "UPDATE entities SET aliases=$2, updated_at=now() WHERE id=$1", id, append([]string{}, staying[1:]...)); err != nil {
		return nil, err
	}
	typ := newType
	if typ == "" {
		typ = e.Type
	}
	var others []string
	for _, a := range moving {
		if a != target {
			others = append(others, a)
		}
	}
	newID, newNameGot, created, err := s.gsUpsert(ctx, target, typ, others,
		fmt.Sprintf("split from '%s' (entity %d)", e.Name, id), "graph_split")
	if err != nil {
		return nil, err
	}
	if newID == id {
		if _, err := s.Pool.Exec(ctx, "UPDATE entities SET aliases=$2 WHERE id=$1", id, e.Aliases); err != nil {
			return nil, err
		}
		return nil, gsErr("the new name resolves back to the same entity; give a different new_name")
	}
	var movedRel, keptRel, movedEv int64
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	type idq struct {
		id int64
		q  string
	}
	rows, err := tx.Query(ctx, "SELECT id, quote FROM evidence WHERE entity_id=$1 AND quote <> ''", id)
	if err != nil {
		return nil, err
	}
	evs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (idq, error) {
		var x idq
		return x, r.Scan(&x.id, &x.q)
	})
	if err != nil {
		return nil, err
	}
	for _, ev := range evs {
		if gsMentions(ev.q, moving) && !gsMentions(ev.q, staying) {
			if _, err := tx.Exec(ctx, "UPDATE evidence SET entity_id=$2 WHERE id=$1", ev.id, newID); err != nil {
				return nil, err
			}
			movedEv++
		}
	}
	type rel struct {
		id, src, dst int64
		rel          string
	}
	rows, err = tx.Query(ctx, "SELECT id, src_id, dst_id, rel FROM relations WHERE src_id=$1 OR dst_id=$1", id)
	if err != nil {
		return nil, err
	}
	rels, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (rel, error) {
		var x rel
		return x, r.Scan(&x.id, &x.src, &x.dst, &x.rel)
	})
	if err != nil {
		return nil, err
	}
	for _, r := range rels {
		qrows, err := tx.Query(ctx, "SELECT quote FROM evidence WHERE relation_id=$1 AND quote <> ''", r.id)
		if err != nil {
			return nil, err
		}
		quotes, err := pgx.CollectRows(qrows, pgx.RowTo[string])
		if err != nil {
			return nil, err
		}
		anyMoving, noneStaying := false, true
		for _, q := range quotes {
			anyMoving = anyMoving || gsMentions(q, moving)
			noneStaying = noneStaying && !gsMentions(q, staying)
		}
		if len(quotes) == 0 || !anyMoving || !noneStaying {
			keptRel++
			continue
		}
		col, src, dst := "dst_id", r.src, newID
		if r.src == id {
			col, src, dst = "src_id", newID, r.dst
		}
		if src == dst {
			keptRel++
			continue
		}
		var dup *int64
		if err := tx.QueryRow(ctx, "SELECT id FROM relations WHERE src_id=$1 AND dst_id=$2 AND rel=$3", src, dst, r.rel).Scan(&dup); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if dup != nil && *dup != 0 {
			if _, err := tx.Exec(ctx, "UPDATE evidence SET relation_id=$2 WHERE relation_id=$1", r.id, *dup); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, "DELETE FROM relations WHERE id=$1", r.id); err != nil {
				return nil, err
			}
		} else if _, err := tx.Exec(ctx, "UPDATE relations SET "+col+"=$2 WHERE id=$1", r.id, newID); err != nil {
			return nil, err
		}
		movedRel++
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return grObj{{"from", e.Name}, {"from_id", id}, {"to", newNameGot}, {"to_id", newID}, {"created", created},
		{"aliases_moved", moving}, {"relations_moved", movedRel}, {"relations_kept", keptRel}, {"evidence_moved", movedEv}}, nil
}

// gsApply is graph_audit.apply_plan: split each group off, then drop the descriptions from the aliases (kept
// in attrs.dropped_aliases).
func (s *Server) gsApply(ctx context.Context, p *gsPlan) (grObj, error) {
	var split, relMoved, evMoved, dropped int64
	errs := []any{}
	for _, g := range p.Groups {
		r, err := s.gsSplitEntity(ctx, p.ID, g.Aliases, g.Name, g.Type)
		var ve *gsValueError
		if errors.As(err, &ve) {
			errs = append(errs, g.Name+": "+ve.msg)
			continue
		}
		if err != nil {
			return nil, err
		}
		split++
		relMoved += r.get("relations_moved").(int64)
		evMoved += r.get("evidence_moved").(int64)
	}
	if len(p.Drop) > 0 {
		var aliases []string
		var attrsRaw []byte
		err := s.Pool.QueryRow(ctx, "SELECT aliases, attrs::text FROM entities WHERE id=$1", p.ID).Scan(&aliases, &attrsRaw)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			gone := map[string]bool{}
			for _, d := range p.Drop {
				gone[strings.ToLower(d)] = true
			}
			attrs, _ := grDecode(attrsRaw).(grObj)
			set := map[string]bool{}
			for _, d := range grList(attrs.get("dropped_aliases")) {
				if str, ok := d.(string); ok {
					set[str] = true
				}
			}
			for _, d := range p.Drop {
				set[d] = true
			}
			var all []string
			for d := range set {
				all = append(all, d)
			}
			sort.Strings(all)
			attrs = fxSet(attrs, "dropped_aliases", all)
			left := []string{}
			for _, a := range aliases {
				if !gone[strings.ToLower(a)] {
					left = append(left, a)
				}
			}
			if _, err := s.Pool.Exec(ctx, "UPDATE entities SET aliases=$2, attrs=$3::jsonb, updated_at=now() WHERE id=$1",
				p.ID, left, pyDumpsC(attrs, true)); err != nil {
				return nil, err
			}
			dropped = int64(len(aliases) - len(left))
		}
	}
	return grObj{{"split", split}, {"relations_moved", relMoved}, {"evidence_moved", evMoved}, {"dropped", dropped},
		{"errors", errs}}, nil
}

// gsBackup is graph_clean.backup_graph: every row of entities, relations and evidence, gzipped JSON.
func (s *Server) gsBackup(ctx context.Context, path string) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return 0, err
	}
	f, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	zw := gzip.NewWriter(f)
	var n int64
	err = func() error {
		for i, t := range []string{"entities", "relations", "evidence"} {
			sep := "{"
			if i > 0 {
				sep = ", "
			}
			if _, err := zw.Write([]byte(sep + `"` + t + `": [`)); err != nil {
				return err
			}
			rows, err := s.Pool.Query(ctx, "SELECT row_to_json(t)::text FROM "+t+" t")
			if err != nil {
				return err
			}
			first := true
			for rows.Next() {
				var row string
				if err := rows.Scan(&row); err != nil {
					rows.Close()
					return err
				}
				if !first {
					zw.Write([]byte(", "))
				}
				first = false
				if _, err := zw.Write([]byte(row)); err != nil {
					rows.Close()
					return err
				}
				n++
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			zw.Write([]byte("]"))
		}
		_, err := zw.Write([]byte("}"))
		return err
	}()
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return 0, err
	}
	return n, nil
}

// gsBody is web_graph.split_body: the entity and the JSON body of a split POST, or the error answer written.
func (s *Server) gsBody(w http.ResponseWriter, r *http.Request, eid int64) (*gsEntity, *anObj) {
	if !s.Authorized(r) || !nwSameOrigin(r) {
		nwBad(w, r, http.StatusForbidden, "needs the token and this page's origin")
		return nil, nil
	}
	if !strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		nwBad(w, r, http.StatusUnsupportedMediaType, "send JSON")
		return nil, nil
	}
	data := fxParseObj(r)
	if data == nil {
		nwBad(w, r, http.StatusBadRequest, "bad JSON")
		return nil, nil
	}
	e, err := s.gsGetEntity(r.Context(), s.Pool, eid)
	if err != nil {
		fxServerError(w, r, err)
		return nil, nil
	}
	if e == nil {
		nwBad(w, r, http.StatusNotFound, "no such entity")
		return nil, nil
	}
	return e, data
}

// gsErrName is f"{type(exc).__name__}: {exc}" for the suggest route's 502.
func gsErrName(err error) string {
	var ve *gsValueError
	var mu *llm.ModelUnavailableError
	var ae *llm.APIError
	var ce *llm.ConnError
	switch {
	case errors.As(err, &ve):
		return "ValueError: " + ve.msg
	case errors.As(err, &mu):
		return "ModelUnavailable: " + mu.Error()
	case errors.As(err, &ae):
		return "APIError: " + ae.Error()
	case errors.As(err, &ce):
		return "APIConnectionError: " + ce.Error()
	case strings.HasPrefix(err.Error(), "TypeError: ") || strings.HasPrefix(err.Error(), "AttributeError: ") ||
		strings.HasPrefix(err.Error(), "JSONDecodeError: "):
		return err.Error()
	}
	return "Error: " + err.Error()
}

// graphSplit serves POST /graph/entity/<id>/split/{suggest,preview,apply}.
func (s *Server) graphSplit(w http.ResponseWriter, r *http.Request, eid int64, what string) {
	if r.Method != http.MethodPost {
		fxMethodNotAllowed(w, "POST")
		return
	}
	e, data := s.gsBody(w, r, eid)
	if e == nil {
		return
	}
	ctx := r.Context()
	switch what {
	case "suggest":
		p, err := s.gsPlanFix(ctx, e.ID)
		if err != nil {
			nwBad(w, r, http.StatusBadGateway, gsErrName(err))
			return
		}
		nwWriteJSON(w, r, http.StatusOK, p)
	case "preview":
		p, err := gsCleanPlan(e, data)
		var res grObj
		if err == nil {
			res, err = s.gsPreview(ctx, p)
		}
		var ve *gsValueError
		if errors.As(err, &ve) {
			nwBad(w, r, http.StatusBadRequest, ve.msg)
			return
		}
		if err != nil {
			fxServerError(w, r, err)
			return
		}
		nwWriteJSON(w, r, http.StatusOK, res)
	case "apply":
		if c, ok := data.Get("confirm").(bool); !ok || !c {
			nwBad(w, r, http.StatusBadRequest, "not confirmed")
			return
		}
		p, err := gsCleanPlan(e, data)
		var ve *gsValueError
		if errors.As(err, &ve) {
			nwBad(w, r, http.StatusBadRequest, ve.msg)
			return
		}
		if err != nil {
			fxServerError(w, r, err)
			return
		}
		if len(p.Groups) == 0 && len(p.Drop) == 0 {
			nwBad(w, r, http.StatusBadRequest, "nothing to change")
			return
		}
		if !gsLock.TryLock() {
			nwBad(w, r, http.StatusConflict, "another split is running")
			return
		}
		defer gsLock.Unlock()
		bk := filepath.Join(s.chWorkspace(), "graph", "backup-before-websplit-"+time.Now().Format("20060102-150405")+".json.gz")
		if _, err := s.gsBackup(ctx, bk); err != nil {
			fxServerError(w, r, err)
			return
		}
		res, err := s.gsApply(ctx, p)
		if err != nil {
			fxServerError(w, r, err)
			return
		}
		targets := []any{}
		for _, g := range p.Groups {
			typ := g.Type
			t, err := gsFind(ctx, s.Pool, g.Name, &typ, 0)
			if err != nil {
				fxServerError(w, r, err)
				return
			}
			if t != nil {
				targets = append(targets, grObj{{"id", t.ID}, {"name", t.Name}})
			}
		}
		nwWriteJSON(w, r, http.StatusOK, grObj{{"result", res}, {"targets", targets}, {"backup", bk}})
	}
}
