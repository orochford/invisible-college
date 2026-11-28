package clijobs

// The GraphStore methods (dixie/graph.py) the graph commands need: find and merge.

import (
	"context"
	"strings"
)

// findEntity is GraphStore.find(name, type): an exact (case-insensitive) name or alias within the type ("" =
// any type), else the same letters and digits. 0 when none.
func findEntity(ctx context.Context, env *Env, name, typ string) (int64, error) {
	name = strings.Join(PyFields(name), " ")
	var t *string
	if typ != "" {
		t = &typ
	}
	var id int64
	err := env.Pool.QueryRow(ctx, "SELECT e.id FROM entities e WHERE ($2::text IS NULL OR e.type=$2) AND "+
		"(lower(e.name)=lower($1) OR lower($1) = ANY(SELECT lower(a) FROM unnest(e.aliases) a)) "+
		"ORDER BY (lower(e.name)=lower($1)) DESC, e.id LIMIT 1", name, t).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !isNoRows(err) {
		return 0, err
	}
	key := entityKey(name)
	if runeLen(key) < 4 {
		return 0, nil
	}
	err = env.Pool.QueryRow(ctx, "SELECT e.id FROM entities e WHERE ($2::text IS NULL OR e.type=$2) AND "+
		"lower(regexp_replace(e.name, '[^a-zA-Z0-9]', '', 'g'))=$1 ORDER BY e.id LIMIT 1", key, t).Scan(&id)
	if isNoRows(err) {
		return 0, nil
	}
	return id, err
}

// dedupeNames is graph._dedupe: case-insensitive, first spelling kept, the entity's own name dropped.
func dedupeNames(names []string, exclude string) []string {
	seen := map[string]bool{}
	if exclude != "" {
		seen[PyLower(exclude)] = true
	}
	out := []string{}
	for _, n := range names {
		if n != "" && !seen[PyLower(n)] {
			seen[PyLower(n)] = true
			out = append(out, n)
		}
	}
	return out
}

// mergeEntities is GraphStore.merge(keep, gone): relations and evidence move over (dropping duplicate triples
// and self-loops), the names become aliases. false when either entity is gone.
func mergeEntities(ctx context.Context, env *Env, keep, gone int64) (bool, error) {
	if keep == gone {
		return false, valueError("cannot merge an entity into itself")
	}
	type ent struct {
		name, desc string
		aliases    []string
		attrs      string
		wikidata   *string
	}
	get := func(id int64) (*ent, error) {
		var e ent
		err := env.Pool.QueryRow(ctx, "SELECT name, aliases, description, attrs::text, wikidata_id FROM entities WHERE id=$1", id).
			Scan(&e.name, &e.aliases, &e.desc, &e.attrs, &e.wikidata)
		if isNoRows(err) {
			return nil, nil
		}
		return &e, err
	}
	k, err := get(keep)
	if err != nil || k == nil {
		return false, err
	}
	g, err := get(gone)
	if err != nil || g == nil {
		return false, err
	}
	tx, err := env.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	for _, c := range [][2]string{{"src_id", "dst_id"}, {"dst_id", "src_id"}} {
		col, other := c[0], c[1]
		for _, q := range []string{
			"UPDATE evidence ev SET relation_id = x.id FROM relations r, relations x WHERE ev.relation_id=r.id AND r." + col +
				"=$2 AND x." + col + "=$1 AND x." + other + "=r." + other + " AND x.rel=r.rel",
			"DELETE FROM relations r WHERE r." + col + "=$2 AND (r." + other + "=$1 OR EXISTS (SELECT 1 FROM relations x WHERE x." +
				col + "=$1 AND x." + other + "=r." + other + " AND x.rel=r.rel))",
			"UPDATE relations SET " + col + "=$1 WHERE " + col + "=$2",
		} {
			if _, err := tx.Exec(ctx, q, keep, gone); err != nil {
				return false, err
			}
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE evidence SET entity_id=$1 WHERE entity_id=$2", keep, gone); err != nil {
		return false, err
	}
	aliases := dedupeNames(append(append(append([]string{}, k.aliases...), g.name), g.aliases...), k.name)
	if _, err := tx.Exec(ctx, "UPDATE entities SET aliases=$2, description=CASE WHEN description='' THEN $3 ELSE description END, "+
		"attrs = $4::jsonb || attrs, wikidata_id=coalesce(wikidata_id,$5), updated_at=now() WHERE id=$1",
		keep, aliases, g.desc, g.attrs, g.wikidata); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM entities WHERE id=$1", gone); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}
