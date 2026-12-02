package web

// The embedding map: the library's passages placed in 3-D by meaning (the embed-map analysis, internal/embedmap),
// drawn with WebGL (three.js) or flat on a canvas.
//
//	/map                 the page (?doc= highlights a document's passages, ?q= places a query)
//	/map/meta.json       the latest run (model, method) and the documents (title, kind, collection, family, year)
//	/map/points.bin      ?run=: every point as 20 bytes, little-endian: int32 chunk, int32 document, float32 x, y, z
//	/map/items.json      ?ids=1,2,…: up to 200 passages: document, page, the first words
//	/map/query.json      ?q=: the query embedded with the library's model and its nearest passages (pgvector)
//	/map/clusters.json   ?run=: the map's labelled regions (k-means centres and their distinctive words), from the
//	                     run (the embed-map job stores them) or, for a run made before that, worked out here once;
//	                     with the names and descriptions a model wrote (embed-map-describe), and who wrote them
//	/map/terms           POST {"a": [chunk ids], "b": [chunk ids]}: the words that set a apart from b and b from a
//	                     (b empty: from an even sample of the whole map)
//
// Nothing here loads vectors: the points are the stored coordinates, and a query is placed by its nearest passages
// (the HNSW index), at their similarity-weighted centre, on the client.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/analyses"
	"dixie/internal/embedmap"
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
	// (with each family's id and the description a model wrote, for the map's family labels)
	fam := map[int64]int{}
	var famNames, famDescs []string
	var famIDs []int64
	famIdx := map[int64]int{}
	frows, err := s.Pool.Query(ctx, `SELECT DISTINCT ON (s.document_id) s.document_id, f.id, coalesce(nullif(f.name, ''), 'family '||f.idx), f.description
		FROM sightings s JOIN sighting_family sf ON sf.sighting_id=s.id JOIN report_families f ON f.id=sf.family_id
		WHERE f.run_id=(SELECT max(id) FROM report_family_runs) AND s.document_id IN (SELECT DISTINCT document_id FROM embed_map_points WHERE run_id=$1)
		GROUP BY s.document_id, f.id, f.name, f.idx, f.description ORDER BY s.document_id, count(*) DESC, f.id`, run.ID)
	if err == nil {
		for frows.Next() {
			var doc, fid int64
			var name, desc string
			if frows.Scan(&doc, &fid, &name, &desc) != nil {
				continue
			}
			i, ok := famIdx[fid]
			if !ok {
				i = len(famNames)
				famIdx[fid] = i
				famNames, famIDs, famDescs = append(famNames, name), append(famIDs, fid), append(famDescs, desc)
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
	v := map[string]any{"docs": grxOr(docs), "kinds": kinds, "collections": colls, "families": grxOr(famNames),
		"family_ids": grxOr(famIDs), "family_desc": grxOr(famDescs)}
	emMetaCache.val[s.Pool], emMetaCache.key[s.Pool], emMetaCache.at[s.Pool] = v, run.ID, time.Now()
	return v, nil
}

func (s *Server) embedMapAPI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/map/terms" && r.Method == http.MethodPost {
		s.emTerms(w, r)
		return
	}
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
	case "clusters.json":
		run, err := s.emLatest(ctx)
		if err != nil {
			grxErr(w, 500, err.Error())
			return
		}
		if run == nil {
			grxJSON(w, map[string]any{"clusters": []any{}})
			return
		}
		cl, from, err := s.emClusters(ctx, run)
		if err != nil {
			grxErr(w, 500, err.Error())
			return
		}
		out := map[string]any{"run": run.ID, "clusters": s.emMarkDebris(ctx, run, cl), "from": from}
		if d := emDescribed(run); d != nil {
			out["described"] = d
		}
		grxJSON(w, out)
	default:
		s.notServed(w, r)
	}
}

// emDescribedInfo is who named the run's regions (the method's "described").
type emDescribedInfo struct {
	Model   string `json:"model"`
	Label   string `json:"label"`
	At      string `json:"at"`
	Regions int    `json:"regions"`
	Named   int    `json:"named"`
}

// emDescribed is who named the run's regions, nil = nobody yet.
func emDescribed(run *emRun) *emDescribedInfo {
	var m struct {
		Described *emDescribedInfo `json:"described"`
	}
	if json.Unmarshal(run.methodRaw, &m) != nil || m.Described == nil || m.Described.Named == 0 {
		return nil
	}
	return m.Described
}

// emDescBar is the line above the map about the region names: who wrote them, or that a model can, with the
// number of calls it takes; the button queues the embed-map-describe analysis. It is a div, not a p: the button's
// form cannot sit inside a paragraph (the browser would close it early and leave an empty paragraph below).
func (s *Server) emDescBar(ctx context.Context, t string, run *emRun) string {
	a := analyses.Get("embed-map-describe")
	if a == nil || !a.On(s.Profile.Features) {
		return ""
	}
	var m struct {
		Clusters []json.RawMessage `json:"clusters"`
	}
	json.Unmarshal(run.methodRaw, &m)
	k := len(m.Clusters)
	if k == 0 {
		k = embedmap.ClusterCount(int(run.NPoints))
	}
	d := emDescribed(run)
	var lead string
	switch {
	case d != nil:
		when := d.At
		if at, err := time.Parse(time.RFC3339, d.At); err == nil {
			when = at.Local().Format("2 January 2006")
		}
		model := d.Model
		if i := strings.LastIndex(model, "/"); i >= 0 {
			model = model[i+1:]
		}
		lead = fmt.Sprintf("A language model (%s) wrote the region names and descriptions from sample passages on %s. "+
			"Point at a name to read its description.", model, when)
		unnamed, debris := 0, 0
		if cl, _, err := s.emClusters(ctx, run); err == nil {
			for _, c := range s.emMarkDebris(ctx, run, cl) {
				if c.Name == "" {
					unnamed++
					if c.Kind == embedmap.KindOCRNoise {
						debris++
					}
				}
			}
		}
		switch {
		case unnamed == 0:
		case unnamed == debris && unnamed == 1:
			lead += " One region has no name because its text is mostly scanning debris."
		case unnamed == debris:
			lead += fmt.Sprintf(" %d regions have no name because their text is mostly scanning debris.", unnamed)
		case unnamed == 1:
			lead += " One region has no name. Its label shows its most distinctive words."
		default:
			lead += fmt.Sprintf(" %d regions have no name. Their labels show their most distinctive words.", unnamed)
		}
	default:
		lead = "Each region is labelled with its most distinctive words."
	}
	if p := a.ModelState(ctx, s.Pool); p != "" {
		if d != nil {
			return `<div class="k em-descbar">` + H(lead) + `</div>`
		}
		return `<div class="k em-descbar">` + H(lead) + ` A language model can name and describe each region. To use one, choose a model for Quick jobs in ` +
			`<a href="` + H(Q(t, "/system/models")) + `">System → Models</a>.</div>`
	}
	calls := fmt.Sprintf("%d model calls (one per region)", k)
	var btn string
	if r := a.Last(ctx, s.Pool); r.Active() {
		btn = `<button class="btn ghost" title="A job is naming the regions now" disabled>Naming the regions…</button> ` + anJobLink(t, r.ID)
	} else {
		label, ask := "Name the regions", "A language model will read sample passages from each region and write a name and a description for it. "+
			"This takes about "+calls+" and costs a few cents. Continue?"
		if d != nil {
			label, ask = "Name the regions again", "This replaces the current names and descriptions. It takes about "+calls+" and costs a few cents. Continue?"
		}
		btn = `<form class="inline" method="post" action="` + H(Q(t, "/system/analyses")) + `" onsubmit="return confirm(` + H(strconv.Quote(ask)) + `)">` +
			`<input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="do" value="run">` +
			`<input type="hidden" name="id" value="` + H(a.ID) + `"><input type="hidden" name="back" value="/map">` +
			`<button class="btn ghost" type="submit" title="A language model reads sample passages and writes a name and a description for each region. This costs a few cents.">` +
			H(label) + `</button></form>`
	}
	more := ""
	if d == nil {
		more = " A language model can name each region and describe it from sample passages. This takes about " + calls + "."
	}
	return `<div class="k em-descbar"><span>` + H(lead+more) + `</span> ` + btn + `</div>`
}

// emRunLine is the line about the map's last build: when, by whom, how many passages, which model, how long; what
// is new since; and Rebuild. A build that is queued, running or failed gets the analyses' usual line.
func (s *Server) emRunLine(ctx context.Context, t string, run *emRun) string {
	a := analyses.Get("embed-map")
	if a == nil || !a.On(s.Profile.Features) {
		return ""
	}
	r := a.Last(ctx, s.Pool)
	if r != nil && r.Status != "done" {
		return s.anRebuildBar(ctx, t, a.ID, "/map")
	}
	line := "The map was built " + emAgo(run.Created)
	if r != nil {
		line += " by " + H(r.By) + " (" + anJobLink(t, r.ID) + ")"
	}
	line += " from " + N(run.NPoints) + " passages"
	if run.NPoints < run.NTotal {
		line += " (an even sample of " + N(run.NTotal) + ")"
	}
	line += ", with the embedding model " + H(run.Model) + "."
	if run.Seconds != nil {
		sec := int(math.Round(*run.Seconds))
		took := fmt.Sprintf("%d s", sec)
		if sec >= 60 {
			took = fmt.Sprintf("%d min %d s", sec/60, sec%60)
		}
		line += " The build took " + took + "."
	}
	if _, n := a.Stale(ctx, s.Pool); n == 1 {
		line += ` <span class="pill dot muted">1 passage added since then</span>`
	} else if n > 1 {
		line += ` <span class="pill dot muted">` + N(n) + ` passages added since then</span>`
	}
	return `<div class="k em-runbar" data-analysis="` + H(a.ID) + `"><span>` + line + `</span> ` + s.anButton(ctx, t, a, "/map", "") + `</div>`
}

// emAgo is how long ago t was, in words: "5 minutes ago", "20 hours ago", "3 days ago", or the date.
func emAgo(t time.Time) string {
	d := time.Since(t)
	unit := func(n int, one string) string {
		if n == 1 {
			return "1 " + one + " ago"
		}
		return strconv.Itoa(n) + " " + one + "s ago"
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return unit(int(d.Minutes()), "minute")
	case d < 48*time.Hour:
		return unit(int(d.Hours()), "hour")
	case d < 30*24*time.Hour:
		return unit(int(d.Hours()/24), "day")
	}
	return "on " + t.Local().Format("2 January 2006")
}

// the regions whose passages are mostly scanning debris, worked out once per run (and its stored regions)
var emDebrisCache struct {
	sync.Mutex
	key map[any]string
	val map[any]map[int]bool
}

// emMarkDebris gives each unnamed region whose passages are mostly scanning debris the kind ocr_noise, so that the
// page labels it "Mostly scanning debris" instead of with its word fragments. It reads the 30 passages nearest the
// region's centre and uses the describe step's check (embedmap.Garbled). It returns a copy.
func (s *Server) emMarkDebris(ctx context.Context, run *emRun, cl []embedmap.Cluster) []embedmap.Cluster {
	emDebrisCache.Lock()
	defer emDebrisCache.Unlock()
	if emDebrisCache.key == nil {
		emDebrisCache.key, emDebrisCache.val = map[any]string{}, map[any]map[int]bool{}
	}
	h := fnv.New64a()
	h.Write(run.methodRaw)
	key := fmt.Sprintf("%d/%x", run.ID, h.Sum64())
	debris, ok := emDebrisCache.val[s.Pool]
	if !ok || emDebrisCache.key[s.Pool] != key {
		debris = map[int]bool{}
		for _, c := range cl {
			if c.Name != "" || c.Kind != "" {
				continue
			}
			rows, err := s.Pool.Query(ctx, `SELECT left(c.content, 1500) FROM embed_map_points p JOIN chunks c ON c.id=p.chunk_id
				WHERE p.run_id=$1 ORDER BY (p.x-$2)*(p.x-$2) + (p.y-$3)*(p.y-$3) + (p.z-$4)*(p.z-$4) LIMIT 30`,
				run.ID, float64(c.X), float64(c.Y), float64(c.Z))
			if err != nil {
				return cl
			}
			texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return cl
			}
			bad := 0
			for _, x := range texts {
				if embedmap.Garbled(x) {
					bad++
				}
			}
			if len(texts) > 0 && 2*bad >= len(texts) {
				debris[c.ID] = true
			}
		}
		emDebrisCache.val[s.Pool], emDebrisCache.key[s.Pool] = debris, key
	}
	out := make([]embedmap.Cluster, len(cl))
	copy(out, cl)
	for i := range out {
		if out[i].Name == "" && out[i].Kind == "" && debris[out[i].ID] {
			out[i].Kind = embedmap.KindOCRNoise
		}
	}
	return out
}

// the regions of a run made before the job labelled them, worked out once per run
var emClusterCache struct {
	sync.Mutex
	key map[any]int64
	val map[any][]embedmap.Cluster
}

// emClusters is the run's labelled regions: those the job stored in its method, or (an older run) k-means and
// words worked out here and kept in memory. from says which.
func (s *Server) emClusters(ctx context.Context, run *emRun) ([]embedmap.Cluster, string, error) {
	var m struct {
		Clusters []embedmap.Cluster `json:"clusters"`
	}
	if json.Unmarshal(run.methodRaw, &m) == nil && m.Clusters != nil {
		return m.Clusters, "run", nil
	}
	emClusterCache.Lock()
	defer emClusterCache.Unlock()
	if emClusterCache.key == nil {
		emClusterCache.key, emClusterCache.val = map[any]int64{}, map[any][]embedmap.Cluster{}
	}
	if v, ok := emClusterCache.val[s.Pool]; ok && emClusterCache.key[s.Pool] == run.ID {
		return v, "page", nil
	}
	rows, err := s.Pool.Query(ctx, "SELECT chunk_id, x, y, z FROM embed_map_points WHERE run_id=$1 ORDER BY chunk_id", run.ID)
	if err != nil {
		return nil, "", err
	}
	var ids []int32
	var pos []float32
	for rows.Next() {
		var id int32
		var x, y, z float32
		if err := rows.Scan(&id, &x, &y, &z); err != nil {
			rows.Close()
			return nil, "", err
		}
		ids, pos = append(ids, id), append(pos, x, y, z)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	cl, err := embedmap.LabelClusters(pos, ids, 0, 1, func(batch []int32, add func(int32, string)) error {
		return s.emTexts(ctx, batch, add)
	})
	if err != nil {
		return nil, "", err
	}
	emClusterCache.val[s.Pool], emClusterCache.key[s.Pool] = cl, run.ID
	return cl, "page", nil
}

// emTexts calls add with the first 2,000 characters of each passage of ids.
func (s *Server) emTexts(ctx context.Context, ids []int32, add func(int32, string)) error {
	rows, err := s.Pool.Query(ctx, "SELECT id, left(content, 2000) FROM chunks WHERE id = ANY($1)", ids)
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
}

const emMaxCompare = 3000

// emTerms is the words that set one selection of passages apart from another (or from the whole map).
func (s *Server) emTerms(w http.ResponseWriter, r *http.Request) {
	if !s.Authorized(r) || !nwSameOrigin(r) {
		grxErr(w, 403, "needs the token and this page's origin")
		return
	}
	var body struct {
		A []int32 `json:"a"`
		B []int32 `json:"b"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		grxErr(w, 400, "bad JSON")
		return
	}
	if len(body.A) == 0 {
		grxErr(w, 400, "no passages")
		return
	}
	ctx := r.Context()
	cut := func(x []int32) []int32 { // an even sample of a big selection
		if len(x) <= emMaxCompare {
			return x
		}
		out := make([]int32, 0, emMaxCompare)
		for i := 0; i < emMaxCompare; i++ {
			out = append(out, x[i*len(x)/emMaxCompare])
		}
		return out
	}
	a, b := cut(body.A), cut(body.B)
	against := "the other selection"
	if len(b) == 0 {
		against = "the whole map"
		run, err := s.emLatest(ctx)
		if err != nil || run == nil {
			grxErr(w, 500, "no map")
			return
		}
		rows, err := s.Pool.Query(ctx, `SELECT chunk_id FROM (SELECT chunk_id, row_number() OVER (ORDER BY chunk_id) k, count(*) OVER () n
			FROM embed_map_points WHERE run_id=$1) p WHERE k % greatest(1, n / $2) = 0 LIMIT $2`, run.ID, emMaxCompare)
		if err != nil {
			grxErr(w, 500, err.Error())
			return
		}
		b, err = pgx.CollectRows(rows, pgx.RowTo[int32])
		if err != nil {
			grxErr(w, 500, err.Error())
			return
		}
	}
	texts := func(ids []int32) ([]string, error) {
		var out []string
		err := s.emTexts(ctx, ids, func(_ int32, t string) { out = append(out, t) })
		return out, err
	}
	ta, err := texts(a)
	if err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	tb, err := texts(b)
	if err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	wa, wb := embedmap.Compare(ta, tb, 15)
	grxJSON(w, map[string]any{"a": wa, "b": wb, "n_a": len(ta), "n_b": len(tb), "against": against,
		"sampled": len(body.A) > emMaxCompare || len(body.B) > emMaxCompare})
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
		grxJSON(w, map[string]any{"error": "The map was built with " + run.Model + ", but the library now uses " + model +
			". Rebuild the map before you search on it."})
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
		grxJSON(w, map[string]any{"error": "The embedding model (" + use + ") is not available, so the text cannot be shown on the map: " +
			grCut(msg, 300)})
		return
	}
	if run.Dims != 0 && len(vecs[0]) != run.Dims {
		grxJSON(w, map[string]any{"error": "The query has " + strconv.Itoa(len(vecs[0])) + " dimensions but the map has " +
			strconv.Itoa(run.Dims) + ", so they come from different models. Rebuild the map."})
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
		body = `<div class="phead"><div><h1>Embedding map</h1><p>Every passage in the library as a point, placed by meaning: ` +
			`points close together are similar text.</p></div></div>` + anEmpty("embed-map")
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
		if v := qp.Get("colour"); v == "collection" || v == "kind" || v == "family" || v == "year" || v == "region" {
			start["colour"] = v
		}
		if q := grStrip(qp.Get("q")); q != "" {
			start["q"] = grCut(q, 300)
		}
		body = strings.NewReplacer("__T__", H(token), "__TJS__", jsStr(token), "__START__", grJS(start),
			"__RUNBAR__", s.emRunLine(ctx, token, run), "__DESCBAR__", s.emDescBar(ctx, token, run)).Replace(webassets.Get("embed_map.html")) + webassets.Get("dossierpick.html")
	}
	body = s.anMarkers(ctx, token, "/map", body)
	s.grShell(w, "Embedding map", body, token, "Map")
}
