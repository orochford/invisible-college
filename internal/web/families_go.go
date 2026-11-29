package web

// The reader's "Report family" neighbours in Go (the switch is off by default). With DIXIE_FAMILIES_GO=1 the
// neighbours come from the Go model file of the database's latest run (<workspace>/models/families-<db>-run<N>.json.gz,
// clijobs.FamNeighbours) instead of the worker's POST /family-neighbours (the scikit-learn joblib). Same rows in,
// same answer out: the rows are the JSON the worker would get, and a missing model file is the worker's 404 (no
// families in the panel). docs/families-comparison.md.

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
)

// FamilyNeighbours is clijobs.FamNeighbours (set by cmd/dixie): for each row whose family index is given, the n most
// similar other reports of that family, best first. An error wrapping os.ErrNotExist means there is no model file.
var FamilyNeighbours func(ws, db string, run int64, rows []map[string]any, famIdx map[int64]int, n int) (map[int64][]int64, error)

// familiesGo reports whether the Go neighbours are switched on (DIXIE_FAMILIES_GO=1 and the function is set).
func familiesGo() bool {
	return FamilyNeighbours != nil && os.Getenv("DIXIE_FAMILIES_GO") == "1"
}

// goFamilyNeighbours answers what the worker's /family-neighbours would, from the Go model file.
func (s *Server) goFamilyNeighbours(_ context.Context, db string, run int64, reports []any, famIdx map[string]int64,
	n int) (map[string][]int64, error) {
	var rows []map[string]any
	if err := json.Unmarshal([]byte(grDumps(reports)), &rows); err != nil {
		return nil, err
	}
	idx := make(map[int64]int, len(famIdx))
	for k, v := range famIdx {
		id, err := strconv.ParseInt(k, 10, 64)
		if err != nil {
			return nil, err
		}
		idx[id] = int(v)
	}
	got, err := FamilyNeighbours(s.chWorkspace(), db, run, rows, idx, n)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]int64, len(got))
	for id, l := range got {
		out[strconv.FormatInt(id, 10)] = l
	}
	return out, nil
}
