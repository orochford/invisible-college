package clijobs

// What runs after an import: the processing chain (feeds.run_chain, cli job_process: graph, sightings, places,
// sky checks, report families, events for a collection's documents that haven't had them), feed checks
// (feeds.check / check_feed / process_collection: `watch check`, `watch add --baseline`) and `fetch --import`.
//
// Feature modules: a research area without the sightings module (Scriptorium) gets the graph only (no sighting
// extraction, places, sky checks, families or events); without the sky module, no sky checks. Placing new
// reports in the report families (families.assign_new) needs the saved scikit-learn model, so it is queued as a
// Python job (`families --assign`) and waited for.

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func init() {
	register(&Command{
		Name: "process",
		Opts: []Opt{Str("--collection", nil).S("-c")},
		Run:  runProcess,
	})
}

func runProcess(ctx context.Context, env *Env, a Args) (any, error) {
	if !a.Has("collection") {
		return nil, errText(&ArgError{"dixie process", "the following arguments are required: --collection/-c"})
	}
	coll := a.Str("collection")
	out, err := env.runChain(ctx, coll, env.Say)
	if err != nil {
		return nil, err
	}
	env.Say("processed " + coll + ": " + strings.Join(out, "; "))
	list := make([]any, len(out))
	for i, s := range out {
		list[i] = s
	}
	return list, nil
}

// quiet is the env with its output going to say (nil: nowhere), as Python passes progress=None or a prefixing
// callback to the steps.
func (e *Env) quiet(say func(string)) *Env {
	q := *e
	q.say = say
	return &q
}

// familiesWait is how long the chain waits for the Python job that places new reports in families.
var familiesWait = 5 * time.Minute

// assignFamilies is families.assign_new as the chain calls it: with no saved family model there is nothing to
// place (Python: {"assigned": 0, "note": ...}); otherwise a `families --assign` job for the Python runner,
// waited for. Returns the chain's line.
func (e *Env) assignFamilies(ctx context.Context) string {
	n, msg := e.placeFamilies(ctx)
	if n == nil {
		return msg
	}
	return fmt.Sprintf("%d placed in report families", *n)
}

// placeFamilies is families.assign_new(repo)["assigned"] (nil and the chain's line when it failed or is still
// running).
func (e *Env) placeFamilies(ctx context.Context) (*int, string) {
	zero := 0
	var run *int64
	err := e.Pool.QueryRow(ctx, "SELECT CASE WHEN to_regclass('report_family_runs') IS NULL THEN NULL "+
		"ELSE (SELECT max(id) FROM report_family_runs) END").Scan(&run)
	if err != nil {
		return nil, "report families: " + pyExcText(err)
	}
	if run == nil {
		return &zero, ""
	}
	js, _ := json.Marshal(map[string]any{"argv": []string{"families", "--assign"}})
	var id int64
	if err := e.Pool.QueryRow(ctx, `INSERT INTO jobs(kind, args, created_by, max_attempts, priority) VALUES('cli', $1, 'process', 1, 150)
		RETURNING id`, js).Scan(&id); err != nil {
		return nil, "report families: " + pyExcText(err)
	}
	e.Pool.Exec(ctx, "SELECT pg_notify('dixie_jobs', 'cli')")
	deadline := time.Now().Add(familiesWait)
	for time.Now().Before(deadline) {
		var status string
		var result []byte
		var jerr *string
		if err := e.Pool.QueryRow(ctx, "SELECT status, result, error FROM jobs WHERE id=$1", id).Scan(&status, &result, &jerr); err != nil {
			return nil, "report families: " + pyExcText(err)
		}
		switch status {
		case "done":
			var r struct {
				Result map[string]any `json:"result"`
			}
			json.Unmarshal(result, &r)
			f, _ := r.Result["assigned"].(float64)
			n := int(f)
			return &n, ""
		case "failed", "cancelled":
			return nil, "report families: " + strp(jerr)
		}
		if e.Stopped() {
			break
		}
		select {
		case <-ctx.Done():
			return nil, "report families: " + ctx.Err().Error()
		case <-time.After(2 * time.Second):
		}
	}
	return nil, fmt.Sprintf("report families: still running in the Python job runner (job %d)", id)
}

// runChain is feeds.run_chain: graph, sightings, places, sky checks, families and events for the collection's
// documents that haven't had them; one line per step.
func (e *Env) runChain(ctx context.Context, collection string, say func(string)) ([]string, error) {
	coll, err := e.getCollection(ctx, collection)
	if err != nil {
		return nil, err
	}
	if coll == nil {
		return nil, valueError("no collection '%s'", collection)
	}
	loud := e.quiet(say)
	silent := e.quiet(nil)
	var out []string
	maxPages := 400
	if coll.Kind == "books" {
		maxPages = 5000
	}
	g, err := loud.rebuildGraph(ctx, coll, "", maxPages, 8, false, "small", true)
	if err != nil {
		return nil, err
	}
	out = append(out, g)
	if e.NoSightings { // e.g. Scriptorium: no sightings, places, sky checks, families or events
		return out, nil
	}
	s, err := loud.extractSightings(ctx, coll, glmFast, 6, false, glmSlow)
	if err != nil {
		return nil, err
	}
	out = append(out, fmt.Sprintf("%v sighting(s) from %v document(s)", s.g("rows"), s.g("done")))
	geo, err := geocodeSightings(ctx, silent, "", false)
	if err != nil {
		return nil, err
	}
	gm, _ := geo.(map[string]any)
	out = append(out, fmt.Sprintf("%v placed", orZero(gm["rows"])))
	if !e.NoSky {
		sky, err := runSkyChecks(ctx, silent, nil, false)
		if err != nil {
			return nil, err
		}
		out = append(out, fmt.Sprintf("%v sky check(s)", orZero(sky["done"])))
	}
	out = append(out, e.assignFamilies(ctx))
	rv, err := reviewNearMisses(ctx, silent, 1500)
	if err != nil {
		return nil, err
	}
	ev, _ := rv.(map[string]any)
	if _, ok := ev["events"]; !ok {
		b, err := buildEvents(ctx, silent)
		if err != nil {
			return nil, err
		}
		ev, _ = b.(map[string]any)
	}
	md := any("?")
	if v, ok := ev["multi_document"]; ok {
		md = v
	}
	out = append(out, fmt.Sprintf("%v incidents in 2+ documents", md))
	return out, nil
}

// ── feeds ──────────────────────────────────────────────────────────────────────────────────────────────────

const feedLockKey = 0x0D1C5EE5 // feeds.LOCK_KEY: one feed checker at a time per database

func (e *Env) recordFeed(ctx context.Context, f watchFeed, nNew int, errText, report *string) {
	e.Pool.Exec(ctx, "UPDATE feeds SET last_checked=now(), last_new=$2, last_error=$3, last_report=coalesce($4, "+
		"last_report) WHERE id=$1", f.ID, nNew, errText, report)
}

func sp(s string) *string { return &s }

func (e *Env) feedRegexes(f watchFeed, match string) (follow, rx *regexp.Regexp, err error) {
	compile := func(p string) (r *regexp.Regexp, err error) {
		defer func() {
			if x := recover(); x != nil {
				err = &PyError{"error", fmt.Sprint(x)}
			}
		}()
		return pyre(p), nil
	}
	if f.Follow != nil && *f.Follow != "" {
		if follow, err = compile(*f.Follow); err != nil {
			return nil, nil, err
		}
	}
	if match != "" {
		if rx, err = compile("(?i)" + match); err != nil {
			return nil, nil, err
		}
	}
	return follow, rx, nil
}

// checkFeed is feeds.check_feed: the links the page has now, the new ones downloaded and imported into the
// feed's collection, then the processing chain.
func (e *Env) checkFeed(ctx context.Context, f watchFeed, baseline bool) (jdict, error) {
	say := func(m string) { e.Say("[" + f.Name + "] " + m) }
	into := filepath.Join(e.Workspace, "collections", slugify(f.Collection, 60))
	listing := func() ([]string, error) {
		follow, rx, err := e.feedRegexes(f, strp(f.Match))
		if err != nil {
			return nil, err
		}
		res, err := fetchListing(ctx, e.quiet(nil), f.URL, into, 2048, follow, 20, true, rx, false)
		if err != nil {
			return nil, err
		}
		var out []string
		seen := map[string]bool{}
		for _, l := range res.Links {
			if !seen[l] {
				seen[l] = true
				out = append(out, l)
			}
		}
		return out, nil
	}
	links, err := listing()
	if err != nil {
		e.recordFeed(ctx, f, 0, sp(pyExcText(err)), nil)
		say("could not read " + f.URL + ": " + pyExcText(err))
		return jdict{{"new", 0}, {"error", excMsg(err)}}, nil
	}
	rows, err := e.Pool.Query(ctx, "SELECT url FROM feed_links WHERE feed_id=$1", f.ID)
	if err != nil {
		return nil, err
	}
	seenList, _ := pgx.CollectRows(rows, pgx.RowTo[string])
	seen := map[string]bool{}
	for _, u := range seenList {
		seen[u] = true
	}
	var fresh []string
	for _, u := range links {
		if !seen[u] {
			fresh = append(fresh, u)
		}
	}
	if baseline {
		b := &pgx.Batch{}
		for _, u := range fresh {
			b.Queue("INSERT INTO feed_links(feed_id,url,status) VALUES($1,$2,'baseline') ON CONFLICT DO NOTHING", f.ID, u)
		}
		if err := e.Pool.SendBatch(ctx, b).Close(); err != nil {
			return nil, err
		}
		report := fmt.Sprintf("baseline: %d link(s) recorded as already seen; nothing downloaded", len(links))
		e.recordFeed(ctx, f, 0, nil, &report)
		say(report)
		return jdict{{"new", 0}, {"baseline", len(fresh)}, {"report", report}}, nil
	}
	if len(fresh) == 0 {
		report := fmt.Sprintf("nothing new (%d link(s), all seen before)", len(links))
		e.recordFeed(ctx, f, 0, nil, &report)
		say(report)
		return jdict{{"new", 0}, {"report", report}}, nil
	}
	var names []string
	for _, u := range fresh[:min(8, len(fresh))] {
		p, _, _ := strings.Cut(u, "?")
		names = append(names, filepath.Base(strings.TrimRight(p, "/")))
	}
	line := fmt.Sprintf("%d new link(s): ", len(fresh)) + strings.Join(names, ", ")
	if len(fresh) > 8 {
		line += " …"
	}
	say(line)
	quoted := make([]string, len(fresh))
	for i, u := range fresh {
		quoted[i] = regexp.QuoteMeta(u)
	}
	follow, rx, err := e.feedRegexes(f, "^("+strings.Join(quoted, "|")+")$")
	var res *fetchResult
	if err == nil {
		res, err = fetchListing(ctx, e.quiet(say), f.URL, into, 8000, follow, 20, false, rx, false)
	}
	if err != nil { // as in Python, this fails the check
		return nil, err
	}
	failed := map[string]bool{}
	for _, fl := range res.Failed {
		failed[fl[0]] = true
	}
	b := &pgx.Batch{}
	for _, u := range fresh {
		if !failed[u] {
			b.Queue("INSERT INTO feed_links(feed_id,url,status) VALUES($1,$2,$3) ON CONFLICT DO NOTHING", f.ID, u, "downloaded")
		}
	}
	if err := e.Pool.SendBatch(ctx, b).Close(); err != nil {
		return nil, err
	}
	report := []string{fmt.Sprintf("%d new link(s), %d downloaded, %d failed", len(fresh), len(res.Downloaded), len(failed))}
	imported := 0
	if len(res.Downloaded) > 0 {
		n, chain, err := e.processCollection(ctx, f.Collection, into, say)
		if err != nil {
			return nil, err
		}
		imported = n
		report = append(append(report, fmt.Sprintf("%d document(s) imported", n)), chain...)
	}
	text := strings.Join(report, "; ")
	var ferr *string
	if len(failed) > 0 {
		ferr = sp(fmt.Sprintf("%d download(s) failed", len(failed)))
	}
	e.recordFeed(ctx, f, len(fresh), ferr, &text)
	say(text)
	return jdict{{"new", len(fresh)}, {"downloaded", len(res.Downloaded)}, {"imported", imported}, {"report", text}}, nil
}

// processCollection is feeds.process_collection: import the folder into the collection (no folder tags), then
// the chain.
func (e *Env) processCollection(ctx context.Context, collection, folder string, say func(string)) (int, []string, error) {
	q := e.quiet(say)
	opts := importOpts{Collection: collection, FolderTags: false, GraphPages: 40, GraphModel: "small", CreatedBy: "import",
		Media: defaultMedia(), Graph: boolPtr(false)}
	rs, err := q.importDrop(ctx, folder, opts)
	if err != nil {
		return 0, nil, err
	}
	n := 0
	for _, r := range rs {
		if r.Status == "imported" {
			n++
		}
	}
	chain, err := e.runChain(ctx, collection, say)
	return n, chain, err
}

// watchCheck is feeds.check (one checker at a time per database, an advisory lock) and job_watch's last line.
func (e *Env) watchCheck(ctx context.Context, names []string, onlyDue, baseline bool) (any, error) {
	conn, err := e.Pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	var got bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", feedLockKey).Scan(&got); err != nil {
		return nil, err
	}
	out := []any{}
	if !got {
		e.Say("another feed check is running; skipped")
	} else {
		defer conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", feedLockKey)
		feeds, err := listWatchFeeds(ctx, e)
		if err != nil {
			return nil, err
		}
		var todo []watchFeed
		if len(names) > 0 {
			have := map[string]bool{}
			for _, f := range feeds {
				have[f.Name] = true
			}
			var missing []string
			for _, n := range names {
				if !have[n] && !contains(missing, n) {
					missing = append(missing, n)
				}
			}
			if len(missing) > 0 {
				sort.Strings(missing)
				e.Say("no feed named " + strings.Join(missing, ", "))
			}
			for _, f := range feeds {
				if contains(names, f.Name) {
					todo = append(todo, f)
				}
			}
		} else {
			now := time.Now()
			for _, f := range feeds {
				due := f.LastChecked == nil || !f.LastChecked.Add(hoursDur(f.EveryHours)).After(now)
				if f.Enabled && (!onlyDue || due) {
					todo = append(todo, f)
				}
			}
		}
		for _, f := range todo {
			res, err := e.checkFeed(ctx, f, baseline)
			if err != nil {
				return nil, err
			}
			out = append(out, append(jdict{{"feed", f.Name}}, res...))
		}
	}
	return out, nil
}

// fetchImport is the --import half of cli.job_fetch: the downloaded folder imported with the source URL.
func (e *Env) fetchImport(ctx context.Context, a Args, into, url string) (any, error) {
	rs, err := e.jobImport(ctx, a, into, url)
	if err != nil {
		return nil, err
	}
	return importResult(rs), nil
}
