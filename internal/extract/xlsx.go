package extract

import (
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	nsSheet    = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
	relSST     = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/sharedStrings"
	relStylesX = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles"
)

// DefaultMaxRows is read_xlsx's max_rows.
const DefaultMaxRows = 2000

// ReadXLSX reads a workbook as media.read_xlsx does with openpyxl (read_only, data_only): one page per
// worksheet, non-empty rows as tab-joined cached values, at most maxRows rows per sheet. Values are written as
// Python's str() of what openpyxl returns: ints, float repr, True/False, datetimes for date-formatted numbers.
// The sheets are streamed, so a large sheet costs only the rows read.
func ReadXLSX(path string, maxRows int) (*Source, error) {
	pkg, err := openOOXML(path)
	if err != nil {
		return nil, err
	}
	defer pkg.Close()
	main, err := pkg.mainPart()
	if err != nil {
		return nil, err
	}
	wb, err := pkg.xml(main)
	if err != nil {
		return nil, err
	}
	rels := pkg.rels(main)
	epoch := time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
	if pr := wb.child(nsSheet, "workbookPr"); pr != nil {
		if v := pr.get("", "date1904"); v == "1" || v == "true" {
			epoch = time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC)
		}
	}
	var sst []string
	if r, ok := relOfType(rels, relSST); ok && pkg.has(r.target) {
		if sst, err = readSharedStrings(pkg, r.target); err != nil {
			return nil, err
		}
	}
	dates, deltas := map[int]bool{}, map[int]bool{}
	if r, ok := relOfType(rels, relStylesX); ok {
		dates, deltas = xlsxDateStyles(pkg, r.target)
	}
	var pages []Page
	for _, sh := range wb.child(nsSheet, "sheets").kids(nsSheet, "sheet") {
		r, ok := relByID(rels, sh.get(nsR, "id"))
		if !ok || !pkg.has(r.target) {
			continue // openpyxl skips a sheet whose part is missing
		}
		if strings.Contains(r.typ, "chartsheet") {
			continue
		}
		ws := &xlsxSheet{pkg: pkg, part: r.target, sst: sst, epoch: epoch, dates: dates, deltas: deltas}
		rows, err := ws.rows(maxRows)
		if err != nil {
			return nil, fmt.Errorf("sheet %s: %w", sh.get("", "name"), err)
		}
		pages = append(pages, Page{"sheet " + sh.get("", "name"), strings.Join(rows, "\n")})
	}
	if len(pages) == 0 {
		pages = []Page{{"1", ""}}
	}
	cp := pkg.coreProps("docProps/core.xml") // openpyxl reads this fixed path
	title := cp.title
	if title == "" {
		title = pyStem(path)
	}
	return &Source{Title: pyStrip(title), Kind: "xlsx", Pages: pages, Author: cp.creator, Path: path,
		Meta: map[string]any{}}, nil
}

// readSharedStrings is openpyxl's read_string_table: each <si>'s plain text plus its rich-text runs, with
// "x005F_" removed; phonetic runs are left out.
func readSharedStrings(pkg *ooxmlPkg, part string) ([]string, error) {
	rc, err := pkg.open(part)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	d := xml.NewDecoder(rc)
	d.Strict = false
	var out []string
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "si" && se.Name.Space == nsSheet {
			n, err := subtree(d, se)
			if err != nil {
				return nil, err
			}
			out = append(out, strings.ReplaceAll(richText(n), "x005F_", ""))
		}
	}
	return out, nil
}

// richText is openpyxl Text.content: the <t> child's text, then each <r>'s <t>.
func richText(n *xnode) string {
	s := ""
	if t := n.child(nsSheet, "t"); t != nil {
		s += t.Text
	}
	for _, r := range n.kids(nsSheet, "r") {
		if t := r.child(nsSheet, "t"); t != nil {
			s += t.Text
		}
	}
	return s
}

// subtree reads the element that start opened into an xnode.
func subtree(d *xml.Decoder, start xml.StartElement) (*xnode, error) {
	root := &xnode{Space: start.Name.Space, Local: start.Name.Local, Attr: start.Attr}
	stack := []*xnode{root}
	for len(stack) > 0 {
		tok, err := d.Token()
		if err != nil {
			return nil, err
		}
		top := stack[len(stack)-1]
		switch t := tok.(type) {
		case xml.StartElement:
			n := &xnode{Space: t.Name.Space, Local: t.Name.Local, Attr: t.Attr}
			top.Kids = append(top.Kids, n)
			top.textDone = true
			stack = append(stack, n)
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if !top.textDone {
				top.Text += string(t)
			}
		case xml.Comment, xml.ProcInst:
			top.textDone = true
		}
	}
	return root, nil
}

var builtinNumFmts = map[int]string{0: "General", 1: "0", 2: "0.00", 3: "#,##0", 4: "#,##0.00",
	5: `"$"#,##0_);("$"#,##0)`, 6: `"$"#,##0_);[Red]("$"#,##0)`, 7: `"$"#,##0.00_);("$"#,##0.00)`,
	8: `"$"#,##0.00_);[Red]("$"#,##0.00)`, 9: "0%", 10: "0.00%", 11: "0.00E+00", 12: "# ?/?", 13: "# ??/??",
	14: "mm-dd-yy", 15: "d-mmm-yy", 16: "d-mmm", 17: "mmm-yy", 18: "h:mm AM/PM", 19: "h:mm:ss AM/PM",
	20: "h:mm", 21: "h:mm:ss", 22: "m/d/yy h:mm", 37: "#,##0_);(#,##0)", 38: "#,##0_);[Red](#,##0)",
	39: "#,##0.00_);(#,##0.00)", 40: "#,##0.00_);[Red](#,##0.00)", 41: `_(* #,##0_);_(* \(#,##0\);_(* "-"_);_(@_)`,
	42: `_("$"* #,##0_);_("$"* \(#,##0\);_("$"* "-"_);_(@_)`,
	43: `_(* #,##0.00_);_(* \(#,##0.00\);_(* "-"??_);_(@_)`,
	44: `_("$"* #,##0.00_)_("$"* \(#,##0.00\)_("$"* "-"??_)_(@_)`, 45: "mm:ss", 46: "[h]:mm:ss", 47: "mmss.0",
	48: "##0.0E+0", 49: "@"}

// xlsxDateStyles indexes the cellXfs whose number format is a date or a duration (openpyxl
// Stylesheet._normalise_numbers).
func xlsxDateStyles(pkg *ooxmlPkg, part string) (dates, deltas map[int]bool) {
	dates, deltas = map[int]bool{}, map[int]bool{}
	root, err := pkg.xml(part)
	if err != nil {
		return
	}
	custom := map[int]string{}
	for _, nf := range root.child(nsSheet, "numFmts").kids(nsSheet, "numFmt") {
		if id, err := strconv.Atoi(nf.get("", "numFmtId")); err == nil {
			custom[id] = nf.get("", "formatCode")
		}
	}
	for i, xf := range root.child(nsSheet, "cellXfs").kids(nsSheet, "xf") {
		id := 0
		if v := xf.get("", "numFmtId"); v != "" {
			id, _ = strconv.Atoi(v)
		}
		fmtCode, ok := custom[id]
		if !ok {
			fmtCode, ok = builtinNumFmts[id]
		}
		if !ok {
			continue
		}
		if isDateFormat(fmtCode) {
			dates[i] = true
		}
		if isTimedeltaFormat(fmtCode) {
			deltas[i] = true
		}
	}
	return
}

var timedeltaRE = regexp.MustCompile(`(?i)\[hh?\]|\[mm?\]|\[ss?\]`)

func isTimedeltaFormat(f string) bool {
	f, _, _ = strings.Cut(f, ";")
	return timedeltaRE.MatchString(f)
}

// isDateFormat is openpyxl's is_date_format: after dropping quoted literals and [locale] groups (but not
// [h], [mm], [ss]), a d, m, h, y or s not escaped by _ or \.
func isDateFormat(f string) bool {
	f, _, _ = strings.Cut(f, ";")
	var sb strings.Builder
	for i := 0; i < len(f); {
		if f[i] == '"' {
			if j := strings.IndexByte(f[i+1:], '"'); j >= 0 {
				i += j + 2
				continue
			}
		}
		if f[i] == '[' {
			rest := f[i+1:]
			elapsed := false
			for _, e := range []string{"hh]", "h]", "mm]", "m]", "ss]", "s]"} {
				if strings.HasPrefix(rest, e) {
					elapsed = true
				}
			}
			if !elapsed {
				if j := strings.IndexByte(rest, ']'); j >= 0 {
					i += j + 2
					continue
				}
			}
		}
		sb.WriteByte(f[i])
		i++
	}
	s := sb.String()
	for i := 0; i < len(s); i++ {
		if strings.IndexByte("dmhysDMHYS", s[i]) >= 0 && (i == 0 || (s[i-1] != '_' && s[i-1] != '\\')) {
			return true
		}
	}
	return false
}

type xlsxSheet struct {
	pkg           *ooxmlPkg
	part          string
	sst           []string
	epoch         time.Time
	dates, deltas map[int]bool
}

type xlsxCell struct {
	col   int
	value *string // str() of the value; nil for None
}

// rows streams the sheet: openpyxl ReadOnlyWorksheet.iter_rows(values_only=True) with rows padded to the
// <dimension> width (or the row's last cell), all-empty rows left out, "[… truncated at N rows]" after N rows.
func (ws *xlsxSheet) rows(maxRows int) ([]string, error) {
	rc, err := ws.pkg.open(ws.part)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	d := xml.NewDecoder(rc)
	d.Strict = false
	maxCol, maxRow := 0, 0
	dimDone := false
	rowCounter := 0
	var out []string
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Space != nsSheet {
			continue
		}
		switch se.Name.Local {
		case "dimension":
			if !dimDone {
				dimDone = true
				if b, ok := rangeBounds(attrOf(se, "ref")); ok {
					maxCol, maxRow = b[2], b[3]
				}
			}
		case "sheetData":
			dimDone = true
		case "row":
			n, err := subtree(d, se)
			if err != nil {
				return nil, err
			}
			if r := attrOf(se, "r"); r != "" {
				if v, err := strconv.Atoi(r); err == nil {
					rowCounter = v
				} else if f, err := strconv.ParseFloat(r, 64); err == nil && f == math.Trunc(f) {
					rowCounter = int(f)
				} else {
					return nil, fmt.Errorf("%s is not a valid row number", r)
				}
			} else {
				rowCounter++
			}
			if maxRow > 0 && rowCounter > maxRow {
				return out, nil
			}
			cells := ws.parseRow(n, rowCounter)
			width := maxCol
			if width == 0 {
				if len(cells) == 0 {
					continue
				}
				width = cells[len(cells)-1].col
			}
			vals := make([]*string, width)
			for _, c := range cells {
				if c.col >= 1 && c.col <= width {
					vals[c.col-1] = c.value
				}
			}
			any := false
			strs := make([]string, width)
			for i, v := range vals {
				if v != nil {
					any = true
					strs[i] = *v
				}
			}
			if !any {
				continue
			}
			out = append(out, strings.Join(strs, "\t"))
			if len(out) >= maxRows {
				out = append(out, fmt.Sprintf("[… truncated at %d rows]", maxRows))
				return out, nil
			}
		}
	}
	return out, nil
}

func attrOf(se xml.StartElement, local string) string {
	for _, a := range se.Attr {
		if a.Name.Local == local && a.Name.Space == "" {
			return a.Value
		}
	}
	return ""
}

func (ws *xlsxSheet) parseRow(row *xnode, rowNum int) []xlsxCell {
	var out []xlsxCell
	col := 0
	for _, c := range row.Kids {
		if c.Local != "c" || c.Space != nsSheet {
			continue
		}
		if ref := c.get("", "r"); ref != "" {
			if cc, _, ok := cellRef(ref); ok {
				col = cc
			} else {
				col++
			}
		} else {
			col++
		}
		out = append(out, xlsxCell{col: col, value: ws.cellValue(c)})
	}
	return out
}

// cellValue is openpyxl WorkSheetParser.parse_cell with data_only, then str().
func (ws *xlsxSheet) cellValue(c *xnode) *string {
	typ := c.get("", "t")
	if typ == "" {
		typ = "n"
	}
	style := 0
	if s := c.get("", "s"); s != "" {
		style, _ = strconv.Atoi(s)
	}
	str := func(s string) *string { return &s }
	if typ == "inlineStr" {
		if is := c.child(nsSheet, "is"); is != nil {
			return str(richText(is))
		}
		return nil
	}
	v := ""
	if vn := c.child(nsSheet, "v"); vn != nil {
		v = vn.Text
	}
	if v == "" {
		return nil
	}
	switch typ {
	case "n":
		num, isInt, ok := castNumber(v)
		if !ok {
			return str(v)
		}
		if ws.dates[style] {
			if s, ok := fromExcel(num, ws.epoch, ws.deltas[style]); ok {
				return str(s)
			}
			return str("#VALUE!")
		}
		if isInt {
			return str(num.Text('f', 0))
		}
		f, _ := num.Float64()
		return str(pyFloat(f))
	case "s":
		i, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || i < 0 || i >= len(ws.sst) {
			return nil
		}
		return str(ws.sst[i])
	case "b":
		i, _ := strconv.Atoi(strings.TrimSpace(v))
		if i != 0 {
			return str("True")
		}
		return str("False")
	case "d":
		if s, ok := fromISO8601(v); ok {
			return str(s)
		}
		return str(v)
	}
	return str(v) // "str", "e" and anything else: the text as is
}

// castNumber is openpyxl's _cast_number: int unless the text has ".", "e" or "E". num holds the value (an
// integer exactly; a float as float64).
func castNumber(v string) (num *big.Float, isInt bool, ok bool) {
	if strings.ContainsAny(v, ".eE") {
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil && !strings.Contains(err.Error(), "range") {
			return nil, false, false
		}
		return big.NewFloat(f), false, true
	}
	i, okInt := new(big.Int).SetString(strings.TrimSpace(strings.ReplaceAll(v, "_", "")), 10)
	if !okInt {
		return nil, false, false
	}
	return new(big.Float).SetPrec(0).SetInt(i), true, true
}

// fromExcel is openpyxl's from_excel followed by str(): a serial day number as datetime, time or timedelta.
func fromExcel(num *big.Float, epoch time.Time, delta bool) (string, bool) {
	value, _ := num.Float64()
	if delta {
		us := math.RoundToEven(value * 86400e6)
		if math.Abs(us) > 1e17 {
			return "", false
		}
		total := int64(us)
		if total%1_000_000 != 0 {
			secs := math.Floor(float64(total) / 1e6)
			frac := total - int64(secs)*1_000_000
			ms := int64(math.RoundToEven(float64(frac)/1000)) * 1000
			total = int64(secs)*1_000_000 + ms
		}
		return pyTimedelta(total), true
	}
	day := math.Floor(value)
	fraction := value - day
	diffMS := math.RoundToEven(fraction * 86400 * 1000)
	if value >= 0 && value < 1 && diffMS < 86400*1000 {
		return pyTime(int64(diffMS) * 1000), true
	}
	if value > 0 && value < 60 && epoch.Year() == 1899 {
		day++
	}
	if math.Abs(day) > 3_000_000 {
		return "", false
	}
	t := epoch.AddDate(0, 0, int(day)).Add(time.Duration(diffMS) * time.Millisecond)
	if t.Year() < 1 || t.Year() > 9999 {
		return "", false
	}
	return pyDatetime(t), true
}

func pyDatetime(t time.Time) string {
	s := fmt.Sprintf("%04d-%02d-%02d %02d:%02d:%02d", t.Year(), int(t.Month()), t.Day(), t.Hour(), t.Minute(), t.Second())
	if us := t.Nanosecond() / 1000; us != 0 {
		s += fmt.Sprintf(".%06d", us)
	}
	return s
}

func pyTime(us int64) string {
	s := us / 1_000_000
	out := fmt.Sprintf("%02d:%02d:%02d", s/3600, s%3600/60, s%60)
	if r := us % 1_000_000; r != 0 {
		out += fmt.Sprintf(".%06d", r)
	}
	return out
}

// pyTimedelta is str(datetime.timedelta(microseconds=us)).
func pyTimedelta(us int64) string {
	days := us / 86_400_000_000
	rem := us % 86_400_000_000
	if rem < 0 {
		rem += 86_400_000_000
		days--
	}
	secs, micros := rem/1_000_000, rem%1_000_000
	s := fmt.Sprintf("%d:%02d:%02d", secs/3600, secs%3600/60, secs%60)
	if days != 0 {
		plural := "s"
		if days == 1 || days == -1 {
			plural = ""
		}
		s = fmt.Sprintf("%d day%s, ", days, plural) + s
	}
	if micros != 0 {
		s += fmt.Sprintf(".%06d", micros)
	}
	return s
}

var isoRE = regexp.MustCompile(`^(?:(\d{4})-(\d{2})-(\d{2}))?T?(?:(\d{2}):(\d{2})(?::(\d{2})(\.\d{1,3})?)?)?Z?`)

// fromISO8601 is openpyxl's from_ISO8601 then str() for t="d" cells.
func fromISO8601(v string) (string, bool) {
	m := isoRE.FindStringSubmatch(v)
	if m == nil || (m[1] == "" && m[4] == "") {
		return "", false
	}
	n := func(s string) int { i, _ := strconv.Atoi(s); return i }
	us := 0
	if m[7] != "" {
		f, _ := strconv.ParseFloat(m[7], 64)
		us = int(f * 1_000_000)
	}
	switch {
	case m[1] == "":
		return pyTime(int64(((n(m[4])*60+n(m[5]))*60+n(m[6]))*1_000_000 + us)), true
	case m[4] == "":
		return fmt.Sprintf("%s-%s-%s", m[1], m[2], m[3]), true
	}
	t := time.Date(n(m[1]), time.Month(n(m[2])), n(m[3]), n(m[4]), n(m[5]), n(m[6]), us*1000, time.UTC)
	return pyDatetime(t), true
}

// cellRef splits "AB12" into column 28 and row 12.
func cellRef(ref string) (col, row int, ok bool) {
	i := 0
	for i < len(ref) && (ref[i] == '$' || (ref[i] >= 'A' && ref[i] <= 'Z') || (ref[i] >= 'a' && ref[i] <= 'z')) {
		if ref[i] != '$' {
			c := ref[i]
			if c >= 'a' {
				c -= 'a' - 'A'
			}
			col = col*26 + int(c-'A'+1)
		}
		i++
	}
	rest := strings.TrimPrefix(ref[i:], "$")
	if col == 0 {
		return 0, 0, false
	}
	if rest == "" {
		return col, 0, true
	}
	r, err := strconv.Atoi(rest)
	if err != nil {
		return 0, 0, false
	}
	return col, r, true
}

// rangeBounds is openpyxl's range_boundaries for a <dimension ref>: min_col, min_row, max_col, max_row.
func rangeBounds(ref string) ([4]int, bool) {
	a, b, found := strings.Cut(ref, ":")
	if !found {
		b = a
	}
	c1, r1, ok1 := cellRef(a)
	c2, r2, ok2 := cellRef(b)
	if !ok1 || !ok2 {
		return [4]int{}, false
	}
	return [4]int{c1, r1, c2, r2}, true
}
