package clijobs

// catalog nara-uap against a local copy of the bucket: the listing (in two pages), the JSON Lines files, a re-run
// that downloads and imports nothing unchanged, a changed file whose item is replaced, a copyright-restricted item
// kept without its text, and a failing bucket that leaves what was imported. Nothing leaves the machine.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type fakeBucket struct {
	mu    sync.Mutex
	files map[string]string // key -> body
	etags map[string]string
	gets  map[string]int
	fail  bool
}

func (b *fakeBucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fail {
		http.Error(w, "slow down", http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path == "/" {
		if r.URL.Query().Get("prefix") != naraPrefix || r.URL.Query().Get("list-type") != "2" {
			http.Error(w, "bad listing", 400)
			return
		}
		keys := []string{}
		for k := range b.files {
			keys = append(keys, k)
		}
		sortKeysNara(keys)
		// page one: the first key, with a continuation token; page two: the rest
		var page []string
		next := ""
		if r.URL.Query().Get("continuation-token") == "" {
			page, next = keys[:1], "tok2"
		} else if r.URL.Query().Get("continuation-token") == "tok2" {
			page = keys[1:]
		}
		var sb strings.Builder
		sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
		for _, k := range page {
			fmt.Fprintf(&sb, `<Contents><Key>%s</Key><LastModified>2026-09-28T20:22:01.000Z</LastModified><ETag>&quot;%s&quot;</ETag><Size>%d</Size></Contents>`,
				k, b.etags[k], len(b.files[k]))
		}
		fmt.Fprintf(&sb, `<IsTruncated>%v</IsTruncated>`, next != "")
		if next != "" {
			fmt.Fprintf(&sb, `<NextContinuationToken>%s</NextContinuationToken>`, next)
		}
		sb.WriteString(`</ListBucketResult>`)
		w.Write([]byte(sb.String()))
		return
	}
	k := strings.TrimPrefix(r.URL.Path, "/")
	body, ok := b.files[k]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !strings.Contains(r.Header.Get("User-Agent"), "dixie-research") {
		http.Error(w, "no user agent", 403)
		return
	}
	b.gets[k]++
	w.Write([]byte(body))
}

func sortKeysNara(s []string) {
	for i := range s {
		for j := i + 1; j < len(s); j++ {
			if s[j] < s[i] {
				s[i], s[j] = s[j], s[i]
			}
		}
	}
}

func naraLine(naID int64, title, text, use string) string {
	rec := map[string]any{"record": map[string]any{
		"naId": naID, "title": title, "levelOfDescription": "item",
		"scopeAndContentNote": "A report about " + title + ".",
		"ancestors": []any{
			map[string]any{"distance": 2, "levelOfDescription": "recordGroup", "naId": 445887258, "recordGroupNumber": 615,
				"title": "Unidentified Anomalous Phenomena Records Collection"},
			map[string]any{"distance": 1, "levelOfDescription": "series", "naId": 493468575,
				"title":    "Records from the Federal Aviation Administration Relating to Unidentified Anomalous Phenomena",
				"creators": []any{map[string]any{"heading": "Department of Transportation. Federal Aviation Administration. (04/01/1967 - )"}}},
		},
		"useRestriction":        map[string]any{"status": use, "note": "Material may be subject to copyright restrictions."},
		"accessRestriction":     map[string]any{"status": "Unrestricted"},
		"variantControlNumbers": []any{map[string]any{"note": "This is the UAP Record Identifier.", "number": fmt.Sprintf("237UAP%05d", naID%100000)}},
		"digitalObjects": []any{map[string]any{"completeExtractedText": text, "extractedText": text, "objectFileSize": 1234,
			"objectFilename": fmt.Sprintf("237UAP%05d.pdf", naID%100000), "objectUrl": "https://example.invalid/x.pdf"}},
	}}
	b, _ := json.Marshal(rec)
	return string(b)
}

func TestCatalogNaraUAP(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	series := `{"record":{"naId":493468575,"title":"Records from the FAA","levelOfDescription":"series"}}`
	bk := &fakeBucket{gets: map[string]int{}, files: map[string]string{
		naraPrefix + "rg_615-1.jsonl": naraLine(499915823, "AAL266 UFO-UAP ACTIVITY 07-21-2023",
			"PRELIM INFO FROM FAA OPS: CAMARILLO, CA. PHENOMENON DESCRIBED AS MULTIPLE LIGHTS APPEARING TO SEPARATE.", "Unrestricted") + "\n",
		naraPrefix + "rg_615-2.jsonl": series + "\n" + naraLine(499915900, "Press clipping on lights over Ohio",
			"Copyrighted newspaper text that must not be copied.", "Restricted - Partly") + "\n" + "{not json\n",
	}, etags: map[string]string{naraPrefix + "rg_615-1.jsonl": "a1", naraPrefix + "rg_615-2.jsonl": "b1"}}
	srv := httptest.NewServer(bk)
	defer srv.Close()
	oldBase, oldPause := naraBase, naraPause
	naraBase, naraPause = srv.URL, 0
	defer func() { naraBase, naraPause = oldBase, oldPause }()

	var lines []string
	env := &Env{Pool: d.Pool, Workspace: d.WS, Embed: &flakyEmbed{}, say: func(m string) { lines = append(lines, m) }}
	res, err := Run(ctx, env, []string{"catalog", "nara-uap"})
	if err != nil {
		t.Fatalf("import: %v\n%s", err, strings.Join(lines, "\n"))
	}
	r := res["result"].(jdict)
	if r.g("new") != 2 || r.g("description_only") != 1 || r.g("files_downloaded") != 2 || r.g("source_updated") != "2026-09-28" {
		t.Fatalf("result %v\n%s", r, strings.Join(lines, "\n"))
	}
	all := strings.Join(lines, "\n")
	if !strings.Contains(all, "1 series description(s) skipped, 1 line(s) not readable") {
		t.Errorf("the skipped lines are not reported:\n%s", all)
	}
	// the open item: description page plus the file's text, its provenance, the graph waiting
	var title, url, coll string
	var meta []byte
	var pages int
	d.Pool.QueryRow(ctx, `SELECT d.title, d.url, c.name, d.meta, (SELECT count(*) FROM doc_pages p WHERE p.document_id=d.id)
		FROM documents d JOIN collections c ON c.id=d.collection_id WHERE d.source='nara:499915823'`).Scan(&title, &url, &coll, &meta, &pages)
	if title != "AAL266 UFO-UAP ACTIVITY 07-21-2023" || url != "https://catalog.archives.gov/id/499915823" || coll != naraCollection || pages != 2 {
		t.Errorf("open item: %q %q %q %d pages", title, url, coll, pages)
	}
	var m map[string]any
	json.Unmarshal(meta, &m)
	nara, _ := m["nara"].(map[string]any)
	if nara["uap_id"] != "237UAP15823" || nara["bucket_key"] != naraPrefix+"rg_615-1.jsonl" || m["graph_pending"] == nil ||
		!strings.Contains(fmt.Sprint(m["licence"]), "US Government work") {
		t.Errorf("open item meta: %s", meta)
	}
	var text string
	d.Pool.QueryRow(ctx, `SELECT string_agg(p.text, ' | ' ORDER BY p.idx) FROM doc_pages p JOIN documents d ON d.id=p.document_id
		WHERE d.source='nara:499915823'`).Scan(&text)
	if !strings.Contains(text, "MULTIPLE LIGHTS") || !strings.Contains(text, "UAP record identifier: 237UAP15823") ||
		!strings.Contains(text, "Federal Aviation Administration") {
		t.Errorf("open item text: %s", text)
	}
	// the restricted item: NARA's description only
	d.Pool.QueryRow(ctx, `SELECT string_agg(p.text, ' | ' ORDER BY p.idx), count(*) FROM doc_pages p JOIN documents d ON d.id=p.document_id
		WHERE d.source='nara:499915900'`).Scan(&text, &pages)
	if pages != 1 || strings.Contains(text, "Copyrighted newspaper text") || !strings.Contains(text, "Use restriction (Restricted - Partly)") {
		t.Errorf("restricted item: %d pages: %s", pages, text)
	}

	// a re-run: nothing downloaded, nothing replaced
	lines = nil
	var firstID int64
	d.Pool.QueryRow(ctx, "SELECT id FROM documents WHERE source='nara:499915823'").Scan(&firstID)
	res, err = Run(ctx, env, []string{"catalog", "nara-uap"})
	if err != nil {
		t.Fatal(err)
	}
	if r := res["result"].(jdict); r.g("files_downloaded") != 0 || r.g("unchanged") != 2 || r.g("new") != 0 || r.g("updated") != 0 {
		t.Errorf("re-run: %v", r)
	}
	if bk.gets[naraPrefix+"rg_615-1.jsonl"] != 1 {
		t.Errorf("unchanged file fetched again: %v", bk.gets)
	}
	// the first file changes upstream: only it is fetched, only its item replaced; an item gone is reported, kept
	bk.mu.Lock()
	bk.files[naraPrefix+"rg_615-1.jsonl"] = naraLine(499915823, "AAL266 UFO-UAP ACTIVITY 07-21-2023 (corrected)", "NEW OCR TEXT", "Unrestricted") + "\n"
	bk.etags[naraPrefix+"rg_615-1.jsonl"] = "a2"
	delete(bk.files, naraPrefix+"rg_615-2.jsonl")
	bk.mu.Unlock()
	res, err = Run(ctx, env, []string{"catalog", "nara-uap"})
	if err != nil {
		t.Fatal(err)
	}
	if r := res["result"].(jdict); r.g("files_downloaded") != 1 || r.g("updated") != 1 || r.g("no_longer_listed") != 1 {
		t.Errorf("after a change: %v", r)
	}
	var n int
	d.Pool.QueryRow(ctx, "SELECT count(*) FROM documents WHERE source LIKE 'nara:%'").Scan(&n)
	d.Pool.QueryRow(ctx, "SELECT title FROM documents WHERE source='nara:499915823'").Scan(&title)
	if n != 2 || !strings.HasSuffix(title, "(corrected)") {
		t.Errorf("after a change: %d documents, %q", n, title)
	}
	// the bucket failing: a plain error, and what was imported stays
	bk.mu.Lock()
	bk.fail = true
	bk.mu.Unlock()
	if _, err := Run(ctx, env, []string{"catalog", "nara-uap"}); err == nil || !strings.Contains(err.Error(), "could not list the National Archives bucket") {
		t.Errorf("failing bucket: %v", err)
	}
	d.Pool.QueryRow(ctx, "SELECT count(*) FROM documents WHERE source LIKE 'nara:%'").Scan(&n)
	if n != 2 {
		t.Errorf("after a failure: %d documents", n)
	}
	// a dry run imports nothing
	bk.mu.Lock()
	bk.fail = false
	bk.mu.Unlock()
	if res, err := Run(ctx, env, []string{"catalog", "nara-uap", "--dry-run"}); err != nil || res["result"].(jdict).g("items") != 1 {
		t.Errorf("dry run: %v %v", res, err)
	}
}
