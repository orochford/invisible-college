package clijobs

// catalog nuforc (dixie/catalog_nuforc.py): NUFORC's public reports as cleaned for TidyTuesday 2023-06-20
// (ufo_sightings.csv and places.csv, downloaded from GitHub, never from nuforc.org), one document per year with a
// page per month and one sightings row per report; --embed-missing indexes the month pages in normal chunks.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"dixie/internal/rag"
)

// nuforcBase is catalog_nuforc.BASE (tests point it at a local server).
var nuforcBase = "https://raw.githubusercontent.com/rfordatascience/tidytuesday/main/data/2023/2023-06-20/"

var nuforcFiles = []string{"ufo_sightings.csv", "places.csv"}

const (
	nuforcCollection  = "NUFORC reports (TidyTuesday 2023)"
	nuforcSourceClass = "NUFORC report (self-reported)"
	nuforcGeoSource   = "geonames (TidyTuesday places.csv)"
	nuforcLicence     = "TidyTuesday repository: CC0 1.0. Reports: National UFO Reporting Center (nuforc.org), cleaned by " +
		"Jon Harmon; NUFORC's own terms could not be read (Cloudflare challenge). Personal research use, credited."
	nuforcURL = "https://github.com/rfordatascience/tidytuesday/tree/main/data/2023/2023-06-20"
)

// nuforcDownload is catalog_nuforc.download.
func (e *Env) nuforcDownload(ctx context.Context, folder string) error {
	os.MkdirAll(folder, 0o755)
	c := &http.Client{Timeout: 300 * time.Second}
	for _, name := range nuforcFiles {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, nuforcBase+name, nil)
		if err != nil {
			return err
		}
		req.Header.Set("User-Agent", fetchUA)
		r, err := c.Do(req)
		if err != nil {
			return err
		}
		b, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			return err
		}
		if r.StatusCode >= 400 {
			kind := "Client"
			if r.StatusCode >= 500 {
				kind = "Server"
			}
			return &PyError{"HTTPStatusError", fmt.Sprintf("%s error '%d %s' for url '%s'", kind, r.StatusCode,
				http.StatusText(r.StatusCode), nuforcBase+name)}
		}
		if err := os.WriteFile(filepath.Join(folder, name), b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// dictCSV is csv.DictReader over a UTF-8 file: the first row names the fields, missing fields are absent.
func dictCSV(path string) ([]map[string]*string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, pyFileNotFound(path)
	}
	recs := pyCSV(string(b), ',')
	var head []string
	var out []map[string]*string
	for _, r := range recs {
		if len(r) == 0 {
			continue
		}
		if head == nil {
			head = r
			continue
		}
		m := map[string]*string{}
		for i, h := range head {
			if i < len(r) {
				v := r[i]
				m[h] = &v
			} else {
				m[h] = nil
			}
		}
		out = append(out, m)
	}
	return out, nil
}

func nfClean(v *string) *string {
	if v == nil {
		return nil
	}
	s := PyStrip(*v)
	if s == "" || s == "NA" {
		return nil
	}
	return &s
}

func strOr(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

type nfRow struct {
	Date        *string
	Year, Month *int
	Time        *string
	City, State *string
	Country     *string
	Lat, Lon    *float64
	Shape       *string
	Duration    *string
	Summary     string
	Posted      *string
	DayPart     *string
}

type nfKey struct{ city, state, cc string }

type nfPlace struct {
	ll    *[2]float64
	cname *string
}

// readNuforc is catalog_nuforc.read_reports: ufo_sightings.csv joined to places.csv.
func readNuforc(folder string) ([]*nfRow, error) {
	ps, err := dictCSV(filepath.Join(folder, "places.csv"))
	if err != nil {
		return nil, err
	}
	places := map[nfKey]nfPlace{}
	for _, p := range ps {
		var ll *[2]float64
		la, ok1 := pyFloat(strOr(p["latitude"]))
		lo, ok2 := pyFloat(strOr(p["longitude"]))
		if ok1 && ok2 && p["latitude"] != nil && p["longitude"] != nil {
			ll = &[2]float64{la, lo}
		}
		places[nfKey{strOr(p["city"]), strOr(p["state"]), strOr(p["country_code"])}] = nfPlace{ll, nfClean(p["country"])}
	}
	rs, err := dictCSV(filepath.Join(folder, "ufo_sightings.csv"))
	if err != nil {
		return nil, err
	}
	var out []*nfRow
	for _, r := range rs {
		when := strOr(nfClean(r["reported_date_time"]))
		n := runeLen(when)
		row := &nfRow{}
		if n >= 10 {
			row.Date = sp(runeSlice(when, 0, 10))
		}
		if y := runeSlice(when, 0, 4); pyIsDigitStr(y) {
			v := atoiPy(y)
			row.Year = &v
		}
		if m := runeSlice(when, 5, 7); n >= 7 && pyIsDigitStr(m) {
			v := atoiPy(m)
			row.Month = &v
		}
		if n >= 16 {
			if hhmm := runeSlice(when, 11, 16); hhmm != "" && hhmm != "00:00" {
				row.Time = &hhmm
			}
		}
		row.City, row.State = nfClean(r["city"]), nfClean(r["state"])
		cc := nfClean(r["country_code"])
		pl := places[nfKey{strOr(r["city"]), strOr(r["state"]), strOr(r["country_code"])}]
		if pl.cname != nil && *pl.cname == "USA" {
			row.Country = sp("United States")
		} else if pl.cname != nil {
			row.Country = pl.cname
		}
		if row.Country == nil || *row.Country == "" {
			row.Country = cc
		}
		if pl.ll != nil {
			row.Lat, row.Lon = &pl.ll[0], &pl.ll[1]
		}
		if s := PyLower(strOr(nfClean(r["shape"]))); s != "" {
			row.Shape = &s
		}
		row.Duration = nfClean(r["reported_duration"])
		row.Summary = strOr(nfClean(r["summary"]))
		row.Posted = nfClean(r["posted_date"])
		row.DayPart = nfClean(r["day_part"])
		out = append(out, row)
	}
	return out, nil
}

func nfWhere(c *nfRow) string {
	var w []string
	for _, x := range []*string{c.City, c.State, c.Country} {
		if x != nil && *x != "" {
			w = append(w, *x)
		}
	}
	return strings.Join(w, ", ")
}

// nfLine is catalog_nuforc._line.
func nfLine(c *nfRow) string {
	where := nfWhere(c)
	if where == "" {
		where = "place not given"
	}
	d := "undated"
	if c.Date != nil && *c.Date != "" {
		d = *c.Date
	}
	var bits []string
	for _, b := range []string{d, strOr(c.Time), where, strOr(c.Shape), strOr(c.Duration)} {
		if b != "" {
			bits = append(bits, b)
		}
	}
	return strings.Join(bits, " · ") + " — " + Trunc(c.Summary, 400)
}

// describeNuforc is catalog_nuforc.describe.
func describeNuforc(rows []*nfRow, n int) (string, error) {
	noLL, noTime, abroad := 0, 0, 0
	dec := map[int]int{}
	var order []int
	lo, hi, any := 0, 0, false
	for _, r := range rows {
		if r.Lat == nil {
			noLL++
		}
		if r.Time == nil {
			noTime++
		}
		if r.Country == nil || *r.Country != "United States" {
			abroad++
		}
		d := 0
		if r.Year != nil && *r.Year != 0 {
			d = *r.Year / 10 * 10
			if !any || *r.Year < lo {
				lo = *r.Year
			}
			if !any || *r.Year > hi {
				hi = *r.Year
			}
			any = true
		} else if r.Year != nil {
			d = 0
		}
		if _, ok := dec[d]; !ok {
			order = append(order, d)
		}
		dec[d]++
	}
	if !any {
		return "", valueError("min() iterable argument is empty")
	}
	sort.SliceStable(order, func(i, j int) bool { return order[i] < order[j] })
	var ds []string
	for _, d := range order {
		k := "?"
		if d != 0 {
			k = strconv.Itoa(d)
		}
		ds = append(ds, fmt.Sprintf("%ss %d", k, dec[d]))
	}
	lines := []string{fmt.Sprintf("%d report(s); %d without coordinates; %d without a clock time; %d outside the US",
		len(rows), noLL, noTime, abroad), "by decade: " + strings.Join(ds, ", "), fmt.Sprintf("years %d–%d", lo, hi)}
	for i, r := range rows {
		if i >= n {
			break
		}
		lines = append(lines, "  "+Trunc(nfLine(r), 160))
	}
	return strings.Join(lines, "\n"), nil
}

// importNuforc is catalog_nuforc.import_nuforc.
func (e *Env) importNuforc(ctx context.Context, rows []*nfRow, embed bool) (jdict, error) {
	coll, err := e.ensureCollectionDesc(ctx, nuforcCollection, "records", "NUFORC (National UFO Reporting Center) public "+
		"reports, 1925–2023, as cleaned for TidyTuesday 2023-06-20. Self-reported and not adjudicated: no outcome. Mostly "+
		"United States.", nuforcURL)
	if err != nil {
		return nil, err
	}
	byYear := map[int]map[int][]*nfRow{}
	for _, r := range rows {
		y, m := yearOr(r.Year, 0), 0
		if r.Month != nil {
			m = *r.Month
		}
		if byYear[y] == nil {
			byYear[y] = map[int][]*nfRow{}
		}
		byYear[y][m] = append(byYear[y][m], r)
	}
	var old int64
	if err := e.Pool.QueryRow(ctx, "SELECT count(*) FROM documents WHERE source LIKE 'catalog://nuforc/%'").Scan(&old); err != nil {
		return nil, err
	}
	if _, err := e.Pool.Exec(ctx, "DELETE FROM documents WHERE source LIKE 'catalog://nuforc/%'"); err != nil {
		return nil, err
	}
	docs, n := 0, 0
	var batch []embedItem
	for _, year := range sortedOr(byYear, 9999) {
		months := byYear[year]
		label := "undated"
		if year != 0 {
			label = strconv.Itoa(year)
		}
		title := "NUFORC reports, " + label
		var pages []catPage
		var pageRows [][]*nfRow
		total := 0
		for _, mo := range sortedOr(months, 13) {
			head := title + " — month not given"
			if year != 0 && mo != 0 {
				head = fmt.Sprintf("%s — %d-%02d", title, year, mo)
			}
			var ls []string
			for _, c := range months[mo] {
				ls = append(ls, nfLine(c))
			}
			lab := "?"
			if mo != 0 {
				lab = strconv.Itoa(mo)
			}
			pages = append(pages, catPage{lab, head + "\n\n" + strings.Join(ls, "\n"), len(months[mo])})
			pageRows = append(pageRows, months[mo])
			total += len(months[mo])
		}
		var pub *string
		if year != 0 {
			pub = sp(strconv.Itoa(year))
		}
		meta, _ := json.Marshal(jdict{{"catalog", "nuforc"}, {"reports", total}, {"licence", nuforcLicence}})
		tx, err := e.Pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		var doc int64
		err = tx.QueryRow(ctx, "INSERT INTO documents(title,source,tags,created_by,kind,published,url,meta,collection_id) "+
			"VALUES($1,$2,$3,'catalog import','text',$4,$5,$6::jsonb,$7) RETURNING id", title, "catalog://nuforc/"+label,
			[]string{"nuforc", "catalog"}, pub, nuforcURL, string(meta), coll.ID).Scan(&doc)
		for i, p := range pages {
			if err != nil {
				break
			}
			_, err = tx.Exec(ctx, "INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,$2,$3,$4)", doc, i, p.label, p.text)
		}
		for i, cs := range pageRows {
			for _, c := range cs {
				if err != nil {
					break
				}
				d := "undated"
				if c.Date != nil && *c.Date != "" {
					d = *c.Date
				}
				var label, geoSrc *string
				prec := "none"
				if c.Lat != nil {
					label, prec, geoSrc = sp(nfWhere(c)), "place", sp(nuforcGeoSource)
				}
				_, err = tx.Exec(ctx, "INSERT INTO sightings(document_id,page_idx,case_ref,date,year,time_of_day,location,region,country,"+
					"lat,lon,geo_label,geo_precision,geo_source,duration,shape,summary,quote,quote_located,model,"+
					"source_class) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,true,"+
					"'catalog: nuforc',$19)", doc, i, PyStrip(fmt.Sprintf("NUFORC %s %s", d, strOr(c.City))), c.Date, c.Year,
					c.Time, c.City, c.State, c.Country, c.Lat, c.Lon, label, prec, geoSrc, c.Duration, c.Shape,
					Trunc(c.Summary, 2000), Trunc(nfLine(c), 1000), nuforcSourceClass)
			}
		}
		if err != nil {
			tx.Rollback(ctx)
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		docs++
		n += total
		for i, p := range pages {
			batch = append(batch, embedItem{Doc: doc, Idx: i, Page: i, Text: Trunc(p.text, 4000)})
		}
		if len(batch) >= 32 {
			if embed {
				if err := e.embedChunks(ctx, batch); err != nil {
					return nil, err
				}
			}
			batch = nil
		}
		if docs%10 == 0 || (year != 0 && year >= 2015) {
			e.Sayf("  %s: %d report(s)", label, total)
		}
	}
	if embed {
		if err := e.embedChunks(ctx, batch); err != nil {
			return nil, err
		}
	}
	return jdict{{"collection", coll.Name}, {"documents", docs}, {"rows", n}, {"replaced_documents", old}}, nil
}

// embedRetry is llm._retry(lambda: llm.embed(...), attempts, base): transient failures retried with backoff.
func (e *Env) embedRetry(ctx context.Context, texts []string, attempts int, base float64) ([][]float32, error) {
	for n := 0; ; n++ {
		v, err := e.embedder().Embed(ctx, embeddingModel(), texts)
		if err == nil {
			return v, nil
		}
		if n == attempts-1 || !transient(err) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(base * math.Pow(2, float64(n)) * retryScale * float64(time.Second))):
		}
	}
}

// nuforcEmbedMissing is catalog_nuforc.embed_missing: the month pages without chunks, chunked and embedded.
func (e *Env) nuforcEmbedMissing(ctx context.Context, batchN int) (jdict, error) {
	type pg struct {
		doc  int64
		idx  int
		text string
	}
	rs, err := e.Pool.Query(ctx, "SELECT p.document_id, p.idx, p.text FROM doc_pages p JOIN documents d ON d.id=p.document_id "+
		"WHERE d.source LIKE 'catalog://nuforc/%' AND NOT EXISTS (SELECT 1 FROM chunks k WHERE "+
		"k.document_id=p.document_id AND k.page_idx=p.idx) ORDER BY p.document_id, p.idx")
	if err != nil {
		return nil, err
	}
	var pages []pg
	for rs.Next() {
		var p pg
		if err := rs.Scan(&p.doc, &p.idx, &p.text); err != nil {
			rs.Close()
			return nil, err
		}
		pages = append(pages, p)
	}
	rs.Close()
	start := map[int64]int{}
	rs, err = e.Pool.Query(ctx, "SELECT document_id, coalesce(max(idx), -1) + 1 AS n FROM chunks k JOIN documents d ON d.id=k.document_id "+
		"WHERE d.source LIKE 'catalog://nuforc/%' GROUP BY document_id")
	if err != nil {
		return nil, err
	}
	for rs.Next() {
		var d int64
		var n int
		rs.Scan(&d, &n)
		start[d] = n
	}
	rs.Close()
	done, nChunks := 0, 0
	for _, p := range pages {
		parts := chunkText(p.text)
		for i := 0; i < len(parts); i += batchN {
			part := parts[i:min(i+batchN, len(parts))]
			vecs, err := e.embedRetry(ctx, part, 4, 10)
			if err != nil {
				return nil, err
			}
			k0 := start[p.doc]
			tx, err := e.Pool.Begin(ctx)
			if err != nil {
				return nil, err
			}
			for j := range part {
				if j >= len(vecs) {
					break
				}
				if _, err := tx.Exec(ctx, "INSERT INTO chunks(document_id,idx,content,embedding,page_idx) VALUES($1,$2,$3,$4::text::vector,$5)",
					p.doc, k0+j, part[j], rag.VectorLiteral(vecs[j]), p.idx); err != nil {
					tx.Rollback(ctx)
					return nil, err
				}
			}
			if err := tx.Commit(ctx); err != nil {
				return nil, err
			}
			start[p.doc] = k0 + len(part)
			nChunks += len(part)
		}
		done++
		if done%10 == 0 || done == len(pages) {
			e.Sayf("  %d/%d pages indexed · %d chunks", done, len(pages), nChunks)
		}
	}
	return jdict{{"pages", done}, {"chunks", nChunks}}, nil
}

// runNuforc is job_catalog's nuforc branch.
func (e *Env) runNuforc(ctx context.Context, a Args) (any, error) {
	if a.Bool("embed_missing") {
		r, err := e.nuforcEmbedMissing(ctx, 64)
		if err != nil {
			return nil, err
		}
		e.Sayf("indexed %v page(s), %v chunk(s)", r.g("pages"), r.g("chunks"))
		return r, nil
	}
	folder := filepath.Join(e.Workspace, "catalogs", "nuforc")
	if a.Has("file") && a.Str("file") != "" {
		folder = expandUser(a.Str("file"))
	}
	all := true
	for _, f := range nuforcFiles {
		if _, err := os.Stat(filepath.Join(folder, f)); err != nil {
			all = false
		}
	}
	if !all {
		e.Sayf("downloading the TidyTuesday 2023 NUFORC files from GitHub into %s…", folder)
		if err := e.nuforcDownload(ctx, folder); err != nil {
			return nil, err
		}
	}
	rows, err := readNuforc(folder)
	if err != nil {
		return nil, err
	}
	d, err := describeNuforc(rows, 6)
	if err != nil {
		return nil, err
	}
	e.Say(d)
	if a.Bool("dry_run") {
		return jdict{{"reports", len(rows)}}, nil
	}
	res, err := e.importNuforc(ctx, rows, !a.Bool("no_embed"))
	if err != nil {
		return nil, err
	}
	e.Sayf("imported %v report(s) in %v yearly document(s) into '%v' (places already geocoded; no outcome: NUFORC doesn't adjudicate).",
		res.g("rows"), res.g("documents"), res.g("collection"))
	return res, nil
}
