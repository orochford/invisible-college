package clijobs

// dixie geipan (dixie/geipan.py, cli.job_geipan): GEIPAN's public case file (CNES, France), downloaded as CSV in a
// browser, imported as one document and one sightings row per case, read straight from the columns (no model);
// GEIPAN's A/B/C/D class in source_class and the outcome that follows from it. `catalog geipan FILE` is the same
// import (catalog.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"dixie/internal/rag"
)

func init() {
	register(&Command{
		Name: "geipan",
		Opts: []Opt{Bool("--apply"), Str("--collection", "GEIPAN").S("-c")},
		Pos:  []Pos{{Dest: "file"}},
		Run:  runGeipan,
	})
}

var geipanNoHeader = []string{"id", "name", "date", "code", "region", "province", "area", "place", "summary", "observation",
	"type", "category", "class", "class_date", "extra"}

type geipanHdr struct {
	re    *regexp.Regexp
	field string
}

var geipanHeaderMap = []geipanHdr{
	{pyre(`^id(_cas)?$|^cas_id$|numetude|^id$|^id [ée]tude`), "id"},
	{pyre(`nom_dossier|^name$|^titre|^nom$`), "name"},
	{pyre(`aaaa|ann[ée]e|year`), "year"}, {pyre(`^cas_mm$|mois|month`), "month"}, {pyre(`^cas_jj$|jour|^day`), "day"},
	{pyre(`^(cas_)?date(_obs|_observation)?$|^date$|^date d.observation`), "date"},
	{pyre(`^code d[ée]partement|zone_code|^code$`), "code"},
	{pyre(`zone_nom|d[ée]partement|province`), "province"},
	{pyre(`r[ée]gion`), "region"}, {pyre(`commune|lieu|place|ville`), "place"},
	{pyre(`resume_web|resume|summary|synthese|^d[ée]tails$`), "summary"},
	{pyre(`classification|^class(e)?$`), "class"}, {pyre(`^identification$`), "identification"},
	{pyre(`^latitude$`), "lat"}, {pyre(`^longitude$`), "lon"},
	{pyre(`date_maj|class_date|date_class`), "class_date"}, {pyre(`temoignages_nb|nb_temoin`), "witnesses_n"},
}

var geipanOutcome = map[string]string{"A": "resolved", "B": "resolved", "C": "insufficient data", "D": "unresolved",
	"D1": "unresolved", "D2": "unresolved"}

// cp1252Undefined are the bytes Python's cp1252 codec refuses.
var cp1252Undefined = map[byte]bool{0x81: true, 0x8d: true, 0x8f: true, 0x90: true, 0x9d: true}

var cp1252High = []rune("€\u0081‚ƒ„…†‡ˆ‰Š‹Œ\u008dŽ\u008f\u0090‘’“”•–—˜™š›œ\u009džŸ")

// decodeText is geipan._decode: UTF-8 (with or without a BOM), else cp1252, else Latin-1.
func decodeText(raw []byte) string {
	if utf8.Valid(raw) {
		s := string(raw)
		return strings.TrimPrefix(s, "\ufeff")
	}
	cp := true
	for _, b := range raw {
		if cp1252Undefined[b] {
			cp = false
			break
		}
	}
	var sb strings.Builder
	for _, b := range raw {
		switch {
		case cp && b >= 0x80 && b < 0xa0:
			sb.WriteRune(cp1252High[b-0x80])
		default:
			sb.WriteRune(rune(b))
		}
	}
	return sb.String()
}

// pyCSV reads text as Python's csv.reader does with the excel dialect and this delimiter: quotes '"', doubled
// quotes inside a quoted field, a quote after the closing one taken literally (strict off), "\r\n", "\n" and "\r"
// ending a record outside quotes, a blank line an empty record.
func pyCSV(text string, delim rune) [][]string {
	var out [][]string
	var rec []string
	var f strings.Builder
	const (
		startRecord = iota
		startField
		inField
		inQuoted
		quoteInQuoted
	)
	state := startRecord
	save := func() { rec = append(rec, f.String()); f.Reset() }
	end := func() { out = append(out, rec); rec = nil; state = startRecord }
	rs := []rune(text)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		nl := c == '\n' || c == '\r'
		if nl && c == '\r' && i+1 < len(rs) && rs[i+1] == '\n' && state != inQuoted {
			i++
		}
		switch state {
		case startRecord:
			if nl {
				out = append(out, []string{})
				continue
			}
			state = startField
			fallthrough
		case startField:
			switch {
			case nl:
				save()
				end()
			case c == '"':
				state = inQuoted
			case c == delim:
				save()
			default:
				f.WriteRune(c)
				state = inField
			}
		case inField:
			switch {
			case nl:
				save()
				end()
			case c == delim:
				save()
				state = startField
			default:
				f.WriteRune(c)
			}
		case inQuoted:
			if c == '"' {
				state = quoteInQuoted
			} else {
				f.WriteRune(c)
			}
		case quoteInQuoted:
			switch {
			case c == '"':
				f.WriteRune(c)
				state = inQuoted
			case c == delim:
				save()
				state = startField
			case nl:
				save()
				end()
			default:
				f.WriteRune(c)
				state = inField
			}
		}
	}
	if state != startRecord {
		save()
		out = append(out, rec)
	}
	return out
}

type geipanInfo struct {
	Delim   string
	Header  bool
	Columns []string
}

// geipanCase is one case: its columns in order (the CSV's own names or ours), later duplicates winning.
type geipanCase struct {
	keys []string
	vals map[string]string
}

func (c *geipanCase) get(k string) string { return c.vals[k] }

func (c *geipanCase) json() jdict {
	var d jdict
	for _, k := range c.keys {
		d = append(d, jkv{k, c.vals[k]})
	}
	return d
}

var (
	geipanHeadWordRe = pyre(`cas|class|date|resume|region|id`)
	geipanISODateRe  = pyre(`^\d{4}-\d{2}-\d{2}.*$`)
)

// readGeipanCases is geipan.read_cases.
func readGeipanCases(path string) ([]*geipanCase, geipanInfo, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, geipanInfo{}, pyFileNotFound(path)
	}
	text := decodeText(raw)
	sample := string([]rune(text)[:min(20000, utf8.RuneCountInString(text))])
	delim, best := '|', -1
	for _, d := range "|;,\t" {
		if n := strings.Count(sample, string(d)); n > best {
			delim, best = d, n
		}
	}
	var rows [][]string
	for _, r := range pyCSV(text, delim) {
		for _, x := range r {
			if PyStrip(x) != "" {
				rows = append(rows, r)
				break
			}
		}
	}
	info := geipanInfo{Delim: string(delim), Columns: []string{}}
	if len(rows) == 0 {
		return nil, info, nil
	}
	var first []string
	for _, x := range rows[0] {
		first = append(first, PyLower(PyStrip(x)))
	}
	n, iso := 0, false
	for _, x := range first {
		if geipanHeadWordRe.MatchString(x) {
			n++
		}
		if geipanISODateRe.MatchString(x) && !strings.Contains(x, "\n") {
			iso = true
		}
	}
	header := n >= 3 && !iso
	var cols []string
	body := rows
	if header {
		for _, h := range first {
			f := h
			for _, m := range geipanHeaderMap {
				if m.re.MatchString(h) {
					f = m.field
					break
				}
			}
			cols = append(cols, f)
		}
		body = rows[1:]
	} else {
		cols = geipanNoHeader
	}
	info.Header, info.Columns = header, cols
	var cases []*geipanCase
	for _, r := range body {
		c := &geipanCase{vals: map[string]string{}}
		for i, v := range r {
			k := fmt.Sprintf("col%d", i)
			if i < len(cols) {
				k = cols[i]
			}
			if _, ok := c.vals[k]; !ok {
				c.keys = append(c.keys, k)
			}
			c.vals[k] = PyStrip(v)
		}
		cases = append(cases, c)
	}
	return cases, info, nil
}

func pyFileNotFound(path string) error {
	return &PyError{"FileNotFoundError", "[Errno 2] No such file or directory: " + PyRepr(path)}
}

var (
	gpFullRe   = pyre(`^(\d{4})-(\d{2})-(\d{2})`)
	gpDMYEnd   = pyre(`^(\d{1,2})[/.](\d{1,2})[/.](\d{4})$`)
	gpDMY      = pyre(`^(\d{1,2})[/.](\d{1,2})[/.](\d{4})`)
	gpYM       = pyre(`^(\d{4})[/.-](\d{1,2})$`)
	gpY        = pyre(`^(\d{4})$`)
	gpFourDig  = pyre(`^\d{4}$`)
	gpClassRe  = pyre(`^(D[12]|[ABCD])\b`)
	gpParenRe  = pyre(`\s*\(\d+\)\s*`)
	gpSpaceRe  = pyre(`\s+`)
	gpAbroadRe = pyre(`[A-Z]{2}\.\d`)
)

func pyIsDigitStr(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if _, ok := digitValue(r); !ok {
			return false
		}
	}
	return true
}

func i02(s string) string { return fmt.Sprintf("%02d", atoiPy(s)) }

// geipanDate is geipan._date.
func geipanDate(c *geipanCase) *string {
	raw := PyStrip(c.get("date"))
	if m := gpFullRe.FindStringSubmatch(raw); m != nil && m[2] != "00" {
		if m[3] != "00" {
			return sp(m[0])
		}
		return sp(string([]rune(m[0])[:7]))
	}
	if m := gpDMYEnd.FindStringSubmatch(raw); m != nil && atoiPy(m[2]) != 0 {
		s := m[3] + "-" + i02(m[2])
		if atoiPy(m[1]) != 0 {
			s += "-" + i02(m[1])
		}
		return sp(s)
	}
	y, mo, d := c.get("year"), c.get("month"), c.get("day")
	if y != "" && gpFourDig.MatchString(y) {
		if mo != "" && pyIsDigitStr(mo) && atoiPy(mo) != 0 && d != "" && pyIsDigitStr(d) && atoiPy(d) != 0 {
			return sp(y + "-" + i02(mo) + "-" + i02(d))
		}
		if mo != "" && pyIsDigitStr(mo) && atoiPy(mo) != 0 {
			return sp(y + "-" + i02(mo))
		}
		return sp(y)
	}
	s := c.get("date")
	if m := gpFullRe.FindStringSubmatch(s); m != nil {
		return sp(m[0])
	}
	if m := gpDMY.FindStringSubmatch(s); m != nil {
		return sp(m[3] + "-" + i02(m[2]) + "-" + i02(m[1]))
	}
	if m := gpYM.FindStringSubmatch(s); m != nil {
		return sp(m[1] + "-" + i02(m[2]))
	}
	if m := gpY.FindStringSubmatch(s); m != nil {
		return sp(m[1])
	}
	return nil
}

// geipanClass is geipan._class.
func geipanClass(c *geipanCase) *string {
	v := strings.ToUpper(PyStrip(c.get("class")))
	if m := gpClassRe.FindStringSubmatch(v); m != nil {
		return &m[1]
	}
	return nil
}

type geipanSighting struct {
	CaseRef                  string
	Date                     *string
	Year                     *int
	Lat, Lon                 *float64
	Explanation, Location    *string
	Region, Country, Outcome *string
	Summary, Quote           string
	SourceClass, Witnesses   *string
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// geipanNum is to_sighting's num(): float(str(v).replace(",", ".")), None when 0 or not a number.
func geipanNum(v string) *float64 {
	f, ok := pyFloat(strings.ReplaceAll(v, ",", "."))
	if !ok || f == 0 {
		return nil
	}
	return &f
}

// toGeipanSighting is geipan.to_sighting.
func toGeipanSighting(c *geipanCase) geipanSighting {
	sm := c.get("summary")
	if sm == "" {
		sm = c.get("observation")
	}
	summary := PyStrip(gpSpaceRe.ReplaceAllString(sm, " "))
	cls := geipanClass(c)
	date := geipanDate(c)
	name := c.get("name")
	place := c.get("place")
	if place == "" && name != "" {
		place = strings.Split(gpParenRe.ReplaceAllString(name, " "), " ")[0]
	}
	lat, lon := geipanNum(c.get("lat")), geipanNum(c.get("lon"))
	abroad := strings.HasPrefix(name, "[AERO]") || gpAbroadRe.MatchString(c.get("code"))
	if strings.HasPrefix(place, "[") {
		place = ""
	}
	ident := PyStrip(gpSpaceRe.ReplaceAllString(c.get("identification"), " "))
	ref := c.get("id")
	if ref == "" {
		ref = name
	}
	s := geipanSighting{CaseRef: PyStrip("GEIPAN " + ref), Date: date, Year: sgYear(date),
		Explanation: nilIfEmpty(Trunc(ident, 200)), Location: nilIfEmpty(place),
		Summary: Trunc(summary, 600), Quote: Trunc(summary, 400), SourceClass: cls}
	if lat != nil && *lat >= -90 && *lat <= 90 {
		s.Lat = lat
	}
	if lon != nil && *lon >= -180 && *lon <= 180 {
		s.Lon = lon
	}
	reg := c.get("province")
	if reg == "" {
		reg = c.get("region")
	}
	s.Region = nilIfEmpty(reg)
	if !abroad {
		fr := "France"
		s.Country = &fr
	}
	if cls != nil {
		if o, ok := geipanOutcome[*cls]; ok {
			s.Outcome = &o
		}
	}
	if w := c.get("witnesses_n"); w != "" {
		s.Witnesses = nilIfEmpty(w + " witness(es)")
	}
	return s
}

func pyNoneStr(s *string) string {
	if s == nil {
		return "None"
	}
	return *s
}

// geipanPreview is geipan.preview.
func geipanPreview(path string, n int) (string, error) {
	cases, info, err := readGeipanCases(path)
	if err != nil {
		return "", err
	}
	hdr := "no header (15-column order)"
	if info.Header {
		hdr = "header row"
	}
	cols := info.Columns
	if len(cols) > 20 {
		cols = cols[:20]
	}
	lines := []string{fmt.Sprintf("%d case(s); delimiter %s; %s", len(cases), PyRepr(info.Delim), hdr),
		"columns: " + strings.Join(cols, ", ")}
	classes := map[string]int{}
	for _, c := range cases {
		k := "?"
		if cl := geipanClass(c); cl != nil {
			k = *cl
		}
		classes[k]++
	}
	var keys []string
	for k := range classes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s %d", k, classes[k]))
	}
	lines = append(lines, "classes: "+strings.Join(parts, ", "))
	for i, c := range cases {
		if i >= n {
			break
		}
		s := toGeipanSighting(c)
		lines = append(lines, fmt.Sprintf("- %s · %s · %s / %s · class %s → %s · %s", s.CaseRef, pyNoneStr(s.Date),
			pyNoneStr(s.Location), pyNoneStr(s.Region), pyNoneStr(s.SourceClass), pyNoneStr(s.Outcome), Trunc(s.Summary, 90)))
	}
	return strings.Join(lines, "\n"), nil
}

// embedBatch is the catalogues' flush(): embed the texts (llm.embed on the embedding model) and store one chunk
// each. idx and page_idx come from the batch.
type embedItem struct {
	Doc       int64
	Idx, Page int
	Text      string
}

func (e *Env) embedChunks(ctx context.Context, batch []embedItem) error {
	if len(batch) == 0 {
		return nil
	}
	texts := make([]string, len(batch))
	for i, b := range batch {
		texts[i] = b.Text
	}
	vecs, err := e.embedder().Embed(ctx, embeddingModel(), texts)
	if err != nil {
		return err
	}
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	for i, b := range batch {
		if i >= len(vecs) {
			break
		}
		if _, err := tx.Exec(ctx, "INSERT INTO chunks(document_id,idx,content,embedding,page_idx) VALUES($1,$2,$3,$4::text::vector,$5)",
			b.Doc, b.Idx, b.Text, rag.VectorLiteral(vecs[i]), b.Page); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// importGeipan is geipan.import_geipan.
func (e *Env) importGeipan(ctx context.Context, path, collection string) (jdict, error) {
	cases, info, err := readGeipanCases(path)
	if err != nil {
		return nil, err
	}
	coll, err := e.ensureCollectionDesc(ctx, collection, "records", "GEIPAN (CNES) public case base: one document and "+
		"one sighting per case, with GEIPAN's A/B/C/D classification.", "https://www.cnes-geipan.fr/")
	if err != nil {
		return nil, err
	}
	made, updated := 0, 0
	var batch []embedItem
	for i, c := range cases {
		s := toGeipanSighting(c)
		ref := c.get("id")
		if ref == "" {
			ref = c.get("name")
		}
		if ref == "" {
			continue
		}
		source := "geipan://" + ref
		nm := c.get("name")
		if nm == "" {
			nm = ref
		}
		title := "GEIPAN " + nm
		if s.SourceClass != nil {
			title += " (class " + *s.SourceClass + ")"
		}
		var where []string
		for _, x := range []*string{s.Location, s.Region} {
			if x != nil && *x != "" {
				where = append(where, *x)
			}
		}
		place := strings.Join(where, ", ")
		if place == "" {
			place = "unknown"
		}
		dt := "unknown"
		if s.Date != nil && *s.Date != "" {
			dt = *s.Date
		}
		sc := "not given"
		if s.SourceClass != nil && *s.SourceClass != "" {
			sc = *s.SourceClass
		}
		body := c.get("summary")
		if body == "" {
			body = c.get("observation")
		}
		text := strings.Join([]string{title, "Date: " + dt, "Place: " + place, "GEIPAN classification: " + sc, "", body}, "\n")
		tag := "x"
		if s.SourceClass != nil && *s.SourceClass != "" {
			tag = PyLower(*s.SourceClass)
		}
		meta, _ := json.Marshal(map[string]any{"geipan": c.json(), "imported_from": filepath.Base(path)})
		tx, err := e.Pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		var old *int64
		if err := tx.QueryRow(ctx, "SELECT id FROM documents WHERE source=$1", source).Scan(&old); err != nil && !isNoRows(err) {
			tx.Rollback(ctx)
			return nil, err
		}
		if old != nil {
			if _, err := tx.Exec(ctx, "DELETE FROM documents WHERE id=$1", *old); err != nil {
				tx.Rollback(ctx)
				return nil, err
			}
			updated++
		} else {
			made++
		}
		var doc int64
		err = tx.QueryRow(ctx, "INSERT INTO documents(title,source,tags,created_by,kind,published,url,meta,collection_id) "+
			"VALUES($1,$2,$3,'geipan import','text',$4,$5,$6::jsonb,$7) RETURNING id",
			title, source, []string{"geipan", "geipan-" + tag}, s.Date, "https://www.cnes-geipan.fr/", string(meta), coll.ID).Scan(&doc)
		if err == nil {
			_, err = tx.Exec(ctx, "INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,0,'1',$2)", doc, text)
		}
		if err == nil {
			summ := s.Summary
			if summ == "" {
				summ = title
			}
			var geoLabel, geoPrec, geoSrc *string
			if s.Lat != nil {
				geoLabel, geoPrec, geoSrc = s.Location, sp("place"), sp("geipan")
			}
			_, err = tx.Exec(ctx, "INSERT INTO sightings(document_id,page_idx,case_ref,date,year,location,region,country,witnesses,"+
				"outcome,summary,quote,quote_located,model,source_class,explanation,lat,lon,geo_label,"+
				"geo_precision,geo_source) VALUES($1,0,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,'geipan csv',$13,$14,"+
				"$15,$16,$17,$18,$19)", doc, s.CaseRef, s.Date, s.Year, s.Location, s.Region, s.Country, s.Witnesses, s.Outcome,
				summ, s.Quote, s.Quote != "", s.SourceClass, s.Explanation, s.Lat, s.Lon, geoLabel, geoPrec, geoSrc)
		}
		if err != nil {
			tx.Rollback(ctx)
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		batch = append(batch, embedItem{Doc: doc, Text: Trunc(text, 4000)})
		if len(batch) >= 32 {
			if err := e.embedChunks(ctx, batch); err != nil {
				return nil, err
			}
			batch = nil
		}
		if i%200 == 0 || i == len(cases)-1 {
			e.Sayf("[%d/%d] GEIPAN cases: %d new, %d updated", i+1, len(cases), made, updated)
		}
	}
	if err := e.embedChunks(ctx, batch); err != nil {
		return nil, err
	}
	cols := make([]any, len(info.Columns))
	for i, c := range info.Columns {
		cols[i] = c
	}
	return jdict{{"cases", len(cases)}, {"new", made}, {"updated", updated}, {"collection", coll.Name},
		{"read", jdict{{"delimiter", info.Delim}, {"header", info.Header}, {"columns", cols}}}}, nil
}

func runGeipan(ctx context.Context, env *Env, a Args) (any, error) {
	path := expandUser(a.Str("file"))
	if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
		return nil, valueError("no file %s", path)
	}
	if !a.Bool("apply") {
		p, err := geipanPreview(path, 5)
		if err != nil {
			return nil, err
		}
		env.Say(p)
		env.Say("this was a preview; add --apply to import")
		return 0, nil
	}
	res, err := env.importGeipan(ctx, path, a.Str("collection"))
	if err != nil {
		return nil, err
	}
	env.Sayf("GEIPAN: %v new and %v updated case(s) in %v", res.g("new"), res.g("updated"), res.g("collection"))
	return res, nil
}
