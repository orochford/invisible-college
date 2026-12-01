package web

// The graph explorer: an interactive network drawn on a canvas (d3-force), started from an entity, a community,
// a search or a document, grown by expanding nodes. The page asks for small JSON neighbourhoods:
//
//	/graph/explore                    the page (?entity=, ?community=, ?q=, ?doc= pick the start; ?ids= (and center=,
//	                                  pin=id:x:y,…, sel=, layout=, colour=, the filters) is a saved view, a=&b= a path)
//	/graph/explore/seed.json          the start: nodes only (the page then asks for the links among them)
//	/graph/explore/expand.json        ?id=: the neighbours of one node, most quoted first (?offset= for more)
//	/graph/explore/links              POST {"ids": [...], "new": [...]}: the links among ids (touching new, if given)
//	/graph/explore/node.json          ?id=: one node's details and its first quotes
//	/graph/explore/edge.json          ?a=&b=: the relations between two nodes and their quotes
//	/graph/explore/facets.json        the entity and relation types, for the filters; the communities; starting points
//	/graph/explore/find.json          ?q=: entities by name or alias, for the search boxes
//	/graph/explore/path.json          ?a=&b=: the shortest paths between two entities (pages_graph_paths.go)
//
// Every list takes the filters types= (entity types), rels= (relation types), minw= (at least this many quotes
// behind a link), from= / to= (years; links dated outside are left out, undated ones only with undated=1). A
// link's weight is the number of quotes behind it. Requests are capped (grxMaxLimit nodes, grxMaxIDs ids).

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/webassets"
)

const (
	grxDefLimit = 60
	grxMaxLimit = 400
	grxMaxIDs   = 3000
)

func (s *Server) registerGraphExplore() {
	s.Handle("/graph/explore", http.HandlerFunc(s.graphExplore))
	s.Handle("/graph/explore/", http.HandlerFunc(s.graphExploreAPI))
}

// grxFilter is the filters of a request.
type grxFilter struct {
	Types, Rels []string
	MinW        int64
	From, To    *int
	Undated     bool
}

func grxSplit(v string) []string {
	var out []string
	for _, x := range strings.Split(v, ",") {
		if x = strings.TrimSpace(x); x != "" && len(out) < 50 {
			out = append(out, grCut(x, 80))
		}
	}
	return out
}

func grxYear(v string) *int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < -9999 || n > 9999 {
		return nil
	}
	return &n
}

func grxFilterOf(get func(string) string) grxFilter {
	f := grxFilter{Types: grxSplit(get("types")), Rels: grxSplit(get("rels")), From: grxYear(get("from")), To: grxYear(get("to")),
		Undated: get("undated") != "0"}
	f.MinW, _ = strconv.ParseInt(get("minw"), 10, 64)
	f.MinW = max(0, f.MinW)
	return f
}

// relCond is the SQL condition on relations r for the relation-type and date filters; args continue at $n.
func (f grxFilter) relCond(n int) (string, []any) {
	var rels, from, to any
	if len(f.Rels) > 0 {
		rels = f.Rels
	}
	if f.From != nil {
		from = *f.From
	}
	if f.To != nil {
		to = *f.To
	}
	p := func(i int) string { return "$" + strconv.Itoa(n+i) }
	yf := `substring(r.date_from from '\d{4}')::int`
	yt := `substring(r.date_to from '\d{4}')::int`
	cond := `(` + p(0) + `::text[] IS NULL OR r.rel = ANY(` + p(0) + `))
		AND ((` + p(1) + `::int IS NULL AND ` + p(2) + `::int IS NULL) OR
			(coalesce(` + yf + `, ` + yt + `) IS NULL AND ` + p(3) + `::bool) OR
			(coalesce(` + yf + `, ` + yt + `) IS NOT NULL
				AND (` + p(2) + `::int IS NULL OR coalesce(` + yf + `, ` + yt + `) <= ` + p(2) + `)
				AND (` + p(1) + `::int IS NULL OR coalesce(` + yt + `, ` + yf + `) >= ` + p(1) + `)))`
	return cond, []any{rels, from, to, f.Undated}
}

func (f grxFilter) types() any {
	if len(f.Types) == 0 {
		return nil
	}
	return f.Types
}

type grxNode struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	Degree int64  `json:"degree"`
	Cid    *int64 `json:"cid"`
}

type grxEdge struct {
	S    int64    `json:"s"`
	T    int64    `json:"t"`
	N    int64    `json:"n"` // relations
	W    int64    `json:"w"` // quotes
	Rels []string `json:"rels"`
	Y    *int     `json:"y"` // the earliest year among the relations' dates (nil: undated)
}

// grxYearSQL is a relation r's year: the first four digits of its start date, else of its end date.
const grxYearSQL = `coalesce(substring(r.date_from from '\d{4}')::int, substring(r.date_to from '\d{4}')::int)`

// grxNodes loads the nodes of ids (in that order): degree and community of the latest run.
func (s *Server) grxNodes(ctx context.Context, ids []int64) ([]grxNode, error) {
	if len(ids) == 0 {
		return []grxNode{}, nil
	}
	rows, err := s.Pool.Query(ctx, `SELECT e.id, e.name, e.type,
		(SELECT count(*) FROM relations r WHERE r.src_id=e.id) + (SELECT count(*) FROM relations r WHERE r.dst_id=e.id),
		(SELECT ec.cid FROM entity_community ec WHERE ec.entity_id=e.id AND ec.run_id=(SELECT max(id) FROM graph_community_runs))
		FROM unnest($1::int[]) WITH ORDINALITY u(id, k) JOIN entities e ON e.id=u.id ORDER BY u.k`, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (grxNode, error) {
		var n grxNode
		return n, r.Scan(&n.ID, &n.Name, &n.Type, &n.Degree, &n.Cid)
	})
}

// grxNeighbours is the neighbours of id that pass the filters, most quoted first: their ids, the links to them,
// and how many there are in all.
func (s *Server) grxNeighbours(ctx context.Context, id int64, f grxFilter, offset, limit int) ([]int64, []grxEdge, int64, error) {
	cond, args := f.relCond(6)
	rows, err := s.Pool.Query(ctx, `WITH r AS (
			SELECT CASE WHEN r.src_id=$1 THEN r.dst_id ELSE r.src_id END o, r.rel, `+grxYearSQL+` y,
				(SELECT count(*) FROM evidence v WHERE v.relation_id=r.id) q
			FROM relations r WHERE (r.src_id=$1 OR r.dst_id=$1) AND r.src_id <> r.dst_id AND `+cond+`),
		w AS (SELECT o, count(*) n, sum(q)::bigint q, array_agg(DISTINCT rel) rels, min(y) y FROM r GROUP BY o)
		SELECT w.o, w.n, w.q, w.rels, w.y, count(*) OVER () FROM w JOIN entities e ON e.id=w.o
		WHERE ($2::text[] IS NULL OR e.type = ANY($2)) AND w.q >= $3
		ORDER BY w.q DESC, w.n DESC, e.name OFFSET $4 LIMIT $5`,
		append([]any{id, f.types(), f.MinW, offset, limit}, args...)...)
	if err != nil {
		return nil, nil, 0, err
	}
	defer rows.Close()
	var ids []int64
	var edges []grxEdge
	var total int64
	for rows.Next() {
		var e grxEdge
		if err := rows.Scan(&e.T, &e.N, &e.W, &e.Rels, &e.Y, &total); err != nil {
			return nil, nil, 0, err
		}
		e.S = id
		if len(e.Rels) > 4 {
			e.Rels = e.Rels[:4]
		}
		ids = append(ids, e.T)
		edges = append(edges, e)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, err
	}
	if total == 0 && offset > 0 { // past the end: count anyway
		var n int64
		s.Pool.QueryRow(ctx, `SELECT count(DISTINCT CASE WHEN r.src_id=$1 THEN r.dst_id ELSE r.src_id END) FROM relations r
			WHERE (r.src_id=$1 OR r.dst_id=$1) AND r.src_id <> r.dst_id`, id).Scan(&n)
		total = n
	}
	return ids, edges, total, nil
}

// grxLinks is the links among ids (only those touching fresh, when given) that pass the filters.
func (s *Server) grxLinks(ctx context.Context, ids, fresh []int64, f grxFilter) ([]grxEdge, error) {
	cond, args := f.relCond(5)
	var fr any
	if len(fresh) > 0 {
		fr = fresh
	}
	rows, err := s.Pool.Query(ctx, `SELECT least(r.src_id, r.dst_id), greatest(r.src_id, r.dst_id), count(*),
			sum((SELECT count(*) FROM evidence v WHERE v.relation_id=r.id))::bigint, (array_agg(DISTINCT r.rel))[1:4], min(`+grxYearSQL+`)
		FROM relations r WHERE r.src_id = ANY($1::int[]) AND r.dst_id = ANY($1::int[]) AND r.src_id <> r.dst_id
			AND ($2::int[] IS NULL OR r.src_id = ANY($2) OR r.dst_id = ANY($2)) AND `+cond+`
		GROUP BY 1, 2 HAVING sum((SELECT count(*) FROM evidence v WHERE v.relation_id=r.id)) >= $3 LIMIT $4`,
		append([]any{ids, fr, f.MinW, 20000}, args...)...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (grxEdge, error) {
		var e grxEdge
		return e, r.Scan(&e.S, &e.T, &e.N, &e.W, &e.Rels, &e.Y)
	})
}

func grxJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func grxErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func grxInt(v string, def int64) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return def
	}
	return n
}

func (s *Server) graphExploreAPI(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	qp := r.URL.Query()
	f := grxFilterOf(qp.Get)
	limit := int(min(max(grxInt(qp.Get("limit"), grxDefLimit), 1), grxMaxLimit))
	offset := int(max(grxInt(qp.Get("offset"), 0), 0))
	name := strings.TrimPrefix(r.URL.Path, "/graph/explore/")
	if name == "links" {
		if r.Method != http.MethodPost {
			s.notServed(w, r)
			return
		}
		s.grxLinksPost(w, r)
		return
	}
	if r.Method != http.MethodGet {
		s.notServed(w, r)
		return
	}
	switch name {
	case "seed.json":
		s.grxSeed(w, r, f, limit, offset)
	case "expand.json":
		id := grxInt(qp.Get("id"), 0)
		ids, edges, total, err := s.grxNeighbours(ctx, id, f, offset, limit)
		if err != nil {
			grxErr(w, 500, err.Error())
			return
		}
		nodes, err := s.grxNodes(ctx, ids)
		if err != nil {
			grxErr(w, 500, err.Error())
			return
		}
		grxJSON(w, map[string]any{"id": id, "nodes": nodes, "edges": grxOr(edges), "total": total, "offset": offset})
	case "node.json":
		s.grxNode(w, r, grxInt(qp.Get("id"), 0))
	case "path.json":
		s.grxPath(w, r, f)
	case "find.json":
		q := grCut(grStrip(qp.Get("q")), 200)
		if strings.TrimSpace(q) == "" {
			grxJSON(w, map[string]any{"hits": []any{}})
			return
		}
		hits, err := searchEntities(ctx, s.Pool, q, "", 12)
		if err != nil {
			grxErr(w, 500, err.Error())
			return
		}
		grxJSON(w, map[string]any{"hits": grxOr(hits)})
	case "edge.json":
		s.grxEdgeDetail(w, r, grxInt(qp.Get("a"), 0), grxInt(qp.Get("b"), 0))
	case "facets.json":
		fc, err := s.grxFacets(ctx)
		if err != nil {
			grxErr(w, 500, err.Error())
			return
		}
		grxJSON(w, fc)
	default:
		s.notServed(w, r)
	}
}

func grxOr[T any](xs []T) []T {
	if xs == nil {
		return []T{}
	}
	return xs
}

// grxSeed is the start: one entity and its neighbours, a community's members, a search's matches or the
// entities quoted from a document.
func (s *Server) grxSeed(w http.ResponseWriter, r *http.Request, f grxFilter, limit, offset int) {
	ctx := r.Context()
	qp := r.URL.Query()
	var ids []int64
	var edges []grxEdge
	var total int64
	title, center := "", int64(0)
	var err error
	switch {
	case qp.Get("entity") != "":
		center = grxInt(qp.Get("entity"), 0)
		if err = s.Pool.QueryRow(ctx, "SELECT name FROM entities WHERE id=$1", center).Scan(&title); err == pgx.ErrNoRows {
			grxErr(w, 404, "no such entity")
			return
		}
		if err == nil {
			ids, edges, total, err = s.grxNeighbours(ctx, center, f, offset, limit)
			ids = append([]int64{center}, ids...)
			title = "Around " + title
		}
	case qp.Get("ids") != "": // a saved view: these entities (the page asks for the links among them)
		title = "Saved view"
		seen := map[int64]bool{}
		for _, x := range strings.Split(qp.Get("ids"), ",") {
			if id := grxInt(x, 0); id > 0 && !seen[id] && len(ids) < grxMaxIDs {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		total = int64(len(ids))
		if len(ids) > offset+limit {
			ids = ids[offset : offset+limit]
		} else if offset < len(ids) {
			ids = ids[offset:]
		} else {
			ids = nil
		}
		if c := grxInt(qp.Get("center"), 0); c > 0 && seen[c] {
			center = c
		}
	case qp.Get("community") != "":
		cid := grxInt(qp.Get("community"), -1)
		var run int64
		if err = s.Pool.QueryRow(ctx, "SELECT coalesce(max(id), 0) FROM graph_community_runs").Scan(&run); err != nil {
			break
		}
		var cname *string
		s.Pool.QueryRow(ctx, "SELECT name FROM graph_communities WHERE run_id=$1 AND cid=$2", run, cid).Scan(&cname)
		title = "Community " + strconv.FormatInt(cid, 10)
		if cname != nil && *cname != "" {
			title = *cname
		}
		var rows pgx.Rows
		rows, err = s.Pool.Query(ctx, `SELECT ec.entity_id, count(*) OVER () FROM entity_community ec JOIN entities e ON e.id=ec.entity_id
			WHERE ec.run_id=$1 AND ec.cid=$2 AND ($3::text[] IS NULL OR e.type = ANY($3))
			ORDER BY ec.strength DESC NULLS LAST, ec.entity_id OFFSET $4 LIMIT $5`, run, cid, f.types(), offset, limit)
		if err == nil {
			for rows.Next() {
				var id int64
				rows.Scan(&id, &total)
				ids = append(ids, id)
			}
			rows.Close()
			err = rows.Err()
		}
	case qp.Get("doc") != "":
		doc := grxInt(qp.Get("doc"), 0)
		if err = s.Pool.QueryRow(ctx, "SELECT title FROM documents WHERE id=$1", doc).Scan(&title); err == pgx.ErrNoRows {
			grxErr(w, 404, "no such document")
			return
		}
		title = "Quoted in " + title
		var rows pgx.Rows
		rows, err = s.Pool.Query(ctx, `WITH x AS (
				SELECT v.entity_id e FROM evidence v WHERE v.document_id=$1 AND v.entity_id IS NOT NULL
				UNION ALL SELECT r.src_id FROM evidence v JOIN relations r ON r.id=v.relation_id WHERE v.document_id=$1
				UNION ALL SELECT r.dst_id FROM evidence v JOIN relations r ON r.id=v.relation_id WHERE v.document_id=$1)
			SELECT x.e, count(*) OVER () FROM x JOIN entities en ON en.id=x.e WHERE ($2::text[] IS NULL OR en.type = ANY($2))
			GROUP BY x.e ORDER BY count(*) DESC, x.e OFFSET $3 LIMIT $4`, doc, f.types(), offset, limit)
		if err == nil {
			for rows.Next() {
				var id int64
				rows.Scan(&id, &total)
				ids = append(ids, id)
			}
			rows.Close()
			err = rows.Err()
		}
	case strings.TrimSpace(qp.Get("q")) != "":
		q := grCut(grStrip(qp.Get("q")), 200)
		title = "Matches for “" + q + "”"
		typ := ""
		if len(f.Types) == 1 {
			typ = f.Types[0]
		}
		var hits []entityHit
		hits, err = searchEntities(ctx, s.Pool, q, typ, offset+limit)
		total = int64(len(hits))
		for i, h := range hits {
			if i >= offset {
				ids = append(ids, h.ID)
			}
		}
	default:
		grxErr(w, 400, "start from an entity, a community, a search or a document")
		return
	}
	if err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	nodes, err := s.grxNodes(ctx, ids)
	if err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	grxJSON(w, map[string]any{"title": title, "center": center, "nodes": nodes, "edges": grxOr(edges), "total": total,
		"offset": offset})
}

func (s *Server) grxLinksPost(w http.ResponseWriter, r *http.Request) {
	if !s.Authorized(r) || !nwSameOrigin(r) {
		grxErr(w, 403, "needs the token and this page's origin")
		return
	}
	var body struct {
		IDs     []int64           `json:"ids"`
		New     []int64           `json:"new"`
		Filters map[string]string `json:"filters"`
	}
	b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err := json.Unmarshal(b, &body); err != nil {
		grxErr(w, 400, "bad JSON")
		return
	}
	if len(body.IDs) > grxMaxIDs {
		grxErr(w, 400, "too many nodes: at most "+strconv.Itoa(grxMaxIDs))
		return
	}
	f := grxFilterOf(func(k string) string { return body.Filters[k] })
	edges, err := s.grxLinks(r.Context(), body.IDs, body.New, f)
	if err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	grxJSON(w, map[string]any{"edges": grxOr(edges)})
}

func (s *Server) grxNode(w http.ResponseWriter, r *http.Request, id int64) {
	ctx := r.Context()
	token := r.URL.Query().Get("t")
	e, err := s.grLoadEntity(ctx, id)
	if err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	if e == nil {
		grxErr(w, 404, "no such entity")
		return
	}
	nodes, err := s.grxNodes(ctx, []int64{id})
	if err != nil || len(nodes) == 0 {
		grxErr(w, 500, "node")
		return
	}
	rows, err := s.Pool.Query(ctx, `SELECT rel, CASE WHEN src_id=$1 THEN 'out' ELSE 'in' END dir, count(*) n FROM relations
		WHERE (src_id=$1 OR dst_id=$1) AND src_id <> dst_id GROUP BY 1, 2 ORDER BY 3 DESC, 1 LIMIT 12`, id)
	if err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	type grp struct {
		Rel string `json:"rel"`
		Dir string `json:"dir"`
		N   int64  `json:"n"`
	}
	groups, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (grp, error) {
		var g grp
		return g, r.Scan(&g.Rel, &g.Dir, &g.N)
	})
	if err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	evN, evs, err := s.grEvidence(ctx, id, 0, 6, -1)
	if err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	var comm any
	if c := nodes[0].Cid; c != nil {
		var name *string
		s.Pool.QueryRow(ctx, "SELECT name FROM graph_communities WHERE run_id=(SELECT max(id) FROM graph_community_runs) AND cid=$1",
			*c).Scan(&name)
		comm = map[string]any{"cid": *c, "name": name}
	}
	aliases := e.Aliases
	if len(aliases) > 12 {
		aliases = aliases[:12]
	}
	grxJSON(w, map[string]any{"id": id, "name": e.Name, "type": e.Type, "description": e.Description, "aliases": aliases,
		"n_aliases": len(e.Aliases), "degree": nodes[0].Degree, "community": comm, "groups": grxOr(groups),
		"evidence_total": evN, "evidence_html": grEvidenceItems(token, evs),
		"url": "/graph/entity/" + strconv.FormatInt(id, 10) + "?t=" + token})
}

func (s *Server) grxEdgeDetail(w http.ResponseWriter, r *http.Request, a, b int64) {
	ctx := r.Context()
	token := r.URL.Query().Get("t")
	rows, err := s.Pool.Query(ctx, `SELECT r.id, s.name, r.rel, d.name, r.date_from, r.date_to, r.note
		FROM relations r JOIN entities s ON s.id=r.src_id JOIN entities d ON d.id=r.dst_id
		WHERE (r.src_id=$1 AND r.dst_id=$2) OR (r.src_id=$2 AND r.dst_id=$1) ORDER BY r.id LIMIT 50`, a, b)
	if err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	type rel struct {
		ID       int64   `json:"id"`
		Src      string  `json:"src"`
		Rel      string  `json:"rel"`
		Dst      string  `json:"dst"`
		From, To *string `json:"-"`
		When     string  `json:"when"`
		Note     string  `json:"note"`
	}
	rels, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (rel, error) {
		var x rel
		err := r.Scan(&x.ID, &x.Src, &x.Rel, &x.Dst, &x.From, &x.To, &x.Note)
		var parts []string
		for _, d := range []*string{x.From, x.To} {
			if d != nil && *d != "" {
				parts = append(parts, *d)
			}
		}
		x.When = strings.Join(parts, " – ")
		return x, err
	})
	if err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	var relIDs []int64
	for _, x := range rels {
		relIDs = append(relIDs, x.ID)
	}
	var evs []grEv
	var total int64
	if len(relIDs) > 0 {
		s.Pool.QueryRow(ctx, "SELECT count(*) FROM evidence WHERE relation_id = ANY($1::int[])", relIDs).Scan(&total)
		erows, err := s.Pool.Query(ctx, `SELECT v.id, v.quote, v.url, v.document_id, v.page_idx, v.relation_id, d.title, p.label,
			r.rel, s.name, t.name
			FROM evidence v LEFT JOIN documents d ON d.id=v.document_id
			LEFT JOIN doc_pages p ON p.document_id=v.document_id AND p.idx=v.page_idx
			JOIN relations r ON r.id=v.relation_id JOIN entities s ON s.id=r.src_id JOIN entities t ON t.id=r.dst_id
			WHERE v.relation_id = ANY($1::int[]) ORDER BY (v.quote <> '') DESC, v.id LIMIT 20`, relIDs)
		if err != nil {
			grxErr(w, 500, err.Error())
			return
		}
		evs, err = pgx.CollectRows(erows, func(r pgx.CollectableRow) (grEv, error) {
			var x grEv
			return x, r.Scan(&x.ID, &x.Quote, &x.URL, &x.DocumentID, &x.PageIdx, &x.RelID, &x.DocTitle, &x.PageLabel,
				&x.Rel, &x.SrcName, &x.DstName)
		})
		if err != nil {
			grxErr(w, 500, err.Error())
			return
		}
	}
	grxJSON(w, map[string]any{"a": a, "b": b, "relations": grxOr(rels), "evidence_total": total,
		"evidence_html": grEvidenceItems(token, evs)})
}

// facets: the entity types and the 80 commonest relation types, kept ten minutes.
var grxFacetCache struct {
	sync.Mutex
	at  map[any]time.Time
	val map[any]map[string]any
}

func (s *Server) grxFacets(ctx context.Context) (map[string]any, error) {
	grxFacetCache.Lock()
	defer grxFacetCache.Unlock()
	if grxFacetCache.at == nil {
		grxFacetCache.at, grxFacetCache.val = map[any]time.Time{}, map[any]map[string]any{}
	}
	if v, ok := grxFacetCache.val[s.Pool]; ok && time.Since(grxFacetCache.at[s.Pool]) < 10*time.Minute {
		return v, nil
	}
	type kv struct {
		K string `json:"k"`
		N int64  `json:"n"`
	}
	collect := func(sql string) ([]kv, error) {
		rows, err := s.Pool.Query(ctx, sql)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, func(r pgx.CollectableRow) (kv, error) {
			var x kv
			return x, r.Scan(&x.K, &x.N)
		})
	}
	types, err := collect("SELECT type, count(*) FROM entities GROUP BY 1 ORDER BY 2 DESC LIMIT 60")
	if err != nil {
		return nil, err
	}
	rels, err := collect("SELECT rel, count(*) FROM relations GROUP BY 1 ORDER BY 2 DESC LIMIT 80")
	if err != nil {
		return nil, err
	}
	var comms []map[string]any
	crows, err := s.Pool.Query(ctx, `SELECT cid, coalesce(name, ''), size FROM graph_communities
		WHERE run_id=(SELECT max(id) FROM graph_community_runs) ORDER BY size DESC LIMIT 40`)
	if err == nil {
		for crows.Next() {
			var cid, size int64
			var name string
			if crows.Scan(&cid, &name, &size) == nil {
				comms = append(comms, map[string]any{"cid": cid, "name": name, "size": size})
			}
		}
		crows.Close()
	}
	// starting points: the most connected entities of the main types
	var top []map[string]any
	trows, err := s.Pool.Query(ctx, `WITH d AS (SELECT id, count(*) n FROM (SELECT src_id id FROM relations UNION ALL SELECT dst_id FROM relations) x
			GROUP BY id ORDER BY n DESC LIMIT 400)
		SELECT e.id, e.name, e.type, d.n FROM d JOIN entities e ON e.id=d.id
		WHERE e.type IN ('person', 'org', 'program', 'place', 'event') AND e.name !~* '^(unresolved|unknown|unnamed)' ORDER BY d.n DESC LIMIT 12`)
	if err == nil {
		for trows.Next() {
			var id, n int64
			var name, typ string
			if trows.Scan(&id, &name, &typ, &n) == nil {
				top = append(top, map[string]any{"id": id, "name": name, "type": typ, "degree": n})
			}
		}
		trows.Close()
	}
	v := map[string]any{"types": grxOr(types), "rels": grxOr(rels), "communities": grxOr(comms), "top": grxOr(top)}
	grxFacetCache.val[s.Pool], grxFacetCache.at[s.Pool] = v, time.Now()
	return v, nil
}

func (s *Server) graphExplore(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.notServed(w, r)
		return
	}
	qp := r.URL.Query()
	token := qp.Get("t")
	start := map[string]string{}
	for _, k := range []string{"entity", "community", "q", "doc", "ids", "center", "pin", "layout", "colour", "sel", "a", "b",
		"types", "rels", "minw", "from", "to", "undated"} {
		if v := strings.TrimSpace(qp.Get(k)); v != "" {
			start[k] = grCut(v, map[bool]int{true: 40000, false: 200}[k == "ids" || k == "pin"])
		}
	}
	sj, _ := json.Marshal(start)
	body := strings.NewReplacer("__T__", H(token), "__TJS__", jsStr(token), "__START__", strings.ReplaceAll(string(sj), "</", `<\/`)).
		Replace(webassets.Get("graph_explore.html"))
	s.grShell(w, "Graph explorer", body, token, "Graph")
}

// jsStr is s as a JavaScript string literal, safe inside a script element.
func jsStr(s string) string {
	b, _ := json.Marshal(s)
	return strings.ReplaceAll(string(b), "</", `<\/`)
}
