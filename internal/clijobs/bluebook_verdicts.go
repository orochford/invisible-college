package clijobs

// catalog bluebook --verdicts / --dates (dixie/bluebook_verdicts.py): the Air Force's verdict of each Project Blue
// Book case read from its record card. Only the bytes needed are fetched, with ranged requests into the stored zips
// (the local zip header and the PDF's first objects, the cross-reference table, the first page's image); the card
// image goes to the vision model. Every answer and card image is cached under <workspace>/catalogs/bluebook/verdicts/.
//
// Known difference: the images (the cached .jpg files and what the model is shown) are made by Go's image
// packages, not Pillow: JPEG decoding and encoding, the resampling (Catmull-Rom for Pillow's bicubic) and JPEG 2000
// (JPX) cards, which are rendered through PDFium (internal/pdf) from a one-page PDF wrapping the image stream.
// Autocontrast follows ImageOps.autocontrast(cutoff=1).

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	xdraw "golang.org/x/image/draw"

	"dixie/internal/pdf"
)

const (
	bvHead = 24_000
	bvTail = 12_000
)

// bvSleepScale scales the waits between archive.org retries (tests set 0).
var bvSleepScale = 1.0

const bvPrompt = `This is one page of a US Air Force Project Blue Book case file (1947-1969). Identify the form and read ` +
	`the Air Force's evaluation of the sighting.

Forms you may see:
- "10073": the Project 10073 Record (Card), with a CONCLUSION / CONCLUSIONS box: tick boxes (Was / Probably / ` +
	`Possibly Balloon, Aircraft, Astronomical; Other; Insufficient Data for Evaluation; Unknown) or typed text such ` +
	`as "Astro (METEOR)", "Satellite", "Insufficient Data", "Unidentified".
- "ATIC 329": the "Temporary ATIC Form 329" incident card (fields like ATIC No., Date of Info, Location, ` +
	`Source, Type of Observation). It has no conclusion box; the evaluation is often a short, faint handwritten ` +
	`note near the bottom or bottom right of the card, e.g. "Balloon", "Astro (meteor)", "Insuff Info", ` +
	`"Insuff Data", "Aircraft", "Hoax". Look for it carefully.
- "other": a letter, report, photo, form or anything else.

Reply with JSON only:
{"form": "10073"|"ATIC 329"|"other",
 "box_verdict": "<the 10073 conclusion exactly as ticked or typed; empty if there is no conclusion box or ` +
	`nothing in it is marked>",
 "box_confidence": "high"|"low",
 "handwritten": "<a handwritten evaluation note on the page, exactly as written, e.g. 'Balloon', ` +
	`'Astro (meteor)'; empty if none. Do not report crossed-out, ambiguous or unrelated scribbles, initials or ` +
	`dates>",
 "handwritten_confidence": "high"|"low",
 "date": "<the sighting date exactly as printed in DATE, DATE-TIME GROUP, DATE OF SIGHTING or DATE OF INFO, ` +
	`e.g. '15 April 66'; empty if none>",
 "time": "<the time exactly as printed (local or Z/GMT), e.g. '16/0355Z', '2130 local'; empty if none>",
 "note": "<anything that matters, e.g. two boxes ticked, smudged, the card looks like page 2>"}`

const bvDatePrompt = `This is a page of a US Air Force Project Blue Book case file (a Project 10073 Record card, a ` +
	`Temporary ATIC Form 329 incident card, or another page). Read the sighting's date and time exactly as printed ` +
	`in fields such as DATE, DATE-TIME GROUP, DATE OF SIGHTING or DATE OF INFO.

Reply with JSON only: {"date": "<as printed, e.g. '15 April 66'; empty if none>", "time": "<as printed, e.g. ` +
	`'16/0355Z', '2130 local'; empty if none>"}`

const bvZoomPrompt = `These are two enlarged parts (upper and lower) of the right half of a page from a Project Blue ` +
	`Book case file (1947-69), usually a Temporary ATIC Form 329 incident card. Officers wrote a short evaluation by ` +
	`hand on these cards, usually near the bottom right, e.g. "Balloon", "JAH Balloon", "Prob Meteor", "Fireball", ` +
	`"Insuff Info", "Insuff Data", "A/C", "Astro", "Hoax", "Unidentified". Ignore typed form text, stamps ` +
	`(UNCLASSIFIED, RESTRICTED), dates, numbers, signatures and crossed-out words.

Reply with JSON only: {"note": "<the handwritten evaluation exactly as written; empty if there is none>", ` +
	`"confidence": "high"|"low"}`

// ── the verdict as written → outcome and explanation ──────────────────────────────────────────────────────────

type bvFamily struct {
	name string
	re   *regexp.Regexp
}

var bvFamilies = []bvFamily{
	{"hoax", pyre(`hoax|fake|fabricat|prank`)},
	{"balloon", pyre(`balloon|radiosonde|rawin`)},
	{"satellite", pyre(`satellite|re-?entry|rocket|missile|launch`)},
	{"astronomical", pyre(`astro|met(e)?or|fireball|star|planet|venus|jupiter|mars|moon|aurora|sirius|capella|comet`)},
	{"aircraft", pyre(`aircraft|airplane|plane|jet|helicopter|blimp|refuel|contrail|\ba/?c\b|searchlight on a`)},
	{"birds", pyre(`bird`)},
	{"light phenomenon", pyre(`searchlight|reflection|mirage|inversion|sundog|parhelion|cloud|lenticular|light`)},
	{"psychological", pyre(`psych|hallucin|imagin|mental`)},
	{"photographic", pyre(`photo|film|defect|emulsion`)},
	{"radar", pyre(`radar`)},
	{"other", pyre(`other|debris|kite|chaff|flare|insect|weather|lightning|ball lightning|dust`)},
}

var (
	bvNotAVerdict = pyre(`^(no case|case missing|missing|unclassified|restricted|confidential|secret|see \d|see case|duplicate|dup\b)`)
	bvInsuff      = pyre(`insuff|not enough (data|info)|lack of (data|info)`)
	bvUnknown     = pyre(`\bunknown\b|unidentified|unexplained`)
	bvPoss        = pyre(`\bposs`)
	bvProb        = pyre(`\bprob`)
	bvQualWords   = pyre(`\b(prob(ably|able)?|poss(ibly|ible)?|was)\b\.?`)
	bvIdentified  = pyre(`^identified\.?$`)
	bvInitials    = pyre(`^[A-Z]{2,3}\b`)
)

// bvMapVerdict is bluebook_verdicts.map_verdict: (outcome, explanation), nil when it can't be read.
func bvMapVerdict(verdict string) (*string, *string) {
	v := strings.Join(PyFields(verdict), " ")
	low := PyLower(v)
	if low == "" || low == "none" || low == "n/a" || low == "unreadable" || low == "illegible" {
		return nil, nil
	}
	if bvNotAVerdict.MatchString(low) || (runeLen(v) > 60 && !strings.HasPrefix(low, "other")) {
		return nil, nil
	}
	if bvInsuff.MatchString(low) {
		return sp("insufficient data"), nil
	}
	if bvUnknown.MatchString(low) {
		return sp("unresolved"), nil
	}
	qual := ""
	if bvPoss.MatchString(low) {
		qual = "possible"
	} else if bvProb.MatchString(low) {
		qual = "probable"
	}
	fam := ""
	for _, f := range bvFamilies {
		if f.re.MatchString(low) {
			fam = f.name
			break
		}
	}
	if fam == "" {
		core := strings.Trim(bvQualWords.ReplaceAllString(low, ""), " .:()")
		if runeLen(core) <= 4 || (runeLen(v) > 60 && !strings.Contains(low, "other")) || bvIdentified.MatchString(core) ||
			bvInitials.MatchString(v) {
			if bvIdentified.MatchString(core) {
				return sp("resolved"), sp("identified (unspecified)")
			}
			return nil, nil
		}
		return sp("resolved"), sp("other (" + v + ")")
	}
	q := ""
	if qual != "" {
		q = " (" + qual + ")"
	}
	if fam == "hoax" {
		return sp("hoax"), sp("hoax" + q)
	}
	ex := fam + q
	if fam == "other" {
		ex += ": " + v
	}
	return sp("resolved"), sp(ex)
}

// bvSameReading is same_reading: both reads map to the same outcome and explanation family.
func bvSameReading(a, b string) bool {
	oa, ea := bvMapVerdict(a)
	ob, eb := bvMapVerdict(b)
	fam := func(e *string) string {
		s := strOr(e)
		s = strings.SplitN(s, " (", 2)[0]
		return strings.SplitN(s, ":", 2)[0]
	}
	return oa != nil && ob != nil && *oa == *ob && fam(ea) == fam(eb)
}

var bvMonths = func() map[string]int {
	m := map[string]int{}
	for i, ms := range [][]string{{"jan", "january"}, {"feb", "february"}, {"mar", "march"}, {"apr", "april"}, {"may"},
		{"jun", "june"}, {"jul", "july"}, {"aug", "august"}, {"sep", "sept", "september"}, {"oct", "october"},
		{"nov", "november"}, {"dec", "december"}} {
		for _, x := range ms {
			m[x] = i + 1
		}
	}
	return m
}()

var (
	bvDMonY = pyre(`\b(\d{1,2})(?:st|nd|rd|th)?\s*[-/ ]?\s*([a-z]{3,9})\.?\s*[-/ ]?\s*(\d{4}|\d{2})\b`)
	bvMonDY = pyre(`\b([a-z]{3,9})\.?\s+(\d{1,2})(?:st|nd|rd|th)?\s+(\d{4}|\d{2})\b`)
	bvMDY   = pyre(`\b(\d{1,2})/(\d{1,2})/(\d{2}|\d{4})\b`)
	bvTime  = pyre(`\d{3,4}`)
	bvDTG   = pyre(`^\d{1,2}\s*/\s*(\d{3,4})`)
)

// bvParseDate is parse_date: ("YYYY-MM-DD" or nil, status ok | mismatch | unreadable).
func bvParseDate(text string, year, month *int) (*string, string) {
	t := PyLower(strings.Join(PyFields(strings.ReplaceAll(text, ",", " ")), " "))
	if t == "" {
		return nil, "unreadable"
	}
	var d, mo int
	var y string
	if m := bvDMonY.FindStringSubmatch(t); m != nil && bvMonths[m[2]] != 0 {
		d, mo, y = atoiPy(m[1]), bvMonths[m[2]], m[3]
	} else if m := bvMonDY.FindStringSubmatch(t); m != nil && bvMonths[m[1]] != 0 {
		mo, d, y = bvMonths[m[1]], atoiPy(m[2]), m[3]
	} else if m := bvMDY.FindStringSubmatch(t); m != nil {
		mo, d, y = atoiPy(m[1]), atoiPy(m[2]), m[3]
	}
	if d == 0 || mo == 0 || y == "" {
		return nil, "unreadable"
	}
	yy := atoiPy(y)
	if runeLen(y) == 2 {
		yy += 1900
	}
	if !(d >= 1 && d <= 31 && mo >= 1 && mo <= 12) {
		return nil, "unreadable"
	}
	if yy < 1 || yy > 9999 || time.Date(yy, time.Month(mo), d, 0, 0, 0, 0, time.UTC).Day() != d {
		return nil, "unreadable"
	}
	s := fmt.Sprintf("%d-%02d-%02d", yy, mo, d)
	if (year != nil && *year != 0 && yy != *year) || (month != nil && *month != 0 && mo != *month) {
		return &s, "mismatch"
	}
	return &s, "ok"
}

// bvCleanTime is clean_time: the time as printed, minus a date-time group's day prefix; nil if no time.
func bvCleanTime(text string) *string {
	t := strings.Join(PyFields(text), " ")
	if !bvTime.MatchString(t) {
		return nil
	}
	if m := bvDTG.FindStringSubmatchIndex(t); m != nil {
		t = t[m[2]:]
	}
	return sp(Trunc(t, 40))
}

// ── partial PDF reading ─────────────────────────────────────────────────────────────────────────────────────

// bvIOError is Python's IOError (OSError) raised by the card reader.
type bvIOError struct{ msg string }

func (e *bvIOError) Error() string  { return e.msg }
func (e *bvIOError) PyType() string { return "OSError" }

func ioErrf(format string, a ...any) error { return &bvIOError{fmt.Sprintf(format, a...)} }

type bvEntry struct {
	Name   string `json:"name"`
	Offset int64  `json:"offset"`
	Csize  int64  `json:"csize"`
}

type caseReader struct {
	ctx      context.Context
	c        *http.Client
	url      string
	e        bvEntry
	bytes    int
	requests int

	opened   bool
	start    int64
	end      int64
	pdfHead  []byte
	offsets  map[int]int64
	root     int
	objcache map[int][]byte
}

func bvSleep(d time.Duration) { time.Sleep(time.Duration(float64(d) * bvSleepScale)) }

func (r *caseReader) get(a, b int64) ([]byte, error) {
	for attempt := 0; attempt < 5; attempt++ {
		req, err := http.NewRequestWithContext(r.ctx, http.MethodGet, r.url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", catalogUA)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", a, b))
		resp, err := r.c.Do(req)
		var body []byte
		if err == nil {
			body, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		if err != nil {
			if attempt == 4 {
				return nil, err
			}
			bvSleep(time.Duration(10*(attempt+1)) * time.Second)
			continue
		}
		r.requests++
		if resp.StatusCode == 429 || resp.StatusCode == 503 {
			s, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
			if s == 0 {
				s = 30
			}
			bvSleep(time.Duration(min(120, s)) * time.Second)
			continue
		}
		if resp.StatusCode >= 500 {
			bvSleep(time.Duration(5*(attempt+1)) * time.Second)
			continue
		}
		if resp.StatusCode != 206 {
			return nil, ioErrf("HTTP %d", resp.StatusCode)
		}
		r.bytes += len(body)
		return body, nil
	}
	return nil, ioErrf("archive.org kept asking to slow down")
}

var (
	bvStartxref = regexp.MustCompile(`startxref\s+(\d+)`)
	bvRootRe    = regexp.MustCompile(`/Root\s+(\d+)\s+0\s+R`)
	bvTypePages = regexp.MustCompile(`/Type\s*/Pages\b`)
	bvKids      = regexp.MustCompile(`/Kids\s*\[([^\]]*)\]`)
	bvRefRe     = regexp.MustCompile(`(\d+)\s+0\s+R`)
	bvCount     = regexp.MustCompile(`/Count\s+(\d+)`)
	bvXObject   = regexp.MustCompile(`(?s)/XObject\s*<<(.*?)>>`)
	bvXONames   = regexp.MustCompile(`/\w+\s+(\d+)\s+0\s+R`)
	bvLength    = regexp.MustCompile(`/Length\s+(\d+)(\s+0\s+R)?`)
	bvFilter1   = regexp.MustCompile(`/Filter\s*/(\w+)`)
	bvFilter2   = regexp.MustCompile(`/Filter\s*\[\s*/(\w+)`)
)

func (r *caseReader) open() error {
	if r.opened {
		return nil
	}
	off, size := r.e.Offset, r.e.Csize
	head, err := r.get(off, off+bvHead-1)
	if err != nil {
		return err
	}
	if !bytes.HasPrefix(head, []byte("PK\x03\x04")) {
		return ioErrf("not a zip local header")
	}
	if len(head) < 30 {
		return &PyError{"error", "unpack requires a buffer of 4 bytes"}
	}
	n, m := int64(binary.LittleEndian.Uint16(head[26:28])), int64(binary.LittleEndian.Uint16(head[28:30]))
	r.start = off + 30 + n + m
	if int(30+n+m) <= len(head) {
		r.pdfHead = head[30+n+m:]
	}
	r.end = r.start + size
	tail, err := r.get(max(r.start, r.end-bvTail), r.end-1)
	if err != nil {
		return err
	}
	sx := bvStartxref.FindAllSubmatch(tail, -1)
	if len(sx) == 0 {
		return ioErrf("no startxref")
	}
	xpos, _ := strconv.ParseInt(string(sx[len(sx)-1][1]), 10, 64)
	tailStart := max(0, size-bvTail)
	if xpos < tailStart {
		if tail, err = r.get(r.start+xpos, r.end-1); err != nil {
			return err
		}
		tailStart = xpos
	}
	var xref []byte
	if k := xpos - tailStart; k <= int64(len(tail)) {
		xref = tail[k:]
	}
	if r.offsets, err = bvParseXref(xref); err != nil {
		return err
	}
	root := bvRootRe.FindSubmatch(xref)
	if len(r.offsets) == 0 || root == nil {
		return ioErrf("cross-reference stream (not supported) or no root")
	}
	r.root, _ = strconv.Atoi(string(root[1]))
	r.objcache = map[int][]byte{}
	r.opened = true
	return nil
}

func pyBytesFields(b []byte) [][]byte { return bytes.Fields(b) }

func isDigitsB(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// bvParseXref is _parse_xref: a classic cross-reference table's in-use offsets.
func bvParseXref(x []byte) (map[int]int64, error) {
	out := map[int]int64{}
	if !bytes.HasPrefix(x, []byte("xref")) {
		return out, nil
	}
	lines := bytes.Split(x, []byte("\n"))
	i := 1
	for i < len(lines) {
		head := pyBytesFields(lines[i])
		if len(head) == 0 || string(head[0]) == "trailer" {
			break
		}
		if len(head) == 2 && isDigitsB(head[0]) {
			first, _ := strconv.Atoi(string(head[0]))
			count, err := strconv.Atoi(string(head[1]))
			if err != nil {
				return nil, &PyError{"ValueError", fmt.Sprintf("invalid literal for int() with base 10: %s", pyBytesRepr(string(head[1])))}
			}
			for k := 0; k < count; k++ {
				if i+1+k >= len(lines) {
					return nil, &PyError{"IndexError", "list index out of range"}
				}
				e := pyBytesFields(lines[i+1+k])
				if len(e) >= 3 && string(e[2]) == "n" {
					v, err := strconv.ParseInt(string(e[0]), 10, 64)
					if err != nil {
						return nil, &PyError{"ValueError", fmt.Sprintf("invalid literal for int() with base 10: %s", pyBytesRepr(string(e[0])))}
					}
					out[first+k] = v
				}
			}
			i += 1 + count
		} else {
			i++
		}
	}
	return out, nil
}

func (r *caseReader) obj(num *int, extra int) ([]byte, error) {
	if num == nil {
		return nil, ioErrf("object None missing")
	}
	if d, ok := r.objcache[*num]; ok && len(d) >= min(extra, 600) {
		return d, nil
	}
	o, ok := r.offsets[*num]
	if !ok {
		return nil, ioErrf("object %d missing", *num)
	}
	var data []byte
	if o+600 < int64(len(r.pdfHead)) {
		data = r.pdfHead[o:min(int64(len(r.pdfHead)), o+int64(extra))]
	} else {
		var err error
		if data, err = r.get(r.start+o, min(r.end-1, r.start+o+int64(extra)-1)); err != nil {
			return nil, err
		}
	}
	r.objcache[*num] = data
	return data, nil
}

func bvRef(data []byte, key string) *int {
	m := regexp.MustCompile(`/` + key + `\s+(\d+)\s+0\s+R`).FindSubmatch(data)
	if m == nil {
		return nil
	}
	n, _ := strconv.Atoi(string(m[1]))
	return &n
}

func beforeStream(b []byte) []byte {
	if i := bytes.Index(b, []byte("stream")); i >= 0 {
		return b[:i]
	}
	return b
}

func (r *caseReader) page(n int) ([]byte, error) {
	rootObj, err := r.obj(&r.root, 4000)
	if err != nil {
		return nil, err
	}
	node, err := r.obj(bvRef(rootObj, "Pages"), 4000)
	if err != nil {
		return nil, err
	}
	for range 12 {
		d := beforeStream(node)
		if !bvTypePages.Match(d) {
			if n == 0 {
				return node, nil
			}
			return nil, ioErrf("page not found")
		}
		kids := bvKids.FindSubmatch(d)
		if kids == nil {
			return nil, ioErrf("page tree without kids")
		}
		found := false
		for _, km := range bvRefRe.FindAllSubmatch(kids[1], -1) {
			k, _ := strconv.Atoi(string(km[1]))
			kd, err := r.obj(&k, 4000)
			if err != nil {
				return nil, err
			}
			kh := beforeStream(kd)
			if bvTypePages.Match(kh) {
				cnt := 1
				if c := bvCount.FindSubmatch(kh); c != nil {
					cnt, _ = strconv.Atoi(string(c[1]))
				}
				if n < cnt {
					node = kd
					found = true
					break
				}
				n -= cnt
			} else {
				if n == 0 {
					return kd, nil
				}
				n--
			}
		}
		if !found {
			return nil, ioErrf("page beyond the end")
		}
	}
	return nil, ioErrf("page tree too deep")
}

// cardImage is CaseReader.card_image: (image bytes, filter) of the page's largest image.
func (r *caseReader) cardImage(pageNo int) ([]byte, string, error) {
	if err := r.open(); err != nil {
		return nil, "", err
	}
	page, err := r.page(pageNo)
	if err != nil {
		return nil, "", err
	}
	res := page
	if rr := bvRef(page, "Resources"); rr != nil && *rr != 0 {
		if res, err = r.obj(rr, 4000); err != nil {
			return nil, "", err
		}
	}
	var xoBody []byte
	if xo := bvXObject.FindSubmatch(res); xo != nil {
		xoBody = xo[1]
	} else if xr := bvRef(res, "XObject"); xr != nil && *xr != 0 {
		if xoBody, err = r.obj(xr, 4000); err != nil {
			return nil, "", err
		}
	}
	var imgs []int
	for _, m := range bvXONames.FindAllSubmatch(xoBody, -1) {
		n, _ := strconv.Atoi(string(m[1]))
		imgs = append(imgs, n)
	}
	if len(imgs) == 0 {
		return nil, "", ioErrf("no image on page %d", pageNo+1)
	}
	bestNum, bestLen := -1, 0
	var bestD []byte
	for _, num := range imgs[:min(4, len(imgs))] {
		d, err := r.obj(&num, 700)
		if err != nil {
			return nil, "", err
		}
		ln := bvLength.FindSubmatch(d)
		if ln == nil || len(ln[2]) > 0 {
			continue
		}
		l, _ := strconv.Atoi(string(ln[1]))
		if bestNum < 0 || l > bestLen {
			bestNum, bestLen, bestD = num, l, d
		}
	}
	if bestNum < 0 {
		return nil, "", ioErrf("image length not found")
	}
	filt := ""
	if f := bvFilter1.FindSubmatch(bestD); f != nil {
		filt = string(f[1])
	} else if f := bvFilter2.FindSubmatch(bestD); f != nil {
		filt = string(f[1])
	}
	s := bytes.Index(bestD, []byte("stream"))
	o := r.offsets[bestNum] + int64(s) + 6
	if s >= 0 && s+8 <= len(bestD) && string(bestD[s+6:s+8]) == "\r\n" {
		o += 2
	} else {
		o++
	}
	if o+int64(bestLen) <= int64(len(r.pdfHead)) && o >= 0 {
		return r.pdfHead[o : o+int64(bestLen)], filt, nil
	}
	b, err := r.get(r.start+o, r.start+o+int64(bestLen)-1)
	return b, filt, err
}

// ── images ──────────────────────────────────────────────────────────────────────────────────────────────────

func toGray(img image.Image) *image.Gray {
	if g, ok := img.(*image.Gray); ok {
		return g
	}
	b := img.Bounds()
	g := image.NewGray(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			g.Set(x, y, color.GrayModel.Convert(img.At(b.Min.X+x, b.Min.Y+y)))
		}
	}
	return g
}

// autocontrast is ImageOps.autocontrast(im, cutoff=1) on a greyscale image.
func autocontrast(g *image.Gray) *image.Gray {
	var h [256]int
	for _, p := range g.Pix {
		h[p]++
	}
	n := 0
	for _, x := range h {
		n += x
	}
	cut := n * 1 / 100
	for lo := 0; lo < 256; lo++ {
		if cut > h[lo] {
			cut -= h[lo]
			h[lo] = 0
		} else {
			h[lo] -= cut
			cut = 0
		}
		if cut <= 0 {
			break
		}
	}
	cut = n * 1 / 100
	for hi := 255; hi >= 0; hi-- {
		if cut > h[hi] {
			cut -= h[hi]
			h[hi] = 0
		} else {
			h[hi] -= cut
			cut = 0
		}
		if cut <= 0 {
			break
		}
	}
	lo, hi := 0, 255
	for lo = 0; lo < 255 && h[lo] == 0; lo++ {
	}
	for hi = 255; hi > 0 && h[hi] == 0; hi-- {
	}
	var lut [256]uint8
	if hi <= lo {
		for i := range lut {
			lut[i] = uint8(i)
		}
	} else {
		scale := 255.0 / float64(hi-lo)
		offset := -float64(lo) * scale
		for i := range lut {
			v := int(float64(i)*scale + offset)
			lut[i] = uint8(max(0, min(255, v)))
		}
	}
	out := image.NewGray(image.Rect(0, 0, g.Rect.Dx(), g.Rect.Dy()))
	for y := 0; y < out.Rect.Dy(); y++ {
		for x := 0; x < out.Rect.Dx(); x++ {
			out.Pix[y*out.Stride+x] = lut[g.Pix[(y+g.Rect.Min.Y-g.Rect.Min.Y)*g.Stride+x]]
		}
	}
	return out
}

func encodeJPEG(img image.Image, q int) []byte {
	var b bytes.Buffer
	jpeg.Encode(&b, img, &jpeg.Options{Quality: q})
	return b.Bytes()
}

func resizeGray(g *image.Gray, w, h int) *image.Gray {
	out := image.NewGray(image.Rect(0, 0, max(1, w), max(1, h)))
	xdraw.CatmullRom.Scale(out, out.Bounds(), g, g.Bounds(), xdraw.Src, nil)
	return out
}

func decodeGray(b []byte) (*image.Gray, error) {
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, &PyError{"UnidentifiedImageError", "cannot identify image file: " + err.Error()}
	}
	return toGray(img), nil
}

// bvForModel is for_model: autocontrast, JPEG quality 90.
func bvForModel(jpg []byte) ([]byte, error) {
	g, err := decodeGray(jpg)
	if err != nil {
		return nil, err
	}
	return encodeJPEG(autocontrast(g), 90), nil
}

// bvZoomTiles is zoom_tiles: the right half of the page in two overlapping tiles, enlarged 1.5×.
func bvZoomTiles(jpg []byte) ([][]byte, error) {
	g, err := decodeGray(jpg)
	if err != nil {
		return nil, err
	}
	g = autocontrast(g)
	w, h := g.Rect.Dx(), g.Rect.Dy()
	var out [][]byte
	for _, ab := range [][2]float64{{0, 0.55}, {0.45, 1}} {
		r := image.Rect(w/2, int(float64(h)*ab[0]), w, int(float64(h)*ab[1]))
		c := g.SubImage(r).(*image.Gray)
		cw, ch := r.Dx(), r.Dy()
		out = append(out, encodeJPEG(resizeGray(c, cw*3/2, ch*3/2), 90))
	}
	return out, nil
}

// jpxSize reads width and height from a JPEG 2000 file (JP2 ihdr box) or codestream (SIZ marker).
func jpxSize(b []byte) (int, int, bool) {
	if i := bytes.Index(b, []byte("ihdr")); i >= 0 && i+12 <= len(b) {
		h := binary.BigEndian.Uint32(b[i+4:])
		w := binary.BigEndian.Uint32(b[i+8:])
		return int(w), int(h), w > 0 && h > 0
	}
	if i := bytes.Index(b, []byte{0xff, 0x51}); i >= 0 && i+22 <= len(b) {
		x := binary.BigEndian.Uint32(b[i+6:])
		y := binary.BigEndian.Uint32(b[i+10:])
		xo := binary.BigEndian.Uint32(b[i+14:])
		yo := binary.BigEndian.Uint32(b[i+18:])
		return int(x - xo), int(y - yo), x > xo && y > yo
	}
	return 0, 0, false
}

// jpxPool renders JPX images (PDFium decodes JPEG 2000; Go has no decoder).
var jpxPool = sync.OnceValue(func() *pdf.Pool { return pdf.Default() })

// decodeJPX wraps the codestream in a one-page PDF (one point per pixel) and renders it at 72 dpi.
func decodeJPX(ctx context.Context, data []byte) (image.Image, error) {
	w, h, ok := jpxSize(data)
	if !ok {
		return nil, &PyError{"UnidentifiedImageError", "cannot identify image file (JPEG 2000 without a size)"}
	}
	var b bytes.Buffer
	offs := []int{}
	b.WriteString("%PDF-1.5\n")
	obj := func(body string, stream []byte) {
		offs = append(offs, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s", len(offs), body)
		if stream != nil {
			b.WriteString("\nstream\n")
			b.Write(stream)
			b.WriteString("\nendstream")
		}
		b.WriteString("\nendobj\n")
	}
	content := fmt.Sprintf("q %d 0 0 %d 0 0 cm /Im0 Do Q", w, h)
	obj("<< /Type /Catalog /Pages 2 0 R >>", nil)
	obj("<< /Type /Pages /Kids [3 0 R] /Count 1 >>", nil)
	obj(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %d %d] /Resources << /XObject << /Im0 4 0 R >> >> /Contents 5 0 R >>", w, h), nil)
	obj(fmt.Sprintf("<< /Type /XObject /Subtype /Image /Width %d /Height %d /Filter /JPXDecode /Length %d >>", w, h, len(data)), data)
	obj(fmt.Sprintf("<< /Length %d >>", len(content)), []byte(content))
	x := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(offs)+1)
	for _, o := range offs {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offs)+1, x)
	f, err := os.CreateTemp("", "dixie-jpx-*.pdf")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	f.Write(b.Bytes())
	f.Close()
	png, err := jpxPool().RenderPNG(ctx, f.Name(), 0, 72)
	if err != nil {
		return nil, &PyError{"OSError", "JPEG 2000 card: " + err.Error()}
	}
	img, _, err := image.Decode(bytes.NewReader(png))
	return img, err
}

// bvToJPEG is to_jpeg: the card image as a greyscale JPEG at most 2000 px on its longer side, quality 88.
func bvToJPEG(ctx context.Context, data []byte, filt string) ([]byte, error) {
	var img image.Image
	var err error
	switch filt {
	case "DCTDecode":
		if img, _, err = image.Decode(bytes.NewReader(data)); err != nil {
			return nil, &PyError{"UnidentifiedImageError", "cannot identify image file: " + err.Error()}
		}
	case "JPXDecode":
		if img, err = decodeJPX(ctx, data); err != nil {
			return nil, err
		}
	default:
		f := filt
		if f == "" {
			f = "none"
		}
		return nil, ioErrf("image filter %s not supported", f)
	}
	g := toGray(img)
	w, h := g.Rect.Dx(), g.Rect.Dy()
	if max(w, h) > 2000 {
		s := 2000 / float64(max(w, h))
		g = resizeGray(g, max(1, int(math.Round(float64(w)*s))), max(1, int(math.Round(float64(h)*s))))
	}
	return encodeJPEG(g, 88), nil
}

// ── the record ──────────────────────────────────────────────────────────────────────────────────────────────

// pyJSONValue turns decoded or built values (jdict, PyFloat, ...) into what writePyJSON writes.
func pyJSONValue(v any) any {
	switch x := v.(type) {
	case jdict:
		o := pyObj{}
		for _, kv := range x {
			o.Keys = append(o.Keys, kv.K)
			o.Vals = append(o.Vals, pyJSONValue(kv.V))
		}
		return o
	case []jdict:
		out := make([]any, len(x))
		for i, d := range x {
			out[i] = pyJSONValue(d)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, d := range x {
			out[i] = pyJSONValue(d)
		}
		return out
	case PyFloat:
		return float64(x)
	case *string:
		if x == nil {
			return nil
		}
		return *x
	case *int:
		if x == nil {
			return nil
		}
		return *x
	}
	return v
}

func pyJSONText(v any) string {
	var b bytes.Buffer
	w := bufio.NewWriter(&b)
	writePyJSON(w, pyJSONValue(v))
	w.Flush()
	return b.String()
}

func readRec(path string) (jdict, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	v, err := pyLoads(string(b))
	if err != nil {
		return nil, err
	}
	d, _ := v.(jdict)
	return d, nil
}

func (d jdict) str(k string) string {
	v := d.g(k)
	if v == nil {
		return ""
	}
	return pyStrVal(v)
}

// bvChoose is choose: the verdict to use (a 10073 box, else a clear handwritten note).
func bvChoose(pages []jdict) jdict {
	for _, p := range pages {
		if p.str("form") == "10073" && p.str("box_verdict") != "" {
			conf := p.str("box_confidence")
			if conf == "" {
				conf = "low"
			}
			return jdict{{"verdict", p.str("box_verdict")}, {"confidence", conf},
				{"method", "vision OCR of the Project 10073 conclusion box"}, {"form", "10073"}, {"page", p.g("page")}, {"card", true}}
		}
	}
	for _, p := range pages {
		if p.str("handwritten") != "" && p.str("handwritten_confidence") == "high" {
			form := map[string]string{"ATIC 329": "Temporary ATIC Form 329", "10073": "Project 10073 record"}[p.str("form")]
			if form == "" {
				form = "page"
			}
			return jdict{{"verdict", p.str("handwritten")}, {"confidence", "high"}, {"page", p.g("page")}, {"form", p.str("form")},
				{"method", "handwritten note on " + form + ", read by vision OCR"}, {"card", p.str("form") != "other"}}
		}
	}
	form := ""
	if len(pages) > 0 {
		form = pages[0].str("form")
	}
	return jdict{{"verdict", ""}, {"confidence", "low"}, {"method", "not found"}, {"form", form}, {"page", nil},
		{"card", form == "10073" || form == "ATIC 329"}}
}

func (d jdict) update(o jdict) jdict {
	for _, kv := range o {
		d = d.set(kv.K, kv.V)
	}
	return d
}

type ym struct{ y, m *int }

// bvPickDate is pick_date: date and time from the verdict's page, else the first page that prints a date.
func bvPickDate(pages []jdict, verdictPage any, when ym) jdict {
	order := append([]jdict{}, pages...)
	vp := asInt64(verdictPage)
	isVP := func(p jdict) bool { return verdictPage != nil && asInt64(p.g("page")) == vp }
	sort.SliceStable(order, func(i, j int) bool { return isVP(order[i]) && !isVP(order[j]) })
	for _, p := range order {
		if p.str("date") != "" {
			date, status := bvParseDate(p.str("date"), when.y, when.m)
			var dr, tr any
			if status == "ok" {
				dr = *date
				if t := bvCleanTime(p.str("time")); t != nil {
					tr = *t
				}
			}
			return jdict{{"date_printed", p.str("date")}, {"time_printed", p.str("time")}, {"date_status", status},
				{"date_page", p.g("page")}, {"date_read", dr}, {"time_read", tr},
				{"date_method", "vision OCR of the printed date field"}}
		}
	}
	return jdict{{"date_status", "unreadable"}, {"date_read", nil}, {"time_read", nil},
		{"date_method", "vision OCR of the printed date field"}}
}

func (e *Env) bvStoreDate(ctx context.Context, sid int64, rec jdict) error {
	if rec.str("date_status") != "ok" || !pyTruthy(rec.g("date_read")) {
		return nil
	}
	var t *string
	if v := rec.g("time_read"); v != nil {
		s := pyStrVal(v)
		t = &s
	}
	_, err := e.Pool.Exec(ctx, "UPDATE sightings SET date=$2, time_of_day=COALESCE($3, time_of_day) WHERE id=$1",
		sid, rec.str("date_read"), t)
	return err
}

const bvSummarySQL = "UPDATE sightings SET outcome=$2, explanation=$3, summary=regexp_replace(summary, " +
	"' (Verdict not in the index\\.|Air Force verdict.*)$', '') || ' ' || $4 WHERE id=$1"

type bvRow struct {
	id      int64
	caseRef string
	year    *int
	date    *string
}

func (e *Env) bvRows(ctx context.Context, order bool) ([]bvRow, error) {
	q := "SELECT id, case_ref, year, date FROM sightings WHERE model='catalog: bluebook'"
	if order {
		q += " ORDER BY id"
	}
	rs, err := e.Pool.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []bvRow
	for rs.Next() {
		var r bvRow
		var cr *string
		if err := rs.Scan(&r.id, &cr, &r.year, &r.date); err != nil {
			return nil, err
		}
		r.caseRef = strOr(cr)
		out = append(out, r)
	}
	return out, rs.Err()
}

func lastWord(s string) string {
	f := PyFields(s)
	if len(f) == 0 {
		return ""
	}
	return f[len(f)-1]
}

func (r bvRow) ym() ym {
	out := ym{y: r.year}
	if r.date != nil && runeLen(*r.date) >= 7 {
		m := atoiPy(runeSlice(*r.date, 5, 7))
		out.m = &m
	}
	return out
}

var bvEntryNum = pyre(`^[^/]+/[^-]+-[^-]+-(\d+)`)

func (e *Env) bvHTTP() *http.Client {
	if e.HTTP != nil {
		return e.HTTP
	}
	return &http.Client{Timeout: 300 * time.Second}
}

func pyExcOf(err error) string {
	var pt interface{ PyType() string }
	if errors.As(err, &pt) {
		return pt.PyType() + ": " + err.Error()
	}
	return pyExc(err)
}

// bbReadVerdicts is read_verdicts.
func (e *Env) bbReadVerdicts(ctx context.Context, limit *int, concurrency int, redo, inOrder bool) (jdict, error) {
	base := filepath.Join(e.Workspace, "catalogs", "bluebook")
	cache := filepath.Join(base, "verdicts")
	os.MkdirAll(cache, 0o755)
	type entry struct {
		url string
		e   bvEntry
	}
	entries := map[string]entry{}
	for _, z := range bluebookZips {
		f := filepath.Join(base, z+".json")
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, &PyError{"FileNotFoundError", f + " missing: run `catalog bluebook --verdicts` once online to write it"}
		}
		var d struct {
			URL   string    `json:"url"`
			Files []bvEntry `json:"files"`
		}
		if err := json.Unmarshal(b, &d); err != nil {
			return nil, &PyError{"JSONDecodeError", err.Error()}
		}
		for _, fe := range d.Files {
			if m := bvEntryNum.FindStringSubmatch(fe.Name); m != nil {
				entries[m[1]] = entry{d.URL, fe}
			}
		}
	}
	rows, err := e.bvRows(ctx, true)
	if err != nil {
		return nil, err
	}
	yms := map[string]ym{}
	for _, r := range rows {
		yms[lastWord(r.caseRef)] = r.ym()
	}
	type job struct {
		sid int64
		num string
	}
	var todo []job
	for _, r := range rows {
		num := lastWord(r.caseRef)
		if _, ok := entries[num]; !ok {
			continue
		}
		f := filepath.Join(cache, num+".json")
		if _, err := os.Stat(f); redo || err != nil {
			todo = append(todo, job{r.id, num})
			continue
		}
		old, err := readRec(f)
		if err != nil {
			return nil, &PyError{"JSONDecodeError", err.Error()}
		}
		if _, has := old.get("pages"); !pyTruthy(old.g("outcome")) && !has {
			todo = append(todo, job{r.id, num})
		}
	}
	if limit != nil && *limit != 0 && inOrder {
		todo = todo[:min(*limit, len(todo))]
	} else if limit != nil && *limit != 0 && *limit < len(todo) {
		step := float64(len(todo)) / float64(*limit)
		var pick []job
		for i := 0; i < *limit; i++ {
			pick = append(pick, todo[int(float64(i)*step)])
		}
		todo = pick
	}
	var mu sync.Mutex
	st := map[string]int{"asked": len(todo)}
	t0 := time.Now()
	sem := make(chan struct{}, max(1, concurrency))
	var wg sync.WaitGroup
	var dbErr error
	one := func(j job) {
		en := entries[j.num]
		rec := jdict{{"case", j.num}, {"file", en.e.Name}}
		var caseErr error
		sem <- struct{}{}
		func() {
			defer func() { <-sem }()
			rd := &caseReader{ctx: ctx, c: e.bvHTTP(), url: en.url, e: en.e}
			var pages []jdict
			for pno := 0; pno < 2; pno++ {
				name := j.num + ".jpg"
				if pno > 0 {
					name = fmt.Sprintf("%s-p%d.jpg", j.num, pno+1)
				}
				imgPath := filepath.Join(cache, name)
				jpg, err := os.ReadFile(imgPath)
				if err != nil {
					data, filt, err := rd.cardImage(pno)
					if err != nil {
						var ioe *bvIOError
						if errors.As(err, &ioe) && pno > 0 {
							break
						}
						caseErr = err
						return
					}
					if jpg, err = bvToJPEG(ctx, data, filt); err != nil {
						caseErr = err
						return
					}
					os.WriteFile(imgPath, jpg, 0o644)
				}
				seen, err := bvForModel(jpg)
				if err != nil {
					caseErr = err
					return
				}
				raw, err := retry(ctx, 3, 10, func() (string, error) { return e.vision(ctx, bvPrompt, [][]byte{seen}, 700) })
				if err != nil {
					caseErr = err
					return
				}
				ans, err := jsonObject(raw)
				if err != nil {
					caseErr = err
					return
				}
				p := jdict{{"page", pno + 1}}
				for _, k := range []string{"form", "box_verdict", "box_confidence", "handwritten", "handwritten_confidence", "date", "time", "note"} {
					p = append(p, jkv{k, PyStrip(orQ(ans.g(k), ""))})
				}
				pages = append(pages, p)
				if p.str("form") == "10073" && p.str("box_verdict") != "" {
					break
				}
			}
			mu.Lock()
			st["bytes"] += rd.bytes
			st["requests"] += rd.requests
			mu.Unlock()
			rec = rec.set("bytes", rd.bytes)
			pv := make([]any, len(pages))
			for i, p := range pages {
				pv[i] = p
			}
			rec = rec.set("pages", pv).update(bvChoose(pages))
			if strings.HasPrefix(rec.str("method"), "handwritten") {
				pg := asInt64(rec.g("page"))
				name := j.num + ".jpg"
				if pg != 1 {
					name = fmt.Sprintf("%s-p%d.jpg", j.num, pg)
				}
				b, err := os.ReadFile(filepath.Join(cache, name))
				if err != nil {
					caseErr = pyFileNotFound(filepath.Join(cache, name))
					return
				}
				tiles, err := bvZoomTiles(b)
				if err != nil {
					caseErr = err
					return
				}
				raw, err := retry(ctx, 3, 10, func() (string, error) { return e.vision(ctx, bvZoomPrompt, tiles, 300) })
				if err != nil {
					caseErr = err
					return
				}
				z, err := jsonObject(raw)
				if err != nil {
					caseErr = err
					return
				}
				rec = rec.set("zoom_read", PyStrip(orQ(z.g("note"), "")))
				if bvSameReading(rec.str("verdict"), rec.str("zoom_read")) {
					rec = rec.set("method", rec.str("method")+"; confirmed by a second, zoomed read")
				} else {
					rec = rec.set("unconfirmed_note", rec.str("verdict"))
					rec = rec.update(jdict{{"verdict", ""}, {"confidence", "low"},
						{"method", "handwritten note not confirmed by a second read (left unstated)"}})
				}
			}
			rec = rec.update(bvPickDate(pages, rec.g("page"), yms[j.num]))
		}()
		mu.Lock()
		defer mu.Unlock()
		if caseErr != nil {
			rec = rec.set("error", pyExcOf(caseErr))
			st["failed"]++
		} else {
			var outcome, expl *string
			if rec.str("verdict") != "" {
				outcome, expl = bvMapVerdict(rec.str("verdict"))
			}
			rec = rec.set("outcome", pyJSONValue(outcome)).set("explanation", pyJSONValue(expl))
			if outcome != nil {
				st["read"]++
			} else {
				st["unreadable"]++
			}
			txt := "Air Force verdict not found on the first two pages"
			if outcome != nil {
				txt = fmt.Sprintf("Air Force verdict: \"%s\" (%s, page %s, %s confidence)", rec.str("verdict"), rec.str("method"),
					pyStrVal(rec.g("page")), rec.str("confidence"))
			}
			if err := e.bvStoreDate(ctx, j.sid, rec); err != nil && dbErr == nil {
				dbErr = err
			}
			if _, err := e.Pool.Exec(ctx, bvSummarySQL, j.sid, outcome, expl, txt+"."); err != nil && dbErr == nil {
				dbErr = err
			}
		}
		if caseErr == nil {
			os.WriteFile(filepath.Join(cache, j.num+".json"), []byte(pyJSONText(rec)), 0o644)
		} else {
			os.WriteFile(filepath.Join(cache, j.num+".failed.json"), []byte(pyJSONText(rec)), 0o644)
		}
		done := st["read"] + st["unreadable"] + st["failed"]
		if done%25 == 0 || done == len(todo) {
			e.Sayf("  %d/%d · read %d, unreadable %d, failed %d · %.1f MB · %.1f min", done, len(todo), st["read"],
				st["unreadable"], st["failed"], float64(st["bytes"])/1e6, time.Since(t0).Minutes())
		}
	}
	for _, j := range todo {
		wg.Add(1)
		go func(j job) { defer wg.Done(); one(j) }(j)
		if concurrency <= 1 {
			wg.Wait()
		}
	}
	wg.Wait()
	if dbErr != nil {
		return nil, dbErr
	}
	res := jdict{{"asked", st["asked"]}, {"read", st["read"]}, {"unreadable", st["unreadable"]}, {"failed", st["failed"]},
		{"bytes", st["bytes"]}, {"requests", st["requests"]}, {"seconds", int(math.Round(time.Since(t0).Seconds()))}}
	rm, err := e.bbRemap(ctx)
	if err != nil {
		return nil, err
	}
	return res.set("remapped", rm), nil
}

// cachedRecs lists the cached answers (not the failures), sorted.
func cachedRecs(cache string) []string {
	fs, _ := filepath.Glob(filepath.Join(cache, "*.json"))
	var out []string
	for _, f := range fs {
		if !strings.HasSuffix(f, ".failed.json") {
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out
}

// bbReadDates is read_dates: the date and time from the cached card image of the verdict's page (or page 1).
func (e *Env) bbReadDates(ctx context.Context, limit *int, concurrency int) (jdict, error) {
	cache := filepath.Join(e.Workspace, "catalogs", "bluebook", "verdicts")
	rows, err := e.bvRows(ctx, false)
	if err != nil {
		return nil, err
	}
	byNum := map[string]bvRow{}
	for _, r := range rows {
		byNum[lastWord(r.caseRef)] = r
	}
	type job struct {
		f   string
		rec jdict
	}
	var todo []job
	for _, f := range cachedRecs(cache) {
		rec, err := readRec(f)
		if err != nil {
			return nil, &PyError{"JSONDecodeError", err.Error()}
		}
		if _, has := rec.get("date_status"); has {
			continue
		}
		if _, ok := byNum[rec.str("case")]; !ok || rec.g("case") == nil {
			continue
		}
		todo = append(todo, job{f, rec})
	}
	if limit != nil && *limit != 0 {
		todo = todo[:min(*limit, len(todo))]
	}
	var mu sync.Mutex
	st := map[string]int{}
	sem := make(chan struct{}, max(1, concurrency))
	var wg sync.WaitGroup
	var dbErr error
	one := func(j job) {
		rec := j.rec
		r := byNum[rec.str("case")]
		page := int64(1)
		if p := asInt64(rec.g("page")); p != 0 {
			page = p
		}
		img := filepath.Join(cache, rec.str("case")+".jpg")
		if page != 1 {
			img = filepath.Join(cache, fmt.Sprintf("%s-p%d.jpg", rec.str("case"), page))
		}
		if _, err := os.Stat(img); err != nil {
			img = filepath.Join(cache, rec.str("case")+".jpg")
			page = 1
		}
		b, err := os.ReadFile(img)
		if err != nil {
			mu.Lock()
			st["failed"]++
			mu.Unlock()
			return
		}
		sem <- struct{}{}
		var ans jdict
		func() {
			defer func() { <-sem }()
			var seen []byte
			if seen, err = bvForModel(b); err != nil {
				return
			}
			var raw string
			if raw, err = retry(ctx, 3, 10, func() (string, error) { return e.vision(ctx, bvDatePrompt, [][]byte{seen}, 200) }); err != nil {
				return
			}
			ans, err = jsonObject(raw)
		}()
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			st["failed"]++
			rec = rec.set("date_error", pyExcOf(err))
			os.WriteFile(j.f, []byte(pyJSONText(rec)), 0o644)
			return
		}
		p := jdict{{"page", page}, {"date", PyStrip(orQ(ans.g("date"), ""))}, {"time", PyStrip(orQ(ans.g("time"), ""))}}
		rec = rec.update(bvPickDate([]jdict{p}, page, r.ym()))
		rec = rec.set("date_method", rec.str("date_method")+" (separate pass over the cached card image)")
		st[rec.str("date_status")]++
		if err := e.bvStoreDate(ctx, r.id, rec); err != nil && dbErr == nil {
			dbErr = err
		}
		os.WriteFile(j.f, []byte(pyJSONText(rec)), 0o644)
		done := st["ok"] + st["mismatch"] + st["unreadable"] + st["failed"]
		if done%50 == 0 || done == len(todo) {
			e.Sayf("  dates %d/%d · ok %d, mismatch %d, unreadable %d, failed %d", done, len(todo), st["ok"], st["mismatch"],
				st["unreadable"], st["failed"])
		}
	}
	for _, j := range todo {
		wg.Add(1)
		go func(j job) { defer wg.Done(); one(j) }(j)
		if concurrency <= 1 {
			wg.Wait()
		}
	}
	wg.Wait()
	if dbErr != nil {
		return nil, dbErr
	}
	return jdict{{"asked", len(todo)}, {"ok", st["ok"]}, {"mismatch", st["mismatch"]}, {"unreadable", st["unreadable"]},
		{"failed", st["failed"]}}, nil
}

// bbRemap is remap: map_verdict applied again to every cached answer; no model calls.
func (e *Env) bbRemap(ctx context.Context) (int, error) {
	cache := filepath.Join(e.Workspace, "catalogs", "bluebook", "verdicts")
	rows, err := e.bvRows(ctx, false)
	if err != nil {
		return 0, err
	}
	ids := map[string]int64{}
	for _, r := range rows {
		ids[lastWord(r.caseRef)] = r.id
	}
	changed := 0
	for _, f := range cachedRecs(cache) {
		rec, err := readRec(f)
		if err != nil {
			return 0, &PyError{"JSONDecodeError", err.Error()}
		}
		var outcome, expl *string
		if pyTruthy(rec.g("verdict")) {
			outcome, expl = bvMapVerdict(rec.str("verdict"))
		}
		eq := func(p *string, v any) bool {
			if p == nil {
				return v == nil
			}
			s, ok := v.(string)
			return ok && s == *p
		}
		id, ok := ids[rec.str("case")]
		if (eq(outcome, rec.g("outcome")) && eq(expl, rec.g("explanation"))) || !ok {
			continue
		}
		rec = rec.set("outcome", pyJSONValue(outcome)).set("explanation", pyJSONValue(expl))
		os.WriteFile(f, []byte(pyJSONText(rec)), 0o644)
		var txt string
		if outcome != nil {
			method := "vision OCR"
			if v, has := rec.get("method"); has {
				method = pyStrVal(v)
			}
			txt = fmt.Sprintf("Air Force verdict: \"%s\" (%s, page %s, %s confidence)", rec.str("verdict"), method,
				pyStrVal(rec.g("page")), pyStrVal(rec.g("confidence")))
		} else {
			txt = "Air Force verdict not found on the first two pages"
			if pyTruthy(rec.g("verdict")) {
				txt += fmt.Sprintf(" (card reads \"%s\", not a verdict)", rec.str("verdict"))
			}
		}
		if _, err := e.Pool.Exec(ctx, bvSummarySQL, id, outcome, expl, txt+"."); err != nil {
			return 0, err
		}
		changed++
	}
	return changed, nil
}
