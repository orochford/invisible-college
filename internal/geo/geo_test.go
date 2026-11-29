package geo

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"dixie/internal/geo/geotiff/geotifftest"
)

func TestTileNamesAndMollweide(t *testing.T) {
	for _, c := range []struct {
		lat, lon float64
		wc, et   string
	}{{45.37, -121.7, "N45W123", "N60W135"}, {47.99, -122.99, "N45W123", "N60W135"}, {-33.9, 151.2, "S36E150", "S30E150"},
		{0.5, 0.5, "N00E000", "N15E000"}, {-0.5, -0.5, "S03W003", "N00W015"}, {57.3, -4.45, "N57W006", "N60W015"}} {
		if g := WorldCoverTile(c.lat, c.lon); g != c.wc {
			t.Errorf("WorldCover tile of %v,%v = %s, want %s", c.lat, c.lon, g, c.wc)
		}
		if g := ETOPOTile(c.lat, c.lon); g != c.et {
			t.Errorf("ETOPO tile of %v,%v = %s, want %s", c.lat, c.lon, g, c.et)
		}
	}
	if x, y := Mollweide(0, 0); x != 0 || y != 0 {
		t.Error(x, y)
	}
	if _, y := Mollweide(90, 0); math.Abs(y-9020047.848) > 0.01 {
		t.Errorf("pole y %v", y)
	}
	if x, _ := Mollweide(0, 180); math.Abs(x-18040095.697) > 0.01 {
		t.Errorf("antimeridian x %v", x)
	}
	// Loch Ness and Mount Hood fall in the expected 1000 km tiles
	if r, c := GHSLTile(57.3, -4.45); r != 3 || c != 18 {
		t.Errorf("Loch Ness GHSL tile R%d C%d", r, c)
	}
}

// fakeGeo serves fixture rasters with range support, counting requests and checking the User-Agent.
type fakeGeo struct {
	mu    sync.Mutex
	files map[string][]byte
	hits  map[string]int
	bad   []string
}

func (f *fakeGeo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.hits[r.URL.Path]++
	if r.Header.Get("User-Agent") != UserAgent {
		f.bad = append(f.bad, r.Header.Get("User-Agent"))
	}
	b, ok := f.files[r.URL.Path]
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	http.ServeContent(w, r, "f", time.Time{}, bytes.NewReader(b))
}

func ghslZip(t *testing.T, tif []byte) []byte {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	w, _ := z.Create("GHS_POP_tile.tif")
	w.Write(tif)
	z.Close()
	return b.Bytes()
}

func setupGeo(t *testing.T) (*fakeGeo, string) {
	// a point near Mount Hood: 45.37 N, 121.70 W
	lat, lon := 45.37, -121.70
	fg := &fakeGeo{files: map[string][]byte{}, hits: map[string]int{}}
	// land cover: a 10 m grid 0.06° square around the point (origin snapped like WorldCover's), all tree cover,
	// a lake 1.2 km east and a road (built-up) at the point
	const sc = 1.0 / 12000
	ox, oy := lon-0.03, lat+0.03
	n := 720
	vals := make([]float64, n*n)
	for i := range vals {
		vals[i] = 10
	}
	pc, pr := 360, 360
	vals[pr*n+pc] = 50
	mPerCol := sc * 111320 * math.Cos(lat*math.Pi/180)
	lakeCol := pc + int(1200/mPerCol)
	for y := pr - 3; y <= pr+3; y++ {
		for x := lakeCol; x < lakeCol+20; x++ {
			vals[y*n+x] = 80
		}
	}
	wc := geotifftest.Write(geotifftest.Spec{W: n, H: n, Values: vals, TileW: 256, TileH: 256, Compression: 8,
		Origin: [2]float64{ox, oy}, Scale: [2]float64{sc, sc}, EPSG: 4326, NoData: fp(0)})
	fg.files["/wc/"+WorldCoverTile(lat, lon)+".tif"] = wc
	// elevation: 0.1° cells over the ETOPO tile N60W135, the point's cell at 1234.4 m
	ev := make([]float64, 150*150)
	for i := range ev {
		ev[i] = -99999
	}
	er, ec := int((60-lat)/0.1), int((lon+135)/0.1)
	ev[er*150+ec] = 1234.4
	fg.files["/etopo/N60W135.tif"] = geotifftest.Write(geotifftest.Spec{W: 150, H: 150, Values: ev, Bits: 32, Format: 3, TileW: 64,
		TileH: 64, Compression: 8, Predictor: 3, Origin: [2]float64{-135, 60}, Scale: [2]float64{0.1, 0.1}, EPSG: 4326, NoData: fp(-99999)})
	// population: the GHSL tile of the point, 10 km cells, 12.5 people per km² everywhere
	row, col := GHSLTile(lat, lon)
	pop := make([]float64, 100*100)
	for i := range pop {
		pop[i] = 12.5
	}
	tif := geotifftest.Write(geotifftest.Spec{W: 100, H: 100, Values: pop, Bits: 32, Format: 3, TileW: 32, TileH: 32, Compression: 5,
		Origin: [2]float64{GHSLOriginX + float64(col-1)*GHSLTileM, GHSLOriginY - float64(row-1)*GHSLTileM}, Scale: [2]float64{10000, 10000},
		EPSG: 4326, ModelType: 32767, NoData: fp(-200)}) // as GHSL declares its Mollweide tiles
	fg.files[fmt.Sprintf("/ghsl/R%d_C%d.zip", row, col)] = ghslZip(t, tif)
	srv := httptest.NewServer(fg)
	t.Cleanup(srv.Close)
	oldW, oldE, oldG := WorldCoverURL, ETOPOURL, GHSLURL
	WorldCoverURL, ETOPOURL, GHSLURL = srv.URL+"/wc/%s.tif", srv.URL+"/etopo/%s.tif", srv.URL+"/ghsl/R%d_C%d.zip"
	t.Cleanup(func() { WorldCoverURL, ETOPOURL, GHSLURL = oldW, oldE, oldG })
	return fg, srv.URL
}

func TestSampleFromRemoteTiles(t *testing.T) {
	fg, _ := setupGeo(t)
	dir := t.TempDir()
	f := NewFetcher(filepath.Join(dir, "cache"))
	f.Interval = time.Millisecond
	f.free = func(string) (int64, error) { return 100 << 30, nil }
	r := &Rasters{F: f}
	h := Sample(context.Background(), r, 45.37, -121.70, Options{})
	if h.LandCover == nil || *h.LandCover != "built-up" || *h.LandCoverCode != 50 {
		t.Errorf("land cover %v (%v)", h.LandCover, h.Notes)
	}
	if h.WaterKM == nil || math.Abs(*h.WaterKM-1.2) > 0.02 || *h.WaterMaxKM != 3 {
		t.Errorf("water %v (%v)", h.WaterKM, h.Notes)
	}
	if h.TreeShare == nil || *h.TreeShare < 0.99 {
		t.Errorf("tree share %v", h.TreeShare)
	}
	if h.ElevationM == nil || *h.ElevationM != 1234 {
		t.Errorf("elevation %v (%v)", h.ElevationM, h.Notes)
	}
	if h.PopulationKM == nil || *h.PopulationKM != 12.5 {
		t.Errorf("population %v (%v)", h.PopulationKM, h.Notes)
	}
	if h.Sources["land_cover"].Licence != "CC BY 4.0" || h.Sources["population"].DOI == "" || h.Sources["elevation"].Name != ETOPO.Name {
		t.Errorf("sources %+v", h.Sources)
	}
	if len(fg.bad) > 0 {
		t.Errorf("requests without the User-Agent: %v", fg.bad)
	}
	first := f.Requests()
	// the WorldCover tile was read in 64 KB chunks, never whole
	if f.Bytes() >= int64(len(fg.files["/wc/"+WorldCoverTile(45.37, -121.70)+".tif"])+len(fg.files["/etopo/N60W135.tif"])+200000) {
		t.Errorf("read %d bytes", f.Bytes())
	}
	// a second run on a new Rasters reads from the disk cache only
	h2 := Sample(context.Background(), &Rasters{F: f}, 45.37, -121.70, Options{})
	if f.Requests() != first || *h2.ElevationM != 1234 || *h2.PopulationKM != 12.5 {
		t.Errorf("second run made %d requests", f.Requests()-first)
	}
	// offline with an empty cache: no requests, notes instead of values
	off := NewFetcher(filepath.Join(dir, "empty"))
	off.Offline = true
	h3 := Sample(context.Background(), &Rasters{F: off}, 45.37, -121.70, Options{})
	if h3.LandCover != nil || h3.ElevationM != nil || len(h3.Notes) < 3 || off.Requests() != 0 {
		t.Errorf("offline: %+v", h3)
	}
	// a missing tile (sea): a note, asked once
	h4 := Sample(context.Background(), &Rasters{F: f}, 10, -150, Options{})
	h4 = Sample(context.Background(), &Rasters{F: f}, 10, -150, Options{})
	if h4.LandCover != nil || fg.hits["/wc/"+WorldCoverTile(10, -150)+".tif"] != 1 {
		t.Errorf("missing tile asked %d times", fg.hits["/wc/"+WorldCoverTile(10, -150)+".tif"])
	}
}

func TestFetcherBoundsAndDisk(t *testing.T) {
	big := bytes.Repeat([]byte("x"), 100<<10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "f", time.Time{}, bytes.NewReader(big))
	}))
	defer srv.Close()
	dir := t.TempDir()
	f := NewFetcher(dir)
	f.Interval = time.Millisecond
	f.MaxBytes = 250 << 10
	f.free = func(string) (int64, error) { return 100 << 30, nil }
	for i := 0; i < 6; i++ {
		if _, err := f.Get(context.Background(), fmt.Sprintf("%s/f%d", srv.URL, i), 0, 1<<20); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond) // distinct modification times
	}
	if n := f.CacheSize(); n > 250<<10 {
		t.Errorf("cache %d bytes over its bound", n)
	}
	if _, err := os.Stat(filepath.Join(dir, key(srv.URL+"/f5"))); err != nil {
		t.Error("the newest file was evicted")
	}
	// too little free space: nothing written, the fetch fails
	f.free = func(string) (int64, error) { return 900 << 20, nil }
	if _, err := f.Get(context.Background(), srv.URL+"/g", 0, 1<<20); err == nil || !strings.Contains(err.Error(), "free disk space") {
		t.Errorf("low disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, key(srv.URL+"/g"))); err == nil {
		t.Error("written despite low disk")
	}
	if _, err := f.Get(context.Background(), srv.URL+"/h", 0, 1000); err == nil {
		t.Error("over the size limit")
	}
}

// writeShapefile writes polygons (one ring each) with a NAME and DESIG_ENG field.
func writeShapefile(t *testing.T, path string, rings [][][2]float64, names, desig []string) {
	var recs bytes.Buffer
	le, be := binary.LittleEndian, binary.BigEndian
	for i, ring := range rings {
		var c bytes.Buffer
		minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
		for _, p := range ring {
			minX, maxX = math.Min(minX, p[0]), math.Max(maxX, p[0])
			minY, maxY = math.Min(minY, p[1]), math.Max(maxY, p[1])
		}
		binary.Write(&c, le, int32(5))
		binary.Write(&c, le, []float64{minX, minY, maxX, maxY})
		binary.Write(&c, le, int32(1))
		binary.Write(&c, le, int32(len(ring)))
		binary.Write(&c, le, int32(0))
		for _, p := range ring {
			binary.Write(&c, le, p[0])
			binary.Write(&c, le, p[1])
		}
		binary.Write(&recs, be, int32(i+1))
		binary.Write(&recs, be, int32(c.Len()/2))
		recs.Write(c.Bytes())
	}
	var shp bytes.Buffer
	binary.Write(&shp, be, int32(9994))
	shp.Write(make([]byte, 20))
	binary.Write(&shp, be, int32((100+recs.Len())/2))
	binary.Write(&shp, le, int32(1000))
	binary.Write(&shp, le, int32(5))
	shp.Write(make([]byte, 64))
	shp.Write(recs.Bytes())
	os.WriteFile(path, shp.Bytes(), 0o644)
	var dbf bytes.Buffer
	fields := []struct {
		name string
		n    int
	}{{"NAME", 30}, {"DESIG_ENG", 20}}
	reclen := 1
	for _, f := range fields {
		reclen += f.n
	}
	hdr := 32 + 32*len(fields) + 1
	dbf.WriteByte(3)
	dbf.Write([]byte{126, 11, 29})
	binary.Write(&dbf, le, uint32(len(names)))
	binary.Write(&dbf, le, uint16(hdr))
	binary.Write(&dbf, le, uint16(reclen))
	dbf.Write(make([]byte, 20))
	for _, f := range fields {
		nm := make([]byte, 11)
		copy(nm, f.name)
		dbf.Write(nm)
		dbf.WriteByte('C')
		dbf.Write(make([]byte, 4))
		dbf.WriteByte(byte(f.n))
		dbf.Write(make([]byte, 15))
	}
	dbf.WriteByte(0x0d)
	for i := range names {
		dbf.WriteByte(' ')
		dbf.WriteString(fmt.Sprintf("%-30s%-20s", names[i], desig[i]))
	}
	dbf.WriteByte(0x1a)
	os.WriteFile(strings.TrimSuffix(path, ".shp")+".dbf", dbf.Bytes(), 0o644)
}

func TestProtectedAreasFromALocalWDPA(t *testing.T) {
	local := t.TempDir()
	os.MkdirAll(filepath.Join(local, "wdpa"), 0o755)
	// a square park with a square hole (a private inholding), and a second park elsewhere
	park := [][2]float64{{-122, 45}, {-121, 45}, {-121, 46}, {-122, 46}, {-122, 45}}
	hole := [][2]float64{{-121.6, 45.4}, {-121.4, 45.4}, {-121.4, 45.6}, {-121.6, 45.6}, {-121.6, 45.4}}
	other := [][2]float64{{10, 50}, {11, 50}, {11, 51}, {10, 51}, {10, 50}}
	ring := append(append([][2]float64{}, park...), hole...)
	writeShapefile(t, filepath.Join(local, "wdpa", "WDPA_Nov2026_Public_shp-polygons.shp"), [][][2]float64{ring, other},
		[]string{"Mount Hood Wilderness", "Test Park"}, []string{"Wilderness Area", "National Park"})
	hs := []*Habitat{{Lat: 45.37, Lon: -121.70, Sources: map[string]Dataset{}}, {Lat: 45.5, Lon: -121.5, Sources: map[string]Dataset{}},
		{Lat: 50.5, Lon: 10.5, Sources: map[string]Dataset{}}, {Lat: 0, Lon: 0, Sources: map[string]Dataset{}}}
	if err := Protected(local, hs); err != nil {
		t.Fatal(err)
	}
	want := []string{"Mount Hood Wilderness (Wilderness Area)", "", "Test Park (National Park)", ""}
	for i, h := range hs {
		if h.Protected == nil || *h.Protected != (want[i] != "") || h.ProtectedAs != want[i] {
			t.Errorf("point %d: %v %q", i, h.Protected, h.ProtectedAs)
		}
		if ds := h.Sources["protected"]; ds.Version != "Nov 2026" || !strings.Contains(ds.Attribution, "(Nov 2026)") {
			t.Errorf("point %d: source %+v", i, ds)
		}
	}
	// no files: nothing is said about protection
	h := &Habitat{Sources: map[string]Dataset{}}
	if err := Protected(t.TempDir(), []*Habitat{h}); err != nil || h.Protected != nil {
		t.Errorf("without WDPA: %v %v", h.Protected, err)
	}
}
