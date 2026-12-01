package clijobs

// Region names for the embedding map (Go only): a language model names each region of the map and says what its
// passages have in common, from sample passages (internal/embedmap/describe.go).
//
//	embed-map-describe [--estimate]    (re)describe the current map's regions; the layout is not touched
//
// The embed-map job does the same after it builds a map, when a model can run (--no-describe skips it). The
// model is the "small" role (Quick jobs). Each region is one call (a second when the first answer names things
// the samples do not show; an answer that still does is dropped and the region keeps its word label). The
// names go in the run's method: each cluster's name, desc, kind and samples, and "described" (the model, when,
// how many). Usage is recorded as kind "embedmap_describe".

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"dixie/internal/embedmap"
	"dixie/internal/llm"
	"dixie/internal/modelcheck"
)

func init() {
	register(&Command{Name: "embed-map-describe", Opts: []Opt{Bool("--estimate")}, Run: runEmbedMapDescribe})
}

// DescribeRole is the model role that names the regions.
const DescribeRole = "small"

const (
	emDescNear   = 8 // samples nearest the centre
	emDescSpread = 4 // samples further out
	emDescPerDoc = 2 // at most this many from one document
)

// emDescPause paces the calls; tests set it to 0.
var emDescPause = 400 * time.Millisecond

// describeModel is the model that names the regions, or why there is none.
func (e *Env) describeModel(ctx context.Context) (llm.ModelRef, string) {
	if e.LLM == nil { // a stub model (tests) is used as it is
		if _, problem := modelcheck.State(ctx, e.Pool, DescribeRole, ""); problem != "" {
			return llm.ModelRef{}, problem
		}
	}
	ref, err := llm.Resolve(ctx, e.Pool, DescribeRole, "")
	if err != nil {
		return llm.ModelRef{}, err.Error()
	}
	return ref, ""
}

const emNoModel = "Naming the regions needs a language model (System → Models, the Quick jobs role); until then they are labelled with their distinctive words"

func runEmbedMapDescribe(ctx context.Context, env *Env, a Args) (any, error) {
	var run int64
	err := env.Pool.QueryRow(ctx, "SELECT id FROM embed_map_runs ORDER BY id DESC LIMIT 1").Scan(&run)
	if err != nil {
		return nil, valueError("the embedding map is not built yet: run the Embedding map analysis first")
	}
	if a.Bool("estimate") {
		var k int
		env.Pool.QueryRow(ctx, "SELECT coalesce(jsonb_array_length(method->'clusters'), 0) FROM embed_map_runs WHERE id=$1", run).Scan(&k)
		if k == 0 {
			var n int
			env.Pool.QueryRow(ctx, "SELECT count(*) FROM embed_map_points WHERE run_id=$1", run).Scan(&n)
			k = embedmap.ClusterCount(n)
		}
		env.Sayf("map run %d has %d regions: about %d model calls, one per region (up to %d if answers must be asked again)", run, k, k, 2*k)
		return map[string]any{"run": run, "regions": k, "calls": k, "max_calls": 2 * k}, nil
	}
	ref, problem := env.describeModel(ctx)
	if problem != "" {
		return nil, valueError("%s (%s).", emNoModel, problem)
	}
	return emDescribe(ctx, env, run, ref)
}

// emDescPoints is a run's points: chunk, document, place, and whether the passage still exists.
type emDescPoints struct {
	ids, docs []int32
	pos       []float32
	live      []bool
}

func emLoadPoints(ctx context.Context, env *Env, run int64) (*emDescPoints, error) {
	rows, err := env.Pool.Query(ctx, `SELECT p.chunk_id, p.document_id, p.x, p.y, p.z, c.id IS NOT NULL FROM embed_map_points p
		LEFT JOIN chunks c ON c.id=p.chunk_id WHERE p.run_id=$1 ORDER BY p.chunk_id`, run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	p := &emDescPoints{}
	for rows.Next() {
		var id, doc int32
		var x, y, z float32
		var live bool
		if err := rows.Scan(&id, &doc, &x, &y, &z, &live); err != nil {
			return nil, err
		}
		p.ids, p.docs, p.pos, p.live = append(p.ids, id), append(p.docs, doc), append(p.pos, x, y, z), append(p.live, live)
	}
	return p, rows.Err()
}

var emYear = regexp.MustCompile(`\b(1[5-9]\d\d|20\d\d)\b`)

// emSamples reads the sample passages: their documents' titles and years, and the first 700 characters.
func emSamples(ctx context.Context, env *Env, ids []int32) ([]embedmap.Sample, error) {
	rows, err := env.Pool.Query(ctx, `SELECT c.id, d.title, coalesce(d.published, ''), left(c.content, 700)
		FROM unnest($1::int[]) WITH ORDINALITY u(id, k) JOIN chunks c ON c.id=u.id JOIN documents d ON d.id=c.document_id ORDER BY u.k`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []embedmap.Sample
	for rows.Next() {
		var s embedmap.Sample
		var pub string
		if err := rows.Scan(&s.Chunk, &s.Title, &pub, &s.Text); err != nil {
			return nil, err
		}
		if m := emYear.FindString(pub); m != "" {
			s.Year, _ = strconv.Atoi(m)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// emDescribe names the regions of map run `run` with the model and stores the names in the run's method,
// region by region (a stopped job keeps what it has). A region whose answer fails keeps any name it had.
func emDescribe(ctx context.Context, env *Env, run int64, ref llm.ModelRef) (map[string]any, error) {
	t0 := time.Now()
	var raw []byte
	if err := env.Pool.QueryRow(ctx, "SELECT method FROM embed_map_runs WHERE id=$1", run).Scan(&raw); err != nil {
		return nil, err
	}
	method := map[string]json.RawMessage{}
	json.Unmarshal(raw, &method)
	var cl []embedmap.Cluster
	json.Unmarshal(method["clusters"], &cl)
	pts, err := emLoadPoints(ctx, env, run)
	if err != nil {
		return nil, err
	}
	if len(pts.ids) == 0 {
		return nil, valueError("map run %d has no points", run)
	}
	if len(cl) == 0 {
		// a map made before the job stored its regions: work them out as the page does (all points, seed 1),
		// so the names fit the regions the page has been showing
		env.Say("this map has no stored regions; working them out from its points")
		cl, err = embedmap.LabelClusters(pts.pos, pts.ids, 0, 1, func(batch []int32, add func(int32, string)) error {
			rows, err := env.Pool.Query(ctx, "SELECT id, left(content, 2000) FROM chunks WHERE id = ANY($1)", batch)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id int32
				var text string
				if err := rows.Scan(&id, &text); err != nil {
					return err
				}
				add(id, text)
			}
			return rows.Err()
		})
		if err != nil {
			return nil, err
		}
	}
	picks := embedmap.RegionSamples(pts.pos, pts.docs, cl, emDescNear, emDescSpread, emDescPerDoc, func(i int) bool { return pts.live[i] })
	env.Sayf("naming %d regions with %s: one model call each", len(cl), ref.Label())

	named, dropped, failed, calls := 0, 0, 0, 0
	var lastErr error
	save := func() error {
		cj, _ := json.Marshal(cl)
		method["clusters"] = cj
		if countNamed(cl) > 0 {
			dj, _ := json.Marshal(map[string]any{"model": ref.Model, "label": ref.Label(), "at": time.Now().UTC().Format(time.RFC3339),
				"regions": len(cl), "named": countNamed(cl), "calls": calls, "dropped": dropped, "failed": failed})
			method["described"] = dj
		}
		mj, _ := json.Marshal(method)
		tag, err := env.Pool.Exec(ctx, "UPDATE embed_map_runs SET method=$2 WHERE id=$1", run, mj)
		if err == nil && tag.RowsAffected() == 0 {
			return valueError("map run %d is gone (a newer map replaced it)", run)
		}
		return err
	}
	for g := range cl {
		if env.Stopped() {
			if err := save(); err != nil {
				return nil, err
			}
			return nil, errors.New("stopped")
		}
		ids := make([]int32, 0, len(picks[g]))
		for _, i := range picks[g] {
			ids = append(ids, pts.ids[i])
		}
		samples, err := emSamples(ctx, env, ids)
		if err != nil {
			return nil, err
		}
		if len(samples) == 0 {
			continue
		}
		if g > 0 && emDescPause > 0 {
			time.Sleep(emDescPause)
		}
		d, n, why, err := emAsk(ctx, env, ref, cl[g].Terms, samples)
		calls += n
		switch {
		case err != nil:
			failed++
			lastErr = err
			env.Sayf("region %d (%s): the model failed: %v", g+1, cl[g].Label, err)
			if failed >= 3 && named == 0 {
				return nil, fmt.Errorf("the model failed on the first %d regions: %w", failed, err)
			}
		case why != "":
			dropped++
			env.Sayf("region %d (%s): answer dropped: %s", g+1, cl[g].Label, why)
		default:
			named++
			cl[g].Name, cl[g].Desc, cl[g].Kind = d.Name, d.Text, d.Kind
			cl[g].Samples = make([]int32, len(samples))
			for k, s := range samples {
				cl[g].Samples[k] = s.Chunk
			}
			env.Sayf("region %d/%d: %s (was %q)", g+1, len(cl), d.Name, cl[g].Label)
		}
		if err := save(); err != nil {
			return nil, err
		}
	}
	if err := save(); err != nil {
		return nil, err
	}
	var cost float64
	env.Pool.QueryRow(ctx, "SELECT coalesce(sum(cost_usd), 0) FROM llm_usage WHERE kind='embedmap_describe' AND ts >= $1", t0).Scan(&cost)
	summary := fmt.Sprintf("%d of %d regions named by %s in %d model calls", named, len(cl), ref.Model, calls)
	if dropped > 0 {
		summary += fmt.Sprintf("; %d answers dropped (they named things the samples do not show)", dropped)
	}
	if failed > 0 {
		summary += fmt.Sprintf("; %d calls failed (%v)", failed, lastErr)
	}
	if left := len(cl) - countNamed(cl); left > 0 {
		summary += fmt.Sprintf("; %d regions keep their word labels", left)
	}
	if cost > 0 {
		summary += fmt.Sprintf("; cost $%.4f", cost)
	}
	env.Say(summary)
	return map[string]any{"summary": summary, "run": run, "regions": len(cl), "named": named, "dropped": dropped, "failed": failed,
		"calls": calls, "cost_usd": cost, "model": ref.Model, "seconds": r1(time.Since(t0).Seconds())}, nil
}

func countNamed(cl []embedmap.Cluster) int {
	n := 0
	for _, c := range cl {
		if c.Name != "" {
			n++
		}
	}
	return n
}

// emAsk asks for one region's name: a second time when the answer cannot be read or names things the samples
// do not show. why says why the last answer was dropped ("" = kept); n is the calls made.
func emAsk(ctx context.Context, env *Env, ref llm.ModelRef, terms []string, samples []embedmap.Sample) (embedmap.Description, int, string, error) {
	prompt := embedmap.DescribePrompt(terms, samples)
	src := embedmap.Source(terms, samples)
	c := call{Temp: 0.2, MaxTokens: 4000, Kind: "embedmap_describe"} // complete() asks Hugging Face for low reasoning effort
	ask := prompt
	why := ""
	for n := 1; n <= 2; n++ {
		reply, err := retry(ctx, 4, 5, func() (string, error) { return env.complete(ctx, ref, ask, c) })
		if err != nil {
			return embedmap.Description{}, n, "", err
		}
		d, ok := embedmap.ParseDescription(reply)
		if !ok {
			why = "no usable JSON answer"
			ask = prompt + "\nYour previous answer could not be used. Reply with the JSON object only, with a name of 2 to 5 words.\n"
			continue
		}
		bad := embedmap.Ungrounded(d.Name+". "+d.Text, src)
		if len(bad) == 0 {
			return d, n, "", nil
		}
		why = fmt.Sprintf("%q / %q uses %v, not in the samples", d.Name, d.Text, bad)
		ask = embedmap.RetryPrompt(prompt, bad)
	}
	return embedmap.Description{}, 2, why, nil
}
