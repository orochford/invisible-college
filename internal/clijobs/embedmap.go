package clijobs

// The `embed-map` command (Go only): the 3-D layout of the chunks' embeddings behind the embedding map (/map).
// It reads the vectors in batches (never all at once: each is cut to a 256-d random projection as it arrives),
// finds every chunk's nearest neighbours after PCA, lays them out UMAP-style (internal/embedmap), and stores a new
// run in embed_map_runs / embed_map_points with the embedding model named in settings.embedding_model. Older
// runs are dropped. Options: --max N (at most N chunks, an even sample by id; default 100,000), --k, --epochs,
// --seed, --no-describe (do not ask a model to name the regions; see embedmap_describe.go).

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/embedmap"
	"dixie/internal/rag"
)

func init() {
	register(&Command{
		Name: "embed-map",
		Opts: []Opt{Int("--max", 100000), Int("--k", 15), Int("--epochs", 0), Int("--seed", 1), Bool("--no-describe")},
		Run:  runEmbedMap,
	})
}

const emBatch = 2000

func runEmbedMap(ctx context.Context, env *Env, a Args) (any, error) {
	t0 := time.Now()
	var model string
	env.Pool.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", rag.EmbeddingTagKey).Scan(&model)
	var total int
	if err := env.Pool.QueryRow(ctx, "SELECT count(*) FROM chunks WHERE embedding IS NOT NULL").Scan(&total); err != nil {
		return nil, err
	}
	if total == 0 {
		env.Say("no embedded passages yet: nothing to map")
		return map[string]any{"points": 0}, nil
	}
	if model == "" {
		return nil, valueError("the library's embedding model is not recorded (settings.embedding_model); refusing to map vectors of unknown origin")
	}
	p := embedmap.Params{K: max(2, a.Int("k")), Epochs: max(0, a.Int("epochs")), Seed: uint64(max(0, a.Int("seed")))}.Defaults()
	step := 1
	if mx := a.Int("max"); mx > 0 && total > mx {
		step = (total + mx - 1) / mx
	}
	env.Sayf("reading %s embedded passages%s (model %s)", Commas(total), map[bool]string{true: fmt.Sprintf(", every %d", step), false: ""}[step > 1], model)
	m, err := emBuild(ctx, env, p, step, total)
	if err != nil {
		return nil, err
	}
	if err := emLabel(ctx, env, m, p.Seed); err != nil {
		return nil, err
	}
	out, err := emStore(ctx, env, m, model, total, time.Since(t0).Seconds())
	if err != nil || a.Bool("no_describe") {
		return out, err
	}
	// name the regions with a model, when one can run; the map is stored already, so a failure here keeps it
	ref, problem := env.describeModel(ctx)
	if problem != "" {
		env.Sayf("%s.", emNoModel)
		return out, nil
	}
	d, err := emDescribe(ctx, env, out["run"].(int64), ref)
	if err != nil {
		if env.Stopped() {
			return nil, err
		}
		env.Sayf("the regions were not named: %v", err)
		out["described"] = map[string]any{"error": err.Error()}
		return out, nil
	}
	out["described"] = d
	return out, nil
}

// emMap is a computed layout: chunk and document ids, n×3 positions, the vector size and how it was made.
type emMap struct {
	ids, docs []int32
	pos       []float32
	dims      int
	method    map[string]any
}

// emBuild reads the vectors (every step-th chunk by id) and lays them out; it writes nothing.
func emBuild(ctx context.Context, env *Env, p embedmap.Params, step, total int) (*emMap, error) {
	t0 := time.Now()
	var red *embedmap.Reducer
	var ids, docs []int32
	dims := 0
	last := int64(0)
	for {
		if env.Stopped() {
			return nil, errors.New("stopped")
		}
		rows, err := env.Pool.Query(ctx, `SELECT id, document_id, embedding FROM chunks WHERE embedding IS NOT NULL AND id > $1
			AND ($3::int = 1 OR id % $3 = 0) ORDER BY id LIMIT $2`,
			pgx.QueryResultFormats{pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode}, last, emBatch, step)
		if err != nil {
			return nil, err
		}
		got := 0
		for rows.Next() {
			var id, doc int64
			var raw []byte
			if err := rows.Scan(&id, &doc, &raw); err != nil {
				rows.Close()
				return nil, err
			}
			v, err := emVector(raw)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("chunk %d: %w", id, err)
			}
			if red == nil {
				dims = len(v)
				red = embedmap.NewReducer(dims, p)
				red.Reserve(total/step + 1)
			}
			if err := red.Add(v); err != nil {
				rows.Close()
				return nil, fmt.Errorf("chunk %d: %w", id, err)
			}
			ids, docs = append(ids, int32(id)), append(docs, int32(doc))
			last = id
			got++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if got > 0 && red.Len()%(emBatch*10) < emBatch {
			env.Sayf("read %s", Commas(red.Len()))
		}
		if got < emBatch {
			break
		}
	}
	n := len(ids)
	tRead := time.Since(t0)
	env.Sayf("read %s vectors of %d dimensions in %.0fs; PCA to %d", Commas(n), dims, tRead.Seconds(), p.PCADim)
	y, share := red.PCA(p.PCADim)
	red = nil
	d := p.PCADim
	if n > 0 {
		d = len(y) / n
	}
	kept := 0.0
	for _, s := range share {
		kept += s
	}
	env.Sayf("PCA keeps %.0f%% of the projected variance; finding %d neighbours of each passage", kept*100, p.K)
	t1 := time.Now()
	idx, dist := embedmap.KNN(y, n, d, p.K, env.Stopped)
	if idx == nil && n > 1 {
		return nil, errors.New("stopped")
	}
	tKNN := time.Since(t1)
	env.Sayf("neighbours found in %.0fs; laying out in 3-D", tKNN.Seconds())
	t2 := time.Now()
	pos := embedmap.Layout3D(y, n, d, idx, dist, p, env.Stopped)
	y, idx, dist = nil, nil, nil
	if env.Stopped() {
		return nil, errors.New("stopped")
	}
	tLay := time.Since(t2)
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	method := map[string]any{"name": "random projection + PCA + kNN + UMAP-style 3-D layout", "params": p,
		"pca_variance": math.Round(kept*1000) / 1000, "every": step,
		"seconds":      map[string]float64{"read": r1(tRead.Seconds()), "knn": r1(tKNN.Seconds()), "layout": r1(tLay.Seconds())},
		"peak_heap_mb": ms.HeapSys >> 20}
	return &emMap{ids: ids, docs: docs, pos: pos, dims: dims, method: method}, nil
}

// emLabel names the map's regions: k-means on the 3-D points, each region's distinctive words from its passages
// (internal/embedmap), kept in the run's method as "clusters" for the page's labels. No model is called.
func emLabel(ctx context.Context, env *Env, m *emMap, seed uint64) error {
	t0 := time.Now()
	cl, err := embedmap.LabelClusters(m.pos, m.ids, 0, seed, func(batch []int32, add func(int32, string)) error {
		if env.Stopped() {
			return errors.New("stopped")
		}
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
		return err
	}
	m.method["clusters"] = cl
	if s, ok := m.method["seconds"].(map[string]float64); ok {
		s["labels"] = r1(time.Since(t0).Seconds())
	}
	env.Sayf("%d regions labelled from their passages' words in %.0fs", len(cl), time.Since(t0).Seconds())
	return nil
}

// emStore saves the layout as a new run and drops the older ones.
func emStore(ctx context.Context, env *Env, m *emMap, model string, total int, secs float64) (map[string]any, error) {
	ids, docs, pos, n, method := m.ids, m.docs, m.pos, len(m.ids), m.method
	mj, _ := json.Marshal(method)
	tx, err := env.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var run int64
	if err := tx.QueryRow(ctx, `INSERT INTO embed_map_runs(model, dims, method, n_points, n_total, seconds) VALUES($1, $2, $3, $4, $5, $6)
		RETURNING id`, model, m.dims, mj, n, total, secs).Scan(&run); err != nil {
		return nil, err
	}
	src := pgx.CopyFromSlice(n, func(i int) ([]any, error) {
		return []any{run, ids[i], docs[i], pos[i*3], pos[i*3+1], pos[i*3+2]}, nil
	})
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"embed_map_points"}, []string{"run_id", "chunk_id", "document_id", "x", "y", "z"}, src); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM embed_map_runs WHERE id <> $1", run); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	env.Sayf("map run %d: %s passages placed in %.0fs (model %s)", run, Commas(n), secs, model)
	return map[string]any{"run": run, "points": n, "total": total, "model": model, "seconds": r1(secs), "method": method}, nil
}

func r1(f float64) float64 { return math.Round(f*10) / 10 }

// emVector reads a pgvector value: binary (uint16 dims, uint16 unused, float32s big-endian) or text ("[1,2,3]").
func emVector(raw []byte) ([]float32, error) {
	if len(raw) > 0 && raw[0] == '[' {
		parts := strings.Split(strings.Trim(string(raw), "[]"), ",")
		v := make([]float32, len(parts))
		for i, s := range parts {
			f, err := strconv.ParseFloat(strings.TrimSpace(s), 32)
			if err != nil {
				return nil, err
			}
			v[i] = float32(f)
		}
		return v, nil
	}
	if len(raw) < 4 {
		return nil, errors.New("bad vector")
	}
	n := int(binary.BigEndian.Uint16(raw))
	if len(raw) != 4+4*n {
		return nil, errors.New("bad vector length")
	}
	v := make([]float32, n)
	for i := range v {
		v[i] = math.Float32frombits(binary.BigEndian.Uint32(raw[4+4*i:]))
	}
	return v, nil
}
