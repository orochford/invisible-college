package clijobs

// What runs after an import: the processing chain (feeds.run_chain, cli job_process: graph, sightings, places,
// sky checks, report families, events for a collection's documents that haven't had them), feed checks
// (feeds.check / check_feed / process_collection: `watch check`, `watch add --baseline`) and `fetch --import`.
//
// Feature modules: a research area without the sightings module (Scriptorium) gets the graph only (no sighting
// extraction, places, sky checks, families or events); without the sky module, no sky checks. Placing new
// reports in the report families (families.assign_new) reads the Go model file of the latest run (famAssignNew).

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/feedpack"
	"dixie/internal/fetcherr"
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

// assignFamilies is families.assign_new as the chain calls it (Go, famAssignNew: with no family model there
// is nothing to place, Python's {"assigned": 0, "note": ...}). Returns the chain's line.
func (e *Env) assignFamilies(ctx context.Context) string {
	n, msg := e.placeFamilies(ctx)
	if n == nil {
		return msg
	}
	return fmt.Sprintf("%d placed in report families", *n)
}

// placeFamilies is families.assign_new(repo)["assigned"] (nil and the chain's line when it failed). Its own
// progress line is not part of the chain's output, as in Python (assign_new is called without progress).
func (e *Env) placeFamilies(ctx context.Context) (*int, string) {
	q := *e
	q.say = nil
	r, err := famAssignNew(ctx, &q)
	if err != nil {
		return nil, "report families: " + pyExcText(err)
	}
	n := asInt(r["assigned"])
	return &n, ""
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
	// The documents are stored before the chain runs: a step that fails is a line saying so, and the steps
	// after it still run (a feed check goes on to its other feeds).
	stepFailed := func(step string, err error) {
		out = append(out, step+" failed: "+oneLine(err))
	}
	g, err := loud.rebuildGraph(ctx, coll, "", maxPages, 8, false, "role:extraction", true)
	if err != nil {
		stepFailed("graph", err)
	} else {
		out = append(out, g)
	}
	if e.NoSightings { // e.g. Scriptorium: no sightings, places, sky checks, families or events
		return out, nil
	}
	if p := e.modelProblem(ctx, glmFast); p != "" && e.modelProblem(ctx, glmSlow) != "" {
		// no silent switch to another model: the extraction is GLM's; the documents stay to do (no meta mark)
		out = append(out, "sightings skipped: the extraction model cannot run ("+p+"); see System → Models")
	} else if s, err := loud.extractSightings(ctx, coll, glmFast, 6, false, glmSlow); err != nil {
		stepFailed("sightings", err)
	} else {
		out = append(out, fmt.Sprintf("%v sighting(s) from %v document(s)", s.g("rows"), s.g("done")))
	}
	if geo, err := geocodeSightings(ctx, silent, "", false); err != nil {
		stepFailed("places", err)
	} else {
		gm, _ := geo.(map[string]any)
		out = append(out, fmt.Sprintf("%v placed", orZero(gm["rows"])))
	}
	if !e.NoSky {
		if sky, err := runSkyChecks(ctx, silent, nil, false); err != nil {
			stepFailed("sky checks", err)
		} else {
			out = append(out, fmt.Sprintf("%v sky check(s)", orZero(sky["done"])))
		}
	}
	if !e.NoUAPStats { // report families are the uap-stats module's
		out = append(out, e.assignFamilies(ctx))
	}
	rv, err := reviewNearMisses(ctx, silent, 1500)
	if err != nil {
		stepFailed("events", err)
		return out, nil
	}
	ev, _ := rv.(map[string]any)
	if _, ok := ev["events"]; !ok {
		b, err := buildEvents(ctx, silent)
		if err != nil {
			stepFailed("events", err)
			return out, nil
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
		"last_report), last_error_detail=NULL, status='' WHERE id=$1", f.ID, nNew, errText, report)
}

// recordFeedFailure records a check whose page could not be read: the plain sentence, its technical detail, and
// the watch's status ('blocked' when the site refuses automated access: checked weekly from then on, and never
// worked around; empty for any other failure).
func (e *Env) recordFeedFailure(ctx context.Context, f watchFeed, msg, detail, status string) {
	e.Pool.Exec(ctx, "UPDATE feeds SET last_checked=now(), last_new=0, last_error=$2, last_error_detail=$3, status=$4 "+
		"WHERE id=$1", f.ID, msg, detail, status)
}

func sp(s string) *string { return &s }

// feedCheck is one row of feed_checks (migration 0011): a check of a watched page, for the Sources tab's history
// and the trigger event "drop" (a check that imported files).
type feedCheck struct {
	Links, NewLinks, Downloaded, Failed, Imported int
	DocIDs                                        []int64
	Baseline                                      bool
	Report, Error, ErrorDetail                    string
}

// recordCheck keeps the check in feed_checks. A failure is said (it is the history, not the check itself).
func (e *Env) recordCheck(ctx context.Context, f watchFeed, c feedCheck, say func(string)) {
	ids := c.DocIDs
	if ids == nil {
		ids = []int64{}
	}
	var report, errText *string
	if c.Report != "" {
		report = &c.Report
	}
	if c.Error != "" {
		errText = &c.Error
	}
	var detail *string
	if c.ErrorDetail != "" {
		detail = &c.ErrorDetail
	}
	if _, err := e.Pool.Exec(ctx, `INSERT INTO feed_checks(feed_id, feed_name, collection, links, new_links, downloaded,
		failed, imported, document_ids, baseline, report, error, error_detail) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
		f.ID, f.Name, f.Collection, c.Links, c.NewLinks, c.Downloaded, c.Failed, c.Imported, ids, c.Baseline, report,
		errText, detail); err != nil {
		say("could not record this check in its history: " + err.Error())
	}
}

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
		var se *fetcherr.StatusError
		if errors.As(err, &se) {
			se.Scheduled = true // a watch is checked again by itself
		}
		msg, detail, status := pyExcText(err), fetcherr.Detail(err), f.Status // a network hiccup keeps the status
		if fetcherr.Blocked(err) {
			status = "blocked"
		} else if fetcherr.Code(err) != 0 {
			status = ""
		}
		e.recordFeedFailure(ctx, f, msg, detail, status)
		e.recordCheck(ctx, f, feedCheck{Error: msg, ErrorDetail: detail}, say)
		say("could not read " + f.URL + ": " + msg)
		out := jdict{{"new", 0}, {"error", msg}}
		if status == "blocked" {
			out = append(out, jkv{"status", status})
		}
		return out, nil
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
		e.recordCheck(ctx, f, feedCheck{Links: len(links), NewLinks: len(fresh), Baseline: true, Report: report}, say)
		say(report)
		return jdict{{"new", 0}, {"baseline", len(fresh)}, {"report", report}}, nil
	}
	if len(fresh) == 0 {
		report := fmt.Sprintf("nothing new (%d link(s), all seen before)", len(links))
		e.recordFeed(ctx, f, 0, nil, &report)
		e.recordCheck(ctx, f, feedCheck{Links: len(links), Report: report}, say)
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
	var docIDs []int64
	if len(res.Downloaded) > 0 {
		n, ids, chain, err := e.processCollectionDocs(ctx, f.Collection, into, say)
		if err != nil {
			return nil, err
		}
		imported, docIDs = n, ids
		report = append(append(report, fmt.Sprintf("%d document(s) imported", n)), chain...)
	}
	text := strings.Join(report, "; ")
	var ferr *string
	if len(failed) > 0 {
		ferr = sp(fmt.Sprintf("%d download(s) failed", len(failed)))
	}
	e.recordFeed(ctx, f, len(fresh), ferr, &text)
	e.recordCheck(ctx, f, feedCheck{Links: len(links), NewLinks: len(fresh), Downloaded: len(res.Downloaded),
		Failed: len(failed), Imported: imported, DocIDs: docIDs, Report: text, Error: strp(ferr)}, say)
	say(text)
	return jdict{{"new", len(fresh)}, {"downloaded", len(res.Downloaded)}, {"imported", imported}, {"report", text}}, nil
}

// processCollection is feeds.process_collection: import the folder into the collection (no folder tags), then
// the chain.
func (e *Env) processCollection(ctx context.Context, collection, folder string, say func(string)) (int, []string, error) {
	n, _, chain, err := e.processCollectionDocs(ctx, collection, folder, say)
	return n, chain, err
}

// processCollectionDocs is processCollection that also returns the ids of the documents imported now.
func (e *Env) processCollectionDocs(ctx context.Context, collection, folder string, say func(string)) (int, []int64, []string, error) {
	q := e.quiet(say)
	opts := importOpts{Collection: collection, FolderTags: false, GraphPages: 40, GraphModel: "role:extraction", CreatedBy: "import",
		Media: defaultMedia(), Graph: boolPtr(false)}
	rs, err := q.importDrop(ctx, folder, opts)
	if err != nil {
		return 0, nil, nil, err
	}
	n := 0
	var ids []int64
	for _, r := range rs {
		if r.Status == "imported" {
			n++
			if r.DocID != nil {
				ids = append(ids, *r.DocID)
			}
		}
	}
	chain, err := e.runChain(ctx, collection, say)
	return n, ids, chain, err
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
				due := f.LastChecked == nil || !f.LastChecked.Add(watchEvery(f)).After(now)
				if f.Enabled && (!onlyDue || due) {
					todo = append(todo, f)
				}
			}
		}
		// a watch added by a feed pack: its first check records the page's links without downloading them
		pendingBaseline := feedpack.BaselinePending(ctx, e.Pool)
		for _, f := range todo {
			res, err := e.checkFeed(ctx, f, baseline || pendingBaseline[f.Name])
			if err != nil {
				return nil, err
			}
			if pendingBaseline[f.Name] {
				if _, ok := res.get("baseline"); ok { // not after a failed listing: that check is tried again
					feedpack.BaselineDone(ctx, e.Pool, f.Name)
				}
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
