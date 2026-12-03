package web

// The Chronicle (/chronicle): a dated record of what happened, per scope (internal/chronicle). The page is one
// shell (webassets/chronicle.html) that reads JSON:
//
//	GET  /chronicle/scopes.json                     the scopes, with their counts
//	GET  /chronicle/data.json?scope=&from=&to=&type=&sig=&q=   the state paragraph and the events for the timeline and the buckets
//	GET  /chronicle/context.json?scope=&since=      the context block the chat agent's chronicle tool gives
//	GET  /chronicle/status.json?scope=&days=        the model, the hourly pass, the recent runs and jobs, what "Generate now" would cost
//	GET  /chronicle/pick.json?kind=entity|dossier&q= candidates for a new scope
//	POST /chronicle/scopes   do=add kind ref label terms | do=delete id
//	POST /chronicle/event    id do=pin|unpin|delete
//	POST /chronicle/generate scope days            queue `chronicle generate` (a cli job)

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"dixie/internal/analyses"
	"dixie/internal/chronicle"
	"dixie/internal/dossierchat"
	"dixie/internal/modelcheck"
	"dixie/internal/profile"
	"dixie/webassets"
)

func (s *Server) registerChronicle() {
	s.Handle("/chronicle", http.HandlerFunc(s.chroniclePage))
	s.Handle("/chronicle/", http.HandlerFunc(s.chronicleAPI))
}

func (s *Server) chOptions() chronicle.Options {
	f := s.Profile.Features
	return chronicle.Options{Sightings: f.Has(profile.Sightings), Flaps: f.Has(profile.Sightings) && f.Has(profile.UAPStats),
		Workspace: s.Profile.Workspace}
}

func (s *Server) chroniclePage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	ctx, t := r.Context(), r.URL.Query().Get("t")
	if !chronicle.Available(ctx, s.Pool) {
		s.Page(w, r, "Chronicle", "Chronicle", "chronicle", "", `<main class="sys">`+head("Chronicle",
			"A dated record of what happened, built every day from the news, new documents and new reports.", "")+
			`<div class="card"><b>Not set up yet.</b> The database needs its update for the Chronicle (migration 0020). `+
			`Restart Invisible College and this page fills in.</div></main>`)
		return
	}
	back := ""
	if a := analyses.Get("chronicle-backfill"); a != nil && a.On(s.Profile.Features) {
		est := ""
		if area, err := chronicle.AreaScope(ctx, s.Pool); err == nil {
			o := s.chOptions()
			if plan, err := chronicle.Estimate(ctx, s.Pool, area, o, chronicle.BackfillOptions{}, time.Now()); err == nil {
				switch {
				case plan.Periods == 0 && plan.Done > 0:
					est = fmt.Sprintf("All %d past periods with data are built.", plan.Done)
				case plan.Periods == 0:
					est = "The library has no dated reports, incidents, documents or news to build the past from yet."
				default:
					est = fmt.Sprintf("%d past period(s) to build (%s back to %s): about %d model call(s) in all; one run makes at most %d.",
						plan.Periods, plan.To, plan.From, plan.ModelCalls, plan.ThisRun)
					if plan.CountsOnly > 0 {
						est += fmt.Sprintf(" %d of them have counts, spikes and flaps already (built without a model); a model adds their summaries.", plan.CountsOnly)
					}
					if p := a.ModelState(ctx, s.Pool); p != "" {
						est += " No model is ready, so a run writes counts, spikes and flaps only."
					}
				}
			}
		}
		back = `<p class="note">` + H(est) + `</p><p class="note">` + H(s.anModelNote(ctx, a)) + `</p><p>` +
			s.anButton(ctx, t, a, "/chronicle", "Build the past") + ` ` + s.anRunStatus(ctx, t, a) + `</p>`
	}
	sight := "0"
	if s.chOptions().Sightings {
		sight = "1"
	}
	body := strings.NewReplacer("__T__", H(t), "__TJS__", jsStr(t), "__BACKFILL__", back, "__FLASH__", flashHTML(r),
		"__SIGHTINGS__", sight, "__MAXDAYS__", strconv.Itoa(chronicle.MaxGenerateDays)).Replace(webassets.Get("chronicle.html"))
	s.Page(w, r, "Chronicle", "Chronicle", "chronicle", "", body)
}

func chJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(grDumps(v)))
}

func chErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	w.Write([]byte(grDumps(map[string]any{"error": msg})))
}

func chInt(v string, def int64) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return def
	}
	return n
}

func (s *Server) chronicleAPI(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rest := strings.TrimPrefix(r.URL.Path, "/chronicle/")
	if !chronicle.Available(ctx, s.Pool) {
		chErr(w, http.StatusServiceUnavailable, "The Chronicle is not set up yet: the database needs migration 0020 (restart the app).")
		return
	}
	if r.Method == http.MethodPost {
		if !postGuard(s, w, r) {
			return
		}
		switch rest {
		case "scopes":
			s.chScopesPost(w, r)
		case "event":
			s.chEventPost(w, r)
		case "generate":
			s.chGenerate(w, r)
		default:
			http.NotFound(w, r)
		}
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	switch rest {
	case "scopes.json":
		s.chScopes(w, r)
	case "data.json":
		s.chData(w, r)
	case "context.json":
		sc := s.chScope(w, r)
		if sc == nil {
			return
		}
		sc.Resolve(ctx, s.Pool, s.Profile.Workspace)
		txt, err := chronicle.Context(ctx, s.Pool, sc, r.URL.Query().Get("since"), 8000)
		if err != nil {
			chErr(w, 500, err.Error())
			return
		}
		chJSON(w, map[string]any{"scope": sc.ID, "context": txt})
	case "status.json":
		s.chStatus(w, r)
	case "pick.json":
		s.chPick(w, r)
	default:
		http.NotFound(w, r)
	}
}

// chScope is the ?scope= scope (default: the whole area); nil after an error was written.
func (s *Server) chScope(w http.ResponseWriter, r *http.Request) *chronicle.Scope {
	ctx := r.Context()
	id := chInt(r.URL.Query().Get("scope"), 0)
	if id <= 0 {
		id = chInt(r.PostFormValue("scope"), 0)
	}
	var sc *chronicle.Scope
	var err error
	if id > 0 {
		sc, err = chronicle.GetScope(ctx, s.Pool, id)
	} else {
		sc, err = chronicle.AreaScope(ctx, s.Pool)
	}
	if err != nil {
		chErr(w, 500, err.Error())
		return nil
	}
	if sc == nil {
		chErr(w, 404, "no such scope")
		return nil
	}
	return sc
}

func (s *Server) chScopes(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, err := chronicle.AreaScope(ctx, s.Pool); err != nil {
		chErr(w, 500, err.Error())
		return
	}
	scopes, err := chronicle.Scopes(ctx, s.Pool)
	if err != nil {
		chErr(w, 500, err.Error())
		return
	}
	type row struct {
		*chronicle.Scope
		Events int    `json:"n_events"`
		Latest string `json:"latest"`
	}
	counts := map[int64][2]any{}
	rows, err := s.Pool.Query(ctx, "SELECT scope_id, count(*), coalesce(max(event_date)::text, '') FROM chronicle_events WHERE NOT hidden GROUP BY 1")
	if err == nil {
		for rows.Next() {
			var id int64
			var n int
			var latest string
			if rows.Scan(&id, &n, &latest) == nil {
				counts[id] = [2]any{n, latest}
			}
		}
		rows.Close()
	}
	var out []row
	for _, sc := range scopes {
		rw := row{Scope: sc}
		if c, ok := counts[sc.ID]; ok {
			rw.Events, rw.Latest = c[0].(int), c[1].(string)
		}
		if rw.Terms == nil {
			rw.Terms = []string{}
		}
		out = append(out, rw)
	}
	chJSON(w, map[string]any{"scopes": out, "kinds": chronicle.Kinds})
}

// chHref is where an evidence item opens (without the token; the page adds it). External news links stay as they are.
func chHref(e chronicle.Evidence) string {
	page := func(p *int) string {
		if p == nil {
			return ""
		}
		return "p=" + strconv.Itoa(*p)
	}
	switch e.Kind {
	case "news":
		return e.URL
	case "doc":
		if pg := page(e.Page); pg != "" {
			return fmt.Sprintf("/doc/%d?%s", e.ID, pg)
		}
		return fmt.Sprintf("/doc/%d", e.ID)
	case "report":
		if e.Doc > 0 {
			q := []string{}
			if pg := page(e.Page); pg != "" {
				q = append(q, pg)
			}
			q = append(q, "s="+strconv.FormatInt(e.ID, 10))
			return fmt.Sprintf("/doc/%d?%s", e.Doc, strings.Join(q, "&"))
		}
		return fmt.Sprintf("/atlas?s=%d", e.ID)
	case "incident":
		if e.Doc > 0 { // the incident's first report
			return fmt.Sprintf("/incident?s=%d", e.Doc)
		}
		return "/trends"
	case "flap":
		return fmt.Sprintf("/flaps/%d", e.ID)
	case "claim":
		return fmt.Sprintf("/claims/%d", e.ID)
	case "dispute":
		return fmt.Sprintf("/disputes/%d", e.ID)
	}
	return ""
}

type chEvidence struct {
	chronicle.Evidence
	Href string `json:"href"`
}

type chEvent struct {
	*chronicle.Event
	Evidence []chEvidence `json:"evidence"`
}

func chEvents(es []*chronicle.Event) []chEvent {
	out := make([]chEvent, 0, len(es))
	for _, e := range es {
		ce := chEvent{Event: e, Evidence: make([]chEvidence, 0, len(e.Evidence))}
		for _, v := range e.Evidence {
			ce.Evidence = append(ce.Evidence, chEvidence{Evidence: v, Href: chHref(v)})
		}
		out = append(out, ce)
	}
	return out
}

func chList(v string) []string {
	var out []string
	for _, x := range strings.Split(v, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

func chDate(v string) string {
	v = strings.TrimSpace(v)
	if len(v) == 4 {
		v += "-01-01"
	} else if len(v) == 7 {
		v += "-01"
	}
	if _, err := time.Parse(time.DateOnly, v); err != nil {
		return ""
	}
	return v
}

func (s *Server) chData(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sc := s.chScope(w, r)
	if sc == nil {
		return
	}
	qp := r.URL.Query()
	f := chronicle.Filter{Types: chList(qp.Get("type")), Significance: chList(qp.Get("sig")), From: chDate(qp.Get("from")),
		To: chDate(qp.Get("to")), Query: qp.Get("q"), IncludeStale: true, Limit: 3000}
	all, total, err := chronicle.Events(ctx, s.Pool, sc.ID, f)
	if err != nil {
		chErr(w, 500, err.Error())
		return
	}
	st, err := chronicle.GetState(ctx, s.Pool, sc.ID)
	if err != nil {
		chErr(w, 500, err.Error())
		return
	}
	chJSON(w, map[string]any{"scope": sc, "state": st, "events": chEvents(all), "total": total, "shown": len(all)})
}

func (s *Server) chStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sc := s.chScope(w, r)
	if sc == nil {
		return
	}
	label, problem := modelcheck.State(ctx, s.Pool, chronicle.Role, "")
	var sw string
	s.Pool.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", chronicle.SwitchKey).Scan(&sw)
	days := int(chInt(r.URL.Query().Get("days"), 7))
	out := map[string]any{
		"model":    map[string]any{"label": label, "problem": problem, "role": strings.TrimPrefix(chronicle.Role, "role:")},
		"schedule": sw != "off", "daily_after_hour": chronicle.DailyAfterHour,
		"generate": map[string]any{"days": days, "model_calls": chronicle.GenerateEstimate(ctx, s.Pool, sc, days, time.Now())},
	}
	if problem != "" {
		out["generate"].(map[string]any)["model_calls"] = 0
	}
	type run struct {
		Scope   string  `json:"scope"`
		Type    string  `json:"run_type"`
		Date    string  `json:"run_date"`
		Status  string  `json:"status"`
		Items   int     `json:"items"`
		Created int     `json:"created"`
		Deduped int     `json:"deduped"`
		Model   string  `json:"model"`
		Note    string  `json:"note"`
		At      string  `json:"at"`
		Seconds float64 `json:"seconds"`
	}
	var runs []run
	rows, err := s.Pool.Query(ctx, `SELECT sc.label, r.run_type, r.run_date::text, r.status, r.items, r.created, r.deduped, coalesce(r.model,''),
		coalesce(r.note,''), to_char(r.created_at, 'YYYY-MM-DD HH24:MI'), coalesce(r.seconds, 0)::float8
		FROM chronicle_runs r JOIN chronicle_scopes sc ON sc.id = r.scope_id ORDER BY r.created_at DESC, r.id DESC LIMIT 25`)
	if err == nil {
		for rows.Next() {
			var x run
			if rows.Scan(&x.Scope, &x.Type, &x.Date, &x.Status, &x.Items, &x.Created, &x.Deduped, &x.Model, &x.Note, &x.At, &x.Seconds) == nil {
				runs = append(runs, x)
			}
		}
		rows.Close()
	}
	out["runs"] = runs
	type job struct {
		ID       int64  `json:"id"`
		Kind     string `json:"kind"`
		Status   string `json:"status"`
		Summary  string `json:"summary"`
		Progress string `json:"progress"`
		Error    string `json:"error"`
		At       string `json:"at"`
	}
	var jl []job
	rows, err = s.Pool.Query(ctx, `SELECT id, CASE WHEN kind='cli' THEN coalesce(args->'argv'->>1, 'chronicle') ELSE 'hourly pass' END, status,
		coalesce(result->>'summary',''), coalesce(progress->'lines'->>-1, ''), coalesce(error,''), to_char(created_at, 'YYYY-MM-DD HH24:MI')
		FROM jobs WHERE kind='chronicle.cycle' OR (kind='cli' AND args->'argv'->>0 = 'chronicle') ORDER BY id DESC LIMIT 6`)
	if err == nil {
		for rows.Next() {
			var x job
			if rows.Scan(&x.ID, &x.Kind, &x.Status, &x.Summary, &x.Progress, &x.Error, &x.At) == nil {
				x.Summary, x.Error = clipText(x.Summary, 300), clipText(x.Error, 300)
				jl = append(jl, x)
			}
		}
		rows.Close()
	}
	out["jobs"] = jl
	counts := map[string]int{}
	rows, err = s.Pool.Query(ctx, "SELECT granularity, count(*) FROM chronicle_events WHERE scope_id=$1 AND NOT hidden GROUP BY 1", sc.ID)
	if err == nil {
		for rows.Next() {
			var g string
			var n int
			if rows.Scan(&g, &n) == nil {
				counts[g] = n
			}
		}
		rows.Close()
	}
	out["counts"] = counts
	chJSON(w, out)
}

func (s *Server) chPick(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	type cand struct {
		Ref   string `json:"ref"`
		Label string `json:"label"`
		Note  string `json:"note"`
	}
	var out []cand
	switch r.URL.Query().Get("kind") {
	case "entity":
		if len([]rune(q)) < 2 {
			break
		}
		rows, err := s.Pool.Query(ctx, `SELECT id, name, coalesce(type,'') FROM entities
			WHERE name ILIKE $1 OR EXISTS (SELECT 1 FROM unnest(aliases) a WHERE a ILIKE $1)
			ORDER BY lower(name) = lower($2) DESC, type IN ('program','org','event') DESC, length(name), id LIMIT 12`,
			"%"+strings.NewReplacer("%", "", "_", "").Replace(q)+"%", q)
		if err != nil {
			chErr(w, 500, err.Error())
			return
		}
		for rows.Next() {
			var id int64
			var name, typ string
			if rows.Scan(&id, &name, &typ) == nil {
				out = append(out, cand{Ref: strconv.FormatInt(id, 10), Label: name, Note: typ})
			}
		}
		rows.Close()
	case "dossier":
		for _, d := range dossierchat.Find(s.Profile.Workspace, q, 15) {
			out = append(out, cand{Ref: d.Slug, Label: d.Label, Note: d.Made})
		}
	}
	chJSON(w, map[string]any{"candidates": out})
}

func (s *Server) chScopesPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := r.PostForm
	switch f.Get("do") {
	case "add":
		id, err := chronicle.AddScope(ctx, s.Pool, s.Profile.Workspace, f.Get("kind"), f.Get("ref"), f.Get("label"),
			chronicle.SplitTerms(f.Get("terms")), "you")
		var se *chronicle.ErrScope
		if errors.As(err, &se) {
			chErr(w, 400, se.Msg)
			return
		}
		if err != nil {
			chErr(w, 500, err.Error())
			return
		}
		chJSON(w, map[string]any{"id": id})
	case "delete":
		if err := chronicle.DeleteScope(ctx, s.Pool, chInt(f.Get("id"), 0)); err != nil {
			chErr(w, 400, err.Error())
			return
		}
		chJSON(w, map[string]any{"ok": true})
	default:
		chErr(w, 400, "unknown action")
	}
}

func (s *Server) chEventPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chInt(r.PostForm.Get("id"), 0)
	e, err := chronicle.GetEvent(ctx, s.Pool, id)
	if err != nil {
		chErr(w, 500, err.Error())
		return
	}
	if e == nil {
		chErr(w, 404, "no such event")
		return
	}
	switch r.PostForm.Get("do") {
	case "pin", "unpin":
		err = chronicle.SetPinned(ctx, s.Pool, id, r.PostForm.Get("do") == "pin")
	case "delete":
		err = chronicle.Hide(ctx, s.Pool, id)
	default:
		chErr(w, 400, "unknown action")
		return
	}
	if err != nil {
		chErr(w, 500, err.Error())
		return
	}
	chJSON(w, map[string]any{"ok": true})
}

func (s *Server) chGenerate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sc := s.chScope(w, r)
	if sc == nil {
		return
	}
	days := min(max(int(chInt(r.PostForm.Get("days"), 1)), 1), chronicle.MaxGenerateDays)
	var running int64
	err := s.Pool.QueryRow(ctx, `SELECT id FROM jobs WHERE kind='cli' AND status IN ('queued','running')
		AND args->'argv'->>0 = 'chronicle' AND args->'argv'->>1 = 'generate' ORDER BY id LIMIT 1`).Scan(&running)
	if err == nil && running > 0 {
		chJSON(w, map[string]any{"job": running, "already": true})
		return
	}
	argv := []string{"chronicle", "generate", "--scope", strconv.FormatInt(sc.ID, 10), "--days", strconv.Itoa(days)}
	id, err := analyses.QueueArgv(ctx, s.Pool, argv, "web")
	if err != nil {
		chErr(w, 500, err.Error())
		return
	}
	chJSON(w, map[string]any{"job": id})
}
