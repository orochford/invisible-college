package web

// POST /review/s/<id>/act {action: ok|fix|drop|reopen|undo, fields: {...}}: the hand review of one sighting,
// ported from web_review.act and sightings.review_sighting. ok, drop and reopen set sightings.review; fix
// changes the given fields (the old values go to review_prev, newest last, so undo can put them back); a
// changed quote or page is looked up again on the document's pages, and a changed place clears the map
// position. The answer is {sighting, changed, rerun}.
//
// With "ai": true the person is accepting the review helper's suggestion (pages_review_helper.go) for ok, fix or
// drop: the suggestion must be there, and the model that made it, the fields taken as suggested, the ones the
// person changed first and the person's approval are recorded on the suggestion row and, for a fix, in its
// review_prev entry (as "ai"). Undoing that fix clears the decision again.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// reviewFields are sightings.REVIEW_FIELDS, in order.
// duration, color and witnesses were added for the review helper (the Python review never changed them).
var reviewFields = []string{"date", "year", "time_of_day", "location", "region", "country", "summary", "quote",
	"page_idx", "shape", "outcome", "explanation", "duration", "color", "witnesses"}

// reviewColTypes: the columns a fix or an undo writes, and their types (anything else is text).
var reviewColTypes = map[string]string{"year": "int", "page_idx": "int", "lat": "real", "lon": "real",
	"quote_located": "bool", "date": "text", "time_of_day": "text", "location": "text", "region": "text",
	"country": "text", "summary": "text", "quote": "text", "shape": "text", "outcome": "text",
	"explanation": "text", "geo_label": "text", "geo_precision": "text", "geo_source": "text", "duration": "text",
	"color": "text", "witnesses": "text"}

// reviewBadRequest is a ValueError/TypeError the route answers with 400.
type reviewBadRequest struct{ msg string }

func (e *reviewBadRequest) Error() string { return e.msg }

func reviewBad(f string, a ...any) error { return &reviewBadRequest{fmt.Sprintf(f, a...)} }

// reviewSighting is sightings.get_sighting: s.*, document, collection, with review_prev decoded.
func (s *Server) reviewSighting(ctx context.Context, sid int64) (grObj, error) {
	rows, err := s.Pool.Query(ctx, "SELECT s.*, d.title AS document, c.name AS collection "+reviewBase+" WHERE s.id=$1", sid)
	if err != nil {
		return nil, err
	}
	objs, err := pyRowObjs(rows, pyStrTime)
	if err != nil || len(objs) == 0 {
		return nil, err
	}
	o := objs[0]
	for i := range o {
		if o[i].K == "review_prev" {
			if txt, ok := o[i].V.(string); ok {
				o[i].V = grDecode([]byte(txt))
			}
		}
	}
	return o, nil
}

// reviewEq is Python's == between a column value (from the row) and a value from the request.
func reviewEq(a, b any) bool {
	num := func(v any) (float64, bool) {
		switch x := v.(type) {
		case int64:
			return float64(x), true
		case float64:
			return x, true
		case json.Number:
			f, err := x.Float64()
			return f, err == nil
		case bool:
			if x {
				return 1, true
			}
			return 0, true
		}
		return 0, false
	}
	if x, ok := num(a); ok {
		y, ok2 := num(b)
		return ok2 && x == y
	}
	switch x := a.(type) {
	case nil:
		return b == nil
	case string:
		y, ok := b.(string)
		return ok && x == y
	}
	return false
}

// reviewCleanFix is sightings._clean_fix: the review fields of the request, strings stripped (empty = None),
// year and page_idx as ints, summary and quote never None; a date gives the year when none is given.
func reviewCleanFix(fields *anObj) (grObj, error) {
	out := grObj{}
	for _, k := range fields.Keys {
		ok := false
		for _, f := range reviewFields {
			ok = ok || f == k
		}
		if !ok {
			continue
		}
		v := fields.Vals[k]
		if str, isStr := v.(string); isStr {
			if v = grStrip(str); v == "" {
				v = nil
			}
		}
		if (k == "year" || k == "page_idx") && v != nil {
			n, err := fxPyInt(v)
			if err != nil {
				return nil, &reviewBadRequest{err.Error()}
			}
			v = n
		}
		if (k == "summary" || k == "quote") && v == nil {
			v = ""
		}
		out = append(out, grKV{k, v})
	}
	hasYear := false
	for _, kv := range out {
		hasYear = hasYear || kv.K == "year"
	}
	for _, kv := range out {
		if kv.K != "date" || hasYear {
			continue
		}
		d := ""
		switch x := kv.V.(type) {
		case nil:
		case string:
			d = x
		default:
			if anJtruthy(x) {
				return nil, reviewBad("expected string or bytes-like object, got '%s'", reviewTypeName(x))
			}
		}
		if ys := grYears(d, func(y string) bool {
			return (y[0] == '1' && y[1] >= '5' && y[1] <= '9') || strings.HasPrefix(y, "20")
		}); len(ys) > 0 {
			out = append(out, grKV{"year", int64(ys[0])})
		}
	}
	return out, nil
}

func reviewTypeName(v any) string {
	if n, ok := v.(json.Number); ok {
		if _, err := n.Int64(); err == nil {
			return "int"
		}
	}
	return fxTypeName(v)
}

// reviewArg converts a value for a sightings column as asyncpg would take it; a value of the wrong type is
// asyncpg's DataError (a ValueError: 400).
func reviewArg(col string, v any, n int) (any, error) {
	if v == nil {
		return nil, nil
	}
	bad := func(want string) error {
		return reviewBad("invalid input for query argument $%d: %s (expected %s, got %s)", n, anPyStr(v), want, reviewTypeName(v))
	}
	switch reviewColTypes[col] {
	case "int":
		switch x := v.(type) {
		case int64:
			return x, nil
		case bool:
			if x {
				return int64(1), nil
			}
			return int64(0), nil
		case json.Number:
			if i, err := x.Int64(); err == nil {
				return i, nil
			}
		}
		return nil, bad("int")
	case "real":
		switch x := v.(type) {
		case float64, int64:
			return x, nil
		case json.Number:
			f, _ := x.Float64()
			return f, nil
		}
		return nil, bad("float")
	case "bool":
		if b, ok := v.(bool); ok {
			return b, nil
		}
		return nil, bad("bool")
	case "text":
		if str, ok := v.(string); ok {
			return str, nil
		}
		return nil, bad("str")
	}
	return nil, fmt.Errorf("sightings has no column %q to review", col)
}

func reviewHas(o grObj, k string) bool {
	for _, kv := range o {
		if kv.K == k {
			return true
		}
	}
	return false
}

// reviewAct is sightings.review_sighting.
func (s *Server) reviewAct(ctx context.Context, sid int64, action string, fieldsV any, ai bool) (grObj, error) {
	sg, err := s.reviewSighting(ctx, sid)
	if err != nil {
		return nil, err
	}
	if sg == nil {
		return nil, reviewBad("no sighting %d", sid)
	}
	now := time.Now().UTC()
	var aiSugg *rhStored
	if ai {
		if action != "ok" && action != "fix" && action != "drop" {
			return nil, reviewBad("only keep, fix or drop can follow the helper's suggestion")
		}
		if s.rhTable(ctx) {
			if aiSugg, err = s.rhGet(ctx, sid); err != nil {
				return nil, err
			}
		}
		if aiSugg == nil {
			return nil, reviewBad("sighting %d has no helper suggestion to accept", sid)
		}
	}
	var decision grObj // what the person did with the helper's suggestion
	prev, _ := sg.get("review_prev").([]any)
	prev = append([]any{}, prev...)
	changed := []any{}
	switch action {
	case "ok", "drop", "reopen":
		state := map[string]any{"ok": "ok", "drop": "dropped", "reopen": nil}[action]
		var at any
		if state != nil {
			at = now
		}
		if _, err := s.Pool.Exec(ctx, "UPDATE sightings SET review=$2, reviewed_at=$3 WHERE id=$1", sid, state, at); err != nil {
			return nil, err
		}
		if aiSugg != nil {
			decision = rhDecision(aiSugg, action, nil, now)
		}
	case "fix":
		fields := &anObj{Vals: map[string]any{}}
		if anJtruthy(fieldsV) {
			o, ok := fieldsV.(*anObj)
			if !ok {
				return nil, fmt.Errorf("'%s' object has no attribute 'items'", fxTypeName(fieldsV))
			}
			fields = o
		}
		clean, err := reviewCleanFix(fields)
		if err != nil {
			return nil, err
		}
		fix := grObj{}
		for _, kv := range clean {
			if !reviewEq(sg.get(kv.K), kv.V) {
				fix = append(fix, kv)
			}
		}
		if aiSugg != nil {
			decision = rhDecision(aiSugg, action, fix, now)
		}
		if len(fix) == 0 {
			if _, err := s.Pool.Exec(ctx, "UPDATE sightings SET review='ok', reviewed_at=$2 WHERE id=$1", sid, now); err != nil {
				return nil, err
			}
			break
		}
		var userCols []any
		for _, kv := range fix {
			userCols = append(userCols, kv.K)
		}
		if reviewHas(fix, "quote") || reviewHas(fix, "page_idx") {
			page := sg.get("page_idx")
			if reviewHas(fix, "page_idx") {
				page = fix.get("page_idx")
			}
			quote := sg.get("quote")
			if reviewHas(fix, "quote") {
				quote = fix.get("quote")
			}
			located := false
			if anJtruthy(quote) {
				q, ok := quote.(string)
				if !ok {
					return nil, fmt.Errorf("must be str, not %s", reviewTypeName(quote))
				}
				docID, _ := sg.get("document_id").(int64)
				pages, err := s.fxPages(ctx, docID)
				if err != nil {
					return nil, err
				}
				var hint *int64
				if p, ok := page.(int64); ok {
					hint = &p
				}
				_, _, _, located = fxLocate(pages, q, hint)
			}
			fix = fxSet(fix, "quote_located", located)
		}
		if reviewHas(fix, "location") || reviewHas(fix, "region") || reviewHas(fix, "country") {
			for _, k := range []string{"lat", "lon", "geo_label", "geo_precision", "geo_source"} {
				fix = fxSet(fix, k, nil)
			}
		}
		values := grObj{}
		for _, kv := range fix {
			values = append(values, grKV{kv.K, sg.get(kv.K)})
		}
		entry := grObj{{"at", now.Format("2006-01-02T15:04:05") + "+00:00"}, {"review", sg.get("review")},
			{"values", values}, {"fields", userCols}}
		if decision != nil {
			entry = append(entry, grKV{"ai", decision})
		}
		prev = append(prev, entry)
		var sets []string
		args := []any{sid}
		for i, kv := range fix {
			a, err := reviewArg(kv.K, kv.V, i+2)
			if err != nil {
				return nil, err
			}
			sets = append(sets, kv.K+"=$"+strconv.Itoa(i+2))
			args = append(args, a)
		}
		n := len(fix)
		args = append(args, now, pyDumpsC(prev, true))
		if _, err := s.Pool.Exec(ctx, "UPDATE sightings SET "+strings.Join(sets, ", ")+", review='fixed', reviewed_at=$"+
			strconv.Itoa(n+2)+", review_prev=$"+strconv.Itoa(n+3)+"::jsonb WHERE id=$1", args...); err != nil {
			return nil, err
		}
		changed = userCols
	case "undo":
		if len(prev) == 0 {
			return nil, reviewBad("sighting %d has no fix to undo", sid)
		}
		last, _ := prev[len(prev)-1].(grObj)
		prev = prev[:len(prev)-1]
		vals, _ := last.get("values").(grObj)
		var sets []string
		args := []any{sid}
		var cols []any
		for i, kv := range vals {
			if reviewColTypes[kv.K] == "" {
				return nil, fmt.Errorf("sightings has no column %q to put back", kv.K)
			}
			a, err := reviewArg(kv.K, kv.V, i+2)
			if err != nil {
				return nil, err
			}
			sets = append(sets, kv.K+"=$"+strconv.Itoa(i+2))
			args = append(args, a)
			cols = append(cols, kv.K)
		}
		var prevArg any
		if len(prev) > 0 {
			prevArg = pyDumpsC(prev, true)
		}
		n := len(vals)
		args = append(args, last.get("review"), prevArg)
		set := ""
		if len(sets) > 0 {
			set = strings.Join(sets, ", ") + ", "
		}
		if _, err := s.Pool.Exec(ctx, "UPDATE sightings SET "+set+"review=$"+strconv.Itoa(n+2)+", review_prev=$"+
			strconv.Itoa(n+3)+"::jsonb WHERE id=$1", args...); err != nil {
			return nil, err
		}
		if last.get("ai") != nil && s.rhTable(ctx) {
			if _, err := s.Pool.Exec(ctx, "UPDATE review_suggestions SET decided_at=NULL, decided_action=NULL, decided_fields=NULL WHERE sighting_id=$1", sid); err != nil {
				return nil, err
			}
		}
		if f, ok := last.get("fields").([]any); ok && len(f) > 0 {
			changed = f
		} else {
			changed = cols
			if changed == nil {
				changed = []any{}
			}
		}
	default:
		return nil, reviewBad("action must be ok, fix, drop, reopen or undo")
	}
	if decision != nil {
		if err := s.rhRecordDecision(ctx, sid, decision, now); err != nil {
			return nil, err
		}
	}
	has := func(names ...string) bool {
		for _, c := range changed {
			for _, n := range names {
				if c == n {
					return true
				}
			}
		}
		return false
	}
	rerun := []any{}
	add := func(x string) {
		for _, r := range rerun {
			if r == x {
				return
			}
		}
		rerun = append(rerun, x)
	}
	if has("location", "region", "country") {
		add("geocode")
	}
	if has("date", "time_of_day", "location", "region", "country", "year") {
		add("skycheck")
		add("events")
	}
	if action == "drop" || action == "reopen" {
		add("events")
	}
	after, err := s.reviewSighting(ctx, sid)
	if err != nil {
		return nil, err
	}
	var sv any
	if after != nil {
		sv = after
	}
	return grObj{{"sighting", sv}, {"changed", changed}, {"rerun", rerun}}, nil
}

// fxPages is repo.get_pages: the document's pages, or one page rebuilt from its chunks for documents
// imported before pages existed.
func (s *Server) fxPages(ctx context.Context, docID int64) ([]fxPage, error) {
	rows, err := s.Pool.Query(ctx, "SELECT idx, text FROM doc_pages WHERE document_id=$1 ORDER BY idx", docID)
	if err != nil {
		return nil, err
	}
	var pages []fxPage
	for rows.Next() {
		var p fxPage
		var t *string
		if err := rows.Scan(&p.Idx, &t); err != nil {
			rows.Close()
			return nil, err
		}
		p.Text = rdDeref(t)
		pages = append(pages, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(pages) > 0 {
		return pages, err
	}
	crows, err := s.Pool.Query(ctx, "SELECT content FROM chunks WHERE document_id=$1 ORDER BY idx", docID)
	if err != nil {
		return nil, err
	}
	var parts []string
	for crows.Next() {
		var c string
		if err := crows.Scan(&c); err != nil {
			crows.Close()
			return nil, err
		}
		parts = append(parts, c)
	}
	crows.Close()
	if len(parts) == 0 {
		return nil, crows.Err()
	}
	return []fxPage{{0, strings.Join(parts, "\n\n")}}, crows.Err()
}

// reviewActRoute is POST /review/s/<id>/act.
func (s *Server) reviewActRoute(w http.ResponseWriter, r *http.Request, sid int64) {
	if r.Method != http.MethodPost {
		fxMethodNotAllowed(w, "POST")
		return
	}
	data := fxJSONBody(r)
	if data == nil {
		nwBad(w, r, http.StatusBadRequest, "send JSON")
		return
	}
	action := ""
	if data.Has("action") {
		action = anPyStr(data.Get("action"))
	}
	res, err := s.reviewAct(r.Context(), sid, action, data.Get("fields"), anJtruthy(data.Get("ai")))
	var bad *reviewBadRequest
	if errors.As(err, &bad) {
		nwBad(w, r, http.StatusBadRequest, bad.msg)
		return
	}
	if err != nil {
		fxServerError(w, r, err)
		return
	}
	nwWriteJSON(w, r, http.StatusOK, res)
}
