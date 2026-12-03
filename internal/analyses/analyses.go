// Package analyses is the list of batch jobs a research area's pages are built from (report families, flaps,
// resemblance, graph communities, events, retellings, claim threads, disputes, the sky and creature checks, the
// exports): what each does, the command line it queues, the modules it needs, whether it calls a model and what
// happens without one, and how to tell it is stale. System → Analyses lists them with Run buttons; the pages they
// fill (an empty /families, /flaps, ...) offer the same buttons; an optional nightly run takes the stale ones.
//
// Every run is an ordinary cli job (args.argv, args.analysis = the id), so System → Jobs shows it and the Go
// executor runs it.
package analyses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/jobs"
	"dixie/internal/modelcheck"
	"dixie/internal/profile"
)

// Analysis is one batch job.
type Analysis struct {
	ID      string
	Title   string
	What    string   // one line
	Argv    []string // the command line queued (Command fills in a file name where needed)
	Modules []string // all of them must be on in the area
	// Model is the model the run asks ("" = none); ModelUse says what for. NoModel is what the run does when that
	// model cannot run ("" = it cannot run at all); NoModelArgs are added to the command line then.
	Model, ModelUse, NoModel string
	NoModelArgs              []string
	// Replaces: the run replaces the current results (a confirm before Rebuild), with this note.
	Replaces string
	Takes    string // roughly how long
	Page     string // the page showing the results ("" = none)
	// Results is SQL counting what the run produced (0 = the page is empty); "" = nothing to count.
	Results string
	// Since is SQL counting what is new since the last run ($1 = its end); SinceUnit names it ("new reports").
	Since, SinceUnit string
	// Pending is SQL counting what waits for the run whenever it last ran (used instead of Since).
	Pending string
	// Download: the finished run offers a file ("sqlite": the export's library.sqlite, "csv": the CSV written).
	Download string
	// Nightly: may run on its own at night (when stale); off until the person switches it on.
	Nightly bool
}

const (
	newReports  = "SELECT count(*) FROM sightings WHERE created_at > $1"
	newEntities = "SELECT count(*) FROM entities WHERE created_at > $1"
	glm         = "huggingface/baseten/zai-org/GLM-5.3-Flash" // the sightings extraction model (clijobs.glmFast)
)

// All is every analysis, in the order System → Analyses shows them.
var All = []Analysis{
	{ID: "graph-pending", Title: "Graph of waiting documents", Argv: []string{"graph"},
		What:  "Finds the people, places and organisations in the documents that wait for graph extraction, and the links between them. A document waits when it was imported without a usable model, or when its extraction failed.",
		Model: "role:extraction", ModelUse: "extract the graph, five pages per call", Takes: "about a minute per 40 pages", Page: "/graph",
		Results: "SELECT count(*) FROM entities", Pending: "SELECT count(*) FROM documents WHERE meta ? 'graph_pending'",
		SinceUnit: "documents waiting", Nightly: true},
	{ID: "events", Title: "Incidents (events)", Argv: []string{"events"}, Modules: []string{profile.Sightings},
		What:     "Groups the reports that describe the same incident, across all documents. Trends and the Atlas show the incidents.",
		Replaces: "This replaces the current incidents.", Takes: "a minute or two", Page: "/trends",
		Results: "SELECT count(*) FROM events", Since: newReports, SinceUnit: "new reports", Nightly: true},
	{ID: "events-review", Title: "Incidents: review near misses", Argv: []string{"events", "--review"}, Modules: []string{profile.Sightings},
		What:  "Some pairs of reports almost match. A language model decides whether each pair describes the same incident. The job then groups the reports again.",
		Model: "small", ModelUse: "decide each near-miss pair", Takes: "several minutes (up to 1,500 pairs)", Page: "/trends",
		Since: newReports, SinceUnit: "new reports"},
	{ID: "geocode", Title: "Places (geocoding)", Argv: []string{"geocode", "--recheck"}, Modules: []string{profile.Sightings},
		What:  "Finds the coordinates of each report's place name, so that the Atlas can show the report. It also redoes places found wrongly before, such as a street found for a town.",
		Takes: "about one second per new place name, which is the OpenStreetMap limit", Page: "/atlas",
		Results: "SELECT count(*) FROM sightings WHERE lat IS NOT NULL", Since: newReports, SinceUnit: "new reports", Nightly: true},
	{ID: "skycheck", Title: "Sky checks", Argv: []string{"skycheck"}, Modules: []string{profile.Sightings, profile.Sky},
		What:  "Works out what was in the sky at each report's place and time. It checks planets, the Moon, satellites, launches and fireballs.",
		Takes: "a few minutes per thousand reports", Results: "SELECT count(*) FROM sky_checks", Since: newReports,
		SinceUnit: "new reports", Nightly: true},
	{ID: "families", Title: "Report families", Argv: []string{"families", "--rebuild"}, Modules: []string{profile.Sightings, profile.UAPStats},
		What:  "Groups the reports into families by what they describe: shape, lights, motion and setting. It also groups the families into broad kinds.",
		Model: "small", ModelUse: "name each family and kind", NoModel: "Without a model, the job names each family from its most common terms. Choose a chat model to get proper names.",
		Replaces: "This replaces the current families.", Takes: "several minutes on 100,000 reports", Page: "/families",
		Results: "SELECT count(*) FROM report_family_runs", Since: newReports, SinceUnit: "new reports"},
	{ID: "resemblance", Title: "Resemblance: train and score", Argv: []string{"resemblance", "--train"}, Modules: []string{profile.Sightings, profile.UAPStats},
		What:     "Learns from the reports that have a known explanation. It then scores each unexplained report by how much it resembles them.",
		Replaces: "This replaces the current model and scores.", Takes: "a few minutes", Page: "/resemblance",
		Results: "SELECT count(*) FROM resemblance_runs", Since: newReports, SinceUnit: "new reports"},
	{ID: "resemblance-score", Title: "Resemblance: score new reports", Argv: []string{"resemblance", "--score"}, Modules: []string{profile.Sightings, profile.UAPStats},
		What:  "Scores the reports added since the last training, with the saved model. Run “Resemblance: train and score” first.",
		Takes: "seconds", Page: "/resemblance", Since: newReports, SinceUnit: "new reports", Nightly: true},
	{ID: "flaps", Title: "Flaps", Argv: []string{"flaps", "--rebuild"}, Modules: []string{profile.Sightings, profile.UAPStats},
		What:  "Finds flaps. A flap is a burst of reports close in place and time. The job compares each flap with the usual rate of reports, to show how unusual it is.",
		Model: "small", ModelUse: "name each flap", NoModel: "Without a model, the job names each flap after its place and dates.", NoModelArgs: []string{"--no-names"},
		Replaces: "This makes a new run. The app keeps the last 3 runs.", Takes: "a few minutes", Page: "/flaps",
		Results: "SELECT count(*) FROM flap_runs", Since: newReports, SinceUnit: "new reports"},
	{ID: "graph-communities", Title: "Graph communities", Argv: []string{"graph-communities", "--rebuild"},
		What:  "Groups the people, organisations and programmes that are linked to each other into communities.",
		Model: "small", ModelUse: "name each community", NoModel: "Without a model, the job names each community after its main members.", NoModelArgs: []string{"--no-names"},
		Replaces: "This replaces the current communities.", Takes: "a minute or two", Page: "/graph/communities",
		Results: "SELECT count(*) FROM graph_community_runs", Since: newEntities, SinceUnit: "new graph entities"},
	{ID: "retellings", Title: "Retellings", Argv: []string{"retellings", "--rebuild"}, Modules: []string{profile.Sightings},
		What:     "For each incident described in two or more documents, the job finds which of those documents copy or cite each other, and counts how many independent accounts remain.",
		Replaces: "This replaces the current retellings.", Takes: "a few minutes", Page: "/retellings",
		Results: "SELECT count(*) FROM retell_edges", Since: newReports, SinceUnit: "new reports"},
	{ID: "claims", Title: "Claim threads", Argv: []string{"claims", "--threads"}, Modules: []string{profile.Sightings},
		What:  "Groups the graph's claims that state the same thing into claim threads. Each thread keeps its sources and disputes.",
		Model: "small", ModelUse: "confirm which claims state the same thing",
		Replaces: "This replaces the current threads.", Takes: "several minutes", Page: "/claims",
		Results: "SELECT count(*) FROM claim_threads", Since: newEntities, SinceUnit: "new graph entities"},
	{ID: "disputes", Title: "Disputes", Argv: []string{"disputes", "--rebuild"}, Modules: []string{profile.Sightings},
		What:  "Finds three kinds of dispute: contested claims, rival claims, and incidents whose verdicts disagree. A language model can summarise each side from its quotes.",
		Model: "small", ModelUse: "summarise each side", NoModel: "Without a model, the job lists the disputes without summaries.", NoModelArgs: []string{"--no-summaries"},
		Replaces: "This replaces the current disputes.", Takes: "several minutes", Page: "/disputes",
		Results: "SELECT count(*) FROM disputes", Since: newEntities, SinceUnit: "new graph entities"},
	{ID: "embed-map", Title: "Embedding map", Argv: []string{"embed-map"},
		What:  "Places the library's passages in 3-D by meaning, from their embeddings. Points that are near each other are similar text. The Map page draws them.",
		Model: "small", ModelUse: "name and describe each region of the map, one call per region (about 30)",
		NoModel: "Without a model, the regions are labelled with their distinctive words.", NoModelArgs: []string{"--no-describe"},
		Replaces: "This replaces the current map.", Takes: "a few minutes on 65,000 passages", Page: "/map",
		Results: "SELECT count(*) FROM embed_map_points", Since: "SELECT count(*) FROM chunks c JOIN documents d ON d.id=c.document_id WHERE d.created_at > $1",
		SinceUnit: "new passages", Nightly: true},
	{ID: "embed-map-describe", Title: "Embedding map: name the regions", Argv: []string{"embed-map-describe"},
		What:  "A language model reads sample passages from each region of the current map, names the region and says in a sentence or two what its passages have in common. The map itself does not change.",
		Model: "small", ModelUse: "name and describe each region, one call per region (about 30)",
		Replaces: "This replaces the current region names.", Takes: "a minute or two", Page: "/map",
		Results: "SELECT count(*) FROM embed_map_runs WHERE method ? 'described'"},
	{ID: "graph-clean", Title: "Graph clean-up (dry run)", Argv: []string{"graph-clean", "--no-review"},
		What:  "Lists junk entities, and duplicates that differ only in spelling. It changes nothing. The log is in the workspace's graph folder.",
		Takes: "a minute", Page: "/graph", Since: newEntities, SinceUnit: "new graph entities"},
	{ID: "graph-audit", Title: "Graph audit", Argv: []string{"graph-audit"},
		What:  "Lists the entities whose names and aliases cannot all refer to the same thing, worst first. It changes nothing.",
		Takes: "a minute", Page: "/graph", Since: newEntities, SinceUnit: "new graph entities"},
	{ID: "refcounts", Title: "Official report counts", Argv: []string{"refcounts"}, Modules: []string{profile.Sky},
		What:  "Loads the report totals from official bodies and surveys, such as AARO, ODNI and national surveys, with their citations.",
		Takes: "seconds", Results: "SELECT count(*) FROM reference_counts"},
	{ID: "knownanimals", Title: "Known-animal check", Argv: []string{"knownanimals"}, Modules: []string{profile.Creatures},
		What:  "For each report with a place, lists the known animals that could explain it. The animals come from GBIF records near the place.",
		Takes: "about one second per GBIF request. Each run checks 50 reports", Results: "SELECT count(*) FROM report_checks",
		Since: newReports, SinceUnit: "new reports", Nightly: true},
	{ID: "habitat", Title: "Habitat context", Argv: []string{"habitat"}, Modules: []string{profile.Creatures},
		What:  "Records the land cover, water, elevation and population at each report's point. It reads open data, one block at a time.",
		Takes: "a few minutes. Each run checks 50 reports", Since: newReports, SinceUnit: "new reports", Nightly: true},
	{ID: "creature-graph", Title: "Creatures in the graph", Argv: []string{"creature-graph"}, Modules: []string{profile.Creatures},
		What:  "Merges the graph entities named after a register creature, such as “Nessie”, into that creature's own node.",
		Takes: "seconds", Page: "/creatures", Since: newEntities, SinceUnit: "new graph entities"},
	{ID: "chronicle-backfill", Title: "Chronicle: the past", Argv: []string{"chronicle", "backfill"},
		What:  "Writes the Chronicle's entries for past years and for this year's past months, newest first. It uses the reports, incidents, flaps, documents and news already in the library. Each run stops after 40 model calls. Run it again to continue.",
		Model: "role:extraction", ModelUse: "write one summary per period, with the developments that its items show. The Chronicle page estimates the number of calls first",
		NoModel: "Without a model, the job writes only the counts, report spikes and flaps.", NoModelArgs: []string{"--no-model"},
		Takes: "about 10 seconds per period with a model", Page: "/chronicle",
		Results: "SELECT count(*) FROM chronicle_runs WHERE run_type LIKE 'backfill_%'", Since: newReports, SinceUnit: "new reports"},
	{ID: "sightings-recheck", Title: "Re-check sighting quotes", Argv: []string{"sightings", "--recheck-quotes", "--ocr"}, Modules: []string{profile.Sightings},
		What:  "Looks again for the quote of each sighting in the review queue. It first searches the stored page text, ignoring case, punctuation, hyphenation and lost word spaces, allowing for a few misread words, and finding table rows quoted cell by cell. If the quote is still not found, it reads the page image again with local OCR. A sighting whose quote is found leaves the review queue. The job changes no sighting's details, and it skips the sightings that someone has reviewed.",
		Takes: "a minute without OCR; a few seconds per page read again, at most 300 pages per run", Page: "/review",
		Pending:   "SELECT count(*) FROM sightings WHERE NOT quote_located AND review IS NULL AND quote <> '' AND coalesce(quote_check->>'by', '') <> 're-check'",
		SinceUnit: "quotes not re-checked yet"},
	{ID: "sightings-export", Title: "Sightings as CSV", Argv: []string{"sightings", "--export"}, Modules: []string{profile.Sightings},
		What: "Writes every report as one CSV row, to open in a spreadsheet. When the job is done, the app offers the file as a download.", Takes: "seconds",
		Download: "csv"},
	{ID: "export", Title: "Full export", Argv: []string{"export"},
		What:  "Exports the whole library to the workspace's exports folder as CSV files, a SQLite database and a database dump. When the job is done, the app offers the SQLite file as a download.",
		Takes: "a few minutes", Download: "sqlite"},
}

// Get is the analysis with this id (nil = none).
func Get(id string) *Analysis {
	for i := range All {
		if All[i].ID == id {
			return &All[i]
		}
	}
	return nil
}

// On is whether the area's modules allow the analysis.
func (a *Analysis) On(f profile.Features) bool {
	for _, m := range a.Modules {
		if !f.Has(m) {
			return false
		}
	}
	return true
}

// For is the analyses the area's modules allow.
func For(f profile.Features) []*Analysis {
	var out []*Analysis
	for i := range All {
		if All[i].On(f) {
			out = append(out, &All[i])
		}
	}
	return out
}

// ModelState is whether the analysis's model can run here: "" = it can (or it needs none), else why not.
func (a *Analysis) ModelState(ctx context.Context, pool *pgxpool.Pool) string {
	if a.Model == "" {
		return ""
	}
	_, p := modelcheck.State(ctx, pool, a.Model, "")
	return p
}

// Blocked is why the analysis cannot run now ("" = it can): its model cannot run and it has no way without.
func (a *Analysis) Blocked(ctx context.Context, pool *pgxpool.Pool) string {
	if p := a.ModelState(ctx, pool); p != "" && a.NoModel == "" {
		return "needs a chat model: " + modelcheck.NotReady
	}
	return ""
}

// Command is the command line to queue now: the file name for a CSV export, the no-model options when the model
// cannot run.
func (a *Analysis) Command(ctx context.Context, pool *pgxpool.Pool, workspace string) []string {
	argv := slices.Clone(a.Argv)
	if a.Download == "csv" {
		argv = append(argv, filepath.Join(workspace, "exports", "sightings-"+time.Now().Format("20060102-150405")+".csv"))
	}
	if len(a.NoModelArgs) > 0 && a.ModelState(ctx, pool) != "" {
		argv = append(argv, a.NoModelArgs...)
	}
	return argv
}

// Run is a job of an analysis.
type Run struct {
	ID                  int64
	Status, By, Summary string
	Error               string
	Created             time.Time
	Started, Finished   *time.Time
	Argv                []string
	Result              json.RawMessage
	Progress            string // the last progress line of a running job
}

// Active is whether the job is still to finish.
func (r *Run) Active() bool { return r != nil && (r.Status == "queued" || r.Status == "running") }

const runCols = `id, status, coalesce(created_by,''), coalesce(result->>'summary',''), coalesce(error,''), created_at, started_at,
	finished_at, args->'argv', coalesce(result,'null'::jsonb), coalesce(progress->'lines'->>-1, '')`

func scanRun(row pgx.Row) (*Run, error) {
	var r Run
	var argv []byte
	if err := row.Scan(&r.ID, &r.Status, &r.By, &r.Summary, &r.Error, &r.Created, &r.Started, &r.Finished, &argv, &r.Result,
		&r.Progress); err != nil {
		return nil, err
	}
	json.Unmarshal(argv, &r.Argv)
	return &r, nil
}

// match is the SQL that finds an analysis's jobs: queued from here (args.analysis) or by hand with the same
// command line (the start of it: an export's file name differs).
const match = `kind='cli' AND (args->>'analysis' = $1 OR (args->'argv') @> $2::jsonb AND jsonb_array_length(args->'argv') <= $3)`

func (a *Analysis) matchArgs() []any {
	b, _ := json.Marshal(a.Argv)
	n := len(a.Argv) + len(a.NoModelArgs)
	if a.Download == "csv" {
		n++
	}
	return []any{a.ID, string(b), n}
}

// Last is the latest job of the analysis (nil = never run); LastDone the latest one that finished well.
func (a *Analysis) Last(ctx context.Context, pool *pgxpool.Pool) *Run {
	r, err := scanRun(pool.QueryRow(ctx, "SELECT "+runCols+" FROM jobs WHERE "+match+" ORDER BY id DESC LIMIT 1", a.matchArgs()...))
	if err != nil {
		return nil
	}
	if !sameCommand(a, r.Argv) {
		return nil
	}
	return r
}

func (a *Analysis) LastDone(ctx context.Context, pool *pgxpool.Pool) *Run {
	rows, err := pool.Query(ctx, "SELECT "+runCols+" FROM jobs WHERE "+match+" AND status='done' ORDER BY id DESC LIMIT 5", a.matchArgs()...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		if r, err := scanRun(rows); err == nil && sameCommand(a, r.Argv) {
			return r
		}
	}
	return nil
}

// sameCommand: argv is the analysis's command (with its optional extras), not another mode of the same program
// (`events --review` is not `events`).
func sameCommand(a *Analysis, argv []string) bool {
	if len(argv) < len(a.Argv) || !slices.Equal(argv[:len(a.Argv)], a.Argv) {
		return false
	}
	for _, x := range argv[len(a.Argv):] {
		if !slices.Contains(a.NoModelArgs, x) && !(a.Download == "csv" && strings.HasSuffix(x, ".csv")) {
			return false
		}
	}
	return true
}

// Stale says what is new since the last good run ("" = nothing, or it cannot tell); never run: "never run".
func (a *Analysis) Stale(ctx context.Context, pool *pgxpool.Pool) (string, int64) {
	if a.Pending != "" {
		var n int64
		if err := pool.QueryRow(ctx, a.Pending).Scan(&n); err != nil || n == 0 {
			return "", 0
		}
		return plural(n, a.SinceUnit), n
	}
	last := a.LastDone(ctx, pool)
	if a.Since == "" {
		if last == nil {
			return "never run", 0
		}
		return "", 0
	}
	var since *time.Time
	if last != nil {
		since = last.Finished
	}
	var n int64
	if since == nil {
		return "never run", 0
	}
	if err := pool.QueryRow(ctx, a.Since, *since).Scan(&n); err != nil || n == 0 {
		return "", 0
	}
	return fmt.Sprintf("%s since the last run", plural(n, a.SinceUnit)), n
}

func plural(n int64, unit string) string {
	if n == 1 {
		unit = strings.Replace(strings.Replace(unit, "reports", "report", 1), "entities", "entity", 1)
		unit = strings.Replace(unit, "documents", "document", 1)
		unit = strings.Replace(unit, "quotes", "quote", 1)
	}
	return fmt.Sprintf("%d %s", n, unit)
}

// ResultCount is what the run produced so far (-1 = nothing to count).
func (a *Analysis) ResultCount(ctx context.Context, pool *pgxpool.Pool) int64 {
	if a.Results == "" {
		return -1
	}
	var n int64
	if err := pool.QueryRow(ctx, a.Results).Scan(&n); err != nil {
		return -1
	}
	return n
}

// ErrBlocked is Queue's error when the analysis needs a model that cannot run.
var ErrBlocked = errors.New("needs a chat model")

// Queue queues a run (by: who asked) unless one is queued or running already; it returns the job and whether it
// is a new one.
func (a *Analysis) Queue(ctx context.Context, pool *pgxpool.Pool, workspace, by string) (int64, bool, error) {
	if r := a.Last(ctx, pool); r.Active() {
		return r.ID, false, nil
	}
	if a.Blocked(ctx, pool) != "" {
		return 0, false, ErrBlocked
	}
	argv := a.Command(ctx, pool, workspace)
	id, err := jobs.Queue{Pool: pool}.EnqueueOpts(ctx, "cli", map[string]any{"argv": argv, "analysis": a.ID}, by,
		jobs.Opts{MaxAttempts: 1})
	return id, err == nil, err
}

// QueueArgv queues a one-off command (the reader's Build graph, the Add page's catalogue imports) as a cli job.
func QueueArgv(ctx context.Context, pool *pgxpool.Pool, argv []string, by string) (int64, error) {
	return jobs.Queue{Pool: pool}.EnqueueOpts(ctx, "cli", map[string]any{"argv": argv}, by, jobs.Opts{MaxAttempts: 1})
}

// ── the nightly run ────────────────────────────────────────────────────────────────────────────────────────

// NightlyKey is the setting listing the analyses switched to run nightly (comma-separated ids).
const NightlyKey = "analyses_nightly"

// NightlyOn is the set of analyses switched on for the nightly run.
func NightlyOn(ctx context.Context, pool *pgxpool.Pool) map[string]bool {
	var v string
	pool.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", NightlyKey).Scan(&v)
	out := map[string]bool{}
	for _, id := range strings.Split(v, ",") {
		if id = strings.TrimSpace(id); id != "" && Get(id) != nil {
			out[id] = true
		}
	}
	return out
}

// SetNightly switches one analysis's nightly run.
func SetNightly(ctx context.Context, pool *pgxpool.Pool, id string, on bool) error {
	cur := NightlyOn(ctx, pool)
	if on {
		cur[id] = true
	} else {
		delete(cur, id)
	}
	var ids []string
	for k := range cur {
		ids = append(ids, k)
	}
	slices.Sort(ids)
	_, err := pool.Exec(ctx, `INSERT INTO settings(key, value) VALUES($1, $2) ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`,
		NightlyKey, strings.Join(ids, ","))
	return err
}

// NightlyHour is the local hour from which the nightly run may start (after the day's imports).
const NightlyHour = 3

// Nightly is the scheduled check (job kind analyses.nightly, hourly): once a day, from NightlyHour, when no
// import or processing is queued or running, each analysis switched on that is stale (and can run) is queued.
// It returns what it did.
func Nightly(ctx context.Context, pool *pgxpool.Pool, f profile.Features, workspace string, now time.Time) (map[string]any, error) {
	on := NightlyOn(ctx, pool)
	if len(on) == 0 {
		return map[string]any{"summary": "no analysis runs nightly"}, nil
	}
	today := now.Format("2006-01-02")
	var last string
	pool.QueryRow(ctx, "SELECT value FROM settings WHERE key='analyses_nightly_last'").Scan(&last)
	if last == today || now.Hour() < NightlyHour {
		return map[string]any{"summary": "not due"}, nil
	}
	var busy int
	pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE status IN ('queued','running') AND (kind='feeds.check' OR
		(kind='cli' AND args->'argv'->>0 IN ('import','process','fetch','books')))`).Scan(&busy)
	if busy > 0 {
		return map[string]any{"summary": "imports still running; next hour"}, nil
	}
	var queued []string
	for _, a := range For(f) {
		if !on[a.ID] || !a.Nightly {
			continue
		}
		if st, n := a.Stale(ctx, pool); st == "" || (n == 0 && st != "never run") {
			continue
		}
		if id, fresh, err := a.Queue(ctx, pool, workspace, "nightly"); err == nil && fresh {
			queued = append(queued, fmt.Sprintf("%s (job %d)", a.ID, id))
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO settings(key, value) VALUES('analyses_nightly_last', $1)
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, today); err != nil {
		return nil, err
	}
	summary := "nothing stale"
	if len(queued) > 0 {
		summary = "queued " + strings.Join(queued, ", ")
	}
	return map[string]any{"summary": summary, "queued": queued}, nil
}

// JobRun is job id as a run of this analysis (nil = no such job, or another analysis's).
func (a *Analysis) JobRun(ctx context.Context, pool *pgxpool.Pool, id int64) *Run {
	r, err := scanRun(pool.QueryRow(ctx, "SELECT "+runCols+" FROM jobs WHERE id=$4 AND "+match, append(a.matchArgs(), id)...))
	if err != nil || !sameCommand(a, r.Argv) {
		return nil
	}
	return r
}
