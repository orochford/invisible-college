package clijobs

// The database-only modes of `dixie watch` (cli.job_watch, dixie/feeds.py) and `dixie news` (cli.job_news,
// dixie/rss.py, news_intel's watchlist). Modes that download, import, save articles or ask a model stay in
// Python: news refresh, add and import-opml (subscribing reads
// the feed and scores its items), save (embeddings), score, and sightings other than on/off.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
)

func init() {
	register(&Command{
		Name: "watch",
		Opts: []Opt{Str("--collection", nil).S("-c"), Str("--match", nil), Str("--follow", nil), Float("--every", 24),
			Bool("--due"), Bool("--baseline"), Bool("--no-process")},
		Pos: []Pos{{Dest: "action", Optional: true, Choices: []string{"list", "check", "add", "remove", "enable", "disable"}},
			{Dest: "names", Rest: true}},
		Run: runWatch,
	})
	register(&Command{
		Name: "news",
		Opts: []Opt{Str("--folder", ""), Int("--every", 60), Str("--auto", nil), Bool("--due"), Bool("--unread"),
			Int("--feed", nil), Str("--search", nil), Int("--limit", 30), Str("--collection", nil).S("-c"), Bool("--redo"),
			Bool("--backfill"), Int("--relevant", nil)},
		Pos: []Pos{{Dest: "action", Optional: true, Choices: []string{"list", "refresh", "add", "remove", "items", "save",
			"import-opml", "export-opml", "schedule", "score", "watch", "sightings"}}, {Dest: "args", Rest: true}},
		Run: runNews,
	})
}

// actionOf is the positional action (nargs="?", default "list").
func actionOf(a Args) string {
	if s := a.Str("action"); s != "" {
		return s
	}
	return "list"
}

// pyG is f"{x:g}".
func pyGen(x float64) string {
	if math.IsInf(x, 0) || math.IsNaN(x) {
		return map[bool]string{true: "inf", false: "-inf"}[x > 0]
	}
	return fmt.Sprintf("%.6g", x)
}

// ── watch ─────────────────────────────────────────────────────────────────────────────────────────────────────

type watchFeed struct {
	ID                    int64
	Name, URL, Collection string
	Match, Follow         *string
	EveryHours            float32
	Enabled               bool
	LastChecked           *time.Time
	LastReport, LastError *string
	Seen                  int64
	Status                string // '' or 'blocked' (migration 0021)
}

func listWatchFeeds(ctx context.Context, env *Env) ([]watchFeed, error) {
	rs, err := env.Pool.Query(ctx, "SELECT f.id, f.name, f.url, f.collection, f.match, f.follow, f.every_hours, f.enabled, "+
		"f.last_checked, f.last_report, f.last_error, (SELECT count(*) FROM feed_links l WHERE l.feed_id=f.id) AS seen, f.status "+
		"FROM feeds f ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []watchFeed
	for rs.Next() {
		var f watchFeed
		if err := rs.Scan(&f.ID, &f.Name, &f.URL, &f.Collection, &f.Match, &f.Follow, &f.EveryHours, &f.Enabled,
			&f.LastChecked, &f.LastReport, &f.LastError, &f.Seen, &f.Status); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rs.Err()
}

func hoursDur(h float32) time.Duration { return time.Duration(float64(h) * float64(time.Hour)) }

// blockedEveryHours is how often a watch whose site refuses automated access is still tried: weekly, so the app
// isn't knocking on a closed door every day.
const blockedEveryHours = 7 * 24

// watchEvery is the watch's interval: its own, or at least weekly while its site blocks the app.
func watchEvery(f watchFeed) time.Duration {
	if f.Status == "blocked" && f.EveryHours < blockedEveryHours {
		return hoursDur(blockedEveryHours)
	}
	return hoursDur(f.EveryHours)
}

// describeWatch is feeds.describe.
func describeWatch(feeds []watchFeed) string {
	if len(feeds) == 0 {
		return "no feeds yet: `watch add <name> <page URL> -c <collection>`"
	}
	var lines []string
	now := time.Now()
	for _, f := range feeds {
		last, nxt := "never", ""
		if f.LastChecked != nil {
			last = f.LastChecked.UTC().Format("2006-01-02 15:04")
		}
		switch {
		case !f.Enabled:
			nxt = "off"
		case f.LastChecked == nil || !f.LastChecked.Add(hoursDur(f.EveryHours)).After(now):
			nxt = "due now"
		default:
			nxt = f.LastChecked.Add(hoursDur(f.EveryHours)).UTC().Format("2006-01-02 15:04")
		}
		l := fmt.Sprintf("- **%s** → %s · every %s h · last check %s · next %s · %d link(s) seen\n  %s", f.Name,
			f.Collection, pyGen(float64(f.EveryHours)), last, nxt, f.Seen, f.URL)
		if f.LastReport != nil && *f.LastReport != "" {
			l += "\n  last: " + *f.LastReport
		}
		if f.LastError != nil && *f.LastError != "" {
			l += "\n  error: " + *f.LastError
		}
		lines = append(lines, l)
	}
	return strings.Join(lines, "\n")
}

func runWatch(ctx context.Context, env *Env, a Args) (any, error) {
	names := a.Strs("names")
	switch act := actionOf(a); act {
	case "list":
		feeds, err := listWatchFeeds(ctx, env)
		if err != nil {
			return nil, err
		}
		env.Say(describeWatch(feeds))
		return 0, nil
	case "add":
		if len(names) != 2 || a.Str("collection") == "" {
			return nil, valueError("usage: watch add NAME URL -c COLLECTION [--match RE] [--every HOURS] [--baseline]")
		}
		var match, follow *string
		if m := a.Str("match"); m != "" {
			if _, err := compilePy(m); err != nil {
				return nil, &PyError{"error", err.Error()}
			}
		}
		if a.Has("match") {
			m := a.Str("match")
			match = &m
		}
		if a.Has("follow") {
			f := a.Str("follow")
			follow = &f
		}
		var name, coll string
		var every float32
		if err := env.Pool.QueryRow(ctx, "INSERT INTO feeds(name,url,collection,match,follow,every_hours) VALUES($1,$2,$3,$4,$5,$6) "+
			"ON CONFLICT(name) DO UPDATE SET url=EXCLUDED.url, collection=EXCLUDED.collection, match=EXCLUDED.match, "+
			"follow=EXCLUDED.follow, every_hours=EXCLUDED.every_hours RETURNING name, collection, every_hours",
			names[0], names[1], a.Str("collection"), match, follow, a.Float("every")).Scan(&name, &coll, &every); err != nil {
			return nil, err
		}
		env.Sayf("feed %s → %s, every %s h", name, coll, pyGen(float64(every)))
		if a.Bool("baseline") {
			if _, err := env.watchCheck(ctx, []string{name}, false, true); err != nil {
				return nil, err
			}
		}
		return 0, nil
	case "check":
		res, err := env.watchCheck(ctx, names, a.Bool("due"), a.Bool("baseline"))
		if err != nil {
			return nil, err
		}
		if l, _ := res.([]any); len(l) == 0 {
			if a.Bool("due") {
				env.Say("no feeds were due")
			} else {
				env.Say("nothing checked")
			}
		}
		return res, nil
	default: // remove, enable, disable
		if len(names) != 1 {
			return nil, valueError("usage: watch %s NAME", act)
		}
		var sql string
		args := []any{names[0]}
		if act == "remove" {
			sql = "DELETE FROM feeds WHERE name=$1"
		} else {
			sql = "UPDATE feeds SET enabled=$2 WHERE name=$1"
			args = append(args, act == "enable")
		}
		tag, err := env.Pool.Exec(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 1 {
			env.Sayf("feed %s %sd", names[0], act)
		} else {
			env.Sayf("no feed named %s", names[0])
		}
		return 0, nil
	}
}

// compilePy compiles a Python regex for Go, reporting a bad one as an error instead of panicking.
func compilePy(p string) (r interface{ MatchString(string) bool }, err error) {
	defer func() {
		if x := recover(); x != nil {
			err = fmt.Errorf("%v", x)
		}
	}()
	return pyre(p), nil
}

// ── news ──────────────────────────────────────────────────────────────────────────────────────────────────────

func getSetting(ctx context.Context, env *Env, key, def string) string {
	var v *string
	env.Pool.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", key).Scan(&v)
	if v == nil {
		return def
	}
	return *v
}

func setSetting(ctx context.Context, env *Env, key, value string) error {
	_, err := env.Pool.Exec(ctx, "INSERT INTO settings(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value", key, value)
	return err
}

type rssFeed struct {
	ID                 int64
	URL, Title, Folder string
	Site               *string
	EveryMinutes       int
	Enabled            bool
	AutoCollection     *string
	LastChecked        *time.Time
	LastError          *string
	Unread, Items      int64
}

// listRSSFeeds is rss.list_feeds.
func listRSSFeeds(ctx context.Context, env *Env) ([]rssFeed, error) {
	rs, err := env.Pool.Query(ctx, "SELECT f.id, f.url, f.title, f.folder, f.site, f.every_minutes, f.enabled, f.auto_collection, "+
		"f.last_checked, f.last_error, (SELECT count(*) FROM rss_items i WHERE i.feed_id=f.id AND NOT i.read) AS unread, "+
		"(SELECT count(*) FROM rss_items i WHERE i.feed_id=f.id) AS items "+
		"FROM rss_feeds f ORDER BY folder, lower(title)")
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []rssFeed
	for rs.Next() {
		var f rssFeed
		if err := rs.Scan(&f.ID, &f.URL, &f.Title, &f.Folder, &f.Site, &f.EveryMinutes, &f.Enabled, &f.AutoCollection,
			&f.LastChecked, &f.LastError, &f.Unread, &f.Items); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rs.Err()
}

// describeRSS is rss.describe.
func describeRSS(feeds []rssFeed) string {
	if len(feeds) == 0 {
		return "no news feeds yet: `/news add <feed or site URL> [--folder NAME]`"
	}
	var lines []string
	folder := "\x00none"
	for _, f := range feeds {
		if f.Folder != folder {
			folder = f.Folder
			name := folder
			if name == "" {
				name = "no folder"
			}
			lines = append(lines, "**"+name+"**")
		}
		last := "never"
		if f.LastChecked != nil {
			last = f.LastChecked.UTC().Format("01-02 15:04")
		}
		l := fmt.Sprintf("- [%d] %s · %d unread of %d · every %d min · checked %s", f.ID, f.Title, f.Unread, f.Items,
			f.EveryMinutes, last)
		if !f.Enabled {
			l += " · off"
		}
		if f.AutoCollection != nil && *f.AutoCollection != "" {
			l += " · auto-saves to " + *f.AutoCollection
		}
		if f.LastError != nil && *f.LastError != "" {
			l += "\n  error: " + *f.LastError
		}
		lines = append(lines, l)
	}
	return strings.Join(lines, "\n")
}

// pyIsDigit is str.isdigit().
func pyIsDigit(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) && !unicode.Is(unicode.No, r) {
			return false
		}
	}
	return true
}

// findRSSFeed is rss.find_feed: by id, exact title or URL, or a unique title/URL substring.
func findRSSFeed(ctx context.Context, env *Env, key string) (*rssFeed, error) {
	feeds, err := listRSSFeeds(ctx, env)
	if err != nil {
		return nil, err
	}
	if pyIsDigit(key) {
		n, ok := pyInt(key)
		if !ok {
			return nil, valueError("invalid literal for int() with base 10: %s", PyRepr(key))
		}
		for i := range feeds {
			if feeds[i].ID == int64(n) {
				return &feeds[i], nil
			}
		}
		return nil, nil
	}
	k := PyLower(key)
	for i := range feeds {
		if PyLower(feeds[i].Title) == k || feeds[i].URL == key {
			return &feeds[i], nil
		}
	}
	var part []int
	for i := range feeds {
		if strings.Contains(PyLower(feeds[i].Title), k) || strings.Contains(PyLower(feeds[i].URL), k) {
			part = append(part, i)
		}
	}
	if len(part) == 1 {
		return &feeds[part[0]], nil
	}
	return nil, nil
}

// xmlEsc is xml.sax.saxutils.escape(s, {'"': "&quot;"}).
func xmlEsc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

// exportOPML is rss.export_opml.
func exportOPML(ctx context.Context, env *Env) (string, error) {
	feeds, err := listRSSFeeds(ctx, env)
	if err != nil {
		return "", err
	}
	lines := []string{`<?xml version="1.0" encoding="UTF-8"?>`, `<opml version="2.0">`,
		"<head><title>Dixie news feeds</title><dateCreated>" + time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05") +
			" GMT</dateCreated></head>", "<body>"}
	by := map[string][]rssFeed{}
	for _, f := range feeds {
		by[f.Folder] = append(by[f.Folder], f)
	}
	outline := func(f rssFeed) string {
		t := xmlEsc(f.Title)
		s := `<outline type="rss" text="` + t + `" title="` + t + `" xmlUrl="` + xmlEsc(f.URL) + `"`
		if f.Site != nil && *f.Site != "" {
			s += ` htmlUrl="` + xmlEsc(*f.Site) + `"`
		}
		return s + "/>"
	}
	for _, folder := range sortedKeys(by) {
		if folder != "" {
			fq := xmlEsc(folder)
			lines = append(lines, `<outline text="`+fq+`" title="`+fq+`">`)
			for _, f := range by[folder] {
				lines = append(lines, "  "+outline(f))
			}
			lines = append(lines, "</outline>")
		} else {
			for _, f := range by[folder] {
				lines = append(lines, outline(f))
			}
		}
	}
	lines = append(lines, "</body>", "</opml>")
	return strings.Join(lines, "\n") + "\n", nil
}

// addWatch is news_intel.add_watch: watch a term (linked to the best-connected entity of that name) and match
// it, quietly, against every item already there.
func addWatch(ctx context.Context, env *Env, term string) (map[string]any, error) {
	term = PyStrip(term)
	if term == "" {
		return nil, valueError("empty watch term")
	}
	var ent *int64
	if err := env.Pool.QueryRow(ctx, "SELECT e.id FROM entities e WHERE lower(e.name)=lower($1) OR lower($1) = ANY("+
		"SELECT lower(a) FROM unnest(e.aliases) a) ORDER BY (SELECT count(*) FROM relations r WHERE "+
		"r.src_id=e.id OR r.dst_id=e.id) DESC LIMIT 1", term).Scan(&ent); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	rows, err := queryDicts(ctx, env.Pool, "INSERT INTO news_watch(term, entity_id) VALUES($1,$2) ON CONFLICT(term) DO UPDATE "+
		"SET entity_id=EXCLUDED.entity_id RETURNING *", term, ent)
	if err != nil {
		return nil, err
	}
	w := rows[0]
	items, err := queryDicts(ctx, env.Pool, "SELECT id, title, summary, content FROM rss_items")
	if err != nil || len(items) == 0 {
		return w, err
	}
	// match_watch(repo, items, [w]): term in the text, or the watched entity linked to the item
	linked := map[int64]bool{}
	if eid := asInt(w["entity_id"]); eid != 0 {
		rs, err := env.Pool.Query(ctx, "SELECT item_id FROM rss_item_entities WHERE entity_id=$1", eid)
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			var i int64
			rs.Scan(&i)
			linked[i] = true
		}
		rs.Close()
	}
	rx := termRe(pyStr(w["term"]))
	var ids []int64
	for _, it := range items {
		id := int64(asInt(it["id"]))
		if termMatch(rx, newsItemText(it, 20000)) || linked[id] {
			ids = append(ids, id)
		}
	}
	if len(ids) > 0 {
		wids := make([]int64, len(ids))
		for i := range wids {
			wids[i] = int64(asInt(w["id"]))
		}
		if _, err := env.Pool.Exec(ctx, "INSERT INTO news_watch_hits(watch_id, item_id) SELECT * FROM unnest($1::int[], $2::int[]) "+
			"ON CONFLICT DO NOTHING", wids, ids); err != nil {
			return nil, err
		}
	}
	return w, nil
}

func runNews(ctx context.Context, env *Env, a Args) (any, error) {
	act, args := actionOf(a), a.Strs("args")
	need := func(n int, usage string) error {
		if len(args) != n {
			return valueError("usage: news %s", usage)
		}
		return nil
	}
	switch act {
	case "list":
		feeds, err := listRSSFeeds(ctx, env)
		if err != nil {
			return nil, err
		}
		env.Say(describeRSS(feeds))
		return 0, nil
	case "refresh", "add", "save", "import-opml", "score":
		return runNewsModel(ctx, env, a, act, args)
	case "sightings":
		if !(len(args) > 0 && (args[0] == "on" || args[0] == "off")) {
			return runNewsModel(ctx, env, a, act, args)
		}
		if err := setSetting(ctx, env, "news_sightings", args[0]); err != nil {
			return nil, err
		}
		env.Sayf("sightings from news after each refresh: %s", args[0])
		return args[0], nil
	case "watch":
		sub := "list"
		if len(args) > 0 {
			sub = args[0]
		}
		if sub == "add" && len(args) >= 2 {
			w, err := addWatch(ctx, env, strings.Join(args[1:], " "))
			if err != nil {
				return nil, err
			}
			line := fmt.Sprintf("watching '%s'", pyStr(w["term"]))
			if e := asInt(w["entity_id"]); e != 0 {
				line += fmt.Sprintf(" (entity %d)", e)
			}
			env.Say(line)
		} else if sub == "remove" && len(args) == 2 {
			var sql string
			var arg any = args[1]
			if pyIsDigit(args[1]) {
				n, ok := pyInt(args[1])
				if !ok {
					return nil, valueError("invalid literal for int() with base 10: %s", PyRepr(args[1]))
				}
				sql, arg = "DELETE FROM news_watch WHERE id=$1", n
			} else {
				sql = "DELETE FROM news_watch WHERE lower(term)=lower($1)"
			}
			tag, err := env.Pool.Exec(ctx, sql, arg)
			if err != nil {
				return nil, err
			}
			if tag.RowsAffected() == 1 {
				env.Say("removed")
			} else {
				env.Say("no watch " + args[1])
			}
		}
		ws, err := queryDicts(ctx, env.Pool, "SELECT w.*, e.name AS entity_name, (SELECT count(*) FROM news_watch_hits h "+
			"WHERE h.watch_id=w.id) AS hits FROM news_watch w LEFT JOIN entities e ON e.id=w.entity_id ORDER BY lower(w.term)")
		if err != nil {
			return nil, err
		}
		var lines []string
		for _, w := range ws {
			l := fmt.Sprintf("- [%d] %s", asInt(w["id"]), pyStr(w["term"]))
			if pyTruthy(w["entity_name"]) {
				l += " → " + pyStr(w["entity_name"])
			}
			lines = append(lines, l+fmt.Sprintf(" · %d match(es)", asInt(w["hits"])))
		}
		if len(lines) == 0 {
			env.Say("watchlist empty: `news watch add <term>`")
		} else {
			env.Say(strings.Join(lines, "\n"))
		}
		return 0, nil
	case "schedule":
		if len(args) > 0 && (args[0] == "on" || args[0] == "off") {
			if err := setSetting(ctx, env, "news_schedule", args[0]); err != nil {
				return nil, err
			}
		}
		env.Say("scheduled news refresh while the app runs: " + getSetting(ctx, env, "news_schedule", "on"))
		return 0, nil
	case "remove":
		if err := need(1, "remove FEED_ID"); err != nil {
			return nil, err
		}
		f, err := findRSSFeed(ctx, env, args[0])
		if err != nil {
			return nil, err
		}
		ok := false
		if f != nil {
			tag, err := env.Pool.Exec(ctx, "DELETE FROM rss_feeds WHERE id=$1", f.ID)
			if err != nil {
				return nil, err
			}
			ok = tag.RowsAffected() == 1
		}
		if ok {
			env.Say("unsubscribed from " + f.Title)
		} else {
			env.Say("no feed " + args[0])
		}
		return 0, nil
	case "items":
		return newsItems(ctx, env, a)
	}
	// export-opml
	if err := need(1, "export-opml FILE"); err != nil {
		return nil, err
	}
	out := expandUser(args[0])
	if !filepath.IsAbs(out) {
		out = filepath.Join(env.Workspace, out)
	}
	text, err := exportOPML(ctx, env)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(out, []byte(text), 0o644); err != nil {
		return nil, &PyError{"FileNotFoundError", err.Error()}
	}
	env.Say("feeds written to " + out)
	return out, nil
}

// newsItems is `news items` (rss.list_items with --feed, --unread, --search, --limit, --relevant).
func newsItems(ctx context.Context, env *Env, a Args) (any, error) {
	var where []string
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if p := a.IntPtr("feed"); p != nil {
		where = append(where, "i.feed_id="+arg(*p))
	}
	if a.Bool("unread") {
		where = append(where, "NOT i.read")
	}
	if p := a.IntPtr("relevant"); p != nil {
		where = append(where, "coalesce(i.relevance, 3) >= "+arg(*p))
	}
	if q := a.Str("search"); q != "" {
		for _, w := range PyFields(q) {
			p := arg("%" + w + "%")
			where = append(where, fmt.Sprintf("(i.title ILIKE %s OR i.summary ILIKE %s OR i.content ILIKE %s)", p, p, p))
		}
	}
	sql := "SELECT i.id, i.title, i.published, i.created_at, i.relevance, i.read, i.document_id, f.title AS feed_title " +
		"FROM rss_items i JOIN rss_feeds f ON f.id=i.feed_id"
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	sql += " ORDER BY coalesce(i.published, i.created_at) DESC, i.id DESC LIMIT " + arg(a.Int("limit"))
	rs, err := env.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var lines []string
	for rs.Next() {
		var id int64
		var title, feed string
		var pub *time.Time
		var created time.Time
		var rel *int16
		var read bool
		var doc *int64
		if err := rs.Scan(&id, &title, &pub, &created, &rel, &read, &doc, &feed); err != nil {
			return nil, err
		}
		when := created
		if pub != nil {
			when = *pub
		}
		l := fmt.Sprintf("[%d] %s ", id, when.UTC().Format("2006-01-02"))
		if rel != nil {
			l += fmt.Sprintf("%d ", *rel)
		}
		if !read {
			l += "• "
		}
		l += title + " · " + feed
		if doc != nil && *doc != 0 {
			l += fmt.Sprintf(" · doc %d", *doc)
		}
		lines = append(lines, l)
	}
	if err := rs.Err(); err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		env.Say("no items")
	} else {
		env.Say(strings.Join(lines, "\n"))
	}
	return len(lines), nil
}
