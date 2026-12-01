package web

// The graph explorer's "how is A connected to B": the shortest paths between two entities, by a breadth-first
// search from both ends at once over the relations (either direction), with the explorer's relation-type and date
// filters. Hubs (an intermediate entity with more than maxdeg links, such as "UAP" or an extraction catch-all) can
// be left out, since a path through one says little. The search stops at maxHops links or when it has read
// grxPathBudget relations, and says so.

import (
	"context"
	"net/http"
	"sort"
	"strconv"
)

const (
	grxPathBudget   = 250000
	grxPathMaxPaths = 12
	grxPathParents  = 6
)

type grxPathResult struct {
	Paths   [][]int64 `json:"paths"`
	Hops    int       `json:"hops"`
	Stopped string    `json:"stopped,omitempty"` // why the search gave up, when it found nothing
	Read    int       `json:"read"`              // relations read
}

// grxShortestPaths finds up to grxPathMaxPaths shortest paths from a to b of at most maxHops links. Entities of
// another type than f.Types (when set) and hubs of more than maxdeg links (maxdeg > 0) are not passed through.
func (s *Server) grxShortestPaths(ctx context.Context, a, b int64, f grxFilter, maxHops int, maxdeg int64) (*grxPathResult, error) {
	res := &grxPathResult{Paths: [][]int64{}}
	if a == b {
		res.Paths = [][]int64{{a}}
		return res, nil
	}
	cond, args := f.relCond(3)
	type side struct {
		dist     map[int64]int
		par      map[int64][]int64
		frontier []int64
	}
	A := &side{dist: map[int64]int{a: 0}, par: map[int64][]int64{}, frontier: []int64{a}}
	B := &side{dist: map[int64]int{b: 0}, par: map[int64][]int64{}, frontier: []int64{b}}
	// passable: may a path go through these (not the ends)? the type filter and the hub limit
	passable := func(ids []int64) (map[int64]bool, error) {
		ok := map[int64]bool{}
		if len(ids) == 0 {
			return ok, nil
		}
		if len(f.Types) == 0 && maxdeg <= 0 {
			for _, id := range ids {
				ok[id] = true
			}
			return ok, nil
		}
		rows, err := s.Pool.Query(ctx, `SELECT e.id FROM entities e WHERE e.id = ANY($1::int[]) AND ($2::text[] IS NULL OR e.type = ANY($2))
			AND ($3::int8 <= 0 OR (SELECT count(*) FROM relations r WHERE r.src_id=e.id) + (SELECT count(*) FROM relations r WHERE r.dst_id=e.id) <= $3)`,
			ids, f.types(), maxdeg)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			ok[id] = true
		}
		return ok, rows.Err()
	}
	hops := 0
	var meets []int64
	for hops < maxHops {
		// grow the smaller side
		S, O := A, B
		if len(B.frontier) < len(A.frontier) {
			S, O = B, A
		}
		if len(S.frontier) == 0 {
			res.Stopped = "no path: one side has nowhere left to go"
			return res, nil
		}
		rows, err := s.Pool.Query(ctx, `SELECT r.src_id, r.dst_id FROM relations r WHERE (r.src_id = ANY($1::int[]) OR r.dst_id = ANY($1::int[]))
			AND r.src_id <> r.dst_id AND `+cond+` LIMIT $2`, append([]any{S.frontier, grxPathBudget - res.Read + 1}, args...)...)
		if err != nil {
			return nil, err
		}
		in := map[int64]bool{}
		for _, id := range S.frontier {
			in[id] = true
		}
		d := S.dist[S.frontier[0]] + 1
		var next []int64
		for rows.Next() {
			var x, y int64
			if err := rows.Scan(&x, &y); err != nil {
				rows.Close()
				return nil, err
			}
			res.Read++
			for _, uv := range [2][2]int64{{x, y}, {y, x}} {
				u, v := uv[0], uv[1]
				if !in[u] {
					continue
				}
				if dv, seen := S.dist[v]; !seen {
					S.dist[v] = d
					S.par[v] = []int64{u}
					next = append(next, v)
				} else if dv == d && len(S.par[v]) < grxPathParents && !containsID(S.par[v], u) {
					S.par[v] = append(S.par[v], u)
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		hops++
		ok, err := passable(next)
		if err != nil {
			return nil, err
		}
		for _, v := range next {
			if _, met := O.dist[v]; met && (ok[v] || v == a || v == b) {
				meets = append(meets, v)
			}
		}
		if len(meets) > 0 {
			break
		}
		if res.Read > grxPathBudget {
			res.Stopped = "stopped after reading " + strconv.Itoa(grxPathBudget) + " links: the two are far apart through busy entities. Try leaving out hubs or narrowing the relation types."
			return res, nil
		}
		S.frontier = S.frontier[:0]
		for _, v := range next {
			if ok[v] {
				S.frontier = append(S.frontier, v)
			}
		}
	}
	if len(meets) == 0 {
		res.Stopped = "no path of " + strconv.Itoa(maxHops) + " links or fewer"
		return res, nil
	}
	// the meeting entities on a shortest path; passable ones only (an end can be met directly)
	best := 1 << 30
	for _, m := range meets {
		best = min(best, A.dist[m]+B.dist[m])
	}
	var mids []int64
	for _, m := range meets {
		if A.dist[m]+B.dist[m] == best {
			mids = append(mids, m)
		}
	}
	sort.Slice(mids, func(i, j int) bool { return mids[i] < mids[j] })
	// all ways back to an end through the parents (at most grxPathMaxPaths)
	var walk func(sd *side, v int64, acc []int64, out *[][]int64)
	walk = func(sd *side, v int64, acc []int64, out *[][]int64) {
		if len(*out) >= grxPathMaxPaths {
			return
		}
		acc = append(acc, v)
		ps := sd.par[v]
		if len(ps) == 0 {
			*out = append(*out, append([]int64(nil), acc...))
			return
		}
		for _, p := range ps {
			walk(sd, p, acc, out)
		}
	}
	seen := map[string]bool{}
	for _, m := range mids {
		var toA, toB [][]int64
		walk(A, m, nil, &toA) // m … a
		walk(B, m, nil, &toB) // m … b
		for _, pa := range toA {
			for _, pb := range toB {
				p := make([]int64, 0, len(pa)+len(pb))
				for i := len(pa) - 1; i >= 0; i-- {
					p = append(p, pa[i])
				}
				p = append(p, pb[1:]...)
				k := ""
				for _, id := range p {
					k += strconv.FormatInt(id, 10) + ","
				}
				if !seen[k] && len(res.Paths) < grxPathMaxPaths {
					seen[k] = true
					res.Paths = append(res.Paths, p)
				}
			}
		}
	}
	res.Hops = best
	if len(res.Paths) == 0 {
		res.Stopped = "no path through entities that pass the filters"
	}
	return res, nil
}

func containsID(xs []int64, x int64) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// grxPath serves path.json: ?a=&b= (entity ids), hops= (1–6, default 4), maxdeg= (hubs above this are not
// passed through; 0 = any), and the filters. The answer: the paths, the nodes on them and the links among them.
func (s *Server) grxPath(w http.ResponseWriter, r *http.Request, f grxFilter) {
	ctx := r.Context()
	qp := r.URL.Query()
	a, b := grxInt(qp.Get("a"), 0), grxInt(qp.Get("b"), 0)
	var n int
	if err := s.Pool.QueryRow(ctx, "SELECT count(*) FROM entities WHERE id = ANY($1::int[])", []int64{a, b}).Scan(&n); err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	if n != map[bool]int{true: 1, false: 2}[a == b] {
		grxErr(w, 404, "no such entity")
		return
	}
	hops := int(min(max(grxInt(qp.Get("hops"), 4), 1), 6))
	res, err := s.grxShortestPaths(ctx, a, b, f, hops, max(0, grxInt(qp.Get("maxdeg"), 0)))
	if err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	var ids []int64
	in := map[int64]bool{}
	for _, p := range res.Paths {
		for _, id := range p {
			if !in[id] {
				in[id] = true
				ids = append(ids, id)
			}
		}
	}
	nodes, err := s.grxNodes(ctx, ids)
	if err != nil {
		grxErr(w, 500, err.Error())
		return
	}
	var edges []grxEdge
	if len(ids) > 1 {
		pf := f
		pf.MinW = 0
		if edges, err = s.grxLinks(ctx, ids, nil, pf); err != nil {
			grxErr(w, 500, err.Error())
			return
		}
	}
	grxJSON(w, map[string]any{"a": a, "b": b, "paths": res.Paths, "hops": res.Hops, "stopped": res.Stopped, "read": res.Read,
		"nodes": nodes, "edges": grxOr(edges)})
}
