// Package feedpack is a research area's default news feeds and page watches: a reviewed JSON file per area in
// packs/ (embedded in the binary), added to an area's database when the area is created, or when the person
// clicks "Subscribe" (the setup wizard's news step, the dashboard's "Get started"). Feeds are never added to an
// area that already exists without that click.
//
// The format is meant to travel on its own later, as a "feed pack" published in the public data repository
// (invisible-college-data) and downloaded by the app. It is one-way: a pack only names public sources, the app
// never sends anything back, and applying it only adds what the area lacks (a feed or watch the person already
// has, edited or not, is left alone). A downloaded pack will come in the same Ed25519 envelope as starter.json
// and the update feed (internal/update.Sign, the same keys), whose payload is exactly this JSON; Parse is what
// checks the payload once the signature is verified. The download is not built yet.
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
	ID            string  `json:"id"`       // stable name of the pack ("uap-news"); a later revision keeps it
	Revision      string  `json:"revision"` // date of this revision (YYYY-MM-DD)
	Area          string  `json:"area"`     // the research area (profile name) it is for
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
		if seen[f.URL] {
			return fmt.Errorf("feed pack %s: %s is listed twice", p.ID, f.URL)
		}
		seen[f.URL] = true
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
// (feedpack:<id> = revision).
func Apply(ctx context.Context, db interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}, p *Pack) (Result, error) {
	return apply(ctx, db, p, true)
}

func apply(ctx context.Context, db interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}, p *Pack, recordPack bool) (Result, error) {
	var res Result
	if p == nil {
		return res, nil
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return res, err
	}
	defer tx.Rollback(ctx)
	for _, f := range p.Feeds {
		tag, err := tx.Exec(ctx, `INSERT INTO rss_feeds(url, title, folder, every_minutes) VALUES($1,$2,$3,$4)
			ON CONFLICT (url) DO NOTHING`, f.URL, f.Title, f.Folder, f.EveryMinutes)
		if err != nil {
			return res, err
		}
		if tag.RowsAffected() == 1 {
			res.Feeds++
		} else {
			res.Kept++
		}
	}
	pending := BaselinePending(ctx, tx)
	for _, w := range p.Watches {
		var match, follow any
		if w.Match != "" {
			match = w.Match
		}
		if w.Follow != "" {
			follow = w.Follow
		}
		tag, err := tx.Exec(ctx, `INSERT INTO feeds(name, url, collection, match, follow, every_hours) VALUES($1,$2,$3,$4,$5,$6)
			ON CONFLICT (name) DO NOTHING`, w.Name, w.URL, w.Collection, match, follow, w.EveryHours)
		if err != nil {
			return res, err
		}
		if tag.RowsAffected() == 1 {
			res.Watches++
			if w.FirstCheck != "download" {
				pending[w.Name] = true
			}
		} else {
			res.Kept++
		}
	}
	if err := saveBaseline(ctx, tx, pending); err != nil {
		return res, err
	}
	if !recordPack {
		return res, tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO settings(key, value) VALUES($1, $2) ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`,
		"feedpack:"+p.ID, p.Revision); err != nil {
		return res, err
	}
	return res, tx.Commit(ctx)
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
