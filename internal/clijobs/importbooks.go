package clijobs

// The catalogue lookup of a book imported into a books collection (books.openlibrary_lookup, enrich_document):
// Open Library by ISBN, else by title and author; missing author, year, publisher, ISBN, subjects and language
// are filled in, differing values are reported and kept.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// openLibraryBase is where the lookups go (tests point it at a fake).
var openLibraryBase = "https://openlibrary.org"

var (
	olYearRe      = regexp.MustCompile(`\b(1[5-9]\d\d|20\d\d)\b`)
	olUnderRe     = regexp.MustCompile(`[_]+`)
	olBracketedRe = pyre(`\s*[\(\[].*?[\)\]]\s*`)
)

func olUA() string {
	ua := "dixie-flatline/0.1 (personal research)"
	if c := strings.TrimSpace(os.Getenv("DIXIE_CONTACT")); c != "" {
		ua += " " + c
	}
	return ua
}

// olGet fetches JSON; ok=false for a non-200 reply.
func (e *Env) olGet(ctx context.Context, u string) (any, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("User-Agent", olUA())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, &PyError{"ReadTimeout", err.Error()}
		}
		return nil, false, &PyError{"ConnectError", err.Error()}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, false, &PyError{"ReadError", err.Error()}
	}
	if resp.StatusCode != 200 {
		return nil, false, nil
	}
	v, err := pyLoads(string(b))
	if err != nil {
		return nil, false, err
	}
	return v, true, nil
}

func jd(v any) jdict { d, _ := v.(jdict); return d }

func jl(v any) []any { l, _ := v.([]any); return l }

func firstOrNil(v any) any {
	if l := jl(v); len(l) > 0 {
		return l[0]
	}
	return nil
}

// openLibraryLookup is books.openlibrary_lookup (limit 3): candidate records.
func (e *Env) openLibraryLookup(ctx context.Context, isbn, title, author string) ([]jdict, error) {
	return e.openLibraryLookupN(ctx, isbn, title, author, 3)
}

// openLibraryLookupN is books.openlibrary_lookup with a limit.
func (e *Env) openLibraryLookupN(ctx context.Context, isbn, title, author string, limit int) ([]jdict, error) {
	var out []jdict
	if isbn != "" {
		v, ok, err := e.olGet(ctx, openLibraryBase+"/isbn/"+isbn+".json")
		if err != nil {
			return nil, err
		}
		if ok {
			ed := jd(v)
			var authors []string
			as := jl(ed.g("authors"))
			for _, a := range as[:min(4, len(as))] {
				key := jStr(jd(a).g("key"))
				av, ok, err := e.olGet(ctx, openLibraryBase+key+".json")
				if err != nil {
					return nil, err
				}
				if ok {
					if n := jOrStr(jd(av).g("name")); n != "" {
						authors = append(authors, n)
					}
				}
			}
			subjects := []any{}
			work := jd(firstOrNil(ed.g("works"))).g("key")
			if jTruthy(work) {
				wv, ok, err := e.olGet(ctx, openLibraryBase+jStr(work)+".json")
				if err != nil {
					return nil, err
				}
				if ok {
					s := jl(jd(wv).g("subjects"))
					subjects = s[:min(10, len(s))]
				}
			}
			var year any
			if m := olYearRe.FindStringSubmatch(jOrStr(ed.g("publish_date"))); m != nil {
				year = m[1]
			}
			var auth any
			if len(authors) > 0 {
				auth = strings.Join(authors, ", ")
			}
			key := work
			if !jTruthy(key) {
				key = ed.g("key")
			}
			out = append(out, jdict{{"title", ed.g("title")}, {"author", auth}, {"year", year},
				{"publisher", firstOrNil(ed.g("publishers"))}, {"isbn", isbn}, {"subjects", subjects},
				{"pages", ed.g("number_of_pages")}, {"key", key}, {"match", "isbn"}})
		}
	}
	if len(out) == 0 && (title != "" || author != "") {
		q := fmt.Sprintf("limit=%d&fields=", limit) + "" + url.QueryEscape("key,title,author_name,first_publish_year,publisher,isbn,subject,"+
			"language,number_of_pages_median")
		if title != "" {
			q += "&title=" + url.QueryEscape(title)
		}
		if author != "" {
			q += "&author=" + url.QueryEscape(author)
		}
		v, ok, err := e.olGet(ctx, openLibraryBase+"/search.json?"+q)
		if err != nil {
			return nil, err
		}
		if ok {
			docs := jl(jd(v).g("docs"))
			for _, dv := range docs[:max(0, min(limit, len(docs)))] {
				d := jd(dv)
				var isbns []any
				for _, i := range jl(d.g("isbn")) {
					if runeLen(jStr(i)) == 13 {
						isbns = append(isbns, i)
						break
					}
				}
				if len(isbns) == 0 {
					if l := jl(d.g("isbn")); len(l) > 0 {
						isbns = l[:1]
					}
				}
				var auth any
				an := jl(d.g("author_name"))
				if len(an) > 0 {
					names := make([]string, 0, 3)
					for _, a := range an[:min(3, len(an))] {
						names = append(names, jStr(a))
					}
					if s := strings.Join(names, ", "); s != "" {
						auth = s
					}
				}
				var year any
				if jTruthy(d.g("first_publish_year")) {
					year = jStr(d.g("first_publish_year"))
				}
				subj := jl(d.g("subject"))
				out = append(out, jdict{{"title", d.g("title")}, {"author", auth}, {"year", year},
					{"publisher", firstOrNil(d.g("publisher"))}, {"isbn", firstOrNil(isbns)},
					{"subjects", append([]any{}, subj[:min(10, len(subj))]...)}, {"language", firstOrNil(d.g("language"))},
					{"pages", d.g("number_of_pages_median")}, {"key", d.g("key")}, {"match", "search"}})
			}
		}
	}
	return out, nil
}

func olCleanTitle(t string) string {
	t = olUnderRe.ReplaceAllString(t, " ")
	return PyStrip(olBracketedRe.ReplaceAllString(t, " "))
}

// enrichDocument is books.enrich_document(repo, doc): what changed and what differs, as one line.
func (e *Env) enrichDocument(ctx context.Context, docID int64) (string, error) {
	return e.enrichDocumentWith(ctx, docID, false, nil)
}

// enrichDocumentWith is books.enrich_document(repo, doc, overwrite, candidate): with a candidate, no lookup.
func (e *Env) enrichDocumentWith(ctx context.Context, docID int64, overwrite bool, candidate jdict) (string, error) {
	var title string
	var author, published *string
	var metaText string
	if err := e.Pool.QueryRow(ctx, "SELECT title, author, published, meta::text FROM documents WHERE id=$1", docID).
		Scan(&title, &author, &published, &metaText); err != nil {
		return "", err
	}
	meta, _ := pyLoads(metaText)
	book := append(jdict{}, jd(jd(meta).g("book"))...)
	cand := candidate
	if cand == nil {
		firstAuthor, _, _ := strings.Cut(strp(author), ",")
		cands, err := e.openLibraryLookup(ctx, jOrStr(book.g("isbn")), olCleanTitle(title), firstAuthor)
		if err != nil {
			return "", err
		}
		if len(cands) == 0 {
			return fmt.Sprintf("doc %d: no Open Library match", docID), nil
		}
		cand = cands[0]
	}
	var year any
	if m := olYearRe.FindStringSubmatch(strp(published)); m != nil {
		year = m[1]
	}
	var authorV any
	if author != nil {
		authorV = *author
	}
	current := jdict{{"author", authorV}, {"year", year}, {"title", title}}
	for _, k := range []string{"publisher", "isbn", "subjects", "language"} {
		current = append(current, jkv{k, book.g(k)})
	}
	changes := jdict{}
	var conflicts []string
	for _, f := range []string{"author", "year", "publisher", "isbn", "subjects", "language", "title"} {
		nv := cand.g(f)
		ov := current.g(f)
		if !jTruthy(nv) {
			continue
		}
		if f == "title" && jTruthy(ov) {
			if PyLower(jStr(ov)) != PyLower(jStr(nv)) {
				conflicts = append(conflicts, fmt.Sprintf("title: '%s' vs '%s'", jStr(ov), jStr(nv)))
			}
			continue
		}
		if !jTruthy(ov) || overwrite {
			if jRepr(ov) != jRepr(nv) {
				changes = append(changes, jkv{f, nv})
			}
		} else if PyLower(jStr(ov)) != PyLower(jStr(nv)) && f != "subjects" {
			conflicts = append(conflicts, fmt.Sprintf("%s: '%s' vs '%s'", f, jStr(ov), jStr(nv)))
		}
	}
	setKey := func(d jdict, k string, v any) jdict {
		for i := range d {
			if d[i].K == k {
				d[i].V = v
				return d
			}
		}
		return append(d, jkv{k, v})
	}
	if jTruthy(cand.g("key")) {
		book = setKey(book, "openlibrary", "https://openlibrary.org"+jStr(cand.g("key"))) // as Python writes it, whatever the base
	}
	for _, k := range []string{"publisher", "isbn", "subjects", "language"} {
		if v, ok := changes.get(k); ok {
			book = setKey(book, k, v)
		}
	}
	strOrNil := func(v any, ok bool) any {
		if !ok {
			return nil
		}
		return jStr(v)
	}
	av, aok := changes.get("author")
	yv, yok := changes.get("year")
	bj, _ := jdict{{"book", book}}.MarshalJSON()
	if _, err := e.Pool.Exec(ctx, "UPDATE documents SET title=coalesce($2,title), author=coalesce($3,author), "+
		"published=coalesce($4,published), meta = meta || $5::jsonb, updated_at=now() WHERE id=$1",
		docID, nil, strOrNil(av, aok), strOrNil(yv, yok), string(bj)); err != nil {
		return "", err
	}
	var parts []string
	for _, kv := range changes {
		v := jStr(kv.V)
		if l, ok := kv.V.([]any); ok {
			ss := make([]string, 0, 3)
			for _, x := range l[:min(3, len(l))] {
				ss = append(ss, jStr(x))
			}
			v = strings.Join(ss, ", ")
		}
		parts = append(parts, kv.K+" → "+v)
	}
	msg := fmt.Sprintf("doc %d %s: ", docID, title)
	if len(parts) > 0 {
		msg += strings.Join(parts, ", ")
	} else {
		msg += "nothing missing"
	}
	if len(conflicts) > 0 {
		msg += " · differs (kept): " + strings.Join(conflicts, "; ")
	}
	return msg, nil
}

// BookLookup is collection_tools.book_lookup: with a document, its missing catalogue fields filled from Open
// Library (by the given ISBN or title, else its own); without one, the candidates listed.
func BookLookup(ctx context.Context, env *Env, docID int64, isbn, title, author string, overwrite bool) (string, error) {
	if docID != 0 {
		var n int
		if err := env.Pool.QueryRow(ctx, "SELECT count(*) FROM documents WHERE id=$1", docID).Scan(&n); err != nil {
			return "", err
		}
		if n == 0 {
			return "", &ToolError{fmt.Sprintf("no document %d", docID)}
		}
		var cand jdict
		if isbn != "" || title != "" {
			cands, err := env.openLibraryLookupN(ctx, isbn, title, author, 3)
			if err != nil {
				return "", err
			}
			if len(cands) == 0 {
				return "no Open Library match", nil
			}
			cand = cands[0]
		}
		return env.enrichDocumentWith(ctx, docID, overwrite, cand)
	}
	if isbn == "" && title == "" {
		return "", &ToolError{"give a document_id, an isbn, or a title"}
	}
	cands, err := env.openLibraryLookupN(ctx, isbn, title, author, 5)
	if err != nil {
		return "", err
	}
	or := func(v any, d string) string {
		if !jTruthy(v) {
			return d
		}
		return jStr(v)
	}
	var lines []string
	for _, c := range cands {
		lines = append(lines, fmt.Sprintf("- %s · %s · %s · %s · ISBN %s · https://openlibrary.org%s", jStr(c.g("title")),
			or(c.g("author"), "?"), or(c.g("year"), "?"), or(c.g("publisher"), "?"), or(c.g("isbn"), "-"), jStr(c.g("key"))))
	}
	if len(lines) == 0 {
		return "no match", nil
	}
	return strings.Join(lines, "\n"), nil
}
