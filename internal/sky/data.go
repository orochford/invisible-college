// Package sky computes what was in the sky at a time and place the way skyfield 1.55 does (dixie/skycheck.py):
// apparent topocentric altitude and azimuth of the Sun, the Moon, the bright planets (JPL DE421, read from the
// same .bsp file skyfield loads) and fixed stars, with light time, gravitational deflection, aberration, IAU 2006
// precession, IAU 2000A nutation and skyfield's ∆T. It also finds sunrise and sunset (skyfield's almanac search),
// the Moon's illuminated fraction and planetary magnitudes (Mallama & Hilton 2018), and maps coordinates to an
// IANA time zone from the timezone-boundary-builder polygons that timezonefinder uses.
//
// The ∆T, leap-second and nutation tables are skyfield's own bundled data (data/*.npz, MIT licence, see
// data/SKYFIELD-LICENSE), so the two implementations start from the same numbers. Pure Go, no cgo.
package sky

import (
	"archive/zip"
	"bytes"
	"embed"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

//go:embed data/*.npz
var bundled embed.FS

// npyArray is one array of a NumPy .npy file: float64 values (integers converted) in C order.
type npyArray struct {
	shape []int
	data  []float64
}

func (a npyArray) at(i, j int) float64 { return a.data[i*a.shape[1]+j] }

var (
	npzMu    sync.Mutex
	npzCache = map[string]map[string]npyArray{}
)

// loadNPZ reads one of skyfield's bundled .npz files.
func loadNPZ(name string) map[string]npyArray {
	npzMu.Lock()
	defer npzMu.Unlock()
	if m, ok := npzCache[name]; ok {
		return m
	}
	raw, err := bundled.ReadFile("data/" + name)
	if err != nil {
		panic(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		panic(err)
	}
	out := map[string]npyArray{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			panic(err)
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			panic(err)
		}
		a, err := parseNPY(b)
		if err != nil {
			panic(fmt.Sprintf("%s/%s: %v", name, f.Name, err))
		}
		out[strings.TrimSuffix(f.Name, ".npy")] = a
	}
	npzCache[name] = out
	return out
}

var (
	reDescr = regexp.MustCompile(`'descr':\s*'([^']+)'`)
	reShape = regexp.MustCompile(`'shape':\s*\(([^)]*)\)`)
	reOrder = regexp.MustCompile(`'fortran_order':\s*(True|False)`)
)

func parseNPY(b []byte) (npyArray, error) {
	if len(b) < 10 || string(b[1:6]) != "NUMPY" {
		return npyArray{}, fmt.Errorf("not a .npy file")
	}
	var hlen, start int
	if b[6] == 1 {
		hlen, start = int(binary.LittleEndian.Uint16(b[8:10])), 10
	} else {
		hlen, start = int(binary.LittleEndian.Uint32(b[8:12])), 12
	}
	header := string(b[start : start+hlen])
	body := b[start+hlen:]
	d, s, o := reDescr.FindStringSubmatch(header), reShape.FindStringSubmatch(header), reOrder.FindStringSubmatch(header)
	if d == nil || s == nil || o == nil || o[1] != "False" {
		return npyArray{}, fmt.Errorf("unsupported header %q", header)
	}
	var shape []int
	n := 1
	for _, p := range strings.Split(s[1], ",") {
		if p = strings.TrimSpace(p); p != "" {
			k, _ := strconv.Atoi(p)
			shape = append(shape, k)
			n *= k
		}
	}
	data := make([]float64, n)
	switch d[1] {
	case "<f8":
		for i := range data {
			data[i] = math.Float64frombits(binary.LittleEndian.Uint64(body[8*i:]))
		}
	case "<i8":
		for i := range data {
			data[i] = float64(int64(binary.LittleEndian.Uint64(body[8*i:])))
		}
	default:
		return npyArray{}, fmt.Errorf("unsupported dtype %s", d[1])
	}
	return npyArray{shape: shape, data: data}, nil
}

// numpy.interp: piecewise linear, clamped to the end values (or left/right when given).
func interp(x float64, xp, fp []float64, left, right *float64) float64 {
	n := len(xp)
	if x < xp[0] {
		if left != nil {
			return *left
		}
		return fp[0]
	}
	if x > xp[n-1] {
		if right != nil {
			return *right
		}
		return fp[n-1]
	}
	if x == xp[n-1] {
		return fp[n-1]
	}
	// the largest j with xp[j] <= x
	lo, hi := 0, n-1
	for hi-lo > 1 {
		m := (lo + hi) / 2
		if xp[m] <= x {
			lo = m
		} else {
			hi = m
		}
	}
	j := lo
	slope := (fp[j+1] - fp[j]) / (xp[j+1] - xp[j])
	r := slope*(x-xp[j]) + fp[j]
	if math.IsNaN(r) {
		r = slope*(x-xp[j+1]) + fp[j+1]
		if math.IsNaN(r) && fp[j] == fp[j+1] {
			r = fp[j]
		}
	}
	return r
}

// pymod is Python's float % (the sign of the divisor).
func pymod(a, b float64) float64 {
	m := math.Mod(a, b)
	if m != 0 && (b < 0) != (m < 0) {
		m += b
	}
	return m
}

// pydivmod is Python's divmod for floats.
func pydivmod(a, b float64) (float64, float64) {
	m := math.Mod(a, b)
	div := (a - m) / b
	if m != 0 && (b < 0) != (m < 0) {
		m += b
		div -= 1
	}
	var fl float64
	if div != 0 {
		fl = math.Floor(div)
		if div-fl > 0.5 {
			fl += 1
		}
	} else {
		fl = math.Copysign(0, a/b)
	}
	if m == 0 {
		m = math.Copysign(0, b)
	}
	return fl, m
}
