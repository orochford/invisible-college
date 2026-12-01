package web

// The shared map pieces: /geo/base/<name>.json serves the base maps shipped in the binary (webassets/geo: Natural
// Earth countries at 1:110m and 1:50m, admin-1 lines, lakes, rivers and places), gzipped once and cached by the
// browser; geoMapAssets is the shared map component (webassets/geomap.html) with the pinned d3 and topojson
// scripts, for every page that draws a map (Atlas, flaps, a flap, report families, a creature).

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"dixie/webassets"
)

var geoBaseNames = map[string]bool{"world-110m": true, "world-50m": true, "admin1": true, "lakes": true, "rivers": true, "places": true}

var geoBaseGz sync.Map // name -> []byte (gzipped)

func (s *Server) registerGeo() {
	s.Handle("/geo/base/", http.HandlerFunc(s.geoBase))
}

// geoBase serves one base map. The files never change within a build, so the browser may keep them a day.
func (s *Server) geoBase(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/geo/base/"), ".json")
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || !geoBaseNames[name] {
		s.notServed(w, r)
		return
	}
	raw, err := webassets.Geo.ReadFile("geo/" + name + ".json")
	if err != nil {
		anServerErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Header().Add("Vary", "Accept-Encoding")
	if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Write(raw)
		return
	}
	gz, ok := geoBaseGz.Load(name)
	if !ok {
		var b bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&b, gzip.BestCompression)
		zw.Write(raw)
		zw.Close()
		gz, _ = geoBaseGz.LoadOrStore(name, b.Bytes())
	}
	w.Header().Set("Content-Encoding", "gzip")
	w.Write(gz.([]byte))
}

// geoMapAssets is what a page needs to draw a shared map: d3 and topojson (pinned, from cdnjs as everywhere else)
// and the component itself (window.GeoMap), styles included.
func geoMapAssets() string {
	return `<script src="https://cdnjs.cloudflare.com/ajax/libs/d3/7.8.5/d3.min.js"></script>` +
		`<script src="https://cdnjs.cloudflare.com/ajax/libs/topojson/3.0.2/topojson.min.js"></script>` +
		webassets.Get("geomap.html")
}

// geoMount is a map that the shared component draws from cfg (GeoMap.mount: points, categories, a time strip,
// marked circles; see webassets/geomap.html), with fallback (a map drawn on the server) shown until the script
// runs. One per page: it brings the component's scripts.
func geoMount(id string, cfg any, fallback string) string {
	b, _ := json.Marshal(cfg) // escapes <, > and &: safe inside a script element
	return `<div class="gm-mount"><div id="` + id + `">` + fallback + `</div></div><script type="application/json" id="` + id + `-cfg">` +
		string(b) + `</script>` + geoMapAssets() + `<script>GeoMap.mount("` + id + `")</script>`
}

// geoR rounds a coordinate to 5 decimals (about a metre): a real column's float32 noise left out.
func geoR(v float64) float64 { return math.Round(v*1e5) / 1e5 }

// geoPt is one point of a mounted map.
type geoPt struct {
	ID    int64   `json:"id"`
	Lat   float64 `json:"lat"`
	Lon   float64 `json:"lon"`
	Cat   string  `json:"cat"`
	W     int64   `json:"w,omitempty"`
	Y     int     `json:"y,omitempty"`
	Label string  `json:"label"`
	Sub   string  `json:"sub,omitempty"`
	Href  string  `json:"href,omitempty"`
	Date  string  `json:"date,omitempty"`
}

type geoCat struct {
	K     string `json:"k"`
	Label string `json:"label"`
	Color string `json:"color"`
}

// geoVerdictCats colour reports by the Atlas's verdict groups.
var geoVerdictCats = []geoCat{{"unexplained", "Unexplained", "var(--g-unexplained, #2a78d6)"}, {"explained", "Explained or hoax", "var(--g-explained, #eb6834)"},
	{"insufficient", "Insufficient data", "var(--g-insufficient, #1baf7a)"}, {"unstated", "No verdict given", "var(--g-unstated, #9aa4ab)"}}

// ---------------------------------------------------------------- shared geometry (server side of the selection tools)

// geoArea is a selection drawn on a map: a radius around a point, or a polygon in longitude/latitude.
type geoArea struct {
	radius       bool
	lat, lon, km float64
	ring         [][2]float64 // lon, lat
	w, s, e, n   float64      // the ring's bounding box
}

// parseGeoArea reads "r:lat,lon,km" or "p:lon,lat;lon,lat;..." (at least three corners); nil when absent or bad.
func parseGeoArea(v string) *geoArea {
	switch {
	case strings.HasPrefix(v, "r:"):
		f := geoFloats(strings.Split(v[2:], ","))
		if len(f) != 3 || f[2] <= 0 || f[2] > 5000 || math.Abs(f[0]) > 90 || math.Abs(f[1]) > 360 {
			return nil
		}
		return &geoArea{radius: true, lat: f[0], lon: f[1], km: f[2]}
	case strings.HasPrefix(v, "p:"):
		a := &geoArea{w: 999, s: 999, e: -999, n: -999}
		for _, pt := range strings.Split(v[2:], ";") {
			f := geoFloats(strings.Split(pt, ","))
			if len(f) != 2 {
				return nil
			}
			a.ring = append(a.ring, [2]float64{f[0], f[1]})
			a.w, a.e = math.Min(a.w, f[0]), math.Max(a.e, f[0])
			a.s, a.n = math.Min(a.s, f[1]), math.Max(a.n, f[1])
		}
		if len(a.ring) < 3 || len(a.ring) > 2000 {
			return nil
		}
		return a
	}
	return nil
}

func geoFloats(parts []string) []float64 {
	out := make([]float64, 0, len(parts))
	for _, p := range parts {
		f, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil
		}
		out = append(out, f)
	}
	return out
}

// contains says whether a point is in the area: great-circle distance for a radius, even-odd ray casting in the
// longitude/latitude plane for a polygon (fine for the regions people draw; a polygon across the antimeridian is
// drawn with longitudes past ±180, so the point is tried shifted by a turn too).
func (a *geoArea) contains(lat, lon float64) bool {
	if a.radius {
		return geoKm(a.lat, a.lon, lat, lon) <= a.km
	}
	for _, sh := range [3]float64{0, 360, -360} {
		x := lon + sh
		if x < a.w || x > a.e || lat < a.s || lat > a.n {
			continue
		}
		in := false
		for i, j := 0, len(a.ring)-1; i < len(a.ring); j, i = i, i+1 {
			xi, yi, xj, yj := a.ring[i][0], a.ring[i][1], a.ring[j][0], a.ring[j][1]
			if (yi > lat) != (yj > lat) && x < (xj-xi)*(lat-yi)/(yj-yi)+xi {
				in = !in
			}
		}
		if in {
			return true
		}
	}
	return false
}

// geoKm is the haversine distance in km.
func geoKm(lat1, lon1, lat2, lon2 float64) float64 {
	const r = 6371.0088
	p1, p2 := lat1*math.Pi/180, lat2*math.Pi/180
	dp, dl := (lat2-lat1)*math.Pi/180, (lon2-lon1)*math.Pi/180
	h := math.Sin(dp/2)*math.Sin(dp/2) + math.Cos(p1)*math.Cos(p2)*math.Sin(dl/2)*math.Sin(dl/2)
	return 2 * r * math.Asin(math.Min(1, math.Sqrt(h)))
}

// geoBBox is the part of the world in view: west, south, east, north (west > east when it spans the antimeridian).
type geoBBox struct{ w, s, e, n float64 }

func parseGeoBBox(v string) *geoBBox {
	f := geoFloats(strings.Split(v, ","))
	if len(f) != 4 || f[1] > f[3] {
		return nil
	}
	return &geoBBox{f[0], f[1], f[2], f[3]}
}

func (b *geoBBox) contains(lat, lon float64) bool {
	if b == nil {
		return true
	}
	if lat < b.s || lat > b.n {
		return false
	}
	if b.w <= b.e {
		return lon >= b.w && lon <= b.e
	}
	return lon >= b.w || lon <= b.e
}
