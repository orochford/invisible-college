package clijobs

// The other modes of `sightings` (cli job_sightings, dixie/sightings.py): --recheck-quotes (quotecheck.go),
// --export FILE.csv (export_csv,
// query_sightings, csv.writer's bytes), --stats GROUP (sighting_stats) and --reprocess SPEC (cli._reprocess,
// reprocess_pages, reprocess_document, keep_unmatched): pages extracted again (optionally re-read first with the
// vision model, --reread, through internal/web's page fix), their rows replaced, earlier rows the new pass
// doesn't find again kept, hand reviews carried to the rows that replace the reviewed ones.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// PageRereader re-reads one page from its source file with the vision model (pagefix.reread_page, implemented
// by internal/web.GraphFix). result is the report as JSON text; skipped is a PageFixError's message.
type PageRereader interface {
	RereadPage(ctx context.Context, worker string, docID, idx int64) (result, skipped string, err error)
}

func (d jdict) set(k string, v any) jdict {
	for i, kv := range d {
		if kv.K == k {
			out := append(jdict{}, d...)
			out[i].V = v
			return out
		}
	}
	return append(append(jdict{}, d...), jkv{k, v})
}

func nullStrPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// sgStored is a sightings row as insert_row writes it (and as SELECT * reads it back for keep_unmatched).
type sgStored struct {
	ID                                                          int64
	PageIdx                                                     *int
	CaseRef, Date                                               *string
	Year                                                        *int
	TimeOfDay, Location, Region, Country, Duration, ObjectCount *string
	Shape, Color, Witnesses, WitnessKind                        *string
	Sensors                                                     []string
	Behavior, Outcome, Explanation, Summary, Quote              *string
	QuoteLocated                                                bool
	QuoteCheck                                                  *string // jsonb as text
	Model, Review                                               *string
	ReviewedAt                                                  *time.Time
	ReviewPrev                                                  *string // jsonb as text
}

const sgStoredCols = "id, page_idx, case_ref, date, year, time_of_day, location, region, country, duration, object_count, " +
	"shape, color, witnesses, witness_kind, sensors, behavior, outcome, explanation, summary, quote, quote_located, model, " +
	"review, reviewed_at, review_prev::text, quote_check::text"

type pgQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func sgFetch(ctx context.Context, q pgQuerier, sql string, args ...any) ([]*sgStored, error) {
	rs, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rs, func(r pgx.CollectableRow) (*sgStored, error) {
		var s sgStored
		var year, page *int32
		err := r.Scan(&s.ID, &page, &s.CaseRef, &s.Date, &year, &s.TimeOfDay, &s.Location, &s.Region, &s.Country,
			&s.Duration, &s.ObjectCount, &s.Shape, &s.Color, &s.Witnesses, &s.WitnessKind, &s.Sensors, &s.Behavior,
			&s.Outcome, &s.Explanation, &s.Summary, &s.Quote, &s.QuoteLocated, &s.Model, &s.Review, &s.ReviewedAt, &s.ReviewPrev, &s.QuoteCheck)
		if year != nil {
			y := int(*year)
			s.Year = &y
		}
		if page != nil {
			p := int(*page)
			s.PageIdx = &p
		}
		return &s, err
	})
}

// sgInsert is sightings.insert_row.
func sgInsert(ctx context.Context, tx pgx.Tx, docID int64, r sgStored) error {
	_, err := sgInsertID(ctx, tx, docID, r)
	return err
}

// sgInsertID is sgInsert, returning the new row's id.
func sgInsertID(ctx context.Context, tx pgx.Tx, docID int64, r sgStored) (int64, error) {
	sensors := r.Sensors
	if sensors == nil {
		sensors = []string{}
	}
	var id int64
	err := tx.QueryRow(ctx, "INSERT INTO sightings(document_id,page_idx,case_ref,date,year,time_of_day,location,region,country,"+
		"duration,object_count,shape,color,witnesses,witness_kind,sensors,behavior,outcome,explanation,"+
		"summary,quote,quote_located,model,review,reviewed_at,review_prev,quote_check) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,"+
		"$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26::jsonb,$27::jsonb) RETURNING id",
		docID, r.PageIdx, r.CaseRef, r.Date, r.Year, r.TimeOfDay, r.Location, r.Region, r.Country, r.Duration, r.ObjectCount,
		r.Shape, r.Color, r.Witnesses, r.WitnessKind, sensors, r.Behavior, r.Outcome, r.Explanation, strp(r.Summary),
		strp(r.Quote), r.QuoteLocated, r.Model, r.Review, r.ReviewedAt, r.ReviewPrev, r.QuoteCheck).Scan(&id)
	return id, err
}

// place8 is sightings._place8.
func place8(r *sgStored) string { return place(r.Location, 8) }

// sameSighting is sightings.same_sighting: same page, and the same place or a closely similar summary.
func sameSighting(a, b *sgStored) bool {
	if a.PageIdx != nil && b.PageIdx != nil && *a.PageIdx != *b.PageIdx {
		return false
	}
	pa, pb := place8(a), place8(b)
	if pa != "" && pb != "" && min(len(pa), len(pb)) >= 5 && (strings.HasPrefix(pa, pb) || strings.HasPrefix(pb, pa)) {
		return true
	}
	sa, sb := PyLower(strp(a.Summary)), PyLower(strp(b.Summary))
	return sa != "" && sb != "" && strRatio(sa, sb) >= 0.55
}

// keepUnmatched is sightings.keep_unmatched: earlier rows a fresh extraction of the same pages didn't find
// again are put back; a hand review moves to the new row that replaced the reviewed one.
func (e *Env) keepUnmatched(ctx context.Context, docID int64, earlier []*sgStored, whole bool) (int, error) {
	seen := map[int]bool{}
	for _, r := range earlier {
		if r.PageIdx != nil {
			seen[*r.PageIdx] = true
		}
	}
	pages := sortedInts(seen)
	var now []*sgStored
	var err error
	if whole {
		now, err = sgFetch(ctx, e.Pool, "SELECT "+sgStoredCols+" FROM sightings WHERE document_id=$1", docID)
	} else {
		now, err = sgFetch(ctx, e.Pool, "SELECT "+sgStoredCols+" FROM sightings WHERE document_id=$1 AND page_idx = ANY($2::int[])",
			docID, pages)
	}
	if err != nil {
		return 0, err
	}
	var missing []*sgStored
	for _, r := range earlier {
		found := false
		for _, n := range now {
			if sameSighting(r, n) {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, r)
		}
	}
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	for _, r := range missing {
		if err := sgInsert(ctx, tx, docID, *r); err != nil {
			return 0, err
		}
	}
	for _, r := range earlier {
		if strp(r.Review) == "" {
			continue
		}
		for _, n := range now {
			if sameSighting(r, n) && strp(n.Review) == "" {
				n.Review = r.Review
				if _, err := tx.Exec(ctx, "UPDATE sightings SET review=$2, reviewed_at=$3, review_prev=$4::jsonb WHERE id=$1",
					n.ID, r.Review, r.ReviewedAt, r.ReviewPrev); err != nil {
					return 0, err
				}
				break
			}
		}
	}
	return len(missing), tx.Commit(ctx)
}

type sgReprocessed struct {
	Pages      []int
	Before     int
	After      int
	Kept       int
	Errors     []string
	RereadLine string // "p.3 120→340 chars; p.4 kept"
	Reread     []sgReread
}

// sgReread is one page of reprocess_pages' "reread" report: re-read (method, old and new length) or skipped.
type sgReread struct {
	Page          int
	Method        string
	Old, New      int64
	Skipped       string
	Done          bool
}

// reprocessDocument is sightings.reprocess_document.
func (e *Env) reprocessDocument(ctx context.Context, docID int64, model, fallback string) (*sgReprocessed, error) {
	earlier, err := sgFetch(ctx, e.Pool, "SELECT "+sgStoredCols+" FROM sightings WHERE document_id=$1", docID)
	if err != nil {
		return nil, err
	}
	rows, _, errs, err := e.extractDocument(ctx, docID, model, fallback, make(chan struct{}, 6), nil)
	if err != nil {
		return nil, err
	}
	kept, err := e.keepUnmatched(ctx, docID, earlier, true)
	if err != nil {
		return nil, err
	}
	pages, err := e.getPages(ctx, docID)
	if err != nil {
		return nil, err
	}
	return &sgReprocessed{Pages: []int{1, len(pages)}, Before: len(earlier), After: rows + kept, Kept: kept, Errors: errs}, nil
}

// reprocessPages is sightings.reprocess_pages (context 1).
func (e *Env) reprocessPages(ctx context.Context, docID int64, idxs map[int]bool, reread bool, model, fallback string) (*sgReprocessed, error) {
	pages, err := e.getPages(ctx, docID)
	if err != nil {
		return nil, err
	}
	n := len(pages)
	window := map[int]bool{}
	for i := range idxs {
		for j := i - 1; j <= i+1; j++ {
			if j >= 0 && j < n {
				window[j] = true
			}
		}
	}
	earlier, err := sgFetch(ctx, e.Pool, "SELECT "+sgStoredCols+" FROM sightings WHERE document_id=$1 AND page_idx = ANY($2::int[])",
		docID, sortedInts(window))
	if err != nil {
		return nil, err
	}
	var report []string
	var items []sgReread
	if reread {
		// Only pages whose text came from OCR or an image description at import: a PDF's own text layer is
		// what the document says, and a vision transcription would not be more faithful.
		var metaText *string
		if err := e.Pool.QueryRow(ctx, "SELECT meta::text FROM documents WHERE id=$1", docID).Scan(&metaText); err != nil &&
			!errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		meta := jdict{}
		if metaText != nil {
			if v, _ := pyLoads(*metaText); v != nil {
				meta, _ = v.(jdict)
			}
		}
		scanned := map[int]bool{}
		for _, k := range []string{"ocr_pages", "described_pages"} {
			l, _ := meta.g(k).([]any)
			for _, x := range l {
				v, ok := jInt(x)
				if !ok {
					s, isStr := x.(string)
					if v, ok = pyInt(s); !isStr || !ok {
						return nil, valueError("invalid literal for int() with base 10: %s", jRepr(x))
					}
				}
				scanned[v-1] = true
			}
		}
		history, _ := meta.g("page_history").(jdict)
		rr, _ := e.Graph.(PageRereader)
		for _, i := range sortedInts(idxs) {
			_, inHist := history.get(strconv.Itoa(i))
			label := fmt.Sprintf("p.%d ", i+1)
			if !scanned[i] && !inHist {
				report = append(report, label+"kept")
				items = append(items, sgReread{Page: i + 1, Skipped: "text layer kept (not a scanned page)"})
				continue
			}
			if rr == nil {
				return nil, errors.New("re-reading pages needs the page fix (internal/web.GraphFix)")
			}
			res, skipped, err := rr.RereadPage(ctx, e.workerURL(), docID, int64(i))
			if err != nil {
				return nil, err
			}
			if skipped != "" {
				report = append(report, label+"kept")
				items = append(items, sgReread{Page: i + 1, Skipped: skipped})
				continue
			}
			var r struct {
				Old    *int64  `json:"old_chars"`
				New    *int64  `json:"new_chars"`
				Method *string `json:"method"`
			}
			json.Unmarshal([]byte(res), &r)
			if r.Old == nil {
				report = append(report, label+"kept")
			} else {
				report = append(report, fmt.Sprintf("%s%d→%d chars", label, *r.Old, ptrOr(r.New)))
			}
			it := sgReread{Page: i + 1, Old: ptrOr(r.Old), New: ptrOr(r.New)}
			if r.Method != nil {
				it.Method, it.Done = *r.Method, true
			}
			items = append(items, it)
		}
	}
	rows, _, errs, err := e.extractDocument(ctx, docID, model, fallback, make(chan struct{}, 6), window)
	if err != nil {
		return nil, err
	}
	kept, err := e.keepUnmatched(ctx, docID, earlier, false)
	if err != nil {
		return nil, err
	}
	out := &sgReprocessed{Before: len(earlier), After: rows + kept, Kept: kept, Errors: errs, RereadLine: strings.Join(report, "; "),
		Reread: items}
	for _, i := range sortedInts(window) {
		out.Pages = append(out.Pages, i+1)
	}
	return out, nil
}

func ptrOr(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// sgWhere is sightings._where for the filters the shell command passes ({"collection": ...} or none).
func sgWhere(collection string) (string, []any) {
	cond := []string{"true"}
	var args []any
	if collection != "" {
		args = append(args, collection)
		cond = append(cond, "c.name ILIKE $1")
	}
	cond = append(cond, "s.review IS DISTINCT FROM 'dropped'")
	return strings.Join(cond, " AND "), args
}

const sgBase = "FROM sightings s JOIN documents d ON d.id = s.document_id LEFT JOIN collections c ON c.id = d.collection_id"

// pyIntList is [int(x) for x in parts if keep(x)], with int()'s error.
func pyIntList(parts []string, keep func(string) bool) ([]int, error) {
	var out []int
	for _, x := range parts {
		if !keep(x) {
			continue
		}
		n, ok := pyInt(x)
		if !ok {
			return nil, valueError("invalid literal for int() with base 10: %s", PyRepr(x))
		}
		out = append(out, n)
	}
	return out, nil
}

// reprocessSightings is cli._reprocess.
func (e *Env) reprocessSightings(ctx context.Context, a Args, collection string) (any, error) {
	model, fallback := a.Str("model"), a.Str("fallback")
	if model == "" {
		model = glmFast
	}
	if fallback == "" {
		fallback = glmSlow
	}
	spec := PyLower(PyStrip(a.Str("reprocess")))
	wholeDocs := map[int]bool{}
	type ref struct {
		doc  int64
		page *int
	}
	var rows []ref
	where, args := sgWhere(collection)
	switch {
	case spec == "unlocated":
		rs, err := e.Pool.Query(ctx, "SELECT s.document_id, s.page_idx "+sgBase+" WHERE "+where+
			" AND NOT s.quote_located AND s.page_idx IS NOT NULL", args...)
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			var d int64
			var p *int32
			rs.Scan(&d, &p)
			r := ref{doc: d}
			if p != nil {
				i := int(*p)
				r.page = &i
			}
			rows = append(rows, r)
		}
		rs.Close()
		if err := rs.Err(); err != nil {
			return nil, err
		}
	case strings.HasPrefix(spec, "doc:"):
		ids, err := pyIntList(strings.Split(spec[4:], ","), func(x string) bool { return PyStrip(x) != "" })
		if err != nil {
			return nil, err
		}
		for _, i := range ids {
			wholeDocs[i] = true
		}
	case spec == "unpaged":
		rs, err := e.Pool.Query(ctx, "SELECT DISTINCT s.document_id "+sgBase+" WHERE "+where+
			" AND NOT s.quote_located AND s.page_idx IS NULL", args...)
		if err != nil {
			return nil, err
		}
		ids, err := pgx.CollectRows(rs, pgx.RowTo[int64])
		if err != nil {
			return nil, err
		}
		for _, i := range ids {
			wholeDocs[int(i)] = true
		}
	default:
		ids, err := pyIntList(strings.Split(strings.ReplaceAll(spec, " ", ""), ","), func(x string) bool { return x != "" })
		if err != nil {
			return nil, err
		}
		if ids == nil {
			ids = []int{}
		}
		rs, err := e.Pool.Query(ctx, "SELECT id, document_id, page_idx FROM sightings WHERE id = ANY($1::int[])", ids)
		if err != nil {
			return nil, err
		}
		have := map[int]bool{}
		for rs.Next() {
			var id, d int64
			var p *int32
			rs.Scan(&id, &d, &p)
			have[int(id)] = true
			r := ref{doc: d}
			if p != nil {
				i := int(*p)
				r.page = &i
			}
			rows = append(rows, r)
		}
		rs.Close()
		if err := rs.Err(); err != nil {
			return nil, err
		}
		missing := map[int]bool{}
		for _, i := range ids {
			if !have[i] {
				missing[i] = true
			}
		}
		if len(missing) > 0 {
			var ss []string
			for _, i := range sortedInts(missing) {
				ss = append(ss, strconv.Itoa(i))
			}
			e.Say("no sighting(s) " + strings.Join(ss, ", "))
		}
	}
	if len(wholeDocs) > 0 {
		e.Sayf("re-extracting %d whole document(s); earlier rows the new pass doesn't find are kept", len(wholeDocs))
		for _, d := range sortedInts(wholeDocs) {
			res, err := e.reprocessDocument(ctx, int64(d), model, fallback)
			if err != nil {
				return nil, err
			}
			line := fmt.Sprintf("doc %d: %d → %d sighting(s) (%d earlier kept)", d, res.Before, res.After, res.Kept)
			if len(res.Errors) > 0 {
				line += fmt.Sprintf(" · %d error(s)", len(res.Errors))
			}
			e.Say(line)
		}
		return jdict{{"documents", len(wholeDocs)}}, nil
	}
	byDoc := map[int64]map[int]bool{}
	var docOrder []int
	for _, r := range rows {
		if r.page == nil {
			continue
		}
		if byDoc[r.doc] == nil {
			byDoc[r.doc] = map[int]bool{}
			docOrder = append(docOrder, int(r.doc))
		}
		byDoc[r.doc][*r.page] = true
	}
	if len(byDoc) == 0 {
		e.Say("nothing to reprocess")
		return jdict{{"documents", 0}}, nil
	}
	nPages := 0
	for _, s := range byDoc {
		nPages += len(s)
	}
	line := fmt.Sprintf("reprocessing %d page(s) in %d document(s)", nPages, len(byDoc))
	if a.Bool("reread") {
		line += " (re-reading pages first)"
	}
	e.Say(line)
	sortInts(docOrder)
	var docs, before, after, nerr int
	for _, d := range docOrder {
		res, err := e.reprocessPages(ctx, int64(d), byDoc[int64(d)], a.Bool("reread"), model, fallback)
		if err != nil {
			e.Sayf("doc %d: failed: %s", d, pyExcText(err))
			nerr++
			continue
		}
		docs++
		before += res.Before
		after += res.After
		nerr += len(res.Errors)
		line := fmt.Sprintf("doc %d pages %d–%d: %d → %d sighting(s) (%d earlier kept that the new pass didn't find)",
			d, res.Pages[0], res.Pages[len(res.Pages)-1], res.Before, res.After, res.Kept)
		if res.RereadLine != "" {
			line += " · re-read " + res.RereadLine
		}
		if len(res.Errors) > 0 {
			line += fmt.Sprintf(" · %d error(s)", len(res.Errors))
		}
		e.Say(line)
	}
	e.Sayf("reprocessed %d document(s): %d → %d sighting(s), %d error(s)", docs, before, after, nerr)
	return jdict{{"documents", docs}, {"before", before}, {"after", after}, {"errors", nerr}}, nil
}

// ── --stats and --export ───────────────────────────────────────────────────────────────────────────────────

// sightingStats is sightings.sighting_stats(db, group_by, filters, 60).
func (e *Env) sightingStats(ctx context.Context, groupBy, collection string, limit int) (int64, [][2]any, error) {
	expr := map[string]string{"decade": "(s.year / 10 * 10)::text || 's'", "year": "s.year::text", "collection": "c.name",
		"document": "d.title", "sensor": "x"}[groupBy]
	if expr == "" {
		expr = "lower(s." + groupBy + ")"
	}
	src := sgBase
	if groupBy == "sensor" {
		src += " CROSS JOIN LATERAL unnest(CASE WHEN cardinality(s.sensors)=0 THEN ARRAY['(none)'] ELSE s.sensors END) x"
	}
	where, args := sgWhere(collection)
	order := "2 DESC, 1"
	if groupBy == "year" || groupBy == "decade" {
		order = "1"
	}
	rs, err := e.Pool.Query(ctx, fmt.Sprintf("SELECT coalesce(%s, '(not stated)') k, count(*) n %s WHERE %s GROUP BY 1 ORDER BY %s LIMIT %d",
		expr, src, where, order, limit), args...)
	if err != nil {
		return 0, nil, err
	}
	var groups [][2]any
	for rs.Next() {
		var k string
		var n int64
		rs.Scan(&k, &n)
		groups = append(groups, [2]any{k, n})
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return 0, nil, err
	}
	var total int64
	if err := e.Pool.QueryRow(ctx, "SELECT count(*) "+sgBase+" WHERE "+where, args...).Scan(&total); err != nil {
		return 0, nil, err
	}
	return total, groups, nil
}

var sgColumns = []string{"id", "collection", "document_id", "document", "page", "case_ref", "date", "year", "time_of_day",
	"location", "region", "country", "duration", "object_count", "shape", "color", "witnesses", "witness_kind",
	"sensors", "behavior", "outcome", "explanation", "summary", "quote", "quote_located"}

// csvField is one field as Python's csv.writer (excel dialect, QUOTE_MINIMAL) writes it.
func csvField(s string) string {
	if strings.ContainsAny(s, ",\"\r\n") {
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	return s
}

func csvLine(fields []string) string {
	out := make([]string, len(fields))
	for i, f := range fields {
		out[i] = csvField(f)
	}
	return strings.Join(out, ",") + "\r\n"
}

// exportCSV is sightings.export_csv: query_sightings' rows (same joins and order), csv.writer's bytes.
func (e *Env) exportCSV(ctx context.Context, path, collection string) (int, error) {
	where, args := sgWhere(collection)
	rows, err := queryDicts(ctx, e.Pool, "SELECT s.id, c.name AS collection, s.document_id, d.title AS document, s.page_idx, "+
		"s.case_ref, s.date, s.year, s.time_of_day, s.location, s.region, s.country, s.duration, s.object_count, s.shape, "+
		"s.color, s.witnesses, s.witness_kind, s.sensors, s.behavior, s.outcome, s.explanation, s.summary, s.quote, "+
		"s.quote_located "+sgBase+" LEFT JOIN sky_checks k ON k.sighting_id = s.id LEFT JOIN event_sightings es ON es.sighting_id = s.id "+
		"LEFT JOIN events e ON e.id = es.event_id WHERE "+where+" ORDER BY s.year NULLS LAST, s.date NULLS LAST, s.id LIMIT 1000000", args...)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return 0, err
	}
	var b strings.Builder
	b.WriteString(csvLine(sgColumns))
	for _, r := range rows {
		if p, ok := r["page_idx"]; ok && p != nil {
			r["page"] = asInt(p) + 1
		} else {
			r["page"] = ""
		}
		var ss []string
		if l, ok := r["sensors"].([]any); ok {
			for _, x := range l {
				ss = append(ss, pyStr(x))
			}
		}
		r["sensors"] = strings.Join(ss, "; ")
		fields := make([]string, len(sgColumns))
		for i, k := range sgColumns {
			v := r[k]
			switch x := v.(type) {
			case nil:
				fields[i] = ""
			case bool:
				fields[i] = map[bool]string{true: "True", false: "False"}[x]
			default:
				fields[i] = pyStr(x)
			}
		}
		b.WriteString(csvLine(fields))
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return 0, err
	}
	return len(rows), nil
}

// sightingsOtherModes runs --export, --stats and --reprocess (ok=false: none of them was given).
func sightingsOtherModes(ctx context.Context, env *Env, a Args) (any, bool, error) {
	coll := a.Str("collection")
	switch {
	case a.Str("export") != "":
		n, err := env.exportCSV(ctx, expandUser(a.Str("export")), coll)
		if err != nil {
			return nil, true, err
		}
		env.Sayf("exported %d sighting(s) to %s", n, a.Str("export"))
		return n, true, nil
	case a.Str("stats") != "":
		g := a.Str("stats")
		total, groups, err := env.sightingStats(ctx, g, coll, 60)
		if err != nil {
			return nil, true, err
		}
		env.Sayf("%d sighting(s) by %s:", total, g)
		for _, kn := range groups {
			env.Sayf("  %s %s", Ljust(kn[0].(string), 40), Rjust(fmt.Sprint(kn[1]), 5))
		}
		return total, true, nil
	case a.Bool("recheck_quotes"):
		res, err := runRecheckQuotes(ctx, env, a)
		return res, true, err
	case a.Str("reprocess") != "":
		res, err := env.reprocessSightings(ctx, a, coll)
		return res, true, err
	}
	return nil, false, nil
}

// SightingReprocess is analysis_tools.sighting_reprocess: one sighting's page (re-read first with reread) and the
// pages either side extracted again, those rows replaced; the tool's one-line report.
func SightingReprocess(ctx context.Context, env *Env, id int64, reread bool) (string, error) {
	var docID int64
	var idx *int
	if err := env.Pool.QueryRow(ctx, "SELECT document_id, page_idx FROM sightings WHERE id=$1", id).Scan(&docID, &idx); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", &ToolError{fmt.Sprintf("no sighting %d", id)}
		}
		return "", err
	}
	if idx == nil {
		return "", &ToolError{fmt.Sprintf("sighting %d has no page recorded; redo the whole document with `sightings --redo` instead", id)}
	}
	r, err := env.reprocessPages(ctx, docID, map[int]bool{*idx: true}, reread, glmFast, glmSlow)
	if err != nil {
		var pe *PyError
		if errors.As(err, &pe) && pe.Type == "ValueError" {
			return "", &ToolError{pe.Msg}
		}
		return "", err
	}
	if len(r.Pages) == 0 {
		return "", &PyError{"IndexError", "list index out of range"}
	}
	var rr []string
	for _, x := range r.Reread {
		if x.Done {
			rr = append(rr, fmt.Sprintf("page %d re-read by %s (%d → %d chars)", x.Page, x.Method, x.Old, x.New))
		} else {
			rr = append(rr, fmt.Sprintf("page %d: %s", x.Page, x.Skipped))
		}
	}
	out := fmt.Sprintf("doc %d pages %d–%d: %d → %d sighting(s)", docID, r.Pages[0], r.Pages[len(r.Pages)-1], r.Before, r.After)
	if len(rr) > 0 {
		out += "; " + strings.Join(rr, "; ")
	}
	if len(r.Errors) > 0 {
		out += "; errors: " + strings.Join(r.Errors, "; ")
	}
	return out, nil
}
