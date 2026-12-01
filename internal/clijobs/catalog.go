package clijobs

// dixie catalog (dixie/catalog.py, cli.job_catalog): whole case catalogues as a collection plus one sightings row
// per case. bluebook: the Project Blue Book index from the Internet Archive's zip listings (read by ranged
// requests on each zip's table of contents, or from saved listing pages), one document per year with a page per
// month; --verdicts and --dates read the record cards (bluebook_verdicts.go). nuforc: catalog_nuforc.go. geipan:
// geipan.go's import. nara-uap: catalog_nara.go.

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

func init() {
	register(&Command{
		Name: "catalog",
		Opts: []Opt{Bool("--dry-run"), Bool("--no-embed"), Bool("--embed-missing"), Bool("--verdicts"), Int("--limit", nil),
			Int("--concurrency", 3), Bool("--redo"), Bool("--dates"), Bool("--in-order")},
		Pos: []Pos{{Dest: "source", Choices: []string{"bluebook", "geipan", "nuforc", "nara-uap"}}, {Dest: "file", Optional: true}},
		Run: runCatalog,
	})
}

// archiveBase is https://archive.org (tests point it at a local server).
var archiveBase = "https://archive.org"

const (
	bluebookCollection  = "Project Blue Book index"
	bluebookSourceClass = "Blue Book case file"
	catalogUA           = "dixie-research/1.0 (catalog import)"
)

var bluebookZips = []string{"1940s", "1950s", "1960s", "19XXs"}

var bbStates = map[string]string{
	"alabama": "Alabama", "ala": "Alabama", "alaska": "Alaska", "arizona": "Arizona", "ariz": "Arizona",
	"arkansas": "Arkansas", "ark": "Arkansas", "california": "California", "calif": "California", "cal": "California",
	"colorado": "Colorado", "colo": "Colorado", "connecticut": "Connecticut", "conn": "Connecticut",
	"delaware": "Delaware", "del": "Delaware", "florida": "Florida", "fla": "Florida", "georgia": "Georgia",
	"ga": "Georgia", "hawaii": "Hawaii", "idaho": "Idaho", "illinois": "Illinois", "ill": "Illinois",
	"indiana": "Indiana", "ind": "Indiana", "iowa": "Iowa", "kansas": "Kansas", "kan": "Kansas", "kans": "Kansas",
	"kentucky": "Kentucky", "ky": "Kentucky", "louisiana": "Louisiana", "la": "Louisiana", "maine": "Maine",
	"maryland": "Maryland", "md": "Maryland", "massachusetts": "Massachusetts", "mass": "Massachusetts",
	"michigan": "Michigan", "mich": "Michigan", "minnesota": "Minnesota", "minn": "Minnesota",
	"mississippi": "Mississippi", "miss": "Mississippi", "missouri": "Missouri", "mo": "Missouri",
	"montana": "Montana", "mont": "Montana", "nebraska": "Nebraska", "neb": "Nebraska", "nebr": "Nebraska",
	"nevada": "Nevada", "nev": "Nevada", "newhampshire": "New Hampshire", "nh": "New Hampshire",
	"newjersey": "New Jersey", "nj": "New Jersey", "newmexico": "New Mexico", "nm": "New Mexico",
	"newyork": "New York", "ny": "New York", "northcarolina": "North Carolina", "nc": "North Carolina",
	"northdakota": "North Dakota", "nd": "North Dakota", "ohio": "Ohio", "oklahoma": "Oklahoma", "okla": "Oklahoma",
	"oregon": "Oregon", "ore": "Oregon", "pennsylvania": "Pennsylvania", "pa": "Pennsylvania", "penn": "Pennsylvania",
	"rhodeisland": "Rhode Island", "ri": "Rhode Island", "southcarolina": "South Carolina", "sc": "South Carolina",
	"southdakota": "South Dakota", "sd": "South Dakota", "soughdakota": "South Dakota", "tennessee": "Tennessee",
	"tenn": "Tennessee", "texas": "Texas", "tex": "Texas", "utah": "Utah", "vermont": "Vermont", "vt": "Vermont",
	"virginia": "Virginia", "va": "Virginia", "washington": "Washington", "wash": "Washington",
	"westvirginia": "West Virginia", "wva": "West Virginia", "wisconsin": "Wisconsin", "wis": "Wisconsin",
	"wisc": "Wisconsin", "wyoming": "Wyoming", "wyo": "Wyoming", "dc": "District of Columbia",
	"washingtondc": "District of Columbia", "puertorico": "Puerto Rico",
	"penna": "Pennsylvania", "pac": "Pennsylvania", "ncarolina": "North Carolina",
	"scarolina": "South Carolina", "ndakota": "North Dakota", "sdakota": "South Dakota",
	"ndak": "North Dakota", "sdak": "North Dakota", "nmex": "New Mexico", "nmexico": "New Mexico",
	"wvirginia": "West Virginia", "nhamp": "New Hampshire",
}

type bbPlace struct{ country, region *string }

var bbPlaces = map[string]bbPlace{
	"pacific": {nil, sp("Pacific Ocean")}, "pacificocean": {nil, sp("Pacific Ocean")}, "atlantic": {nil, sp("Atlantic Ocean")},
	"atlanticocean": {nil, sp("Atlantic Ocean")}, "gulfofmexico": {nil, sp("Gulf of Mexico")}, "fareast": {nil, sp("Far East")},
	"africa": {nil, sp("Africa")}, "westindies": {nil, sp("West Indies")}, "caribbean": {nil, sp("Caribbean")},
	"mediterranean": {nil, sp("Mediterranean")}, "england": {sp("United Kingdom"), sp("England")},
	"scotland": {sp("United Kingdom"), sp("Scotland")}, "wales": {sp("United Kingdom"), sp("Wales")},
	"newfoundland": {sp("Canada"), sp("Newfoundland")}, "nfld": {sp("Canada"), sp("Newfoundland")},
	"labrador": {sp("Canada"), sp("Labrador")}, "okinawa": {sp("Japan"), sp("Okinawa")}, "mex": {sp("Mexico"), nil},
	"frenchmorocco": {sp("Morocco"), nil}, "ussr": {sp("Soviet Union"), nil}, "russia": {sp("Soviet Union"), nil},
	"germany": {sp("Germany"), nil}, "korea": {sp("Korea"), nil},
}

var bbSeasons = map[string]bool{"spring": true, "summer": true, "fall": true, "autumn": true, "winter": true}

var (
	bbNameRe    = pyre(`(?i)^(?:[^/]+/)?(\d{4}|19XX|XXXX)-(\d{2}|XX|Spring|Summer|Fall|Autumn|Winter)-(\d+)-?(.*?)\.pdf$`)
	bbTrailRe   = pyre(`(-\d+)+-?$`)
	bbIllegible = pyre(`(?i)^(?:\[?ILLEGIBLE\]?|\[?BLANK\]?)$`)
	bbSuffixRe  = regexp.MustCompile(`(area|vicinity|state)$`)
	bbDigitRe   = pyre(`\d`)
	bbListRe    = regexp.MustCompile(`<a href="[^"]*">([^<]+\.pdf)</a>`)
)

func isASCIILower(r rune) bool  { return r >= 'a' && r <= 'z' }
func isASCIIUpper(r rune) bool  { return r >= 'A' && r <= 'Z' }
func isASCIILetter(r rune) bool { return isASCIILower(r) || isASCIIUpper(r) }

// bbWords is catalog._words: 'TomsRiver' -> 'Toms River'; '30MilesNWLakeMeade' -> '30 Miles NW Lake Meade'.
func bbWords(token string) string {
	rs := []rune(token)
	var b strings.Builder
	for i, r := range rs {
		if i > 0 {
			a := rs[i-1]
			if (isASCIILower(a) && isASCIIUpper(r)) || (isASCIILetter(a) && unicode.IsDigit(r)) ||
				(unicode.IsDigit(a) && isASCIILetter(r)) || (isASCIIUpper(a) && isASCIIUpper(r) && i+1 < len(rs) && isASCIILower(rs[i+1])) {
				b.WriteByte(' ')
			}
		}
		b.WriteRune(r)
	}
	return strings.Join(PyFields(b.String()), " ")
}

// pyIsUpper is str.isupper(): some cased character, none lower case.
func pyIsUpper(s string) bool {
	cased := false
	for _, r := range s {
		if unicode.IsLower(r) || unicode.IsTitle(r) {
			return false
		}
		if unicode.IsUpper(r) {
			cased = true
		}
	}
	return cased
}

type bbCase struct {
	Number      string
	Year, Month *int
	Date        *string
	Place       *string
	State       *string
	Country     *string
	Path, Raw   string
	Season      *string
	Zip, URL    string
}

// parseBBName is catalog.parse_name: one case from a zip member name, nil for anything that isn't a case PDF.
func parseBBName(path string) *bbCase {
	m := bbNameRe.FindStringSubmatch(PyStrip(path))
	if m == nil {
		return nil
	}
	year, month, number, rest := m[1], m[2], m[3], m[4]
	rest = bbTrailRe.ReplaceAllString(rest, "")
	var parts []string
	for _, p := range strings.Split(rest, "-") {
		if p != "" && !bbIllegible.MatchString(p) {
			parts = append(parts, p)
		}
	}
	var state, country, region *string
	for _, k := range []int{3, 2, 1} {
		if len(parts) >= k {
			key := bbSuffixRe.ReplaceAllString(strings.ReplaceAll(PyLower(strings.Join(parts[len(parts)-k:], "")), ".", ""), "")
			if s, ok := bbStates[key]; ok {
				state, parts = sp(s), parts[:len(parts)-k]
				break
			}
		}
	}
	region = state
	switch {
	case state != nil:
		if *state != "Puerto Rico" {
			country = sp("United States")
		} else {
			country = sp("Puerto Rico")
		}
	case len(parts) > 0 && bbDigitRe.MatchString(parts[len(parts)-1]):
	case len(parts) > 0 && runeLen(parts[len(parts)-1]) > 2:
		last := parts[len(parts)-1]
		key := strings.ReplaceAll(PyLower(last), " ", "")
		if p, ok := bbPlaces[key]; ok {
			country, region = p.country, p.region
		} else {
			w := bbWords(last)
			if pyIsUpper(w) && runeLen(w) > 3 {
				w = pyTitle(w)
			}
			country = sp(w)
		}
		parts = parts[:len(parts)-1]
	}
	var ws []string
	for _, p := range parts {
		ws = append(ws, bbWords(p))
	}
	c := &bbCase{Number: number, Path: path, Raw: rest, State: region, Country: country,
		Place: nilIfEmpty(PyStrip(strings.Join(ws, " ")))}
	if pyIsDigitStr(year) {
		y := atoiPy(year)
		c.Year = &y
	}
	if pyIsDigitStr(month) {
		if mo := atoiPy(month); mo >= 1 && mo <= 12 {
			c.Month = &mo
		}
	}
	switch {
	case c.Year != nil && *c.Year != 0 && c.Month != nil:
		c.Date = sp(fmt.Sprintf("%d-%02d", *c.Year, *c.Month))
	case c.Year != nil && *c.Year != 0:
		c.Date = sp(strconv.Itoa(*c.Year))
	}
	if l := PyLower(month); bbSeasons[l] {
		c.Season = &l
	}
	return c
}

// parseBBListing is catalog.parse_listing: member paths from an archive.org zip listing page.
func parseBBListing(page string) []string {
	var out []string
	for _, m := range bbListRe.FindAllStringSubmatch(page, -1) {
		out = append(out, html.UnescapeString(m[1]))
	}
	return out
}

// rangeFile is catalog._RangeFile: enough of a remote file for archive/zip to read a zip's central directory with
// ranged GETs, cached in 1 MB blocks.
type rangeFile struct {
	ctx      context.Context
	c        *http.Client
	url      string
	size     int64
	block    int64
	cache    map[int64][]byte
	requests int
}

func newRangeFile(ctx context.Context, c *http.Client, url string) (*rangeFile, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", catalogUA)
	r, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	r.Body.Close()
	if r.StatusCode >= 400 {
		return nil, &PyError{"HTTPStatusError", fmt.Sprintf("Client error '%d %s' for url '%s'", r.StatusCode,
			http.StatusText(r.StatusCode), url)}
	}
	n, err := strconv.ParseInt(r.Header.Get("Content-Length"), 10, 64)
	if err != nil {
		return nil, &PyError{"KeyError", "'content-length'"}
	}
	return &rangeFile{ctx: ctx, c: c, url: r.Request.URL.String(), size: n, block: 1 << 20, cache: map[int64][]byte{}, requests: 1}, nil
}

func (f *rangeFile) blk(i int64) ([]byte, error) {
	if b, ok := f.cache[i]; ok {
		return b, nil
	}
	a := i * f.block
	req, err := http.NewRequestWithContext(f.ctx, http.MethodGet, f.url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", catalogUA)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", a, min(f.size, a+f.block)-1))
	r, err := f.c.Do(req)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	f.requests++
	if r.StatusCode != 206 {
		return nil, &PyError{"OSError", fmt.Sprintf("ranged request refused (HTTP %d)", r.StatusCode)}
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	f.cache[i] = b
	return b, nil
}

func (f *rangeFile) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) && off < f.size {
		i, o := off/f.block, off%f.block
		b, err := f.blk(i)
		if err != nil {
			return n, err
		}
		if o >= int64(len(b)) {
			break
		}
		k := copy(p[n:], b[o:])
		n += k
		off += int64(k)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// zipNames is catalog._zip_names: the .pdf member names of a remote zip, from its table of contents.
func zipNames(ctx context.Context, url string, timeout time.Duration) ([]string, error) {
	c := &http.Client{Timeout: timeout}
	f, err := newRangeFile(ctx, c, url)
	if err != nil {
		return nil, err
	}
	zr, err := zip.NewReader(f, f.size)
	if err != nil {
		return nil, &PyError{"BadZipFile", err.Error()}
	}
	var out []string
	for _, z := range zr.File {
		if strings.HasSuffix(PyLower(z.Name), ".pdf") {
			out = append(out, z.Name)
		}
	}
	return out, nil
}

// bluebookCases is catalog.bluebook_cases: the cases of the listings (in zip order), de-duplicated by case number.
func bluebookCases(zips []string, listings map[string][]string) ([]*bbCase, []string) {
	var cases []*bbCase
	var bad []string
	seen := map[string]bool{}
	for _, z := range zips {
		for _, n := range listings[z] {
			c := parseBBName(n)
			if c == nil {
				bad = append(bad, n)
				continue
			}
			if seen[c.Number] {
				continue
			}
			seen[c.Number] = true
			c.Zip = z
			c.URL = fmt.Sprintf("https://archive.org/download/bluebook/%s.zip/%s", z, strings.ReplaceAll(n, "/", "%2F"))
			cases = append(cases, c)
		}
	}
	key := func(c *bbCase) (int, int, int) {
		y, m := 9999, 13
		if c.Year != nil && *c.Year != 0 {
			y = *c.Year
		}
		if c.Month != nil {
			m = *c.Month
		}
		n, _ := strconv.Atoi(c.Number)
		return y, m, n
	}
	sort.SliceStable(cases, func(i, j int) bool {
		a1, a2, a3 := key(cases[i])
		b1, b2, b3 := key(cases[j])
		if a1 != b1 {
			return a1 < b1
		}
		if a2 != b2 {
			return a2 < b2
		}
		return a3 < b3
	})
	return cases, bad
}

func bbLine(c *bbCase) string {
	var where []string
	if c.Place != nil {
		where = append(where, *c.Place)
	}
	if c.State != nil && *c.State != "" {
		where = append(where, *c.State)
	} else if c.Country != nil && *c.Country != "" && *c.Country != "United States" {
		where = append(where, *c.Country)
	}
	w := strings.Join(where, ", ")
	if w == "" {
		w = "place illegible"
	}
	d := "undated"
	if c.Date != nil && *c.Date != "" {
		d = *c.Date
	}
	return fmt.Sprintf("%s · %s · case %s · %s", d, w, c.Number, c.URL)
}

func yearOr(y *int, def int) int {
	if y == nil || *y == 0 {
		return def
	}
	return *y
}

// describeBB is catalog.describe.
func describeBB(cases []*bbCase, bad []string, n int) string {
	years := map[int]int{}
	var order []int
	undated, noPlace, abroad := 0, 0, 0
	for _, c := range cases {
		y := yearOr(c.Year, 0)
		if _, ok := years[y]; !ok {
			order = append(order, y)
		}
		years[y]++
		if c.Year == nil || *c.Year == 0 {
			undated++
		}
		if c.Place == nil {
			noPlace++
		}
		if c.Country != nil && *c.Country != "" && *c.Country != "United States" {
			abroad++
		}
	}
	sort.SliceStable(order, func(i, j int) bool { return order[i] < order[j] })
	var by []string
	for _, y := range order {
		ys := "?"
		if y != 0 {
			ys = strconv.Itoa(y)
		}
		by = append(by, fmt.Sprintf("%s %d", ys, years[y]))
	}
	lines := []string{fmt.Sprintf("%d case(s); %d file name(s) not understood; %d undated, %d without a place, %d outside the US",
		len(cases), len(bad), undated, noPlace, abroad), "by year: " + strings.Join(by, ", ")}
	for i, c := range cases {
		if i >= n {
			break
		}
		lines = append(lines, "  "+bbLine(c))
	}
	if len(bad) > 0 {
		b := bad
		if len(b) > 5 {
			b = b[:5]
		}
		lines = append(lines, "not understood: "+strings.Join(b, "; "))
	}
	return strings.Join(lines, "\n")
}

// catPage is one month page of a catalogue's yearly document.
type catPage struct {
	label, text string
	n           int
}

// importBluebook is catalog.import_bluebook.
func (e *Env) importBluebook(ctx context.Context, cases []*bbCase, embed bool) (jdict, error) {
	coll, err := e.ensureCollectionDesc(ctx, bluebookCollection, "records", "Project Blue Book (US Air Force, 1947–69): an "+
		"index of the case files on the Internet Archive (item 'bluebook'), one row per case with month and place. The Air "+
		"Force's verdict is not in this index.", "https://archive.org/details/bluebook")
	if err != nil {
		return nil, err
	}
	byYear := map[int]map[int][]*bbCase{}
	for _, c := range cases {
		y, m := yearOr(c.Year, 0), 0
		if c.Month != nil {
			m = *c.Month
		}
		if byYear[y] == nil {
			byYear[y] = map[int][]*bbCase{}
		}
		byYear[y][m] = append(byYear[y][m], c)
	}
	var old int64
	if err := e.Pool.QueryRow(ctx, "SELECT count(*) FROM documents WHERE source LIKE 'catalog://bluebook/%'").Scan(&old); err != nil {
		return nil, err
	}
	if _, err := e.Pool.Exec(ctx, "DELETE FROM documents WHERE source LIKE 'catalog://bluebook/%'"); err != nil {
		return nil, err
	}
	docs, rows := 0, 0
	var batch []embedItem
	for _, year := range sortedOr(byYear, 9999) {
		months := byYear[year]
		label := "undated"
		if year != 0 {
			label = strconv.Itoa(year)
		}
		title := "Project Blue Book case index, " + label
		var pages []catPage
		var pageCases [][]*bbCase
		total := 0
		for _, mo := range sortedOr(months, 13) {
			head := title + " — month not given"
			if year != 0 && mo != 0 {
				head = fmt.Sprintf("%s — %d-%02d", title, year, mo)
			}
			var ls []string
			for _, c := range months[mo] {
				ls = append(ls, bbLine(c))
			}
			lab := "?"
			if mo != 0 {
				lab = strconv.Itoa(mo)
			}
			pages = append(pages, catPage{lab, head + "\n\n" + strings.Join(ls, "\n"), len(months[mo])})
			pageCases = append(pageCases, months[mo])
			total += len(months[mo])
		}
		var pub *string
		if year != 0 {
			pub = sp(strconv.Itoa(year))
		}
		meta, _ := json.Marshal(jdict{{"catalog", "bluebook"}, {"cases", total},
			{"licence", "public domain (US Air Force records; Internet Archive public-domain mark)"}})
		tx, err := e.Pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		var doc int64
		err = tx.QueryRow(ctx, "INSERT INTO documents(title,source,tags,created_by,kind,published,url,meta,collection_id) "+
			"VALUES($1,$2,$3,'catalog import','text',$4,$5,$6::jsonb,$7) RETURNING id", title, "catalog://bluebook/"+label,
			[]string{"blue-book", "catalog"}, pub, "https://archive.org/details/bluebook", string(meta), coll.ID).Scan(&doc)
		for i, p := range pages {
			if err != nil {
				break
			}
			_, err = tx.Exec(ctx, "INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,$2,$3,$4)", doc, i, p.label, p.text)
		}
		for i, cs := range pageCases {
			for _, c := range cs {
				if err != nil {
					break
				}
				pl := "place illegible"
				if c.Place != nil {
					pl = *c.Place
				}
				st := ""
				if c.State != nil && *c.State != "" {
					st = ", " + *c.State
				}
				d := "undated"
				if c.Date != nil && *c.Date != "" {
					d = *c.Date
				}
				summary := fmt.Sprintf("Project Blue Book case file %s: %s%s (%s). Verdict not in the index.", c.Number, pl, st, d)
				_, err = tx.Exec(ctx, "INSERT INTO sightings(document_id,page_idx,case_ref,date,year,location,region,country,summary,"+
					"quote,quote_located,model,source_class) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,true,'catalog: bluebook',$11)",
					doc, i, "BB "+c.Number, c.Date, c.Year, c.Place, c.State, c.Country, summary, bbLine(c), bluebookSourceClass)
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
		rows += total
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
		e.Sayf("  %s: %d case(s)", label, total)
	}
	if embed {
		if err := e.embedChunks(ctx, batch); err != nil {
			return nil, err
		}
	}
	return jdict{{"collection", coll.Name}, {"documents", docs}, {"rows", rows}, {"replaced_documents", old}}, nil
}

// sortedOr sorts the keys with 0 (Python's None) as def.
func sortedOr[V any](m map[int]V, def int) []int {
	var ks []int
	for k := range m {
		ks = append(ks, k)
	}
	key := func(k int) int {
		if k == 0 {
			return def
		}
		return k
	}
	sort.Slice(ks, func(i, j int) bool { return key(ks[i]) < key(ks[j]) })
	return ks
}

func runCatalog(ctx context.Context, env *Env, a Args) (any, error) {
	ws := env.Workspace
	switch a.Str("source") {
	case "geipan":
		if !a.Has("file") || a.Str("file") == "" {
			env.Say("GEIPAN's site doesn't allow automated downloads (robots.txt disallows its case search " +
				"and export). Download 'All cases' as CSV from https://www.cnes-geipan.fr/fr/recherche/cas " +
				"in a browser, then: catalog geipan FILE.csv")
			return nil, nil
		}
		path := expandUser(a.Str("file"))
		if a.Bool("dry_run") {
			p, err := geipanPreview(path, 5)
			if err != nil {
				return nil, err
			}
			env.Say(p)
			return nil, nil
		}
		return env.importGeipan(ctx, path, "GEIPAN")
	case "nuforc":
		return env.runNuforc(ctx, a)
	case "nara-uap":
		return env.runNara(ctx, a)
	}
	if a.Bool("dates") {
		res, err := env.bbReadDates(ctx, a.IntPtr("limit"), a.Int("concurrency"))
		if err != nil {
			return nil, err
		}
		env.Sayf("dates: %v stored, %v disagree with the index (kept the index), %v not legible, %v failed of %v",
			res.g("ok"), res.g("mismatch"), res.g("unreadable"), res.g("failed"), res.g("asked"))
		return res, nil
	}
	if a.Bool("verdicts") {
		res, err := env.bbReadVerdicts(ctx, a.IntPtr("limit"), a.Int("concurrency"), a.Bool("redo"), a.Bool("in_order"))
		if err != nil {
			return nil, err
		}
		env.Sayf("verdicts: %v read, %v not legible, %v failed of %v · %.1f MB in %v requests · %.1f min",
			res.g("read"), res.g("unreadable"), res.g("failed"), res.g("asked"), float64(asInt64(res.g("bytes")))/1e6,
			res.g("requests"), float64(asInt64(res.g("seconds")))/60)
		return res, nil
	}
	folder := filepath.Join(ws, "catalogs", "bluebook")
	os.MkdirAll(folder, 0o755)
	src := folder
	if a.Has("file") && a.Str("file") != "" {
		src = expandUser(a.Str("file"))
	}
	listings := map[string][]string{}
	for _, z := range bluebookZips {
		saved := filepath.Join(src, z+".html")
		if st, err := os.Stat(saved); err == nil && st.Mode().IsRegular() && st.Size() > 1000 {
			b, _ := os.ReadFile(saved)
			if t := decodeReplace(b); strings.Contains(t, "</table>") {
				listings[z] = parseBBListing(t)
				env.Sayf("%s: %d case files (saved listing)", z, len(listings[z]))
				continue
			}
		}
		env.Sayf("%s: reading the zip's table of contents on the Internet Archive (a few slow requests)…", z)
		names, err := zipNames(ctx, archiveBase+"/download/bluebook/"+z+".zip", 600*time.Second)
		if err != nil {
			env.Sayf("  %s: %s; stopping, nothing imported", z, pyExc(err))
			return nil, nil
		}
		var b strings.Builder
		b.WriteString("<table>")
		for _, n := range names {
			b.WriteString(`<a href="">` + n + `</a>`)
		}
		b.WriteString("</table>")
		os.WriteFile(filepath.Join(folder, z+".html"), []byte(b.String()), 0o644)
		listings[z] = names
		env.Sayf("  %s: %d case files", z, len(names))
	}
	cases, bad := bluebookCases(bluebookZips, listings)
	env.Say(describeBB(cases, bad, 8))
	if a.Bool("dry_run") {
		return jdict{{"cases", len(cases)}, {"not_understood", len(bad)}}, nil
	}
	res, err := env.importBluebook(ctx, cases, !a.Bool("no_embed"))
	if err != nil {
		return nil, err
	}
	env.Sayf("imported %v case(s) in %v yearly index document(s) into '%v'. Next: geocode -c '%v', then events.",
		res.g("rows"), res.g("documents"), res.g("collection"), res.g("collection"))
	return res, nil
}

// decodeReplace is bytes.decode("utf-8", errors="replace") (Path.read_text(errors="replace")).
func decodeReplace(b []byte) string { return strings.ToValidUTF8(string(b), "�") }
