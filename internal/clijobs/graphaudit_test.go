package clijobs

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// copyRowsFrom copies the rows of a query on the (read-only) source database into table on d.
func copyRowsFrom(t *testing.T, src *pgx.Conn, d *tdb, table, sql string, args ...any) int {
	t.Helper()
	ctx := context.Background()
	rs, err := src.Query(ctx, "SELECT to_jsonb(x)::text FROM ("+sql+") x", args...)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	var docs []string
	for rs.Next() {
		var s string
		rs.Scan(&s)
		docs = append(docs, s)
	}
	rs.Close()
	for _, j := range docs {
		var m map[string]any
		json.Unmarshal([]byte(j), &m)
		cols := strings.Join(sortedKeys(m), ", ")
		d.exec(t, fmt.Sprintf("INSERT INTO %s (%s) SELECT %s FROM jsonb_populate_record(NULL::%s, $1::jsonb) ON CONFLICT DO NOTHING",
			table, cols, cols, table), j)
	}
	return len(docs)
}

func fixSequences(t *testing.T, d *tdb, tables ...string) {
	for _, tb := range tables {
		d.exec(t, fmt.Sprintf("SELECT setval(pg_get_serial_sequence('%s','id'), GREATEST((SELECT coalesce(max(id), 0) FROM %s), 1))", tb, tb))
	}
}

func seedAuditGraph(t *testing.T, d *tdb) {
	ents := []struct {
		name, typ string
		aliases   []string
	}{}
	for _, e := range auditEntities {
		ents = append(ents, struct {
			name, typ string
			aliases   []string
		}{e["name"].(string), e["type"].(string), e["aliases"].([]string)})
	}
	for i, e := range ents {
		d.exec(t, "INSERT INTO entities(id, name, type, aliases) VALUES($1, $2, $3, $4)", i+1, e.name, e.typ, e.aliases)
	}
	d.exec(t, `INSERT INTO entities(id, name, type, aliases) VALUES (50, 'Hub', 'org', '{}'), (51, 'Lone Person', 'person', '{"Lone P."}')`)
	// degrees, with ties
	for i := 1; i <= 10; i++ {
		for k := 0; k < i%4+1; k++ {
			d.exec(t, "INSERT INTO relations(src_id, rel, dst_id) VALUES($1, $2, 50)", i, fmt.Sprintf("r%d", k))
		}
	}
	d.exec(t, `INSERT INTO documents(id, title, source) VALUES (1, 'doc', 'x')`)
	d.exec(t, `INSERT INTO evidence(entity_id, document_id, quote) VALUES (1, 1, 'q'), (2, 1, 'q')`)
	fixSequences(t, d, "entities", "relations", "documents")
}

func copyAuditSample(t *testing.T, d *tdb) bool {
	src := sourceDB(t)
	if src == nil {
		return false
	}
	ids := `(SELECT id FROM (SELECT id FROM entities WHERE cardinality(aliases) >= 1 ORDER BY cardinality(aliases) DESC, id LIMIT 120) a
		UNION SELECT id FROM (SELECT id FROM entities WHERE cardinality(aliases) >= 1 ORDER BY md5(id::text) LIMIT 400) b)`
	n := copyRowsFrom(t, src, d, "entities", "SELECT id, name, type, aliases, description, attrs, created_by FROM entities WHERE id IN "+ids)
	copyRowsFrom(t, src, d, "relations", "SELECT id, src_id, rel, dst_id FROM relations WHERE src_id IN "+ids+" AND dst_id IN "+ids)
	fixSequences(t, d, "entities", "relations")
	t.Logf("%d real entities copied", n)
	return true
}

func testGraphAuditParity(t *testing.T, d *tdb) {
	for _, argv := range [][]string{{"graph-audit", "--limit", "300"}, {"graph-audit", "--type", "person"}, {"graph-audit", "--limit", "5", "--type", "org"}} {
		py := runPython(t, d, argv...)
		gol, res := runGo(t, d, argv...)
		sameLines(t, strings.Join(argv, " "), py, gol)
		if argv[2] == "300" {
			t.Logf("graph-audit: %d lines", strings.Count(py, "\n"))
			pyRes := pyJobResult(t, d, argv...)
			if g := goJobResult(t, d, res); fmt.Sprint(pyRes) != fmt.Sprint(g) {
				t.Errorf("job result:\n py %v\n go %v", pyRes, g)
			}
		}
	}
}

func TestGraphAuditParity(t *testing.T) {
	d := newDB(t)
	seedAuditGraph(t, d)
	testGraphAuditParity(t, d)
}

func TestGraphAuditParityRealSample(t *testing.T) {
	d := newDB(t)
	if !copyAuditSample(t, d) {
		t.Skip("DIXIE_PARITY_SOURCE not set")
	}
	testGraphAuditParity(t, d)
}

func TestGraphAuditRouting(t *testing.T) {
	for argv, goSide := range map[string]bool{"graph-audit": true, "graph-audit --limit 5 --type person": true,
		"graph-audit --fix top": true, "graph-audit --apply-plan f.json": true, "graph-audit --assign 1,2": true,
		"graph-audit --match-names a.json": true, "graph-audit --apply-match m.json": true,
		"graph-audit --apply-assign a.json": true, "graph-audit --reassign p.json": true, "graph-audit --fix 3 --assign 1": true, "graph-audit --fix=": true} {
		if Route(strings.Fields(argv)) != goSide {
			t.Errorf("Route(%q) = %v", argv, !goSide)
		}
	}
}
