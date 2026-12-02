// Package datasets is the list of third-party data sets the app can download and import (System → Data sets):
// who publishes each, its licence or terms, how big it is, the command line that imports it, what is already
// imported, and whether it can be kept up to date on its own. Every run is an ordinary cli job
// (args.argv, args.dataset = the id), so System → Jobs shows it and the Go executor runs it, as for
// internal/analyses.
//
// "Keep up to date" is off by default. The data sets switched on are checked by the hourly analyses.nightly job
// (the same window as the nightly analyses, from analyses.NightlyHour, never while imports run): one whose last
// good run is older than its interval is queued again. Only data sets whose importer skips what has not changed
// offer it.
package datasets

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/analyses"
	"dixie/internal/docfile"
	"dixie/internal/jobs"
	"dixie/internal/paths"
	"dixie/internal/profile"
)

// Dataset is one third-party data set.
type Dataset struct {
	ID, Title, Group string
	What             string // one or two sentences
	Publisher        string
	PublisherURL     string
	Licence          string // the licence or terms, in a sentence
	LicenceURL       string
	SourceURL        string // where the data is fetched from
	Modules          []string
	Areas            []string // only in these research areas ("" = any)
	Size, Takes      string
	Key              string // the key it needs ("" = none)
	Upstream         string // how often the source itself changes
	// Argv is the command line queued ("" = not started here). Upload: the person downloads the file in a browser
	// and uploads it (the import's command line then ends with the saved file).
	Argv   []string
	Upload string
	// Link is a page that offers the data set instead of a button (the setup wizard, System → Analyses).
	Link, LinkLabel string
	// Every is how often "Keep up to date" runs it (0 = not offered).
	Every time.Duration
	// Rows is SQL counting what is imported; Extra a second count (e.g. verdicts read).
	Rows, RowsUnit, Extra, ExtraUnit string
	// Files are the downloaded files kept in the shared sky cache (instead of rows in the library).
	Files []string
	// Next is what to run after an import.
	Next string
}

const (
	gUAP     = "Case catalogues"
	gRecords = "Official records"
	gSky     = "Sky context"
	gRef     = "Reference figures"
	gStarter = "Starter collection"
	gLive    = "Looked up live (nothing to download)"
)

// Groups is the order of the page's sections.
var Groups = []string{gUAP, gRecords, gSky, gRef, gStarter, gLive}

// All is every data set.
var All = []Dataset{
	{ID: "bluebook", Title: "Project Blue Book index", Group: gUAP, Modules: []string{profile.Sky},
		What: "The US Air Force's Project Blue Book case files (1947–69), indexed from their file names: one document per " +
			"year with a page per month, one report per case (about 10,000), with a link to the case's PDF.",
		Publisher: "US Air Force records, via the Internet Archive item “bluebook”", PublisherURL: "https://archive.org/details/bluebook",
		Licence:    "US Government records; the Internet Archive item carries the public-domain mark.",
		LicenceURL: "https://archive.org/details/bluebook", SourceURL: "https://archive.org/details/bluebook",
		Size:  "a few MB of zip tables of contents (the 22 GB of PDFs are not downloaded)",
		Takes: "5–20 minutes (archive.org answers slowly)", Upstream: "fixed: the project closed in 1969",
		Argv: []string{"catalog", "bluebook"}, Rows: "SELECT count(*) FROM sightings WHERE source_class='Blue Book case file'",
		RowsUnit: "cases", Extra: "SELECT count(*) FROM sightings WHERE source_class='Blue Book case file' AND coalesce(outcome,'') <> ''",
		ExtraUnit: "verdicts read (Add → Other sources → Blue Book verdicts, needs a vision model)",
		Next:      "Places (geocoding) and Incidents in System → Analyses"},
	{ID: "geipan", Title: "GEIPAN case file (France)", Group: gUAP, Modules: []string{profile.Sky},
		What: "The French space agency CNES's UAP office's public case base (about 3,300 cases), each graded A " +
			"(identified) to D (unidentified after investigation): one document and one report per case.",
		Publisher: "GEIPAN (CNES)", PublisherURL: "https://www.cnes-geipan.fr/",
		Licence: "Published for public consultation on cnes-geipan.fr. The site's robots.txt disallows automated access to " +
			"the case search and its export, so the app never downloads it: you download the CSV in a browser and upload it here.",
		LicenceURL: "https://www.cnes-geipan.fr/robots.txt", SourceURL: "https://www.cnes-geipan.fr/fr/recherche/cas",
		Size: "about 3 MB", Takes: "a few minutes", Upstream: "GEIPAN adds and reclassifies cases through the year; upload a new CSV to update",
		Upload: "geipan", Rows: "SELECT count(*) FROM documents WHERE source LIKE 'geipan://%'", RowsUnit: "cases",
		Next: "Places (geocoding) and Incidents in System → Analyses"},
	{ID: "nuforc", Title: "NUFORC reports", Group: gUAP, Modules: []string{profile.Sky},
		What: "The National UFO Reporting Center's public reports, 1925–2023 (about 96,000, mostly US), as cleaned for " +
			"TidyTuesday: one report per row with place coordinates. Self-reported and never adjudicated.",
		Publisher: "National UFO Reporting Center; cleaned by Jon Harmon for TidyTuesday", PublisherURL: "https://github.com/rfordatascience/tidytuesday/tree/main/data/2023/2023-06-20",
		Licence: "The TidyTuesday repository is CC0 1.0. NUFORC's own terms could not be read (its site answers automated " +
			"clients with a challenge) and the site is never accessed; personal research use, credited to NUFORC.",
		LicenceURL: "https://github.com/rfordatascience/tidytuesday/blob/main/LICENSE",
		SourceURL:  "https://github.com/rfordatascience/tidytuesday/tree/main/data/2023/2023-06-20",
		Size:       "about 20 MB", Takes: "20–40 minutes (most of it the search index)", Upstream: "a fixed snapshot of June 2023: nothing newer to fetch",
		Argv: []string{"catalog", "nuforc"}, Rows: "SELECT count(*) FROM sightings WHERE source_class='NUFORC report (self-reported)'",
		RowsUnit: "reports"},
	{ID: "nara-uap", Title: "National Archives UAP Records Collection (RG 615)", Group: gRecords, Modules: []string{profile.Sky},
		What: "The US National Archives' Unidentified Anomalous Phenomena Records Collection, set up by the 2024 NDAA: " +
			"records from the FAA, NSA, Air Force, OSD, State, NRC, FBI and ODNI, each with NARA's description and the text " +
			"NARA extracted from the file. One document per item; their graphs wait for “Graph of waiting documents”.",
		Publisher:    "US National Archives and Records Administration (National Archives Catalog dataset, AWS Open Data)",
		PublisherURL: "https://www.archives.gov/developer/national-archives-catalog-dataset",
		Licence: "US Government work. Fetched from the bulk dataset NARA publishes for download (not the Catalog API, whose " +
			"terms ask clients not to store what it returns). Items NARA marks as possibly under copyright are kept with " +
			"NARA's description only.",
		LicenceURL: "https://registry.opendata.aws/nara-national-archives-catalog/",
		SourceURL:  "https://nara-national-archives-catalog.s3.us-east-2.amazonaws.com/?list-type=2&prefix=descriptions/record-groups/rg_615/",
		Size:       "about 13 MB (some 340 files, 700 items)", Takes: "a few minutes, plus the search index",
		Upstream: "NARA refreshes the dataset about twice a year; agencies keep adding records",
		Argv:     []string{"catalog", "nara-uap"}, Every: 7 * 24 * time.Hour,
		Rows: "SELECT count(*) FROM documents WHERE source LIKE 'nara:%'", RowsUnit: "records",
		Extra: "SELECT count(*) FROM documents WHERE source LIKE 'nara:%' AND meta ? 'graph_pending'", ExtraUnit: "waiting for graph extraction",
		Next: "Graph of waiting documents in System → Analyses; for sightings, `process -c \"NARA UAP Records Collection (RG 615)\"`"},
	{ID: "skydata", Title: "Fireballs and launches", Group: gSky, Modules: []string{profile.Sky},
		What: "The reference files the sky checks compare each report with: NASA/JPL CNEOS fireball reports (1988 on) and " +
			"Jonathan McDowell's GCAT launch log and launch sites. The checks fetch them once; this downloads them again so " +
			"recent reports are checked against recent launches.",
		Publisher: "NASA/JPL Center for Near Earth Object Studies; Jonathan McDowell (GCAT)", PublisherURL: "https://cneos.jpl.nasa.gov/fireballs/",
		Licence:    "CNEOS: US Government work. GCAT: CC BY 4.0, credited as “data from GCAT (J. McDowell, planet4589.org/space/gcat)”.",
		LicenceURL: "https://planet4589.org/space/gcat/", SourceURL: "https://ssd-api.jpl.nasa.gov/doc/fireball.html",
		Size: "about 6 MB", Takes: "under a minute", Upstream: "both change every few days",
		Argv: []string{"skydata"}, Every: 7 * 24 * time.Hour,
		Files: []string{"cneos-fireballs.json", "launchlog.tsv", "sites.tsv"}},
	{ID: "refcounts", Title: "Official report counts", Group: gRef, Modules: []string{profile.Sky},
		What: "Official and survey report totals as reference points (the Canadian UFO Survey by year, AARO's cumulative " +
			"count), each with the URL it was read from. Shipped with the app and loaded on first start.",
		Publisher:    "Ufology Research (Canadian UFO Survey); AARO via the Senate hearing transcript on govinfo.gov",
		PublisherURL: "https://www.govinfo.gov/", Licence: "Figures with their citations (facts, not copied text); see each figure's source.",
		LicenceURL: "https://www.govinfo.gov/", Size: "built in", Takes: "seconds", Upstream: "updated with the app",
		Argv: []string{"refcounts"}, Rows: "SELECT count(*) FROM reference_counts", RowsUnit: "figures"},
	{ID: "starter", Title: "Starter collection", Group: gStarter, Areas: []string{"invisible-college"},
		What: "Public disclosure records (PURSUE, AARO, Project Blue Book) with their text, search index and extracted " +
			"sightings, packed and signed, so a new library has something in it.",
		Publisher: "US Government releases, packed by the Invisible College project", PublisherURL: "",
		Licence: "Public-domain US Government records; each collection's licence is in the pack's manifest.",
		Size:    "shown in the setup wizard", Takes: "a few minutes", Upstream: "a new pack comes with new releases",
		Link: "/setup?step=starter", LinkLabel: "Install in the setup wizard"},
	{ID: "starter-files", Title: "Original files for the starter collection", Group: gStarter, Areas: []string{"invisible-college"},
		What: "The starter collection comes with the text of its PURSUE and AARO documents, not the files themselves. With a " +
			"document's file in place, the reader shows the scanned pages, the image or the video.",
		Publisher: "US Department of War (PURSUE releases) and the All-domain Anomaly Resolution Office (AARO)",
		Licence:   "Public-domain US Government records.",
		Size:      "about 5.4 GB of PDFs, 18.4 GB of videos and 29 MB of images, if you add them all",
		Takes:     "as long as the downloads take; matching a file to its document takes seconds",
		Upstream:  "new PURSUE releases come out from time to time",
		Link:      "/add", LinkLabel: "Add documents"},
	{ID: "gbif", Title: "GBIF occurrence records", Group: gLive, Modules: []string{profile.Creatures},
		What: "Records of known animals near each report's place, asked from GBIF one report at a time by the " +
			"Known-animal check. Nothing is downloaded in bulk: GBIF's download service needs an account, and the " +
			"check needs only the few species near each place.",
		Publisher: "Global Biodiversity Information Facility", PublisherURL: "https://www.gbif.org/",
		Licence:    "Each record keeps its dataset's licence (CC0, CC BY or CC BY-NC); cite GBIF and the datasets.",
		LicenceURL: "https://www.gbif.org/terms", Size: "a few KB per report", Takes: "a second per request",
		Upstream: "continuous", Link: "/system/analyses", LinkLabel: "Known-animal check in System → Analyses"},
}

// Get is the data set with this id (nil = none).
func Get(id string) *Dataset {
	for i := range All {
		if All[i].ID == id {
			return &All[i]
		}
	}
	return nil
}

// On is whether the research area offers the data set.
func (d *Dataset) On(f profile.Features, area string) bool {
	for _, m := range d.Modules {
		if !f.Has(m) {
			return false
		}
	}
	return len(d.Areas) == 0 || slices.Contains(d.Areas, area)
}

// For is the data sets the area offers.
func For(f profile.Features, area string) []*Dataset {
	var out []*Dataset
	for i := range All {
		if All[i].On(f, area) {
			out = append(out, &All[i])
		}
	}
	return out
}

// Runnable: the page has a button that queues it (a command line or an upload).
func (d *Dataset) Runnable() bool { return len(d.Argv) > 0 || d.Upload != "" }

// Matches is whether a job's command line is a run of this data set (a dry run is not).
func (d *Dataset) Matches(argv []string) bool {
	if slices.Contains(argv, "--dry-run") {
		return false
	}
	if d.Upload == "geipan" {
		return (len(argv) == 3 && argv[0] == "catalog" && argv[1] == "geipan") ||
			(len(argv) >= 2 && argv[0] == "geipan" && slices.Contains(argv, "--apply"))
	}
	return len(d.Argv) > 0 && slices.Equal(argv, d.Argv)
}

// Run is a job of a data set.
type Run struct {
	ID                  int64
	Status, By, Summary string
	Error               string
	Created             time.Time
	Finished            *time.Time
	Argv                []string
	SourceUpdated       string // the command's result.source_updated (the newest change at the source), when it says
	Progress            string
}

// Active is whether the job is still to finish.
func (r *Run) Active() bool { return r != nil && (r.Status == "queued" || r.Status == "running") }

// runs is the data set's jobs, newest first (at most n): queued from the page (args.dataset) or by hand.
func (d *Dataset) runs(ctx context.Context, pool *pgxpool.Pool, n int, doneOnly bool) []*Run {
	first := ""
	if len(d.Argv) > 0 {
		first = d.Argv[0]
	} else if d.Upload == "geipan" {
		first = "catalog"
	}
	if first == "" {
		return nil
	}
	q := `SELECT id, status, coalesce(created_by,''), coalesce(result->>'summary',''), coalesce(error,''), created_at,
		finished_at, args->'argv', coalesce(result->'result'->>'source_updated',''), coalesce(progress->'lines'->>-1,'')
		FROM jobs WHERE kind='cli' AND (args->>'dataset' = $1 OR args->'argv'->>0 IN ($2, 'geipan'))`
	if doneOnly {
		q += ` AND status='done'`
	}
	q += ` ORDER BY id DESC LIMIT 200`
	rows, err := pool.Query(ctx, q, d.ID, first)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() && len(out) < n {
		var r Run
		var argv []byte
		if rows.Scan(&r.ID, &r.Status, &r.By, &r.Summary, &r.Error, &r.Created, &r.Finished, &argv, &r.SourceUpdated, &r.Progress) != nil {
			continue
		}
		json.Unmarshal(argv, &r.Argv)
		if d.Matches(r.Argv) {
			out = append(out, &r)
		}
	}
	return out
}

// Last is the latest run (nil = never); LastDone the latest that finished well.
func (d *Dataset) Last(ctx context.Context, pool *pgxpool.Pool) *Run {
	if r := d.runs(ctx, pool, 1, false); len(r) > 0 {
		return r[0]
	}
	return nil
}

func (d *Dataset) LastDone(ctx context.Context, pool *pgxpool.Pool) *Run {
	if r := d.runs(ctx, pool, 1, true); len(r) > 0 {
		return r[0]
	}
	return nil
}

// Count is what is imported (-1 = nothing to count); Extra the second count (-1 = none).
func (d *Dataset) Count(ctx context.Context, pool *pgxpool.Pool) (int64, int64) {
	n, x := int64(-1), int64(-1)
	if d.Rows != "" && pool.QueryRow(ctx, d.Rows).Scan(&n) != nil {
		n = -1
	}
	if d.Extra != "" && pool.QueryRow(ctx, d.Extra).Scan(&x) != nil {
		x = -1
	}
	return n, x
}

// FileState is a downloaded file in the shared sky cache: its name, size and when it was saved (zero = missing).
type FileState struct {
	Name  string
	Size  int64
	Saved time.Time
}

// SkyDir is the shared folder the sky files are kept in (tests point it elsewhere).
var SkyDir = func() string { return paths.CacheSub("sky") }

// FileStates is the state of the data set's files.
func (d *Dataset) FileStates() []FileState {
	var out []FileState
	for _, f := range d.Files {
		fs := FileState{Name: f}
		if st, err := os.Stat(filepath.Join(SkyDir(), f)); err == nil {
			fs.Size, fs.Saved = st.Size(), st.ModTime()
		}
		out = append(out, fs)
	}
	return out
}

// Queue queues a run of the data set's command line (argv: an upload's own command line) unless one is queued or
// running; it returns the job and whether it is new.
func (d *Dataset) Queue(ctx context.Context, pool *pgxpool.Pool, argv []string, by string) (int64, bool, error) {
	if r := d.Last(ctx, pool); r.Active() {
		return r.ID, false, nil
	}
	if argv == nil {
		argv = slices.Clone(d.Argv)
	}
	if len(argv) == 0 {
		return 0, false, fmt.Errorf("%s is not imported from here", d.Title)
	}
	id, err := jobs.Queue{Pool: pool}.EnqueueOpts(ctx, "cli", map[string]any{"argv": argv, "dataset": d.ID}, by,
		jobs.Opts{MaxAttempts: 1})
	return id, err == nil, err
}

// ── keep up to date ────────────────────────────────────────────────────────────────────────────────────────

// AutoKey is the setting listing the data sets kept up to date (comma-separated ids).
const AutoKey = "datasets_auto"

// AutoOn is the set switched on.
func AutoOn(ctx context.Context, pool *pgxpool.Pool) map[string]bool {
	var v string
	pool.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", AutoKey).Scan(&v)
	out := map[string]bool{}
	for _, id := range strings.Split(v, ",") {
		if d := Get(strings.TrimSpace(id)); d != nil && d.Every > 0 {
			out[d.ID] = true
		}
	}
	return out
}

// SetAuto switches one data set's automatic update.
func SetAuto(ctx context.Context, pool *pgxpool.Pool, id string, on bool) error {
	d := Get(id)
	if d == nil || (on && d.Every == 0) {
		return fmt.Errorf("%s cannot be kept up to date automatically", id)
	}
	cur := AutoOn(ctx, pool)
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
		AutoKey, strings.Join(ids, ","))
	return err
}

// Due is whether a data set kept up to date should run now: never run well, or its last good run is older than
// its interval (less an hour, so a weekly run keeps its night).
func (d *Dataset) Due(ctx context.Context, pool *pgxpool.Pool, now time.Time) bool {
	last := d.LastDone(ctx, pool)
	if last == nil || last.Finished == nil {
		return true
	}
	return now.Sub(*last.Finished) >= d.Every-time.Hour
}

// Every says the interval in words.
func EveryText(d time.Duration) string {
	switch {
	case d >= 7*24*time.Hour && d%(7*24*time.Hour) == 0:
		if d == 7*24*time.Hour {
			return "weekly"
		}
		return fmt.Sprintf("every %d weeks", d/(7*24*time.Hour))
	case d >= 24*time.Hour:
		if d == 24*time.Hour {
			return "daily"
		}
		return fmt.Sprintf("every %d days", d/(24*time.Hour))
	}
	return "every " + d.String()
}

// Auto is the automatic update, run by the hourly analyses.nightly job: once a day from analyses.NightlyHour,
// when no import is queued or running, each data set switched on (and offered in this area) that is due is
// queued. It returns what it did ("" = nothing switched on).
func Auto(ctx context.Context, pool *pgxpool.Pool, f profile.Features, area string, now time.Time) (string, error) {
	on := AutoOn(ctx, pool)
	if len(on) == 0 {
		return "", nil
	}
	today := now.Format("2006-01-02")
	var last string
	pool.QueryRow(ctx, "SELECT value FROM settings WHERE key='datasets_auto_last'").Scan(&last)
	if last == today || now.Hour() < analyses.NightlyHour {
		return "not due", nil
	}
	var busy int
	pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE status IN ('queued','running') AND (kind='feeds.check' OR
		(kind='cli' AND args->'argv'->>0 IN ('import','process','fetch','books','catalog','geipan','skydata')))`).Scan(&busy)
	if busy > 0 {
		return "imports still running; next hour", nil
	}
	var queued []string
	for _, d := range For(f, area) {
		if !on[d.ID] || d.Every == 0 || len(d.Argv) == 0 || !d.Due(ctx, pool, now) {
			continue
		}
		if id, fresh, err := d.Queue(ctx, pool, nil, "auto"); err == nil && fresh {
			queued = append(queued, fmt.Sprintf("%s (job %d)", d.ID, id))
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO settings(key, value) VALUES('datasets_auto_last', $1)
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, today); err != nil {
		return "", err
	}
	if len(queued) == 0 {
		return "no data set due", nil
	}
	return "queued " + strings.Join(queued, ", "), nil
}

// StarterSlugs are the collections of the starter pack. An installed pack's collections also carry their licence
// flag (settings.licence.shippable); the slugs find them in the database the pack was made from as well.
var StarterSlugs = []string{"pursue-releases", "aaro-imagery", "project-blue-book-index"}

// KindCount is the starter documents of one kind that lack their file, and the files' total size (Bytes, when
// every one of them records its size in meta.size; else SizeKnown is false).
type KindCount struct {
	Kind      string // pdf, video, image, other
	Missing   int
	Bytes     int64
	SizeKnown bool
}

// StarterSource is a starter collection that has documents with files, and the page its files come from.
type StarterSource struct{ Name, URL string }

// StarterFiles is what the starter collection lacks on this computer.
type StarterFiles struct {
	Installed bool // the area has starter collections with documents
	WithFile  int  // starter documents whose meta names a file
	Missing   int
	Kinds     []KindCount // pdf, video, image, other: only kinds with missing files
	Sources   []StarterSource
}

// StarterMissing counts the starter documents whose file is not on this computer (internal/docfile's rule, the
// reader's), by kind, with the sources to download them from. roots are the folders files may be read from.
func StarterMissing(ctx context.Context, pool *pgxpool.Pool, roots []string) (*StarterFiles, error) {
	out := &StarterFiles{}
	rows, err := pool.Query(ctx, `SELECT coalesce(d.kind, ''), d.meta, c.name, coalesce(c.source_url, '') FROM documents d
		JOIN collections c ON c.id = d.collection_id
		WHERE c.slug = ANY($1) OR c.settings->'licence'->>'shippable' = 'true' ORDER BY c.id, d.id`, StarterSlugs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	by := map[string]*KindCount{}
	seen := map[string]bool{}
	for rows.Next() {
		var kind, name, src string
		var raw []byte
		if err := rows.Scan(&kind, &raw, &name, &src); err != nil {
			return nil, err
		}
		out.Installed = true
		var meta map[string]any
		_ = json.Unmarshal(raw, &meta)
		ref := docfile.FromMeta(meta)
		if !ref.NamesFile {
			continue
		}
		out.WithFile++
		if !seen[name] {
			seen[name] = true
			out.Sources = append(out.Sources, StarterSource{name, src})
		}
		if !ref.Missing(roots) {
			continue
		}
		out.Missing++
		switch kind {
		case "pdf", "video", "image":
		default:
			kind = "other"
		}
		k := by[kind]
		if k == nil {
			k = &KindCount{Kind: kind, SizeKnown: true}
			by[kind] = k
		}
		k.Missing++
		if n, ok := meta["size"].(float64); ok && n > 0 {
			k.Bytes += int64(n)
		} else {
			k.SizeKnown = false
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, kind := range []string{"pdf", "video", "image", "other"} {
		if k := by[kind]; k != nil {
			out.Kinds = append(out.Kinds, *k)
		}
	}
	return out, nil
}
