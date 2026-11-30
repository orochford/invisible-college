package feedpack

// Auto-subscribe: on start (`serve`), an existing area whose profile has a default pack gets it when the area has
// no news feeds and no page watches at all, unless the person dismissed the pack (the dashboard's "Get started"
// item, or the setup wizard's news step put off) or the pack was applied before. The outcome is recorded in
// settings (AutoKey), so it happens at most once: deleting every feed later does not bring them back, and an
// area that had its own feeds when it was first looked at is never touched afterwards.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// AutoKey is the setting recording what auto-subscribe decided for a pack: "added <date>: <what>",
// "dismissed", "had its own feeds" or "applied before".
func AutoKey(p *Pack) string { return "feedpack_auto:" + p.ID }

// AutoOutcome is what AutoSubscribe did.
type AutoOutcome struct {
	Added  bool
	Result Result
	Why    string // why nothing was added ("" when Added)
}

// Log is the line `serve` logs: "added the default UAP feeds: 11 feeds, 2 watches".
func (o AutoOutcome) Log(p *Pack) string {
	if o.Added {
		return fmt.Sprintf("added the default %s: %d feeds, %d watches", packNoun(p), o.Result.Feeds, o.Result.Watches)
	}
	return "default " + packNoun(p) + " not added: " + o.Why
}

// packNoun is "UAP feeds" for the uap-news pack, else "feeds (<id>)".
func packNoun(p *Pack) string {
	if p.ID == "uap-news" {
		return "UAP feeds"
	}
	return "feeds (" + p.ID + ")"
}

type autoDB interface {
	DB
	Begin(ctx context.Context) (pgx.Tx, error)
}

func setting(ctx context.Context, db DB, key string) (string, bool) {
	var v string
	err := db.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", key).Scan(&v)
	return v, err == nil
}

func record(ctx context.Context, db DB, key, value string) error {
	_, err := db.Exec(ctx, `INSERT INTO settings(key, value) VALUES($1, $2) ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`,
		key, value)
	return err
}

// AutoSubscribe adds the pack to an area that has nothing, once. dismissedKeys are the settings holding the
// dashboard's dismissed "Get started" items (a comma-separated list; "feeds" or "all" counts as a dismissal);
// wizardSkipped is the setup wizard's news step being put off.
func AutoSubscribe(ctx context.Context, db autoDB, p *Pack, dismissedKeys []string, wizardSkipped bool) (AutoOutcome, error) {
	if p.Empty() {
		return AutoOutcome{Why: "the area has no default feeds"}, nil
	}
	key := AutoKey(p)
	if v, ok := setting(ctx, db, key); ok {
		return AutoOutcome{Why: "decided before (" + v + ")"}, nil
	}
	if _, ok := setting(ctx, db, "feedpack:"+p.ID); ok {
		return AutoOutcome{Why: "applied before"}, record(ctx, db, key, "applied before")
	}
	for _, k := range dismissedKeys {
		v, _ := setting(ctx, db, k)
		for _, id := range strings.Split(v, ",") {
			if id = strings.TrimSpace(id); id == "feeds" || id == "all" {
				return AutoOutcome{Why: "dismissed"}, record(ctx, db, key, "dismissed")
			}
		}
	}
	if wizardSkipped {
		return AutoOutcome{Why: "dismissed in the setup wizard"}, record(ctx, db, key, "dismissed")
	}
	feeds, watches, err := Count(ctx, db)
	if err != nil {
		return AutoOutcome{}, err
	}
	if feeds+watches > 0 {
		why := fmt.Sprintf("the area has %d feed(s) and %d page watch(es) of its own", feeds, watches)
		return AutoOutcome{Why: why}, record(ctx, db, key, "had its own feeds")
	}
	res, err := Apply(ctx, db, p)
	if err != nil {
		return AutoOutcome{}, err
	}
	out := AutoOutcome{Added: true, Result: res}
	return out, record(ctx, db, key, "added "+time.Now().UTC().Format("2006-01-02")+": "+res.String())
}

// Dismiss records that the person does not want the pack added automatically (the News page's "Not now").
func Dismiss(ctx context.Context, db DB, p *Pack) error {
	if p == nil {
		return errors.New("no default feeds for this area")
	}
	return record(ctx, db, AutoKey(p), "dismissed")
}

// MarkBaseline makes a watch's next check a baseline: the links its page has then are recorded as seen, not
// downloaded (a watch added after importing the page's files, so only files published later are fetched).
func MarkBaseline(ctx context.Context, db DB, name string) error {
	set := BaselinePending(ctx, db)
	set[name] = true
	return saveBaseline(ctx, db, set)
}

// ApplyWatches adds only the pack's page watches the area lacks (the News page's Sources tab).
func ApplyWatches(ctx context.Context, db interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}, p *Pack) (Result, error) {
	if p == nil {
		return Result{}, nil
	}
	q := *p
	q.Feeds = nil
	return applyPart(ctx, db, &q)
}

// ApplyFeeds adds only the pack's news feeds the area lacks (the News page's Feeds tab).
func ApplyFeeds(ctx context.Context, db interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}, p *Pack) (Result, error) {
	if p == nil {
		return Result{}, nil
	}
	q := *p
	q.Watches = nil
	return applyPart(ctx, db, &q)
}

// applyPart is Apply without recording the pack as applied (only part of it was asked for).
func applyPart(ctx context.Context, db interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}, p *Pack) (Result, error) {
	return apply(ctx, db, p, false)
}
