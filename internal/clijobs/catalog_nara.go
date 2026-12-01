package clijobs

// catalog nara-uap: the US National Archives' Unidentified Anomalous Phenomena Records Collection (Record Group
// 615, set up by the 2024 NDAA) from the National Archives Catalog dataset on the AWS Registry of Open Data
// (bucket nara-national-archives-catalog, "US Government work", refreshed about twice a year). The bucket holds
// the catalogue descriptions as JSON Lines, one file per few records, with the text NARA extracted from each
// digitised file. One document per item: a first page with NARA's description, then one page per digital file
// with its extracted text. Nothing is read from catalog.archives.gov or its API (whose terms ask clients not to
// store what it returns); the bucket is the bulk route NARA points to.
//
// A re-run lists the bucket, downloads only the files whose ETag changed, and replaces only the items whose record
// changed (kept in <workspace>/catalogs/nara-uap/). Items NARA marks as possibly under copyright keep NARA's
// description but not the extracted text. The documents wait for graph extraction (meta.graph_pending), as an
// import without a model does.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"dixie/internal/extract"
)

// naraBase is the bucket's address (tests point it at a local server); naraPause the pause between downloads.
var (
	naraBase  = "https://nara-national-archives-catalog.s3.us-east-2.amazonaws.com"
	naraPause = 200 * time.Millisecond
)

const (
	naraPrefix     = "descriptions/record-groups/rg_615/"
	naraCollection = "NARA UAP Records Collection (RG 615)"
	naraLicence    = "US Government work (no copyright in the US). From the National Archives Catalog dataset, AWS Registry " +
		"of Open Data (registry.opendata.aws/nara-national-archives-catalog). Items NARA marks as possibly under " +
		"copyright are kept with NARA's description only."
	naraSourceURL = "https://registry.opendata.aws/nara-national-archives-catalog/"
	naraMaxFile   = 64 << 20
)

type s3Object struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
}

// s3List lists every object under the prefix (ListObjectsV2, unsigned: the bucket is public).
func s3List(ctx context.Context, c *http.Client, base, prefix string) ([]s3Object, error) {
	var out []s3Object
	token := ""
	for page := 0; page < 100; page++ {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		body, err := httpGetBytes(ctx, c, base+"/?"+q.Encode(), 16<<20)
		if err != nil {
			return nil, err
		}
		var res struct {
			Contents  []s3Object `xml:"Contents"`
			Truncated bool       `xml:"IsTruncated"`
			Next      string     `xml:"NextContinuationToken"`
		}
		if err := xml.Unmarshal(body, &res); err != nil {
			return nil, fmt.Errorf("the bucket listing could not be read: %v", err)
		}
		out = append(out, res.Contents...)
		if !res.Truncated || res.Next == "" {
			return out, nil
		}
		token = res.Next
	}
	return nil, fmt.Errorf("the bucket listing did not end after 100 pages")
}

// httpGetBytes is one GET with the catalogue User-Agent; an HTTP error status is an error naming the address.
func httpGetBytes(ctx context.Context, c *http.Client, u string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", catalogUA)
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, u)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is larger than %d MB", u, limit>>20)
	}
	return b, nil
}

// naraItem is one item description, as far as the import uses it.
type naraItem struct {
	NaID     int64
	Title    string
	Scope    string
	Series   string
	SeriesID int64
	Agency   string
	UAPID    string
	Date     string
	Use      string // useRestriction status
	UseNote  string
	Access   string
	Files    []naraFile
	Hash     string // of the record's line: an unchanged item is not imported again
	Key      string // the bucket file it came from
}

type naraFile struct {
	Name, URL, Text, TextField string
	Size                       int64
}

type naraRecord struct {
	Record struct {
		NaID                int64  `json:"naId"`
		Title               string `json:"title"`
		LevelOfDescription  string `json:"levelOfDescription"`
		ScopeAndContentNote string `json:"scopeAndContentNote"`
		Ancestors           []struct {
			Level    string `json:"levelOfDescription"`
			NaID     int64  `json:"naId"`
			Title    string `json:"title"`
			Creators []struct {
				Heading string `json:"heading"`
			} `json:"creators"`
		} `json:"ancestors"`
		Coverage *struct {
			LogicalDate string `json:"logicalDate"`
		} `json:"coverageStartDate"`
		UseRestriction struct {
			Status string `json:"status"`
			Note   string `json:"note"`
		} `json:"useRestriction"`
		AccessRestriction struct {
			Status string `json:"status"`
		} `json:"accessRestriction"`
		Variants []struct {
			Note   string `json:"note"`
			Number string `json:"number"`
		} `json:"variantControlNumbers"`
		DigitalObjects []struct {
			Complete  *string `json:"completeExtractedText"`
			Extracted *string `json:"extractedText"`
			Size      int64   `json:"objectFileSize"`
			Filename  string  `json:"objectFilename"`
			URL       string  `json:"objectUrl"`
		} `json:"digitalObjects"`
	} `json:"record"`
}

// parseNaraLines reads one bucket file: the item descriptions in it, and how many lines were other levels (the
// series descriptions) or could not be read.
func parseNaraLines(key string, data []byte) (items []naraItem, other, bad int) {
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var r naraRecord
		if err := json.Unmarshal([]byte(line), &r); err != nil || r.Record.NaID == 0 {
			bad++
			continue
		}
		rec := r.Record
		if rec.LevelOfDescription != "item" && rec.LevelOfDescription != "fileUnit" {
			other++
			continue
		}
		sum := sha256.Sum256([]byte(line))
		it := naraItem{NaID: rec.NaID, Title: strings.TrimSpace(rec.Title), Scope: strings.TrimSpace(rec.ScopeAndContentNote),
			Use: rec.UseRestriction.Status, UseNote: rec.UseRestriction.Note, Access: rec.AccessRestriction.Status,
			Hash: hex.EncodeToString(sum[:8]), Key: key}
		for _, a := range rec.Ancestors {
			if a.Level == "series" {
				it.Series, it.SeriesID = a.Title, a.NaID
				for _, c := range a.Creators {
					if it.Agency == "" {
						it.Agency = c.Heading
					}
				}
			}
		}
		if rec.Coverage != nil {
			it.Date = rec.Coverage.LogicalDate
		}
		for _, v := range rec.Variants {
			if strings.Contains(v.Note, "UAP Record Identifier") {
				it.UAPID = v.Number
			}
		}
		for _, o := range rec.DigitalObjects {
			f := naraFile{Name: o.Filename, URL: o.URL, Size: o.Size}
			switch {
			case o.Complete != nil:
				f.Text, f.TextField = *o.Complete, "completeExtractedText"
			case o.Extracted != nil:
				f.Text, f.TextField = *o.Extracted, "extractedText"
			}
			it.Files = append(it.Files, f)
		}
		if it.Title == "" {
			it.Title = "NARA " + strconv.FormatInt(it.NaID, 10)
		}
		items = append(items, it)
	}
	return
}

// textAllowed: NARA marks the item free of use restrictions, so its extracted text is kept.
func (it *naraItem) textAllowed() bool { return it.Use == "" || it.Use == "Unrestricted" }

func (it *naraItem) catalogURL() string {
	return "https://catalog.archives.gov/id/" + strconv.FormatInt(it.NaID, 10)
}

// source is the document an item becomes: NARA's description, then one page per digital file.
func (it *naraItem) source() *extract.Source {
	var head []string
	head = append(head, it.Title, "", "National Archives identifier: "+strconv.FormatInt(it.NaID, 10)+" ("+it.catalogURL()+")")
	if it.UAPID != "" {
		head = append(head, "UAP record identifier: "+it.UAPID)
	}
	if it.Series != "" {
		head = append(head, "Series: "+it.Series)
	}
	if it.Agency != "" {
		head = append(head, "Creator: "+it.Agency)
	}
	head = append(head, "Record group 615: Unidentified Anomalous Phenomena Records Collection")
	if it.Use != "" && it.Use != "Unrestricted" {
		head = append(head, "Use restriction ("+it.Use+"): "+it.UseNote+" The file's text is not copied here; read it at the "+
			"National Archives.")
	}
	if it.Scope != "" {
		head = append(head, "", it.Scope)
	}
	pages := []extract.Page{{Label: "description", Text: strings.Join(head, "\n")}}
	files := []any{}
	for _, f := range it.Files {
		files = append(files, map[string]any{"name": f.Name, "url": f.URL, "size": f.Size, "text_field": f.TextField})
		if !it.textAllowed() || strings.TrimSpace(f.Text) == "" {
			continue
		}
		label := f.Name
		if label == "" {
			label = fmt.Sprintf("file %d", len(pages))
		}
		pages = append(pages, extract.Page{Label: label, Text: strings.TrimSpace(f.Text)})
	}
	meta := map[string]any{
		"nara": map[string]any{"naId": it.NaID, "uap_id": it.UAPID, "series": it.Series, "series_naId": it.SeriesID,
			"agency": it.Agency, "use_restriction": it.Use, "use_note": it.UseNote, "access_restriction": it.Access,
			"files": files, "hash": it.Hash, "bucket_key": it.Key, "text_kept": it.textAllowed()},
		"licence":       naraLicence,
		"source_url":    naraSourceURL,
		"imported_from": "s3://nara-national-archives-catalog/" + it.Key,
	}
	return &extract.Source{Title: it.Title, Kind: "text", Pages: pages, Published: it.Date, URL: it.catalogURL(), Meta: meta}
}

// naraManifest is what was downloaded: bucket key -> ETag and last-modified.
type naraManifest map[string][2]string

// runNara is `catalog nara-uap [FOLDER] [--dry-run]`: FOLDER holds bucket files saved before (nothing is fetched).
func (e *Env) runNara(ctx context.Context, a Args) (any, error) {
	folder := filepath.Join(e.Workspace, "catalogs", "nara-uap")
	offline := a.Has("file") && a.Str("file") != ""
	if offline {
		folder = expandUser(a.Str("file"))
	}
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return nil, err
	}
	manPath := filepath.Join(folder, "manifest.json")
	man := naraManifest{}
	if b, err := os.ReadFile(manPath); err == nil {
		json.Unmarshal(b, &man)
	}
	var keys []string
	newest, fetched := "", 0
	if offline {
		ents, err := os.ReadDir(folder)
		if err != nil {
			return nil, err
		}
		for _, d := range ents {
			if strings.HasSuffix(d.Name(), ".jsonl") {
				keys = append(keys, naraPrefix+d.Name())
			}
		}
		e.Sayf("reading %d saved file(s) in %s (nothing is downloaded)", len(keys), folder)
	} else {
		c := e.HTTP
		if c == nil {
			c = &http.Client{Timeout: 120 * time.Second}
		}
		e.Say("listing the UAP Records Collection (RG 615) in the National Archives Catalog dataset (AWS Open Data)…")
		objs, err := s3List(ctx, c, naraBase, naraPrefix)
		if err != nil {
			return nil, fmt.Errorf("could not list the National Archives bucket: %v", err)
		}
		var total int64
		for _, o := range objs {
			if !strings.HasSuffix(o.Key, ".jsonl") {
				continue
			}
			keys = append(keys, o.Key)
			total += o.Size
			if o.LastModified > newest {
				newest = o.LastModified
			}
		}
		if len(keys) == 0 {
			return nil, fmt.Errorf("the National Archives bucket lists no files under %s; nothing imported", naraPrefix)
		}
		e.Sayf("%d file(s), %.1f MB in all; the newest changed %s", len(keys), float64(total)/1e6, naraClip(newest, 10))
		for i, o := range objs {
			if !strings.HasSuffix(o.Key, ".jsonl") {
				continue
			}
			local := filepath.Join(folder, filepath.Base(o.Key))
			if m, ok := man[o.Key]; ok && m[0] == o.ETag {
				if _, err := os.Stat(local); err == nil {
					continue
				}
			}
			if e.Stopped() {
				e.Say("stopped; the files downloaded so far are kept, nothing imported yet")
				os.WriteFile(manPath, naraJSON(man), 0o644)
				return jdict{{"summary", "stopped while downloading"}}, nil
			}
			if fetched > 0 && naraPause > 0 {
				time.Sleep(naraPause)
			}
			b, err := httpGetBytes(ctx, c, naraBase+"/"+(&url.URL{Path: o.Key}).EscapedPath(), naraMaxFile)
			if err != nil {
				os.WriteFile(manPath, naraJSON(man), 0o644)
				return nil, fmt.Errorf("download of %s failed after %d file(s): %v", o.Key, fetched, err)
			}
			if err := os.WriteFile(local+".part", b, 0o644); err != nil {
				return nil, err
			}
			if err := os.Rename(local+".part", local); err != nil {
				return nil, err
			}
			man[o.Key] = [2]string{o.ETag, o.LastModified}
			fetched++
			if fetched%50 == 0 {
				e.Sayf("[%d/%d] downloaded %d changed file(s) so far", i+1, len(objs), fetched)
			}
		}
		if err := os.WriteFile(manPath, naraJSON(man), 0o644); err != nil {
			return nil, err
		}
		e.Sayf("downloaded %d new or changed file(s); %d unchanged", fetched, len(keys)-fetched)
	}
	sort.Strings(keys)
	var items []naraItem
	other, bad := 0, 0
	for _, k := range keys {
		b, err := os.ReadFile(filepath.Join(folder, filepath.Base(k)))
		if err != nil {
			return nil, err
		}
		it, o, x := parseNaraLines(k, b)
		items = append(items, it...)
		other += o
		bad += x
	}
	restricted := 0
	for i := range items {
		if !items[i].textAllowed() {
			restricted++
		}
	}
	e.Sayf("%d item description(s), %d series description(s) skipped, %d line(s) not readable; %d item(s) marked as "+
		"possibly under copyright (description only)", len(items), other, bad, restricted)
	if a.Bool("dry_run") {
		for i, it := range items {
			if i >= 5 {
				break
			}
			e.Sayf("  %d  %s  (%s)", it.NaID, Trunc(it.Title, 100), Trunc(it.Series, 80))
		}
		return jdict{{"items", len(items)}, {"summary", fmt.Sprintf("%d items (dry run)", len(items))}}, nil
	}
	coll, err := e.ensureCollectionDesc(ctx, naraCollection, "records", "The US National Archives' Unidentified Anomalous "+
		"Phenomena Records Collection (Record Group 615, 2024 NDAA): agency records with NARA's descriptions and "+
		"extracted text. "+naraLicence, naraSourceURL)
	if err != nil {
		return nil, err
	}
	have := map[int64]string{}
	rows, err := e.Pool.Query(ctx, "SELECT source, coalesce(meta->'nara'->>'hash','') FROM documents WHERE source LIKE 'nara:%'")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var src, h string
		if rows.Scan(&src, &h) == nil {
			if n, err := strconv.ParseInt(strings.TrimPrefix(src, "nara:"), 10, 64); err == nil {
				have[n] = h
			}
		}
	}
	rows.Close()
	made, updated, same, chunks := 0, 0, 0, 0
	seen := map[int64]bool{}
	stopped := false
	for i, it := range items {
		if seen[it.NaID] {
			continue
		}
		seen[it.NaID] = true
		if h, ok := have[it.NaID]; ok && h == it.Hash {
			same++
			continue
		}
		if e.Stopped() {
			e.Say("stopped; the items imported so far are kept")
			stopped = true
			break
		}
		src := it.source()
		id, n, err := e.ingestSource(ctx, src, "nara:"+strconv.FormatInt(it.NaID, 10), []string{"nara", "rg-615"}, "nara import", &coll.ID)
		if err != nil {
			return nil, fmt.Errorf("item %d (%s): %v", it.NaID, Trunc(it.Title, 80), err)
		}
		if id != 0 {
			if err := e.markGraphPending(ctx, id, "pages", len(src.Pages), "imported from the National Archives catalogue "+
				"(no extraction during the import)"); err != nil {
				return nil, err
			}
		}
		chunks += n
		if _, ok := have[it.NaID]; ok {
			updated++
		} else {
			made++
		}
		if (made+updated)%50 == 0 {
			e.Sayf("[%d/%d] items: %d new, %d updated", i+1, len(items), made, updated)
		}
	}
	gone := 0
	for n := range have {
		if !seen[n] && !stopped {
			gone++
		}
	}
	summary := fmt.Sprintf("%d new and %d updated item(s), %d unchanged", made, updated, same)
	if stopped {
		summary = "stopped part way: " + summary
	}
	if gone > 0 {
		summary += fmt.Sprintf("; %d no longer in the catalogue (kept)", gone)
	}
	if newest != "" {
		summary += "; source last changed " + naraClip(newest, 10)
	}
	e.Sayf("next: System → Analyses → Graph of waiting documents builds their graph; to find the sightings in them run: "+
		"process -c '%s'", coll.Name)
	e.Sayf("%s, in '%s'", summary, coll.Name)
	return jdict{{"summary", summary}, {"items", len(items)}, {"new", made}, {"updated", updated}, {"unchanged", same},
		{"no_longer_listed", gone}, {"description_only", restricted}, {"chunks", chunks}, {"files_downloaded", fetched},
		{"source_updated", naraClip(newest, 10)}, {"collection", coll.Name}}, nil
}

func naraClip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func naraJSON(v any) []byte {
	b, _ := json.MarshalIndent(v, "", " ")
	return b
}
