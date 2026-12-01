package feedpack

// Keeping an area in step with its recommended list. An area "took" the pack's feeds and/or watches when the
// pack was applied to it (a new area, auto-subscribe, the setup wizard, "Add the missing ones"); only those
// parts follow later versions of the list. What the app added or adopted is remembered per area in settings
// (StateKey), entry by entry (a feed by its title, a watch by its name) with the values it set, so that:
//
//   - an entry new in the list is added;
//   - an entry the person removed (it was added, and is gone now) is remembered as removed and never re-added
//     by an update (only an explicit "Add the missing ones" brings it back);
//   - an entry dropped from the list is left where it is (Dropped names them for the Sources tab);
//   - an entry whose address or settings changed in the list is changed in the area only when the person has
//     not edited it (the area's row still has the values the app set).

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"dixie/internal/news"
)

// StateKey is the setting holding what the area took from the pack.
func StateKey(id string) string { return "feedpack_state:" + id }

// entry is the values the app set for one feed or watch.
type entry struct {
	URL          string  `json:"url"`
	Title        string  `json:"title,omitempty"`
	Folder       string  `json:"folder,omitempty"`
	EveryMinutes int     `json:"every_minutes,omitempty"`
	Collection   string  `json:"collection,omitempty"`
	Match        string  `json:"match,omitempty"`
	Follow       string  `json:"follow,omitempty"`
	EveryHours   float64 `json:"every_hours,omitempty"`
}

func (a entry) same(b entry) bool {
	return a.URL == b.URL && a.Title == b.Title && a.Folder == b.Folder && a.EveryMinutes == b.EveryMinutes &&
		a.Collection == b.Collection && a.Match == b.Match && a.Follow == b.Follow && math.Abs(a.EveryHours-b.EveryHours) < 0.01
}

func feedEntry(f Feed) entry {
	return entry{URL: f.URL, Title: f.Title, Folder: f.Folder, EveryMinutes: f.EveryMinutes}
}
func watchEntry(w Watch) entry {
	return entry{URL: w.URL, Collection: w.Collection, Match: w.Match, Follow: w.Follow, EveryHours: w.EveryHours}
}

// State is StateKey's value.
type State struct {
	Version        int              `json:"version"` // the list version last applied
	Feeds          bool             `json:"feeds"`   // the area took the pack's news feeds
	Watches        bool             `json:"watches"` // ... and its page watches
	FeedEntries    map[string]entry `json:"feed_entries"`
	WatchEntries   map[string]entry `json:"watch_entries"`
	RemovedFeeds   []string         `json:"removed_feeds"`   // titles
	RemovedWatches []string         `json:"removed_watches"` // names
}

func has(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func without(l []string, s string) []string {
	out := []string{}
	for _, x := range l {
		if x != s {
			out = append(out, x)
		}
	}
	return out
}

// LoadState reads the area's state for pack id (ok=false: none recorded).
func LoadState(ctx context.Context, db DB, id string) (State, bool) {
	var st State
	v, ok := setting(ctx, db, StateKey(id))
	if !ok || json.Unmarshal([]byte(v), &st) != nil {
		return State{}, false
	}
	return st, true
}

func saveState(ctx context.Context, db DB, id string, st State) error {
	sort.Strings(st.RemovedFeeds)
	sort.Strings(st.RemovedWatches)
	b, _ := json.Marshal(st)
	return record(ctx, db, StateKey(id), string(b))
}

// areaRows is what the area has: news feeds by address, page watches by name.
type areaRows struct {
	feeds   map[string]entry
	watches map[string]entry
}

func readRows(ctx context.Context, tx pgx.Tx) (areaRows, error) {
	r := areaRows{feeds: map[string]entry{}, watches: map[string]entry{}}
	rows, err := tx.Query(ctx, "SELECT url, title, folder, every_minutes FROM rss_feeds")
	if err != nil {
		return r, err
	}
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.URL, &e.Title, &e.Folder, &e.EveryMinutes); err != nil {
			rows.Close()
			return r, err
		}
		r.feeds[e.URL] = e
	}
	rows.Close()
	rows, err = tx.Query(ctx, "SELECT name, url, collection, coalesce(match, ''), coalesce(follow, ''), every_hours FROM feeds")
	if err != nil {
		return r, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var e entry
		var every float32
		if err := rows.Scan(&name, &e.URL, &e.Collection, &e.Match, &e.Follow, &every); err != nil {
			return r, err
		}
		e.EveryHours = math.Round(float64(every)*100) / 100
		r.watches[name] = e
	}
	return r, rows.Err()
}

// legacyState is the state of an area that took the pack before states were recorded (Apply set feedpack:<id>):
// the compiled-in pack's entries it still has were added, the ones it lacks were removed by the person.
func legacyState(ctx context.Context, tx pgx.Tx, id, area string) (State, bool, error) {
	_, applied := setting(ctx, tx, "feedpack:"+id)
	if v, ok := setting(ctx, tx, "feedpack_auto:"+id); ok && strings.HasPrefix(v, "added") {
		applied = true
	}
	b := Builtin(area)
	if !applied || b == nil || b.ID != id {
		return State{}, false, nil
	}
	rows, err := readRows(ctx, tx)
	if err != nil {
		return State{}, false, err
	}
	st := State{Version: b.Version, Feeds: true, Watches: true, FeedEntries: map[string]entry{}, WatchEntries: map[string]entry{}}
	for _, f := range b.Feeds {
		f.URL = news.MovedTo(ctx, tx, f.URL)
		if _, ok := rows.feeds[f.URL]; ok {
			st.FeedEntries[f.Title] = feedEntry(f)
		} else {
			st.RemovedFeeds = append(st.RemovedFeeds, f.Title)
		}
	}
	for _, w := range b.Watches {
		if _, ok := rows.watches[w.Name]; ok {
			st.WatchEntries[w.Name] = watchEntry(w)
		} else {
			st.RemovedWatches = append(st.RemovedWatches, w.Name)
		}
	}
	return st, true, nil
}

// SyncResult is what Sync (or Apply) did.
type SyncResult struct {
	Result
	Updated int      // entries changed to the list's new values
	Edited  int      // entries the list changed but the person had edited (left alone)
	Removed int      // entries the person had removed (not re-added)
	Changes []string // what changed, for the log
}

func (r SyncResult) String() string {
	if len(r.Changes) == 0 {
		return "nothing to change"
	}
	return strings.Join(r.Changes, "; ")
}

// Sync brings an area that took the pack up to p: new entries added, edited and removed ones left alone. An
// area that never took the pack is not touched (taken=false).
func Sync(ctx context.Context, db interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}, p *Pack) (res SyncResult, taken bool, err error) {
	if p == nil {
		return res, false, nil
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return res, false, err
	}
	defer tx.Rollback(ctx)
	st, ok := LoadState(ctx, tx, p.ID)
	if !ok {
		if st, ok, err = legacyState(ctx, tx, p.ID, p.Area); err != nil || !ok {
			return res, false, err
		}
	}
	if !st.Feeds && !st.Watches {
		return res, false, nil
	}
	if res, err = syncTx(ctx, tx, p, &st, false, false, false); err != nil {
		return res, true, err
	}
	if err := saveState(ctx, tx, p.ID, st); err != nil {
		return res, true, err
	}
	return res, true, tx.Commit(ctx)
}

// takeTx is Apply's part: the area takes the pack's feeds and/or watches (recorded in its state), and what it
// lacks of them is added, including entries it had removed (the person asked).
func takeTx(ctx context.Context, tx pgx.Tx, p *Pack, feeds, watches bool) (SyncResult, error) {
	st, ok := LoadState(ctx, tx, p.ID)
	if !ok {
		var err error
		if st, ok, err = legacyState(ctx, tx, p.ID, p.Area); err != nil {
			return SyncResult{}, err
		}
	}
	st.Feeds, st.Watches = st.Feeds || feeds, st.Watches || watches
	res, err := syncTx(ctx, tx, p, &st, true, feeds, watches)
	if err != nil {
		return res, err
	}
	return res, saveState(ctx, tx, p.ID, st)
}

// syncTx applies p to the area per st. readd: the parts named (readdFeeds, readdWatches) are applied on the
// person's request, so entries they had removed are added again.
func syncTx(ctx context.Context, tx pgx.Tx, p *Pack, st *State, readd, readdFeeds, readdWatches bool) (SyncResult, error) {
	var res SyncResult
	if st.FeedEntries == nil {
		st.FeedEntries = map[string]entry{}
	}
	if st.WatchEntries == nil {
		st.WatchEntries = map[string]entry{}
	}
	rows, err := readRows(ctx, tx)
	if err != nil {
		return res, err
	}
	if st.Feeds {
		force := readd && readdFeeds
		for _, f := range p.Feeds {
			// an address the app moved (a permanent redirect, a rediscovered feed) stands for the new one: the
			// list never adds the old address back beside it
			f.URL = news.MovedTo(ctx, tx, f.URL)
			want := feedEntry(f)
			if force {
				st.RemovedFeeds = without(st.RemovedFeeds, f.Title)
			} else if has(st.RemovedFeeds, f.Title) {
				res.Removed++
				continue
			}
			if _, ok := rows.feeds[f.URL]; ok { // the area has this address (as the app set it, or the person's own)
				// the list moved the feed to an address the area already has: the old subscription, if the
				// person left it as the app set it, is merged into the one at the new address (never two)
				if prev, seen := st.FeedEntries[f.Title]; seen && prev.URL != f.URL {
					if row, present := rows.feeds[prev.URL]; present && row.same(prev) {
						if err := relocateFeed(ctx, tx, prev.URL, f.URL); err != nil {
							return res, err
						}
						delete(rows.feeds, prev.URL)
						res.Changes = append(res.Changes, fmt.Sprintf("feed %s merged into %s", f.Title, f.URL))
					}
				}
				if prev, seen := st.FeedEntries[f.Title]; !seen || prev.URL != f.URL || readd {
					st.FeedEntries[f.Title] = want
				}
				if prev := st.FeedEntries[f.Title]; !prev.same(want) {
					if row := rows.feeds[f.URL]; row.same(prev) {
						if _, err := tx.Exec(ctx, "UPDATE rss_feeds SET title=$2, folder=$3, every_minutes=$4 WHERE url=$1",
							f.URL, f.Title, f.Folder, f.EveryMinutes); err != nil {
							return res, err
						}
						st.FeedEntries[f.Title] = want
						res.Updated++
						res.Changes = append(res.Changes, "feed "+f.Title+" updated")
					} else {
						res.Edited++
					}
				}
				res.Kept++
				continue
			}
			prev, seen := st.FeedEntries[f.Title]
			if _, old := rows.feeds[prev.URL]; seen && (!force || old) {
				row, present := rows.feeds[prev.URL]
				if !present { // the person removed it (or gave it another address): never re-added
					st.RemovedFeeds = append(st.RemovedFeeds, f.Title)
					delete(st.FeedEntries, f.Title)
					res.Removed++
					continue
				}
				if !row.same(prev) { // the list moved it, but the person edited it: theirs stays
					res.Edited++
					res.Kept++
					continue
				}
				if err := relocateFeed(ctx, tx, prev.URL, f.URL); err != nil { // the address, with a note in its history
					return res, err
				}
				if _, err := tx.Exec(ctx, "UPDATE rss_feeds SET title=$2, folder=$3, every_minutes=$4 WHERE url=$1",
					f.URL, f.Title, f.Folder, f.EveryMinutes); err != nil {
					return res, err
				}
				st.FeedEntries[f.Title] = want
				res.Updated++
				res.Changes = append(res.Changes, fmt.Sprintf("feed %s moved to %s", f.Title, f.URL))
				continue
			}
			tag, err := tx.Exec(ctx, `INSERT INTO rss_feeds(url, title, folder, every_minutes) VALUES($1,$2,$3,$4)
				ON CONFLICT (url) DO NOTHING`, f.URL, f.Title, f.Folder, f.EveryMinutes)
			if err != nil {
				return res, err
			}
			st.FeedEntries[f.Title] = want
			if tag.RowsAffected() == 1 {
				res.Feeds++
				res.Changes = append(res.Changes, "feed "+f.Title+" added")
			} else {
				res.Kept++
			}
		}
	}
	if st.Watches {
		force := readd && readdWatches
		pending := BaselinePending(ctx, tx)
		baseline := false
		for _, w := range p.Watches {
			want := watchEntry(w)
			if force {
				st.RemovedWatches = without(st.RemovedWatches, w.Name)
			} else if has(st.RemovedWatches, w.Name) {
				res.Removed++
				continue
			}
			row, present := rows.watches[w.Name]
			prev, seen := st.WatchEntries[w.Name]
			switch {
			case present && (!seen || readd):
				st.WatchEntries[w.Name] = want // the area has it already: adopted as it is
				res.Kept++
			case present && prev.same(want):
				res.Kept++
			case present && !row.same(prev):
				res.Edited++
				res.Kept++
			case present:
				var match, follow any
				if w.Match != "" {
					match = w.Match
				}
				if w.Follow != "" {
					follow = w.Follow
				}
				if _, err := tx.Exec(ctx, "UPDATE feeds SET url=$2, collection=$3, match=$4, follow=$5, every_hours=$6 WHERE name=$1",
					w.Name, w.URL, w.Collection, match, follow, w.EveryHours); err != nil {
					return res, err
				}
				if prev.URL != w.URL && w.FirstCheck != "download" { // a moved page: only files new after the move
					pending[w.Name], baseline = true, true
				}
				st.WatchEntries[w.Name] = want
				res.Updated++
				res.Changes = append(res.Changes, "page watch "+w.Name+" updated")
			case seen && !force: // it was added and is gone: the person removed it
				st.RemovedWatches = append(st.RemovedWatches, w.Name)
				delete(st.WatchEntries, w.Name)
				res.Removed++
			default:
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
				st.WatchEntries[w.Name] = want
				if tag.RowsAffected() == 1 {
					res.Watches++
					res.Changes = append(res.Changes, "page watch "+w.Name+" added")
					if w.FirstCheck != "download" {
						pending[w.Name], baseline = true, true
					}
				} else {
					res.Kept++
				}
			}
		}
		if baseline {
			if err := saveBaseline(ctx, tx, pending); err != nil {
				return res, err
			}
		}
	}
	if p.Version > st.Version {
		st.Version = p.Version
	}
	return res, nil
}

// relocateFeed moves the subscription at oldURL to newURL (news.RelocateTx: merged into the feed already there, if
// any), noting that the recommended list gave the new address.
func relocateFeed(ctx context.Context, tx pgx.Tx, oldURL, newURL string) error {
	var id int64
	if err := tx.QueryRow(ctx, "SELECT id FROM rss_feeds WHERE url=$1", oldURL).Scan(&id); err != nil {
		return err
	}
	_, _, err := news.RelocateTx(ctx, tx, id, oldURL, newURL, news.NoteList, "")
	return err
}

// DroppedEntry is a feed or watch the area has from an earlier list that the current list no longer names.
type DroppedEntry struct {
	Kind string // "feed" or "watch"
	Name string // the feed's title or the watch's name
	URL  string
}

// Dropped lists the area's entries from earlier versions of the list that p no longer has (still subscribed).
func Dropped(ctx context.Context, db DB, p *Pack) []DroppedEntry {
	if p == nil {
		return nil
	}
	st, ok := LoadState(ctx, db, p.ID)
	if !ok {
		return nil
	}
	inFeeds, inWatches := map[string]bool{}, map[string]bool{}
	for _, f := range p.Feeds {
		inFeeds[f.Title] = true
	}
	for _, w := range p.Watches {
		inWatches[w.Name] = true
	}
	var out []DroppedEntry
	for title, e := range st.FeedEntries {
		var n int
		if !inFeeds[title] && db.QueryRow(ctx, "SELECT count(*) FROM rss_feeds WHERE url=$1", e.URL).Scan(&n) == nil && n > 0 {
			out = append(out, DroppedEntry{Kind: "feed", Name: title, URL: e.URL})
		}
	}
	for name, e := range st.WatchEntries {
		var n int
		if !inWatches[name] && db.QueryRow(ctx, "SELECT count(*) FROM feeds WHERE name=$1", name).Scan(&n) == nil && n > 0 {
			out = append(out, DroppedEntry{Kind: "watch", Name: name, URL: e.URL})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind+out[i].Name < out[j].Kind+out[j].Name })
	return out
}
