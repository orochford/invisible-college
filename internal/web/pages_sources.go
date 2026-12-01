package web

// The News page's Sources tab: the page watches (the feeds table, `dixie watch`; internal/clijobs/watchnews.go and
// process.go), with their history (feed_checks, migration 0011). The same storage and commands as the shell:
// "Check now" queues the cli job `watch check NAME`, which downloads and imports new files and records the check
// (a check that imported files fires the trigger event "drop"). Also the area's default pack (internal/feedpack):
// which of its watches and feeds the area has, and adding the missing ones.
//
//   GET  /news/sources                 -> {sources: [...], pack: {...}|null}
//   POST /news/source                  {url, name?, every_hours?, types?, collection, import_existing?} -> {source}
//   POST /news/source/<id>             {name?, url?, every_hours?, types?, collection?, enabled?} -> {source}
//   POST /news/source/<id>/remove      -> {removed}
//   POST /news/source/<id>/check       -> {job}
//   GET  /news/source/<id>/history     -> {checks: [...]}
//   GET  /news/source/job/<job id>     -> the check job, as /news/job/<id> reports news jobs
//   POST /news/pack                    {part: "watches"|"feeds"} -> {text}; {part: "check"} -> {ok, text, list, error?}
//
// Writes go through the JSON-POST guard (token, this page's origin, application/json), as the Feeds tab's.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/feedpack"
	"dixie/internal/jobs"
	"dixie/internal/linkimport"
	"dixie/internal/news"
)

func (s *Server) registerSources() {
	s.Handle("/news/sources", http.HandlerFunc(s.sourcesList))
	s.Handle("/news/source", http.HandlerFunc(s.sourceAdd))
	s.Handle("/news/source/", http.HandlerFunc(s.sourceRoute))
	s.Handle("/news/pack", http.HandlerFunc(s.newsPack))
}

// sourceTypes are the file types a source can pick (clijobs.URLType), in the form's order.
var sourceTypes = linkimport.Types

// typesOf reads the types back from a source's match pattern ("" = every type).
func typesOf(match string) []string {
	if strings.TrimSpace(match) == "" {
		return append([]string{}, sourceTypes...)
	}
	rx, err := regexp.Compile("(?i)" + match)
	if err != nil {
		return []string{}
	}
	sample := map[string][]string{"pdf": {"pdf"}, "zip": {"zip"}, "docx": {"docx", "doc"}, "image": {"jpg", "png", "tif"},
		"video": {"mp4", "mov"}, "audio": {"mp3", "wav"}, "office": {"xlsx", "pptx", "epub"}, "text": {"txt", "csv"}}
	out := []string{}
	for _, t := range sourceTypes {
		for _, e := range sample[t] {
			if rx.MatchString("https://example.org/f/file." + e) {
				out = append(out, t)
				break
			}
		}
	}
	return out
}

// sourceTypesArg is the body's types: known names only; none given = the defaults.
func sourceTypesArg(v any) ([]string, bool) {
	l, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := []string{}
	for _, x := range l {
		t := nwStrOf(x)
		if contains(sourceTypes, t) && !contains(out, t) {
			out = append(out, t)
		}
	}
	return out, true
}

var sourceNameRx = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// sourceNameFor makes a watch name from a page address: "aaro-mil-uap-cases".
func sourceNameFor(u string) string {
	u = strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://")
	u = strings.TrimPrefix(u, "www.")
	n := strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(u), "-"), "-")
	if len(n) > 48 {
		n = strings.TrimRight(n[:48], "-")
	}
	if n == "" {
		n = "source"
	}
	return n
}

const sourceCols = `f.id, f.name, f.url, f.collection, coalesce(f.match, ''), coalesce(f.follow, ''), f.every_hours, f.enabled,
	f.last_checked, f.last_new, f.last_report, f.last_error, f.created_at, f.status, f.last_error_detail,
	(SELECT count(*) FROM feed_links l WHERE l.feed_id = f.id) AS links,
	(SELECT count(*) FROM feed_links l WHERE l.feed_id = f.id AND l.status = 'downloaded') AS found,
	(SELECT coalesce(sum(c.imported), 0) FROM feed_checks c WHERE c.feed_id = f.id) AS imported,
	(SELECT count(*) FROM feed_checks c WHERE c.feed_id = f.id) AS checks`

func (s *Server) sourceRows(ctx context.Context, where string, args ...any) ([]grObj, error) {
	rows, err := s.Pool.Query(ctx, "SELECT "+sourceCols+" FROM feeds f "+where+" ORDER BY lower(f.name)", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pending := feedpack.BaselinePending(ctx, s.Pool)
	out := []grObj{}
	now := time.Now()
	for rows.Next() {
		var id int64
		var name, u, coll, match, follow string
		var every float32
		var enabled bool
		var last *time.Time
		var lastNew *int32
		var report, lerr, ldetail *string
		var status string
		var created time.Time
		var links, found, imported, checks int64
		if err := rows.Scan(&id, &name, &u, &coll, &match, &follow, &every, &enabled, &last, &lastNew, &report, &lerr,
			&created, &status, &ldetail, &links, &found, &imported, &checks); err != nil {
			return nil, err
		}
		iso := func(t *time.Time) any {
			if t == nil {
				return nil
			}
			return t.UTC().Format(time.RFC3339)
		}
		var next any
		if enabled {
			n := now
			if last != nil {
				h := float64(every)
				if status == "blocked" { // the site refuses automated access: tried weekly (clijobs.watchEvery)
					h = max(h, 7*24)
				}
				n = last.Add(time.Duration(h * float64(time.Hour)))
			}
			next = n.UTC().Format(time.RFC3339)
		}
		var ln any
		if lastNew != nil {
			ln = int64(*lastNew)
		}
		out = append(out, grObj{{"id", id}, {"name", name}, {"url", u}, {"collection", coll}, {"match", match},
			{"types", typesOf(match)}, {"follow", follow}, {"every_hours", math.Round(float64(every)*100) / 100},
			{"enabled", enabled}, {"last_checked", iso(last)}, {"last_new", ln}, {"last_report", anSp(report)},
			{"last_error", anSp(lerr)}, {"created_at", created.UTC().Format(time.RFC3339)}, {"next_check", next},
			{"links_seen", links}, {"found", found}, {"imported", imported}, {"checks", checks},
			{"first_check_baseline", pending[name]}, {"status", status}, {"last_error_detail", anSp(ldetail)}})
	}
	return out, rows.Err()
}

// packInfo is the area's default pack: its watches and feeds, and which the area has.
func (s *Server) packInfo(ctx context.Context) (grObj, error) {
	p, st := feedpack.Current(s.Profile.Name)
	if p.Empty() {
		return nil, nil
	}
	names := map[string]bool{}
	urls := map[string]bool{}
	rows, err := s.Pool.Query(ctx, "SELECT name, url FROM feeds")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var n, u string
		rows.Scan(&n, &u)
		names[n], urls[u] = true, true
	}
	rows.Close()
	feedURLs := map[string]bool{}
	rows, err = s.Pool.Query(ctx, "SELECT url FROM rss_feeds") // a list address the app moved counts as had (news.MovedTo)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var u string
		rows.Scan(&u)
		feedURLs[u] = true
	}
	rows.Close()
	watches, feeds := []any{}, []any{}
	haveW, haveF := 0, 0
	for _, w := range p.Watches {
		have := names[w.Name] || urls[w.URL]
		if have {
			haveW++
		}
		watches = append(watches, grObj{{"name", w.Name}, {"url", w.URL}, {"collection", w.Collection},
			{"every_hours", w.EveryHours}, {"have", have}})
	}
	for _, f := range p.Feeds {
		have := feedURLs[f.URL] || feedURLs[news.MovedTo(ctx, s.Pool, f.URL)]
		if have {
			haveF++
		}
		feeds = append(feeds, grObj{{"title", f.Title}, {"url", f.URL}, {"folder", f.Folder}, {"have", have}})
	}
	dropped := []any{}
	for _, d := range feedpack.Dropped(ctx, s.Pool, p) {
		dropped = append(dropped, grObj{{"kind", d.Kind}, {"name", d.Name}, {"url", d.URL}})
	}
	return grObj{{"id", p.ID}, {"title", p.Title}, {"description", p.Description}, {"summary", p.Summary()},
		{"watches", watches}, {"feeds", feeds}, {"have_watches", int64(haveW)}, {"have_feeds", int64(haveF)},
		{"dropped", dropped}, {"list", listStatus(st)}}, nil
}

// listStatus is where the recommended list comes from, for the Sources tab's line.
func listStatus(st feedpack.Status) grObj {
	var checked any
	if !st.Checked.IsZero() {
		checked = st.Checked.UTC().Format(time.RFC3339)
	}
	return grObj{{"line", st.Line()}, {"remote", st.Remote}, {"version", int64(st.Version)}, {"updated", st.Updated},
		{"checked", checked}, {"off", st.Off}, {"problem", st.Problem}, {"bad_signature", st.BadSignature}}
}

// checkList is the Sources tab's "Check now": fetch the area's recommended list, then bring the area up to it
// when it took the pack.
func (s *Server) checkList(ctx context.Context) (string, feedpack.Status, error) {
	area := s.Profile.Name
	st, _, err := feedpack.Fetch(ctx, area, feedpack.SourceURL(), nil)
	if err != nil && !errors.Is(err, feedpack.ErrOff) {
		return "", st, err
	}
	p, st := feedpack.Current(area)
	text := st.Line()
	if p.Empty() {
		return text, st, nil
	}
	res, taken, serr := feedpack.Sync(ctx, s.Pool, p)
	if serr != nil {
		return "", st, serr
	}
	if taken && len(res.Changes) > 0 {
		text += " Applied: " + res.String() + "."
		homeCache.Delete(s)
	}
	return text, st, nil
}

func (s *Server) sourcesList(w http.ResponseWriter, r *http.Request) {
	if !newsIsGet(r) {
		stNoMethod(w)
		return
	}
	ctx := r.Context()
	list, err := s.sourceRows(ctx, "")
	if err != nil {
		anServerErr(w, err)
		return
	}
	pack, err := s.packInfo(ctx)
	if err != nil {
		anServerErr(w, err)
		return
	}
	out := make([]any, len(list))
	for i, o := range list {
		out[i] = o
	}
	var pk any
	if pack != nil {
		pk = pack
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"sources", out}, {"pack", pk}, {"types", sourceTypes},
		{"default_types", linkimport.DefaultTypes}})
}

// sourceFields reads and checks what the add and edit forms send. add: every field is required or defaulted.
type sourceIn struct {
	name, url, coll *string
	every           *float64
	types           []string
	typesSet        bool
	enabled         *bool
}

func (s *Server) sourceInput(ctx context.Context, data *anObj, add bool) (sourceIn, string) {
	var in sourceIn
	str := func(k string, limit int) *string {
		if !add && !data.Has(k) {
			return nil
		}
		v := anCut(nwStrip(data.Get(k)), limit)
		return &v
	}
	in.url = str("url", 2000)
	if in.url != nil {
		if *in.url == "" {
			return in, "give the address of the page to watch"
		}
		if why := newsPublicURL(ctx, *in.url); why != "" {
			return in, why
		}
	}
	in.name = str("name", 64)
	if in.name != nil {
		if *in.name == "" && add {
			n := sourceNameFor(*in.url)
			in.name = &n
		}
		*in.name = strings.ToLower(*in.name)
		if !sourceNameRx.MatchString(*in.name) {
			return in, "the name is a short lower-case word: letters, digits, dots, dashes (e.g. pursue)"
		}
	}
	in.coll = str("collection", 120)
	if in.coll != nil && *in.coll == "" {
		if add {
			c := "Watched: " + *in.name
			in.coll = &c
		} else {
			return in, "give the collection its files go into"
		}
	}
	if add || data.Has("every_hours") {
		e := 24.0
		if v := data.Get("every_hours"); anJtruthy(v) {
			f, err := strconv.ParseFloat(nwStrOf(v), 64)
			if err != nil || math.IsNaN(f) {
				return in, "every_hours must be a number"
			}
			e = f
		}
		e = math.Max(1, math.Min(720, e))
		in.every = &e
	}
	if t, ok := sourceTypesArg(data.Get("types")); ok {
		if len(t) == 0 {
			return in, "pick at least one file type"
		}
		in.types, in.typesSet = t, true
	} else if add {
		in.types, in.typesSet = linkimport.DefaultTypes, true
	}
	if data.Has("enabled") {
		b := anJtruthy(data.Get("enabled"))
		in.enabled = &b
	}
	return in, ""
}

// AddSource adds a page watch (the Sources tab's form, the Add page's "Also watch this page"): its first check
// only records the links the page has (a baseline) unless importExisting. ok=false: the name is taken.
func (s *Server) AddSource(ctx context.Context, name, u, coll string, every float64, types []string, importExisting bool) (int64, bool, error) {
	var match any
	if m := linkimport.TypesMatch(types); m != "" {
		match = m
	}
	var id int64
	err := s.Pool.QueryRow(ctx, `INSERT INTO feeds(name, url, collection, match, every_hours) VALUES($1,$2,$3,$4,$5)
		ON CONFLICT (name) DO NOTHING RETURNING id`, name, u, coll, match, every).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if !importExisting {
		if err := feedpack.MarkBaseline(ctx, s.Pool, name); err != nil {
			return id, true, err
		}
	}
	return id, true, nil
}

func (s *Server) sourceAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		stNoMethod(w)
		return
	}
	data := s.jsonPost(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, newsGuardMsg)
		return
	}
	ctx := r.Context()
	in, why := s.sourceInput(ctx, data, true)
	if why != "" {
		nwBad(w, r, http.StatusBadRequest, why)
		return
	}
	id, ok, err := s.AddSource(ctx, *in.name, *in.url, *in.coll, *in.every, in.types, anJtruthy(data.Get("import_existing")))
	if err != nil {
		anServerErr(w, err)
		return
	}
	if !ok {
		nwBad(w, r, http.StatusConflict, "there is a source named "+*in.name+" already: give this one another name")
		return
	}
	rows, err := s.sourceRows(ctx, "WHERE f.id=$1", id)
	if err != nil || len(rows) == 0 {
		anServerErr(w, fmt.Errorf("the new source: %v", err))
		return
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", true}, {"source", rows[0]}})
}

// sourceRoute is /news/source/<id>[/remove|/check|/history] and /news/source/job/<job id>.
func (s *Server) sourceRoute(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/news/source/")
	if jid, ok := strings.CutPrefix(rest, "job/"); ok {
		s.sourceJob(w, r, jid)
		return
	}
	seg, act, _ := strings.Cut(rest, "/")
	id, ok := pyDigits(seg)
	if !ok || id > 1<<31-1 || !(act == "" || act == "remove" || act == "check" || act == "history") {
		stNotFound(w)
		return
	}
	ctx := r.Context()
	if act == "history" {
		if !newsIsGet(r) {
			stNoMethod(w)
			return
		}
		s.sourceHistory(w, r, id)
		return
	}
	if r.Method != http.MethodPost {
		stNoMethod(w)
		return
	}
	data := s.jsonPost(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, newsGuardMsg)
		return
	}
	var name string
	if err := s.Pool.QueryRow(ctx, "SELECT name FROM feeds WHERE id=$1", id).Scan(&name); errors.Is(err, pgx.ErrNoRows) {
		nwBad(w, r, http.StatusNotFound, "no such source")
		return
	} else if err != nil {
		anServerErr(w, err)
		return
	}
	switch act {
	case "remove":
		tag, err := s.Pool.Exec(ctx, "DELETE FROM feeds WHERE id=$1", id)
		if err != nil {
			anServerErr(w, err)
			return
		}
		feedpack.BaselineDone(ctx, s.Pool, name)
		nwWriteJSON(w, r, http.StatusOK, grObj{{"removed", tag.RowsAffected() == 1}})
	case "check":
		jid, err := s.queue().EnqueueOpts(ctx, "cli", map[string]any{"argv": []string{"watch", "check", name}}, "web",
			jobs.Opts{MaxAttempts: 1})
		if err != nil {
			anServerErr(w, err)
			return
		}
		nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", true}, {"job", jid},
			{"text", fmt.Sprintf("check of %s queued as job %d", name, jid)}})
	default:
		s.sourceEdit(w, r, id, name, data)
	}
}

func (s *Server) sourceEdit(w http.ResponseWriter, r *http.Request, id int64, oldName string, data *anObj) {
	ctx := r.Context()
	in, why := s.sourceInput(ctx, data, false)
	if why != "" {
		nwBad(w, r, http.StatusBadRequest, why)
		return
	}
	var cols []string
	var vals []any
	set := func(k string, v any) { cols = append(cols, k); vals = append(vals, v) }
	if in.name != nil && *in.name != oldName {
		var n int
		s.Pool.QueryRow(ctx, "SELECT count(*) FROM feeds WHERE name=$1", *in.name).Scan(&n)
		if n > 0 {
			nwBad(w, r, http.StatusConflict, "there is a source named "+*in.name+" already")
			return
		}
		set("name", *in.name)
	}
	if in.url != nil {
		set("url", *in.url)
		set("status", "") // a new address: whatever blocked the old one is not known of it
	}
	if in.coll != nil {
		set("collection", *in.coll)
	}
	if in.every != nil {
		set("every_hours", *in.every)
	}
	if in.typesSet {
		var m any
		if x := linkimport.TypesMatch(in.types); x != "" {
			m = x
		}
		set("match", m)
	}
	if in.enabled != nil {
		set("enabled", *in.enabled)
	}
	if len(cols) > 0 {
		parts := make([]string, len(cols))
		for i, c := range cols {
			parts[i] = fmt.Sprintf("%s=$%d", c, i+2)
		}
		if _, err := s.Pool.Exec(ctx, "UPDATE feeds SET "+strings.Join(parts, ", ")+" WHERE id=$1", append([]any{id}, vals...)...); err != nil {
			anServerErr(w, err)
			return
		}
		if in.name != nil && *in.name != oldName && feedpack.BaselinePending(ctx, s.Pool)[oldName] { // keep its baseline
			feedpack.BaselineDone(ctx, s.Pool, oldName)
			feedpack.MarkBaseline(ctx, s.Pool, *in.name)
		}
	}
	rows, err := s.sourceRows(ctx, "WHERE f.id=$1", id)
	if err != nil || len(rows) == 0 {
		anServerErr(w, fmt.Errorf("the source: %v", err))
		return
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", true}, {"source", rows[0]}})
}

// sourceHistory is the source's checks, newest first (at most 100), with the documents each imported.
func (s *Server) sourceHistory(w http.ResponseWriter, r *http.Request, id int64) {
	ctx := r.Context()
	rows, err := s.Pool.Query(ctx, `SELECT c.id, c.checked_at, c.links, c.new_links, c.downloaded, c.failed, c.imported,
		c.baseline, coalesce(c.report, ''), coalesce(c.error, ''), coalesce(c.error_detail, ''),
		coalesce((SELECT json_agg(json_build_object('id', d.id, 'title', d.title) ORDER BY d.id) FROM documents d
			WHERE d.id = ANY(c.document_ids)), '[]'::json)::text,
		cardinality(c.document_ids)
		FROM feed_checks c WHERE c.feed_id=$1 ORDER BY c.id DESC LIMIT 100`, id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	defer rows.Close()
	out := []any{}
	for rows.Next() {
		var cid int64
		var at time.Time
		var links, newLinks, down, failed, imported, ndocs int32
		var baseline bool
		var report, cerr, cdetail, docs string
		if err := rows.Scan(&cid, &at, &links, &newLinks, &down, &failed, &imported, &baseline, &report, &cerr, &cdetail, &docs, &ndocs); err != nil {
			anServerErr(w, err)
			return
		}
		out = append(out, grObj{{"id", cid}, {"at", at.UTC().Format(time.RFC3339)}, {"links", int64(links)},
			{"new_links", int64(newLinks)}, {"downloaded", int64(down)}, {"failed", int64(failed)}, {"imported", int64(imported)},
			{"baseline", baseline}, {"report", report}, {"error", cerr}, {"error_detail", cdetail}, {"docs", anToGr(anJparse([]byte(docs)))},
			{"docs_gone", int64(ndocs) - int64(len(anJlist(anJparse([]byte(docs)))))}})
	}
	if err := rows.Err(); err != nil {
		anServerErr(w, err)
		return
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"checks", out}})
}

// sourceJob reports a check job (a cli job running `watch`).
func (s *Server) sourceJob(w http.ResponseWriter, r *http.Request, seg string) {
	id, ok := pyPathInt(seg)
	if !ok {
		stNotFound(w)
		return
	}
	if !newsIsGet(r) {
		stNoMethod(w)
		return
	}
	ctx := r.Context()
	var first string
	if err := s.Pool.QueryRow(ctx, "SELECT coalesce(args->'argv'->>0, '') FROM jobs WHERE id=$1 AND kind='cli'", id).Scan(&first); err != nil || first != "watch" {
		nwBad(w, r, http.StatusNotFound, "no such job")
		return
	}
	o, err := s.jobObj(ctx, id, []string{"cli"})
	if err != nil {
		anServerErr(w, err)
		return
	}
	nwWriteJSON(w, r, http.StatusOK, o)
}

// newsPack is GET (the pack, as in /news/sources) and POST {part: watches|feeds}: add the pack's missing ones.
func (s *Server) newsPack(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if newsIsGet(r) {
		pack, err := s.packInfo(ctx)
		if err != nil {
			anServerErr(w, err)
			return
		}
		if pack == nil {
			nwWriteJSON(w, r, http.StatusOK, grObj{{"pack", nil}})
			return
		}
		nwWriteJSON(w, r, http.StatusOK, grObj{{"pack", pack}})
		return
	}
	if r.Method != http.MethodPost {
		stNoMethod(w)
		return
	}
	data := s.jsonPost(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, newsGuardMsg)
		return
	}
	if nwStrOf(data.Get("part")) == "check" {
		text, st, err := s.checkList(ctx)
		if err != nil { // a failed check (a bad signature included) is shown, and the list in use stays
			nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", false}, {"error", err.Error()}, {"text", st.Line()}, {"list", listStatus(st)}})
			return
		}
		nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", true}, {"text", text}, {"list", listStatus(st)}})
		return
	}
	p := feedpack.For(s.Profile.Name)
	if p.Empty() {
		nwBad(w, r, http.StatusNotFound, "no default sources for this research area")
		return
	}
	var res feedpack.Result
	var err error
	switch nwStrOf(data.Get("part")) {
	case "watches":
		res, err = feedpack.ApplyWatches(ctx, s.Pool, p)
	case "feeds":
		res, err = feedpack.ApplyFeeds(ctx, s.Pool, p)
	default:
		nwBad(w, r, http.StatusBadRequest, "part is watches or feeds")
		return
	}
	if err != nil {
		anServerErr(w, err)
		return
	}
	homeCache.Delete(s)
	nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", true}, {"text", res.String()}, {"feeds", int64(res.Feeds)},
		{"watches", int64(res.Watches)}})
}
