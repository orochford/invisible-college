// Package feedpack is a research area's default news feeds and page watches: a reviewed JSON file per area in
// packs/ (embedded in the binary), added to an area's database when the area is created, or when the person
// clicks "Subscribe" (the setup wizard's news step, the dashboard's "Get started"). Feeds are never added to an
// area that already exists without that click.
//
// The same files are published in the public data repository (invisible-college-data, feeds/<area>.json, each
// with a detached Ed25519 signature in <area>.json.sig made with the update feed's keys) and downloaded by the
// app once a day (remote.go): the "recommended list". A newer signed list replaces the compiled-in one, and the
// areas that took the pack get its new entries (sync.go). It is one-way: a pack only names public sources and
// the app never sends anything back. Applying a pack only adds what the area lacks, never re-adds what the
// person removed, and only changes an entry the person has not edited.
package feedpack

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Format is the pack's "format" value; FormatVersion the newest format_version this build reads.
const (
	Format        = "invisible-college/feed-pack"
	FormatVersion = 1
)

//go:embed packs/*.json
var packs embed.FS

// Pack is one area's list of feeds and page watches.
type Pack struct {
	Format        string  `json:"format"`
	FormatVersion int     `json:"format_version"`
	ID            string  `json:"id"`                // stable name of the pack ("uap-news"); a later revision keeps it
	Version       int     `json:"version,omitempty"` // raised by one for every published change (the recommended list)
	Updated       string  `json:"updated,omitempty"` // date of that version (YYYY-MM-DD)
	Revision      string  `json:"revision"`          // date of this revision (YYYY-MM-DD)
	Area          string  `json:"area"`              // the research area (profile name) it is for
	Title         string  `json:"title"`
	Description   string  `json:"description,omitempty"`
	Reviewed      string  `json:"reviewed,omitempty"` // when a person last checked every source
	Feeds         []Feed  `json:"feeds"`
	Watches       []Watch `json:"watches"`
}

// Feed is an RSS or Atom feed (the News page's rss_feeds).
type Feed struct {
	Title        string `json:"title"`
	URL          string `json:"url"`
	EveryMinutes int    `json:"every_minutes"`
	Folder       string `json:"folder,omitempty"`
}

// Watch is a page watched for new files (`dixie job watch`, the feeds table): new links matching Match are
// downloaded into Collection.
type Watch struct {
	Name       string  `json:"name"`
	URL        string  `json:"url"`
	Collection string  `json:"collection"`
	Match      string  `json:"match,omitempty"`
	Follow     string  `json:"follow,omitempty"`
	EveryHours float64 `json:"every_hours"`
	// FirstCheck "baseline" (the default): the first check records the links the page has then without
	// downloading them, so only files published after subscribing are fetched (the starter collection has the
	// earlier ones). "download" fetches everything on the first check.
	FirstCheck string `json:"first_check,omitempty"`
}

var nameRx = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Parse reads and checks a pack.
func Parse(b []byte) (*Pack, error) {
	var p Pack
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("feed pack: %w", err)
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

func publicURL(u string) error {
	pu, err := url.Parse(u)
	if err != nil || (pu.Scheme != "https" && pu.Scheme != "http") || pu.Host == "" {
		return fmt.Errorf("%q is not an http(s) address", u)
	}
	h := strings.ToLower(pu.Hostname())
	if h == "localhost" || strings.HasPrefix(h, "127.") || h == "::1" || strings.HasSuffix(h, ".local") || !strings.Contains(h, ".") {
		return fmt.Errorf("%q is not a public address", u)
	}
	return nil
}

// Validate checks what a pack may contain: a known format, public http(s) addresses, sane intervals, unique
// feeds and watch names, and match patterns that compile.
func (p *Pack) Validate() error {
	if p.Format != Format {
		return fmt.Errorf("feed pack: format %q, want %q", p.Format, Format)
	}
	if p.FormatVersion < 1 || p.FormatVersion > FormatVersion {
		return fmt.Errorf("feed pack: format_version %d is not supported by this version of the app", p.FormatVersion)
	}
	if !nameRx.MatchString(p.ID) || !nameRx.MatchString(p.Area) {
		return errors.New("feed pack: id and area must be short lower-case names")
	}
	if _, err := time.Parse("2006-01-02", p.Revision); err != nil {
		return fmt.Errorf("feed pack %s: revision %q is not a date", p.ID, p.Revision)
	}
	if p.Version < 0 {
		return fmt.Errorf("feed pack %s: version %d", p.ID, p.Version)
	}
	if _, err := time.Parse("2006-01-02", p.Updated); p.Updated != "" && err != nil {
		return fmt.Errorf("feed pack %s: updated %q is not a date", p.ID, p.Updated)
	}
	seen := map[string]bool{}
	for i, f := range p.Feeds {
		if strings.TrimSpace(f.Title) == "" || len(f.Title) > 300 {
			return fmt.Errorf("feed pack %s: feed %d needs a title", p.ID, i+1)
		}
		if err := publicURL(f.URL); err != nil {
			return fmt.Errorf("feed pack %s: %s: %w", p.ID, f.Title, err)
		}
		if f.EveryMinutes < 15 || f.EveryMinutes > 7*24*60 {
			return fmt.Errorf("feed pack %s: %s: every_minutes must be 15 to 10080", p.ID, f.Title)
		}
		if seen[f.URL] || seen["title:"+f.Title] { // the title names the entry across versions (sync.go)
			return fmt.Errorf("feed pack %s: %s (%s) is listed twice", p.ID, f.Title, f.URL)
		}
		seen[f.URL], seen["title:"+f.Title] = true, true
	}
	for _, w := range p.Watches {
		if !nameRx.MatchString(w.Name) || seen["watch:"+w.Name] {
			return fmt.Errorf("feed pack %s: watch name %q is not a unique short lower-case name", p.ID, w.Name)
		}
		seen["watch:"+w.Name] = true
		if err := publicURL(w.URL); err != nil {
			return fmt.Errorf("feed pack %s: watch %s: %w", p.ID, w.Name, err)
		}
		if strings.TrimSpace(w.Collection) == "" {
			return fmt.Errorf("feed pack %s: watch %s needs a collection", p.ID, w.Name)
		}
		if w.EveryHours < 1 || w.EveryHours > 24*30 {
			return fmt.Errorf("feed pack %s: watch %s: every_hours must be 1 to 720", p.ID, w.Name)
		}
		for _, rx := range []string{w.Match, w.Follow} {
			if _, err := regexp.Compile(rx); rx != "" && err != nil {
				return fmt.Errorf("feed pack %s: watch %s: %w", p.ID, w.Name, err)
			}
		}
		if w.FirstCheck != "" && w.FirstCheck != "baseline" && w.FirstCheck != "download" {
			return fmt.Errorf("feed pack %s: watch %s: first_check is baseline or download", p.ID, w.Name)
		}
	}
	return nil
}

// Empty reports whether the pack has nothing to add.
func (p *Pack) Empty() bool { return p == nil || len(p.Feeds)+len(p.Watches) == 0 }

// Summary is "11 news feeds and 2 page watches".
func (p *Pack) Summary() string {
	if p.Empty() {
		return "no feeds"
	}
	var parts []string
	if n := len(p.Feeds); n > 0 {
		parts = append(parts, fmt.Sprintf("%d news feed%s", n, plural(n)))
	}
	if n := len(p.Watches); n > 0 {
		parts = append(parts, fmt.Sprintf("%d page watch%s", n, map[bool]string{true: "es", false: ""}[n != 1]))
	}
	return strings.Join(parts, " and ")
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// Builtin is the reviewed pack shipped for an area (nil when the area has none). A pack that fails Parse is a
// build error caught by the tests, so it is reported as none here.
func Builtin(area string) *Pack {
	b, err := packs.ReadFile("packs/" + area + ".json")
	if err != nil {
		return nil
	}
	p, err := Parse(b)
	if err != nil || p.Area != area {
		return nil
	}
	return p
}

// Areas lists the areas that have a built-in pack.
func Areas() []string {
	ents, _ := packs.ReadDir("packs")
	var out []string
	for _, e := range ents {
		out = append(out, strings.TrimSuffix(e.Name(), ".json"))
	}
	sort.Strings(out)
	return out
}

// DB is what Apply and the other helpers need (*pgxpool.Pool, *pgx.Conn, pgx.Tx).
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Result is what Apply added.
type Result struct {
	Feeds, Watches int // added now
	Kept           int // already there (left as they are)
}

func (r Result) String() string {
	s := fmt.Sprintf("%d news feed%s and %d page watch%s added", r.Feeds, plural(r.Feeds), r.Watches,
		map[bool]string{true: "es", false: ""}[r.Watches != 1])
	if r.Kept > 0 {
		s += fmt.Sprintf(" (%d already there)", r.Kept)
	}
	return s
}

// BaselineKey is the setting listing the watches whose next check is a baseline (Watch.FirstCheck).
const BaselineKey = "watch_baseline_pending"

// Apply adds the pack's feeds and watches the database lacks, in one transaction. What is there already (the
// same feed address or watch name) is kept as the person has it. It records the pack in settings
// (feedpack:<id> = revision) and that the area took it (StateKey: later versions of the list are applied, sync.go).
func Apply(ctx context.Context, db interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}, p *Pack) (Result, error) {
	return apply(ctx, db, p, true, true, true)
}

func apply(ctx context.Context, db interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}, p *Pack, feeds, watches, recordPack bool) (Result, error) {
	if p == nil {
		return Result{}, nil
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return Result{}, err
	}
	defer tx.Rollback(ctx)
	q := *p
	if !feeds {
		q.Feeds = nil
	}
	if !watches {
		q.Watches = nil
	}
	res, err := takeTx(ctx, tx, &q, feeds, watches)
	if err != nil {
		return res.Result, err
	}
	if recordPack {
		if _, err := tx.Exec(ctx, `INSERT INTO settings(key, value) VALUES($1, $2) ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`,
			"feedpack:"+p.ID, p.Revision); err != nil {
			return res.Result, err
		}
	}
	return res.Result, tx.Commit(ctx)
}

// BaselinePending is the set of watch names whose next check only records links.
func BaselinePending(ctx context.Context, db DB) map[string]bool {
	out := map[string]bool{}
	var v string
	if db.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", BaselineKey).Scan(&v) == nil {
		var names []string
		json.Unmarshal([]byte(v), &names)
		for _, n := range names {
			out[n] = true
		}
	}
	return out
}

func saveBaseline(ctx context.Context, db DB, set map[string]bool) error {
	names := []string{}
	for n := range set {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) == 0 {
		_, err := db.Exec(ctx, "DELETE FROM settings WHERE key=$1", BaselineKey)
		return err
	}
	b, _ := json.Marshal(names)
	_, err := db.Exec(ctx, `INSERT INTO settings(key, value) VALUES($1, $2) ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`,
		BaselineKey, string(b))
	return err
}

// BaselineDone takes a watch off the pending list once its baseline check has run.
func BaselineDone(ctx context.Context, db DB, name string) error {
	set := BaselinePending(ctx, db)
	if !set[name] {
		return nil
	}
	delete(set, name)
	return saveBaseline(ctx, db, set)
}

// Count is how many news feeds and page watches the area has.
func Count(ctx context.Context, db DB) (feeds, watches int, err error) {
	if err = db.QueryRow(ctx, "SELECT count(*) FROM rss_feeds").Scan(&feeds); err != nil {
		return
	}
	err = db.QueryRow(ctx, "SELECT count(*) FROM feeds").Scan(&watches)
	return
}
