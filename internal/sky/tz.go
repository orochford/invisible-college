package sky

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Time zones at a place, replacing timezonefinder (9.2 with timezonefinder-data 2026e, which skycheck._tz_name
// uses): the same source polygons, timezone-boundary-builder's "timezones-with-oceans" release, so every point
// on land or sea has an IANA zone (Etc/GMT±N at sea). The release's GeoJSON (56 MB zipped) is downloaded once
// into the sky data directory and converted to a compact file (coordinates as integers of 1e-7 degree, as
// timezonefinder stores them); a point is answered by an even-odd ray test against the polygons whose bounding
// box holds it, through a 1-degree grid.

// TZRelease is the timezone-boundary-builder release timezonefinder-data 4.2026.5 is built from.
var TZRelease = "2026e"

var TZURL = "https://github.com/evansiroky/timezone-boundary-builder/releases/download/%s/timezones-with-oceans.geojson.zip"

const tzScale = 1e7

type tzPoly struct {
	zone                   int32
	minX, minY, maxX, maxY int32
	rings                  [][2]int32 // [start, count] into coords (pairs)
}

// TZFinder answers which time zone holds a point.
type TZFinder struct {
	Release string
	names   []string
	polys   []tzPoly
	coords  []int32 // x0, y0, x1, y1, ...
	grid    [][]int32
}

var (
	tzMu    sync.Mutex
	tzCache = map[string]*TZFinder{}
)

// LoadTZ opens (building, and downloading the release, when missing) the time-zone polygons in dir.
func LoadTZ(ctx context.Context, dir string) (*TZFinder, error) {
	tzMu.Lock()
	defer tzMu.Unlock()
	bin := filepath.Join(dir, "tz-"+TZRelease+".bin")
	if f, ok := tzCache[bin]; ok {
		return f, nil
	}
	if _, err := os.Stat(bin); err != nil {
		zipPath := filepath.Join(dir, "timezones-with-oceans-"+TZRelease+".geojson.zip")
		if _, err := os.Stat(zipPath); err != nil {
			if err := download(ctx, fmt.Sprintf(TZURL, TZRelease), zipPath); err != nil {
				return nil, fmt.Errorf("time-zone polygons: %w", err)
			}
		}
		if err := BuildTZ(zipPath, bin); err != nil {
			return nil, err
		}
		os.Remove(zipPath) // the compact file is all a lookup needs
	}
	f, err := readTZ(bin)
	if err != nil {
		return nil, err
	}
	tzCache[bin] = f
	return f, nil
}

// BuildTZ converts the release's GeoJSON (in its zip) to the compact file.
func BuildTZ(zipPath, out string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	var jf *zip.File
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, ".json") || strings.HasSuffix(f.Name, ".geojson") {
			jf = f
		}
	}
	if jf == nil {
		return fmt.Errorf("%s: no GeoJSON inside", zipPath)
	}
	rc, err := jf.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	dec := json.NewDecoder(bufio.NewReaderSize(rc, 1<<20))
	// walk to "features": [
	for {
		tok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("%s: %w", zipPath, err)
		}
		if s, ok := tok.(string); ok && s == "features" {
			break
		}
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	f := &TZFinder{Release: TZRelease}
	zoneID := map[string]int32{}
	for dec.More() {
		var feat struct {
			Properties struct {
				Tzid string `json:"tzid"`
			} `json:"properties"`
			Geometry struct {
				Type        string          `json:"type"`
				Coordinates json.RawMessage `json:"coordinates"`
			} `json:"geometry"`
		}
		if err := dec.Decode(&feat); err != nil {
			return err
		}
		id, ok := zoneID[feat.Properties.Tzid]
		if !ok {
			id = int32(len(f.names))
			zoneID[feat.Properties.Tzid] = id
			f.names = append(f.names, feat.Properties.Tzid)
		}
		var polys [][][][2]float64
		switch feat.Geometry.Type {
		case "Polygon":
			var p [][][2]float64
			if err := json.Unmarshal(feat.Geometry.Coordinates, &p); err != nil {
				return err
			}
			polys = [][][][2]float64{p}
		case "MultiPolygon":
			if err := json.Unmarshal(feat.Geometry.Coordinates, &polys); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%s: geometry %s", feat.Properties.Tzid, feat.Geometry.Type)
		}
		for _, p := range polys {
			tp := tzPoly{zone: id}
			for _, ring := range p {
				start := int32(len(f.coords) / 2)
				for _, c := range ring {
					f.coords = append(f.coords, int32(math.Round(c[0]*tzScale)), int32(math.Round(c[1]*tzScale)))
				}
				tp.rings = append(tp.rings, [2]int32{start, int32(len(ring))})
			}
			f.polys = append(f.polys, tp)
		}
	}
	return writeTZ(f, out)
}

func writeTZ(f *TZFinder, out string) error {
	tmp := out + ".tmp"
	fh, err := os.Create(tmp)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(fh, 1<<20)
	put := func(v int32) { binary.Write(w, binary.LittleEndian, v) }
	putS := func(s string) { put(int32(len(s))); w.WriteString(s) }
	w.WriteString("DXTZ1\n")
	putS(f.Release)
	put(int32(len(f.names)))
	for _, n := range f.names {
		putS(n)
	}
	put(int32(len(f.polys)))
	for _, p := range f.polys {
		put(p.zone)
		put(int32(len(p.rings)))
		for _, r := range p.rings {
			put(r[1])
		}
	}
	put(int32(len(f.coords)))
	buf := make([]byte, 4*len(f.coords))
	for i, c := range f.coords {
		binary.LittleEndian.PutUint32(buf[4*i:], uint32(c))
	}
	w.Write(buf)
	if err := w.Flush(); err != nil {
		fh.Close()
		return err
	}
	if err := fh.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, out)
}

func readTZ(path string) (*TZFinder, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	bad := fmt.Errorf("%s: not a time-zone file", path)
	if !strings.HasPrefix(string(raw), "DXTZ1\n") {
		return nil, bad
	}
	pos := 6
	get := func() int32 {
		if pos+4 > len(raw) {
			pos = len(raw) + 1
			return 0
		}
		v := int32(binary.LittleEndian.Uint32(raw[pos:]))
		pos += 4
		return v
	}
	getS := func() string {
		n := int(get())
		if n < 0 || pos+n > len(raw) {
			pos = len(raw) + 1
			return ""
		}
		s := string(raw[pos : pos+n])
		pos += n
		return s
	}
	f := &TZFinder{Release: getS()}
	for n := get(); n > 0; n-- {
		f.names = append(f.names, getS())
	}
	np := get()
	if pos > len(raw) || np < 0 {
		return nil, bad
	}
	f.polys = make([]tzPoly, np)
	var start int32
	for i := range f.polys {
		p := &f.polys[i]
		p.zone = get()
		nr := get()
		for ; nr > 0; nr-- {
			c := get()
			p.rings = append(p.rings, [2]int32{start, c})
			start += c
		}
	}
	nc := int(get())
	if pos > len(raw) || pos+4*nc != len(raw) || nc != 2*int(start) {
		return nil, bad
	}
	f.coords = make([]int32, nc)
	for i := range f.coords {
		f.coords[i] = int32(binary.LittleEndian.Uint32(raw[pos+4*i:]))
	}
	f.index()
	return f, nil
}

// index builds the grid. Where zones overlap (Asia/Urumqi lies inside Asia/Shanghai's polygon), the smaller zone
// wins, as timezonefinder orders candidates by spherical zone area; so each cell lists its polygons by the area
// of their zone, smallest first.
func (f *TZFinder) index() {
	f.grid = make([][]int32, 360*180)
	zoneArea := make([]float64, len(f.names))
	for i := range f.polys {
		p := &f.polys[i]
		for k, r := range p.rings {
			a := f.ringArea(r)
			if k > 0 {
				a = -a
			}
			zoneArea[p.zone] += a
		}
	}
	order := make([]int, len(f.polys))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return zoneArea[f.polys[order[a]].zone] < zoneArea[f.polys[order[b]].zone]
	})
	for _, i := range order {
		p := &f.polys[i]
		p.minX, p.minY, p.maxX, p.maxY = math.MaxInt32, math.MaxInt32, math.MinInt32, math.MinInt32
		r := p.rings[0]
		for k := r[0]; k < r[0]+r[1]; k++ {
			x, y := f.coords[2*k], f.coords[2*k+1]
			p.minX, p.maxX = min(p.minX, x), max(p.maxX, x)
			p.minY, p.maxY = min(p.minY, y), max(p.maxY, y)
		}
		cx0, cx1 := cellX(p.minX), cellX(p.maxX)
		cy0, cy1 := cellY(p.minY), cellY(p.maxY)
		for cy := cy0; cy <= cy1; cy++ {
			for cx := cx0; cx <= cx1; cx++ {
				f.grid[cy*360+cx] = append(f.grid[cy*360+cx], int32(i))
			}
		}
	}
}

// ringArea is the spherical area of a ring (steradians, unsigned).
func (f *TZFinder) ringArea(r [2]int32) float64 {
	c := f.coords[2*int(r[0]) : 2*(int(r[0])+int(r[1]))]
	n := int(r[1])
	var s float64
	for i := 0; i < n; i++ {
		j := (i + 1) % n
		l1, p1 := float64(c[2*i])/tzScale*deg2rad, float64(c[2*i+1])/tzScale*deg2rad
		l2, p2 := float64(c[2*j])/tzScale*deg2rad, float64(c[2*j+1])/tzScale*deg2rad
		s += (l2 - l1) * (2 + math.Sin(p1) + math.Sin(p2))
	}
	return math.Abs(s / 2)
}

func cellX(x int32) int { return clampInt(int(math.Floor(float64(x)/tzScale))+180, 0, 359) }
func cellY(y int32) int { return clampInt(int(math.Floor(float64(y)/tzScale))+90, 0, 179) }

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// inRing is timezonefinder's ray test (utils_numba.pt_in_poly_python), exact in integers: crossings to the
// right of the point count, and a point on an edge counts as inside.
func (f *TZFinder) inRing(r [2]int32, x, y int64) bool {
	n := int(r[1])
	c := f.coords[2*int(r[0]) : 2*(int(r[0])+n)]
	inside := false
	y1 := int64(c[2*(n-1)+1])
	yGT1 := y > y1
	for i := 0; i < n; i++ {
		y2 := int64(c[2*i+1])
		yGT2 := y > y2
		if yGT1 != yGT2 {
			k := i - 1
			if k < 0 {
				k = n - 1
			}
			x1, x2 := int64(c[2*k]), int64(c[2*i])
			le1, le2 := x <= x1, x <= x2
			if le1 || le2 {
				if le1 && le2 {
					inside = !inside
				} else {
					slope1 := (y2 - y) * (x2 - x1)
					slope2 := (y2 - y1) * (x2 - x)
					if yGT1 {
						if slope1 <= slope2 {
							inside = !inside
						}
					} else if slope1 >= slope2 {
						inside = !inside
					}
				}
			}
		}
		y1 = y2
		yGT1 = yGT2
	}
	return inside
}

func (f *TZFinder) contains(p *tzPoly, px, py int64) bool {
	if px < int64(p.minX) || px > int64(p.maxX) || py < int64(p.minY) || py > int64(p.maxY) {
		return false
	}
	if !f.inRing(p.rings[0], px, py) {
		return false
	}
	for _, h := range p.rings[1:] {
		if f.inRing(h, px, py) {
			return false
		}
	}
	return true
}

// ZoneAt is TimezoneFinder().timezone_at(lng=lon, lat=lat): the IANA name, or "" where no polygon is near.
// Coordinates out of range are an error with timezonefinder's message.
func (f *TZFinder) ZoneAt(lat, lon float64) (string, error) {
	if !(lon >= -180.0 && lon <= 180.0) {
		return "", fmt.Errorf("Invalid longitude %s: must be in range [-180.0, 180.0]", pyFloat(lon))
	}
	if !(lat >= -90.0 && lat <= 90.0) {
		return "", fmt.Errorf("Invalid latitude %s: must be in range [-90.0, 90.0]", pyFloat(lat))
	}
	px, py := int64(lon*tzScale), int64(lat*tzScale) // truncated, as timezonefinder's coord2int
	cx, cy := cellX(int32(px)), cellY(int32(py))
	cands := f.grid[cy*360+cx]
	for _, i := range cands {
		if f.contains(&f.polys[i], px, py) {
			return f.names[f.polys[i].zone], nil
		}
	}
	// on a seam between polygons (no polygon holds the point exactly): the zone of the nearest edge
	best, bestD := int32(-1), math.Inf(1)
	for _, i := range cands {
		p := &f.polys[i]
		for _, r := range p.rings {
			c := f.coords[2*int(r[0]) : 2*(int(r[0])+int(r[1]))]
			for k := 0; k+3 < len(c); k += 2 {
				if d := segDist(float64(px), float64(py), float64(c[k]), float64(c[k+1]), float64(c[k+2]),
					float64(c[k+3])); d < bestD {
					best, bestD = p.zone, d
				}
			}
		}
	}
	if best < 0 {
		return "", nil
	}
	return f.names[best], nil
}

func segDist(px, py, ax, ay, bx, by float64) float64 {
	dx, dy := bx-ax, by-ay
	t := 0.0
	if l := dx*dx + dy*dy; l > 0 {
		t = math.Max(0, math.Min(1, ((px-ax)*dx+(py-ay)*dy)/l))
	}
	ex, ey := ax+t*dx-px, ay+t*dy-py
	return ex*ex + ey*ey
}

// pyFloat is repr(float) for messages.
func pyFloat(x float64) string {
	s := strconv.FormatFloat(x, 'g', -1, 64)
	if !strings.ContainsAny(s, ".eEn") {
		s += ".0"
	}
	return s
}

// Names lists the zones in the dataset.
func (f *TZFinder) Names() []string { return append([]string(nil), f.names...) }
