package library

// The news reader tools that read the database (dixie/news_tools.py: news_search, news_feeds, news_watch).

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"dixie/internal/agent"
	"dixie/internal/clijobs"
)

func init() {
	add("news_search", params("", "query", "feed", "folder", "unread_only", "days", "limit", "full", "min_relevance",
		"entity_id", "watchlist"), newsSearchTool)
	add("news_feeds", params(""), newsFeedsTool)
	add("news_watch", params("", "action", "term"), newsWatchTool)
}

func newsFeedsTool(ctx context.Context, t *tc, a *Args) (string, error) {
	s, _, err := clijobs.NewsFeedsText(ctx, t.jobsEnv())
	return s, err
}

func newsSearchTool(ctx context.Context, t *tc, a *Args) (string, error) {
	query, err := a.StrP("query")
	if err != nil {
		return "", err
	}
	feed, err := a.StrP("feed")
	if err != nil {
		return "", err
	}
	folder, err := a.StrP("folder")
	if err != nil {
		return "", err
	}
	unread := a.Bool("unread_only", false)
	days, err := a.IntP("days")
	if err != nil {
		return "", err
	}
	limit, err := a.Int("limit", 20)
	if err != nil {
		return "", err
	}
	full := a.Bool("full", false)
	minRel, err := a.IntP("min_relevance")
	if err != nil {
		return "", err
	}
	entityID, err := a.IntP("entity_id")
	if err != nil {
		return "", err
	}
	watched := a.Bool("watchlist", false)
	env := t.jobsEnv()
	var where []string
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if feed != nil && *feed != "" {
		id, ok, err := clijobs.FindNewsFeed(ctx, env, *feed)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", toolErr("no feed '%s' (news_feeds lists them)", *feed)
		}
		where = append(where, "i.feed_id="+arg(id))
	}
	if folder != nil {
		where = append(where, "f.folder="+arg(*folder))
	}
	if unread {
		where = append(where, "NOT i.read")
	}
	if days != nil && *days != 0 {
		since := time.Now().UTC().Add(-time.Duration(*days) * 24 * time.Hour)
		where = append(where, "coalesce(i.published, i.created_at) >= "+arg(since))
	}
	if minRel != nil {
		where = append(where, "coalesce(i.relevance, 3) >= "+arg(*minRel))
	}
	if watched {
		where = append(where, "EXISTS (SELECT 1 FROM news_watch_hits h WHERE h.item_id=i.id)")
	}
	if entityID != nil {
		where = append(where, "EXISTS (SELECT 1 FROM rss_item_entities x WHERE x.item_id=i.id AND x.entity_id="+arg(*entityID)+")")
	}
	if query != nil && *query != "" {
		for _, w := range strings.FieldsFunc(*query, pyIsSpace) {
			p := arg("%" + w + "%")
			where = append(where, fmt.Sprintf("(i.title ILIKE %s OR i.summary ILIKE %s OR i.content ILIKE %s)", p, p, p))
		}
	}
	sql := "SELECT i.id, i.title, i.link, i.published, i.created_at, i.summary, i.content, i.relevance, i.document_id, " +
		"f.title AS feed_title FROM rss_items i JOIN rss_feeds f ON f.id=i.feed_id"
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	sql += " ORDER BY coalesce(i.published, i.created_at) DESC, i.id DESC LIMIT " + arg(min(max(1, limit), 100))
	rows, err := t.db().Query(ctx, sql, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id int64
		var title, summary, content, feedTitle string
		var link *string
		var pub *time.Time
		var created time.Time
		var rel *int64
		var doc *int64
		if err := rows.Scan(&id, &title, &link, &pub, &created, &summary, &content, &rel, &doc, &feedTitle); err != nil {
			return "", err
		}
		when := created
		if pub != nil {
			when = *pub
		}
		text := content
		if text == "" {
			text = summary
		}
		body := text
		if !full {
			body = cut(strings.Join(strings.FieldsFunc(text, pyIsSpace), " "), 280)
		}
		r := ""
		if rel != nil {
			r = fmt.Sprintf(" · relevance %d/3", *rel)
		}
		s := fmt.Sprintf("[item %d] %s\n  %s · %s%s", id, title, feedTitle, when.UTC().Format("2006-01-02 15:04"), r)
		if deref(link) != "" {
			s += " · " + *link
		}
		if doc != nil && *doc != 0 {
			s += fmt.Sprintf(" · library doc %d", *doc)
		}
		if body != "" {
			s += "\n  " + body
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(out) == 0 {
		_, n, err := clijobs.NewsFeedsText(ctx, env)
		if err != nil {
			return "", err
		}
		if n == 0 {
			return "no news items match (no feeds subscribed yet)", nil
		}
		return "no news items match", nil
	}
	return agent.Truncate(fmt.Sprintf("%d item(s):\n\n", len(out))+strings.Join(out, "\n\n"), agent.MaxOutput), nil
}

func newsWatchTool(ctx context.Context, t *tc, a *Args) (string, error) {
	action, err := a.Str("action", "list")
	if err != nil {
		return "", err
	}
	term, err := a.StrP("term")
	if err != nil {
		return "", err
	}
	head := ""
	switch action {
	case "add":
		if deref(term) == "" {
			return "", toolErr("give a term")
		}
		got, ent, err := clijobs.AddWatch(ctx, t.jobsEnv(), *term)
		if err != nil {
			return "", err
		}
		note := ""
		if ent != 0 {
			note = fmt.Sprintf(" (linked to graph entity %d)", ent)
		}
		head = "watching '" + got + "'" + note + "\n"
	case "remove":
		ok := false
		if deref(term) != "" {
			var n int64
			if pyIsDigit(*term) {
				id, perr := strconv.ParseInt(*term, 10, 64)
				if perr != nil {
					return "", &clijobs.PyError{Type: "ValueError", Msg: "invalid literal for int() with base 10: " + pyRepr(*term)}
				}
				tag, err := t.db().Exec(ctx, "DELETE FROM news_watch WHERE id=$1", id)
				if err != nil {
					return "", err
				}
				n = tag.RowsAffected()
			} else {
				tag, err := t.db().Exec(ctx, "DELETE FROM news_watch WHERE lower(term)=lower($1)", *term)
				if err != nil {
					return "", err
				}
				n = tag.RowsAffected()
			}
			ok = n == 1
		}
		if !ok {
			return "", toolErr("no watch '%s'", pyNoneStr(term))
		}
		head = "removed '" + *term + "'\n"
	}
	rows, err := t.db().Query(ctx, "SELECT w.id, w.term, (SELECT count(*) FROM news_watch_hits h WHERE h.watch_id=w.id) AS hits "+
		"FROM news_watch w LEFT JOIN entities e ON e.id=w.entity_id ORDER BY lower(w.term)")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, hits int64
		var w string
		if err := rows.Scan(&id, &w, &hits); err != nil {
			return "", err
		}
		lines = append(lines, fmt.Sprintf("- [%d] %s · %d match(es)", id, w, hits))
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return head + joinOr(lines, "\n", "watchlist empty"), nil
}
