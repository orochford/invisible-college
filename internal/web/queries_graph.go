package web

// Graph queries shared by several pages. searchEntities is dixie/web_graph.py search(): the site-wide search
// (/search, pages_home.go) uses it, and the graph pages reuse it rather than keep a second copy.

import (
	"context"
	"sort"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
)

// entityQuerier is what searchEntities needs: a pool, a connection or a transaction.
type entityQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// entityHit is one row of web_graph.search, with its field names.
type entityHit struct {
	ID      int64   `json:"id"`
	Name    string  `json:"name"`
	Type    string  `json:"type"`
	Aliases int64   `json:"aliases"`
	Degree  int64   `json:"degree"`
	Exact   bool    `json:"exact"`
	Via     *string `json:"via"` // the alias that matched when the name doesn't
}

// searchEntities: entities whose name or an alias contains q, exact name first, then most connected, then by
// name. typ "" means any type.
func searchEntities(ctx context.Context, c entityQuerier, q, typ string, limit int) ([]entityHit, error) {
	q = strings.Join(pyFields(q), " ")
	var t any
	if typ != "" {
		t = typ
	}
	rows, err := c.Query(ctx, `SELECT e.id FROM entities e WHERE ($2::text IS NULL OR e.type=$2) AND (e.name ILIKE '%'||$1||'%' OR
		EXISTS (SELECT 1 FROM unnest(e.aliases) a WHERE a ILIKE '%'||$1||'%'))
		ORDER BY (lower(e.name)=lower($1)) DESC, length(e.name) LIMIT 600`, q, t)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	rows, err = c.Query(ctx, `SELECT e.id, e.name, e.type, coalesce(array_length(e.aliases, 1), 0) aliases,
		(SELECT count(*) FROM relations r WHERE r.src_id=e.id) + (SELECT count(*) FROM relations r WHERE r.dst_id=e.id) degree,
		(lower(e.name)=lower($2)) exact,
		(SELECT a FROM unnest(e.aliases) a WHERE a ILIKE '%'||$2||'%' AND e.name NOT ILIKE '%'||$2||'%' LIMIT 1) via
		FROM entities e WHERE e.id = ANY($1::int[])`, ids, q)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (entityHit, error) {
		var e entityHit
		err := r.Scan(&e.ID, &e.Name, &e.Type, &e.Aliases, &e.Degree, &e.Exact, &e.Via)
		return e, err
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Exact != b.Exact {
			return a.Exact
		}
		if a.Degree != b.Degree {
			return a.Degree > b.Degree
		}
		return a.Name < b.Name
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// pyFields splits like Python's str.split(): Go's unicode.IsSpace plus the separators \x1c-\x1f.
func pyFields(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) })
}
