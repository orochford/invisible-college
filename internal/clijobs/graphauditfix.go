package clijobs

// graph-audit --fix, --apply-plan and --reassign (cli.job_graph_audit with graph_audit.plan_fix, apply_plan and
// reassign_links). plan_fix, split_entity and apply_plan are the ports the entity page uses (internal/web,
// GraphFix); the plan files are Python's: <workspace>/graph/fix-plan-<local time>.json, json.dumps(plans,
// ensure_ascii=False, indent=1), a list of {"id", "name", "type", "keep", "groups": [{"name", "type",
// "aliases"}], "drop"}. Writes are preceded by a graph backup (graph_clean.backup_graph's gzipped JSON).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Python's modes write their files and backups under <workspace>/graph.

// GraphFixer is internal/web.GraphFix (set by the server and `dixie job`; tests build one).
type GraphFixer interface {
	PlanFix(ctx context.Context, id int64, model string) (string, error)
}

// GraphPlanApplier applies a plan (internal/web.GraphFix.ApplyPlan, wrapped to take the plan as JSON).
type GraphPlanApplier interface {
	ApplyPlanJSON(ctx context.Context, plan string) (string, error)
}

// GraphOps is what the graph-audit write modes need from internal/web.
type GraphOps interface {
	GraphFixer
	GraphPlanApplier
}

func stamp() string { return time.Now().Format("20060102-150405") }

// backupFirst writes <workspace>/graph/backup-before-<what>-<time>.json.gz and says so, as the Python modes do.
func backupFirst(ctx context.Context, env *Env, what string) error {
	bk := filepath.Join(env.Workspace, "graph", "backup-before-"+what+"-"+stamp()+".json.gz")
	n, err := backupGraph(ctx, env.Pool, bk)
	if err != nil {
		return err
	}
	env.Sayf("backup: %d rows in %s", n, bk)
	return nil
}

// ── json.dumps(v, ensure_ascii=False, indent=1, default=str) ────────────────────────────────────────────────

func pyDumpIndent(v any, indent int) string {
	var b strings.Builder
	pyDumpInd(&b, v, indent, 0)
	return b.String()
}

func pyDumpInd(b *strings.Builder, v any, indent, depth int) {
	nl := func(d int) {
		b.WriteByte('\n')
		b.WriteString(strings.Repeat(" ", indent*d))
	}
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case int:
		b.WriteString(strconv.Itoa(x))
	case PyFloat:
		b.WriteString(pyJSONFloat(float64(x)))
	case float64:
		b.WriteString(pyJSONFloat(x))
	case string:
		pyQuoteRaw(b, x)
	case []any:
		if len(x) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			nl(depth + 1)
			pyDumpInd(b, e, indent, depth+1)
		}
		nl(depth)
		b.WriteByte(']')
	case jdict:
		if len(x) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteByte('{')
		for i, kv := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			nl(depth + 1)
			pyQuoteRaw(b, kv.K)
			b.WriteString(": ")
			pyDumpInd(b, kv.V, indent, depth+1)
		}
		nl(depth)
		b.WriteByte('}')
	default:
		pyQuoteRaw(b, fmt.Sprint(x))
	}
}

// pyQuoteRaw is a JSON string as json.dumps(ensure_ascii=False) writes it.
func pyQuoteRaw(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else if r == utf8.RuneError {
				b.WriteRune(r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// readJSONFile is json.loads(Path(f).expanduser().read_text()).
func readJSONFile(path string) (any, error) {
	path = expandUser(path)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, &PyError{"FileNotFoundError", fmt.Sprintf("[Errno 2] No such file or directory: %s", PyRepr(path))}
		}
		return nil, err
	}
	return pyLoads(string(data))
}

func writeJSONFile(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(pyDumpIndent(v, 1)), 0o644)
}

// ── --fix ───────────────────────────────────────────────────────────────────────────────────────────────────

// describePlan is graph_audit.describe_plan(p, width=6).
func describePlan(p jdict) string {
	const width = 6
	strs := func(v any) []string {
		var out []string
		for _, x := range asList(v) {
			out = append(out, jStr(x))
		}
		return out
	}
	head := func(xs []string, n int) string {
		s := strings.Join(xs[:min(n, len(xs))], ", ")
		if len(xs) > n {
			s += " …"
		}
		return s
	}
	keep, drop, groups := strs(p.g("keep")), strs(p.g("drop")), asList(p.g("groups"))
	lines := []string{fmt.Sprintf("%s %s (%s): keep %d, split %d group(s), drop %d", jStr(p.g("id")), jStr(p.g("name")),
		jStr(p.g("type")), len(keep), len(groups), len(drop))}
	if len(keep) > 0 {
		lines = append(lines, "  keep: "+head(keep, 10))
	}
	for _, g := range groups[:min(len(groups), width*4)] {
		gd, _ := g.(jdict)
		lines = append(lines, fmt.Sprintf("  → %s [%s]: ", jStr(gd.g("name")), jStr(gd.g("type")))+head(strs(gd.g("aliases")), width))
	}
	if len(groups) > width*4 {
		lines = append(lines, fmt.Sprintf("  … and %d more group(s)", len(groups)-width*4))
	}
	if len(drop) > 0 {
		lines = append(lines, "  drop: "+head(drop, 12))
	}
	return strings.Join(lines, "\n")
}

func graphAuditFix(ctx context.Context, env *Env, a Args) (any, error) {
	if env.Graph == nil {
		return nil, fmt.Errorf("graph-audit --fix: no graph fixer configured")
	}
	var ids []int64
	if a.Str("fix") == "top" {
		found, err := graphAudit(ctx, env, a.Int("limit"), a.Str("type"))
		if err != nil {
			return nil, err
		}
		for _, f := range found {
			ids = append(ids, int64(f.ID))
		}
	} else {
		for _, x := range strings.Split(a.Str("fix"), ",") {
			if PyStrip(x) == "" {
				continue
			}
			n, ok := pyInt(x)
			if !ok {
				return nil, valueError("invalid literal for int() with base 10: %s", PyRepr(x))
			}
			ids = append(ids, int64(n))
		}
	}
	plans := []any{}
	for _, i := range ids {
		env.Sayf("sorting the names of entity %d…", i)
		raw, err := env.Graph.PlanFix(ctx, i, a.Str("model"))
		if err != nil {
			env.Sayf("  %d: %s", i, graphErr(err))
			continue
		}
		v, err := pyLoads(raw)
		if err != nil {
			return nil, err
		}
		p, _ := v.(jdict)
		plans = append(plans, p)
		env.Say(describePlan(p))
	}
	out := filepath.Join(env.Workspace, "graph", "fix-plan-"+stamp()+".json")
	if err := writeJSONFile(out, plans); err != nil {
		return nil, err
	}
	env.Sayf("plan for %d entit(ies) written to %s; nothing changed yet. Review it, edit it if needed, then: "+
		"graph-audit --apply-plan %s", len(plans), out, out)
	return jsonRound(plans), nil
}

// graphErr is f"{type(exc).__name__}: {exc}" for the web port's errors (ValueError for its own).
func graphErr(err error) string {
	if ve, ok := err.(interface{ IsValueError() bool }); ok && ve.IsValueError() {
		return "ValueError: " + err.Error()
	}
	return pyExc(err)
}

// ── --apply-plan ────────────────────────────────────────────────────────────────────────────────────────────

func graphAuditApplyPlan(ctx context.Context, env *Env, path string) (any, error) {
	if env.Graph == nil {
		return nil, fmt.Errorf("graph-audit --apply-plan: no graph fixer configured")
	}
	v, err := readJSONFile(path)
	if err != nil {
		return nil, err
	}
	plans := asList(v)
	if err := backupFirst(ctx, env, "fix"); err != nil {
		return nil, err
	}
	out := []any{}
	for _, p := range plans {
		pd, _ := p.(jdict)
		js, _ := json.Marshal(pd)
		raw, err := env.Graph.ApplyPlanJSON(ctx, string(js))
		if err != nil {
			return nil, err
		}
		rv, err := pyLoads(raw)
		if err != nil {
			return nil, err
		}
		done, _ := rv.(jdict)
		line := fmt.Sprintf("%s %s: %s split off, %s links and %s quotes moved, %s description(s) dropped",
			jStr(pd.g("id")), jStr(pd.g("name")), jStr(done.g("split")), jStr(done.g("relations_moved")),
			jStr(done.g("evidence_moved")), jStr(done.g("dropped")))
		if errs := asList(done.g("errors")); len(errs) > 0 {
			parts := []string{}
			for _, e := range errs[:min(3, len(errs))] {
				parts = append(parts, jStr(e))
			}
			line += fmt.Sprintf("; %d problem(s): ", len(errs)) + strings.Join(parts, "; ")
		}
		env.Say(line)
		out = append(out, done)
	}
	return jsonRound(out), nil
}

// ── --reassign ──────────────────────────────────────────────────────────────────────────────────────────────

var reCapsAcr = regexp.MustCompile(`^[A-Z][A-Z0-9-]{2,}$`)

// distinctive is graph_audit._distinctive.
func distinctive(name string) bool {
	if isProper(name) || reCapsAcr.MatchString(PyStrip(name)) {
		return true
	}
	any5 := false
	for _, w := range reNameWord.FindAllString(name, -1) {
		if isUpperRune(w) && runeLen(w) >= 5 && !genericWords[PyLower(w)] {
			any5 = true
			break
		}
	}
	return any5 && !isDescription(name)
}

// mentions is graph_audit._mentions: one of the names (3+ characters) as a whole word in the text, ignoring
// case (a "word" boundary is any character other than a-z).
func mentions(text string, names []string) bool {
	low := PyLower(text)
	for _, n := range names {
		if runeLen(n) < 3 {
			continue
		}
		needle := PyLower(n)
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
			_, size := utf8.DecodeRuneInString(low[i:])
			from = i + max(size, 1)
		}
	}
	return false
}

func strList(v any) []string {
	var out []string
	for _, x := range asList(v) {
		out = append(out, jStr(x))
	}
	return out
}

// reassignLinks is graph_audit.reassign_links(repo, p, progress).
func reassignLinks(ctx context.Context, env *Env, p jdict) (jdict, error) {
	pidN, _ := jInt(p.g("id"))
	pid := int64(pidN)
	type target struct {
		id    int64
		names []string
	}
	var targets []target
	for _, g := range asList(p.g("groups")) {
		gd, _ := g.(jdict)
		var names []string
		for _, n := range append([]string{jStr(gd.g("name"))}, strList(gd.g("aliases"))...) {
			if distinctive(n) {
				names = append(names, n)
			}
		}
		if len(names) == 0 {
			continue
		}
		lows := make([]string, len(names))
		for i, n := range names {
			lows[i] = PyLower(n)
		}
		var tid *int64
		err := env.Pool.QueryRow(ctx, "SELECT id FROM entities WHERE id <> $1 AND (lower(name) = ANY($2::text[]) OR EXISTS ("+
			"SELECT 1 FROM unnest(aliases) a WHERE lower(a) = ANY($2::text[]))) ORDER BY "+
			"(lower(name) = lower($3)) DESC, id LIMIT 1", pid, lows, jStr(gd.g("name"))).Scan(&tid)
		if err != nil && !isNoRows(err) {
			return nil, err
		}
		if tid != nil && *tid != 0 {
			targets = append(targets, target{*tid, names})
		}
	}
	var selfNames []string
	for _, n := range append([]string{jStr(p.g("name"))}, strList(p.g("keep"))...) {
		if distinctive(n) {
			selfNames = append(selfNames, n)
		}
	}
	type rel struct {
		id, src, dst int64
		rel          string
		quotes       *string
	}
	var rels []rel
	rs, err := env.Pool.Query(ctx, "SELECT r.id, r.src_id, r.dst_id, r.rel, string_agg(v.quote, ' ') AS quotes "+
		"FROM relations r JOIN evidence v ON v.relation_id = r.id WHERE (r.src_id=$1 OR r.dst_id=$1) AND v.quote <> '' "+
		"GROUP BY r.id", pid)
	if err != nil {
		return nil, err
	}
	for rs.Next() {
		var r rel
		if err := rs.Scan(&r.id, &r.src, &r.dst, &r.rel, &r.quotes); err != nil {
			rs.Close()
			return nil, err
		}
		rels = append(rels, r)
	}
	rs.Close()
	type ev struct {
		id    int64
		quote string
	}
	var evs []ev
	rs, err = env.Pool.Query(ctx, "SELECT id, quote FROM evidence WHERE entity_id=$1 AND quote <> ''", pid)
	if err != nil {
		return nil, err
	}
	for rs.Next() {
		var e ev
		rs.Scan(&e.id, &e.quote)
		evs = append(evs, e)
	}
	rs.Close()
	owner := func(text string) (int64, bool) {
		if len(selfNames) > 0 && mentions(text, selfNames) {
			return 0, false
		}
		hit := map[int64]bool{}
		var last int64
		for _, t := range targets {
			if mentions(text, t.names) {
				hit[t.id] = true
				last = t.id
			}
		}
		return last, len(hit) == 1
	}
	movedRel, movedEv := 0, 0
	tx, err := env.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	for _, r := range rels {
		tid, ok := owner(strp(r.quotes))
		if !ok {
			continue
		}
		src, dst := r.src, r.dst
		if src == pid {
			src = tid
		}
		if dst == pid {
			dst = tid
		}
		if src == dst {
			continue
		}
		var dup *int64
		if err := tx.QueryRow(ctx, "SELECT id FROM relations WHERE src_id=$1 AND dst_id=$2 AND rel=$3", src, dst, r.rel).Scan(&dup); err != nil && !isNoRows(err) {
			return nil, err
		}
		if dup != nil && *dup != 0 {
			if _, err := tx.Exec(ctx, "UPDATE evidence SET relation_id=$2 WHERE relation_id=$1", r.id, *dup); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, "DELETE FROM relations WHERE id=$1", r.id); err != nil {
				return nil, err
			}
		} else if _, err := tx.Exec(ctx, "UPDATE relations SET src_id=$2, dst_id=$3 WHERE id=$1", r.id, src, dst); err != nil {
			return nil, err
		}
		movedRel++
	}
	for _, e := range evs {
		if tid, ok := owner(e.quote); ok {
			if _, err := tx.Exec(ctx, "UPDATE evidence SET entity_id=$2 WHERE id=$1", e.id, tid); err != nil {
				return nil, err
			}
			movedEv++
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	env.Sayf("%d %s: %d of %d quoted links and %d of %d quotes moved to the %d split-off entities", pid, jStr(p.g("name")),
		movedRel, len(rels), movedEv, len(evs), len(targets))
	return jdict{{"relations_moved", int64(movedRel)}, {"relations_left", int64(len(rels) - movedRel)},
		{"evidence_moved", int64(movedEv)}, {"targets", int64(len(targets))}}, nil
}

func graphAuditReassign(ctx context.Context, env *Env, path string) (any, error) {
	v, err := readJSONFile(path)
	if err != nil {
		return nil, err
	}
	if err := backupFirst(ctx, env, "reassign"); err != nil {
		return nil, err
	}
	out := []any{}
	for _, p := range asList(v) {
		pd, _ := p.(jdict)
		r, err := reassignLinks(ctx, env, pd)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return jsonRound(out), nil
}

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }
