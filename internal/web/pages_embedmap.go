package web

// The embedding map: the library's passages placed in 3-D by meaning (the embed-map analysis, internal/embedmap),
// drawn with WebGL (three.js) or flat on a canvas.
//
//	/map                 the page (?doc= highlights a document's passages, ?q= places a query)
//	/map/meta.json       the latest run (model, method) and the documents (title, kind, collection, family, year)
//	/map/points.bin      ?run=: every point as 20 bytes, little-endian: int32 chunk, int32 document, float32 x, y, z
//	/map/items.json      ?ids=1,2,…: up to 200 passages: document, page, the first words
//	/map/query.json      ?q=: the query embedded with the library's model and its nearest passages (pgvector)
//
// Nothing here loads vectors: the points are the stored coordinates, and a query is placed by its nearest passages
// (the HNSW index), at their similarity-weighted centre, on the client.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/rag"
	"dixie/webassets"
)

func (s *Server) registerEmbedMap() {
	s.Handle("/map", http.HandlerFunc(s.embedMapPage))
	s.Handle("/map/", http.HandlerFunc(s.embedMapAPI))
}

type emRun struct {
	ID        int64     `json:"id"`
	Model     string    `json:"model"`
	Dims      int       `json:"dims"`
	Method    any       `json:"method"`
	NPoints   int64     `json:"n_points"`
	NTotal    int64     `json:"n_total"`
	Seconds   *float64  `json:"seconds"`
	Created   time.Time `json:"created"`
	methodRaw []byte
}

// emLatest is the latest run (nil = none, or the table is missing: a database not yet migrated).
func (s *Server) emLatest(ctx context.Context) (*emRun, error) {
	var ok bool
	if err := s.Pool.QueryRow(ctx, "SELECT to_regclass('embed_map_runs') IS NOT NULL").Scan(&ok); err != nil || !ok {
		return nil, err
	}
	var r emRun
	err := s.Pool.QueryRow(ctx, `SELECT id, model, dims, method, n_points, n_total, seconds::float8, created_at FROM embed_map_runs
		ORDER BY id DESC LIMIT 1`).Scan(&r.ID, &r.Model, &r.Dims, &r.methodRaw, &r.NPoints, &r.NTotal, &r.Seconds, &r.Created)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.Method = json.RawMessage(r.methodRaw)
	return &r, nil
}

func (s *Server) emModel(ctx context.Context) string {
	var m string
	s.Pool.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", rag.EmbeddingTagKey).Scan(&m)
	return m
}

var emYearRe = regexp.MustCompile(`\b(1[5-9]\d\d|20\d\d)\b`)

// the documents' table for the page, kept per run for five minutes
var emMetaCache struct {
	sync.Mutex
	key map[any]int64
	at  map[any]time.Time
	val map[any]map[string]any
}

func (s *Server) emMeta(ctx context.Context, run *emRun) (map[string]any, error) {
	emMetaCache.Lock()
	defer emMetaCache.Unlock()
	if emMetaCache.key == nil {
		emMetaCache.key, emMetaCache.at, emMetaCache.val = map[any]int64{}, map[any]time.Time{}, map[any]map[string]any{}
	}
	if v, ok := emMetaCache.val[s.Pool]; ok && emMetaCache.key[s.Pool] == run.ID && time.Since(emMetaCache.at[s.Pool]) < 5*time.Minute {
		return v, nil
	}
	// each document's commonest report family in the latest families run
	fam := map[int64]int{}
	var famNames []string
	famIdx := map[int64]int{}
	frows, err := s.Pool.Query(ctx, `SELECT DISTINCT ON (s.document_id) s.document_id, f.id, coalesce(nullif(f.name, ''), 'family '||f.idx)
		FROM sightings s JOIN sighting_family sf ON sf.sighting_id=s.id JOIN report_families f ON f.id=sf.family_id
		WHERE f.run_id=(SELECT max(id) FROM report_family_runs) AND s.document_id IN (SELECT DISTINCT document_id FROM embed_map_points WHERE run_id=$1)
		GROUP BY s.document_id, f.id, f.name, f.idx ORDER BY s.document_id, count(*) DESC, f.id`, run.ID)
	if err == nil {
		for frows.Next() {
			var doc, fid int64
			var name string
			if frows.Scan(&doc, &fid, &name) != nil {
				continue
			}
			i, ok := famIdx[fid]
			if !ok {
				i = len(famNames)
				famIdx[fid] = i
				famNames = append(famNames, name)
			}
			fam[doc] = i
		}
		frows.Close()
	}
	rows, err := s.Pool.Query(ctx, `SELECT d.id, d.title, d.kind, coalesce(c.name, ''), coalesce(d.published, ''), d.created_at
		FROM documents d LEFT JOIN collections c ON c.id=d.collection_id
		WHERE d.id IN (SELECT DISTINCT document_id FROM embed_map_points WHERE run_id=$1) ORDER BY d.id`, run.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var docs [][]any
	kinds, colls := []string{}, []string{}
	kindIdx, collIdx := map[string]int{}, map[string]int{}
	idx := func(m map[string]int, list *[]string, v string) int {
		if i, ok := m[v]; ok {
			return i
		}
		m[v] = len(*list)
		*list = append(*list, v)
		return m[v]
	}
	for rows.Next() {
		var id int64
		var title, kind, coll, pub string
		var at time.Time
		if err := rows.Scan(&id, &title, &kind, &coll, &pub, &at); err != nil {
			return nil, err
		}
		if coll == "" {
			coll = "(no collection)"
		}
		year := 0
		if m := emYearRe.FindString(pub); m != "" {
			year, _ = strconv.Atoi(m)
		}
		f := -1
		if i, ok := fam[id]; ok {
			f = i
		}
		docs = append(docs, []any{id, grCut(title, 160), idx(kindIdx, &kinds, kind), idx(collIdx, &colls, coll), f, year})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	v := map[string]any{"docs": grxOr(docs), "kinds": kinds, "collections": colls, "families": grxOr(famNames)}
	emMetaCache.val[s.Pool], emMetaCache.key[s.Pool], emMetaCache.at[s.Pool] = v, run.ID, time.Now()
	return v, nil
}

func (s *Server) embedMapAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.notServed(w, r)
		return
	}
	ctx := r.Context()
	qp := r.URL.Query()
	switch strings.TrimPrefix(r.URL.Path, "/map/") {
	case "meta.json":
		run, err := s.emLatest(ctx)
		if err != nil {
			grxErr(w, 500, err.Error())
			return
		}
		model := s.emModel(ctx)
		if run == nil {
			grxJSON(w, map[string]any{"run": nil, "model": model})
			return
		}
		meta, err := s.emMeta(ctx, run)
		if err != nil {
			grxErr(w, 500, err.Error())
			return
		}
		out := map[string]any{"run": run, "model": model, "model_ok": model == run.Model}
		for k, v := range meta {
			out[k] = v
		}
		grxJSON(w, out)
	case "points.bin":
		s.emPoints(w, r, grxInt(qp.Get("run"), 0))
	case "items.json":
		var ids []int64
		for _, x := range strings.Split(qp.Get("ids"), ",") {
			if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil && len(ids) < 200 {
				ids = append(ids, n)
			}
		}
		items, err := s.emItems(ctx, qp.Get("t"), ids)
		if err != nil {
			grxErr(w, 500, err.Error())
			return
		}
		grxJSON(w, map[string]any{"items": items})
	case "query.json":
		s.emQuery(w, r)
	default:
		s.notServed(w, r)
	}
}

// emPoints streams the run's points (skipping those whose passage is gone), 20 bytes each.
func (s *Server) emPoints(w http.ResponseWriter, r *http.Request, run int64) {
	rows, err := s.Pool.Query(r.Context(), `SELECT p.chunk_id, p.document_id, p.x, p.y, p.z FROM embed_map_points p
		JOIN chunks c ON c.id=p.chunk_id WHERE p.run_id=$1 ORDER BY p.chunk_id`, run)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer rows.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "private, max-age=300")
	buf := make([]byte, 0, 20*4096)
	var b [20]byte
	for rows.Next() {
		var c, d int32
		var x, y, z float32
		if err := rows.Scan(&c, &d, &x, &y, &z); err != nil {
			return
		}
		binary.LittleEndian.PutUint32(b[0:], uint32(c))
		binary.LittleEndian.PutUint32(b[4:], uint32(d))
		binary.LittleEndian.PutUint32(b[8:], math.Float32bits(x))
		binary.LittleEndian.PutUint32(b[12:], math.Float32bits(y))
		binary.LittleEndian.PutUint32(b[16:], math.Float32bits(z))
		buf = append(buf, b[:]...)
		if len(buf) >= 20*4096 {
			if _, err := w.Write(buf); err != nil {
				return
			}
			buf = buf[:0]
		}
	}
	w.Write(buf)
}

type emItem struct {
	Chunk   int64   `json:"chunk"`
	Doc     int64   `json:"doc"`
	Title   string  `json:"title"`
	Page    *int64  `json:"page"`
	Snippet string  `json:"snippet"`
	URL     string  `json:"url"`
	Score   float64 `json:"score,omitempty"`
}

// emReaderURL opens the passage in the reader: its page, with its first words highlighted.
func emReaderURL(token string, doc int64, page *int64, content string) string {
	kv := []string{"t", token}
	if page != nil {
		kv = append(kv, "p", strconv.FormatInt(*page, 10))
	}
	words := pyFields(content)
	if len(words) > 10 {
		words = words[:10]
	}
	if len(words) > 0 {
		kv = append(kv, "q", strings.Join(words, " "))
	}
	return "/doc/" + strconv.FormatInt(doc, 10) + "?" + grEnc(kv...)
}

func (s *Server) emItems(ctx context.Context, token string, ids []int64) ([]emItem, error) {
	if len(ids) == 0 {
		return []emItem{}, nil
	}
	rows, err := s.Pool.Query(ctx, `SELECT c.id, c.document_id, d.title, c.page_idx, left(c.content, 400)
		FROM unnest($1::int[]) WITH ORDINALITY u(id, k) JOIN chunks c ON c.id=u.id JOIN documents d ON d.id=c.document_id ORDER BY u.k`, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (emItem, error) {
		var it emItem
		var content string
		err := r.Scan(&it.Chunk, &it.Doc, &it.Title, &it.Page, &content)
		it.Snippet = grCut(grJoinWords(content), 300)
		it.URL = emReaderURL(token, it.Doc, it.Page, content)
		return it, err
	})
}

// emModels embeds queries: the chat's models (the worker or the local models; tests give fakes with SetChat).
func (s *Server) emModels() rag.Models { return s.chat().models(s) }

func (s *Server) emQuery(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	qp := r.URL.Query()
	q := grCut(grStrip(qp.Get("q")), 500)
	if q == "" {
		grxErr(w, 400, "empty query")
		return
	}
	run, err := s.emLatest(ctx)
	if err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	if run == nil {
		grxJSON(w, map[string]any{"error": "The map is not built yet."})
		return
	}
	model := s.emModel(ctx)
	cfg := rag.Config(ctx, s.Pool)
	if model != run.Model {
		grxJSON(w, map[string]any{"error": "The map was made with " + run.Model + ", but the library now uses " + model +
			". Rebuild the map before placing queries on it."})
		return
	}
	use := model
	if use == "" {
		use = cfg.EmbeddingModel
	}
	ectx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	vecs, err := s.emModels().Embed(ectx, use, []string{q})
	if err != nil || len(vecs) != 1 || len(vecs[0]) == 0 {
		msg := "no vector returned"
		if err != nil {
			msg = err.Error()
		}
		grxJSON(w, map[string]any{"error": "The embedding model (" + use + ") is not available, so the query cannot be placed: " +
			grCut(msg, 300)})
		return
	}
	if run.Dims != 0 && len(vecs[0]) != run.Dims {
		grxJSON(w, map[string]any{"error": "The query vector has " + strconv.Itoa(len(vecs[0])) + " dimensions, the map's " +
			strconv.Itoa(run.Dims) + ": not the same model."})
		return
	}
	k := int(min(max(grxInt(qp.Get("k"), 25), 1), 100))
	hits, err := rag.SearchChunks(ctx, s.Pool, vecs[0], k, rag.Filters{})
	if err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	ids := make([]int64, 0, len(hits))
	score := map[int64]float64{}
	for _, h := range hits {
		ids = append(ids, h.ID)
		score[h.ID] = h.Score
	}
	items, err := s.emItems(ctx, qp.Get("t"), ids)
	if err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	for i := range items {
		items[i].Score = math.Round(score[items[i].Chunk]*1000) / 1000
	}
	grxJSON(w, map[string]any{"q": q, "model": use, "items": items})
}

func (s *Server) embedMapPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.notServed(w, r)
		return
	}
	ctx := r.Context()
	qp := r.URL.Query()
	token := qp.Get("t")
	run, err := s.emLatest(ctx)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	var body string
	if run == nil {
		body = `<div class="phead"><div><h1>Embedding map</h1><p>Every passage of the library as a point, placed by meaning: ` +
			`nearby points are similar text.</p></div></div>` + anEmpty("embed-map")
	} else {
		start := map[string]any{}
		if d := grxInt(qp.Get("doc"), 0); d > 0 {
			start["doc"] = d
		}
		if c := grxInt(qp.Get("chunk"), 0); c > 0 {
			start["chunk"] = c
		}
		if v := qp.Get("view"); v == "2d" || v == "3d" {
			start["view"] = v
		}
		if q := grStrip(qp.Get("q")); q != "" {
			start["q"] = grCut(q, 300)
		}
		body = strings.NewReplacer("__T__", H(token), "__TJS__", jsStr(token), "__START__", grJS(start),
			"__RUNBAR__", anBar("embed-map")).Replace(webassets.Get("embed_map.html"))
	}
	body = s.anMarkers(ctx, token, "/map", body)
	s.grShell(w, "Embedding map", body, token, "Map")
}
