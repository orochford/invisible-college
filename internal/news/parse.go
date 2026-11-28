package news

import (
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/mmcdole/gofeed"
)

type Item struct {
	GUID      string     `json:"guid"`
	Title     string     `json:"title"`
	Link      *string    `json:"link"`
	Author    *string    `json:"author"`
	Published *time.Time `json:"published"`
	Summary   string     `json:"summary"`
	Content   string     `json:"content"`
	Image     *string    `json:"image"`
}

// Parse reads RSS/Atom/JSON feed bytes into items, with the same field rules as rss.parse_entries.
func Parse(data []byte) ([]Item, error) {
	f, err := gofeed.NewParser().ParseString(string(data))
	if err != nil {
		return nil, err
	}
	var out []Item
	for _, e := range f.Items {
		link := e.Link
		desc := e.Description
		if desc == "" { // feedparser fills summary from the content when an entry has none (Blogger's Atom)
			desc = e.Content
		}
		summary := ToText(desc)
		content := ToText(e.Content)
		if content != "" && prefix(content, 200) == prefix(summary, 200) && runeLen(content) <= runeLen(summary) {
			content = ""
		}
		when := published(e)
		guid := e.GUID
		if guid == "" {
			guid = link
		}
		if guid == "" {
			guid = e.Title + pyTime(when)
		}
		if guid == "" {
			continue
		}
		title := clip(ToText(e.Title), 500)
		if title == "" {
			title = "(untitled)"
		}
		it := Item{GUID: clip(guid, 2000), Title: title, Published: when, Summary: clip(summary, 20000),
			Content: clip(content, 200000)}
		if link != "" {
			it.Link = &link
		}
		if a := author(e); a != "" {
			it.Author = &a
		}
		if img := itemImage(e); img != "" {
			it.Image = &img
		}
		out = append(out, it)
	}
	return out, nil
}

func published(e *gofeed.Item) *time.Time {
	for _, t := range []*time.Time{e.PublishedParsed, e.UpdatedParsed} {
		if t != nil {
			u := t.UTC().Truncate(time.Second)
			return &u
		}
	}
	return nil
}

// author follows feedparser: "Name (email)" when both are given, else whichever exists.
func author(e *gofeed.Item) string {
	a := e.Author
	if a == nil && len(e.Authors) > 0 {
		a = e.Authors[0]
	}
	if a == nil {
		return ""
	}
	switch {
	case a.Name != "" && a.Email != "":
		return fmt.Sprintf("%s (%s)", a.Name, a.Email)
	case a.Name != "":
		return a.Name
	default:
		return a.Email
	}
}

// pyTime renders a time the way str(datetime) does in the Python guid fallback ("None" when missing).
func pyTime(t *time.Time) string {
	if t == nil {
		return "None"
	}
	return t.Format("2006-01-02 15:04:05+00:00")
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

func prefix(s string, n int) string { return clip(s, n) }

// clip cuts to n characters (Python slicing counts code points, not bytes).
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	i := 0
	for j := range s {
		if i == n {
			return s[:j]
		}
		i++
	}
	return s
}
