package geo

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"dixie/internal/geo/geotiff"
)

// Dataset is one source of a habitat field, with what a page must say about it.
type Dataset struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Licence     string `json:"licence"`
	Attribution string `json:"attribution"`
	DOI         string `json:"doi,omitempty"`
	// Checked says the licence was read on the provider's own page (docs/cryptozoology.md); false: unverified
	Checked bool   `json:"checked"`
	Note    string `json:"note,omitempty"`
}

var (
	WorldCover = Dataset{Name: "ESA WorldCover 10 m", Version: "v200 (2021)", Licence: "CC BY 4.0",
		Attribution: "© ESA WorldCover project 2021 / Contains modified Copernicus Sentinel data (2021) processed by ESA WorldCover consortium",
		DOI:         "10.5281/zenodo.7254221", Checked: true}
	ETOPO = Dataset{Name: "ETOPO 2022 15 arc-second global relief (surface)", Version: "v1 (2022)",
		Licence:     "US Government work (NOAA NCEI): public domain in the US, no restrictions stated",
		Attribution: "NOAA National Centers for Environmental Information. 2022: ETOPO 2022 15 Arc-Second Global Relief Model. NOAA National Centers for Environmental Information.",
		DOI:         "10.25921/fd45-gt74", Checked: false,
		Note: "the licence wording is not verified here; US federal data is generally free of copyright"}
	GHSL = Dataset{Name: "GHSL GHS-POP R2023A, epoch 2020, 1 km (Mollweide)", Version: "R2023A V1-0", Licence: "CC BY 4.0",
		Attribution: "Schiavina, M., Freire, S., Carioli, A., MacManus, K. (2023): GHS-POP R2023A - GHS population grid multitemporal (1975-2030). European Commission, Joint Research Centre (JRC). Pesaresi, M. et al. (2024), Advances on the Global Human Settlement Layer, International Journal of Digital Earth, doi:10.1080/17538947.2024.2390454",
		DOI:         "10.2905/2FF68A52-5B5B-4A22-8F40-C41DA8332CFE", Checked: true,
		Note: "population of 2020 at the place, not at the time of the report"}
	WDPA = Dataset{Name: "World Database on Protected Areas (WDPA)", Licence: "UNEP-WCMC terms: no redistribution; a local file the user downloaded",
		Attribution: "UNEP-WCMC and IUCN ({version}), Protected Planet: The World Database on Protected Areas (WDPA), Cambridge, UK: UNEP-WCMC and IUCN. Available at: www.protectedplanet.net.",
		Checked:     true, Note: "only a yes/no and the area's name are stored; the polygons are never copied or shipped"}
	LocalRaster = Dataset{Name: "local raster", Licence: "as the file's provider states", Attribution: "a file in the area's geo folder"}
)

// Remote sources (variables so tests can point them at httptest servers).
var (
	WorldCoverURL = "https://esa-worldcover.s3.eu-central-1.amazonaws.com/v200/2021/map/ESA_WorldCover_10m_2021_v200_%s_Map.tif"
	ETOPOURL      = "https://www.ngdc.noaa.gov/mgg/global/relief/ETOPO2022/data/15s/15s_surface_elev_gtif/ETOPO_2022_v1_15s_%s_surface.tif"
	GHSLURL       = "https://jeodpp.jrc.ec.europa.eu/ftp/jrc-opendata/GHSL/GHS_POP_GLOBE_R2023A/GHS_POP_E2020_GLOBE_R2023A_54009_1000/V1-0/tiles/GHS_POP_E2020_GLOBE_R2023A_54009_1000_V1_0_R%d_C%d.zip"
)

func ns(v int, pos, neg string, width int) string {
	h := pos
	if v < 0 {
		h, v = neg, -v
	}
	return fmt.Sprintf("%s%0*d", h, width, v)
}

// WorldCoverTile is the 3°×3° tile holding a point, named by its lower-left corner ("N45W123" covers 45-48°N,
// 123-120°W).
func WorldCoverTile(lat, lon float64) string {
	la := int(math.Floor(lat/3)) * 3
	lo := int(math.Floor(lon/3)) * 3
	return ns(la, "N", "S", 2) + ns(lo, "E", "W", 3)
}

// ETOPOTile is the 15°×15° tile holding a point, named by its upper-left corner ("N45W120" covers 30-45°N,
// 120-105°W).
func ETOPOTile(lat, lon float64) string {
	la := int(math.Ceil(lat/15)) * 15
	lo := int(math.Floor(lon/15)) * 15
	if la > 90 {
		la = 90
	}
	return ns(la, "N", "S", 2) + ns(lo, "E", "W", 3)
}

// Mollweide is the World Mollweide projection (ESRI:54009, sphere of the WGS 84 semi-major axis) of a point, in
// metres.
func Mollweide(lat, lon float64) (x, y float64) {
	const R = 6378137.0
	phi, lam := lat*math.Pi/180, lon*math.Pi/180
	th := phi
	if math.Abs(math.Abs(phi)-math.Pi/2) > 1e-12 {
		for i := 0; i < 50; i++ { // Newton on 2θ + sin 2θ = π sin φ
			d := (2*th + math.Sin(2*th) - math.Pi*math.Sin(phi)) / (2 + 2*math.Cos(2*th))
			th -= d
			if math.Abs(d) < 1e-12 {
				break
			}
		}
	}
	return R * 2 * math.Sqrt2 / math.Pi * lam * math.Cos(th), R * math.Sqrt2 * math.Sin(th)
}

// GHSL's 1 km tiles: 1000 km squares from the grid's upper-left corner, rows and columns counted from 1.
var (
	GHSLOriginX = -18041000.0
	GHSLOriginY = 9000000.0
	GHSLTileM   = 1000000.0
)

// GHSLTile is the row and column of the tile holding a point.
func GHSLTile(lat, lon float64) (row, col int) {
	x, y := Mollweide(lat, lon)
	return int(math.Floor((GHSLOriginY-y)/GHSLTileM)) + 1, int(math.Floor((x-GHSLOriginX)/GHSLTileM)) + 1
}

// Rasters opens the rasters of a run: remote ones through the fetcher, local ones from the geo folder, each
// opened once.
type Rasters struct {
	F *Fetcher
	// Local is the folder of the user's own files: local/landcover, local/elevation, local/population
	// (GeoTIFFs in EPSG:4326, or 54009 for population) and local/wdpa (shapefiles)
	Local  string
	open   map[string]*geotiff.Image
	failed map[string]error
	locals map[string][]localRaster
}

type localRaster struct {
	path string
	im   *geotiff.Image
	f    *os.File
}

func (r *Rasters) image(key string, open func() (*geotiff.Image, error)) (*geotiff.Image, error) {
	if r.open == nil {
		r.open, r.failed = map[string]*geotiff.Image{}, map[string]error{}
	}
	if im, ok := r.open[key]; ok {
		return im, nil
	}
	if err, ok := r.failed[key]; ok {
		return nil, err
	}
	im, err := open()
	if err != nil {
		r.failed[key] = err
		return nil, err
	}
	r.open[key] = im
	return im, nil
}

// Close closes the local files.
func (r *Rasters) Close() {
	for _, ls := range r.locals {
		for _, l := range ls {
			l.f.Close()
		}
	}
}

// local is the user's raster of a kind that covers the point (in its own CRS: 4326 by lat/lon, 54009 by
// Mollweide), or nil.
func (r *Rasters) local(kind string, lat, lon float64) (*geotiff.Image, string) {
	if r.Local == "" {
		return nil, ""
	}
	if r.locals == nil {
		r.locals = map[string][]localRaster{}
	}
	ls, ok := r.locals[kind]
	if !ok {
		paths, _ := filepath.Glob(filepath.Join(r.Local, kind, "*.tif"))
		more, _ := filepath.Glob(filepath.Join(r.Local, kind, "*.tiff"))
		for _, p := range append(paths, more...) {
			f, err := os.Open(p)
			if err != nil {
				continue
			}
			im, err := geotiff.Open(f)
			if err != nil || !im.Georef {
				f.Close()
				continue
			}
			ls = append(ls, localRaster{p, im, f})
		}
		r.locals[kind] = ls
	}
	for _, l := range ls {
		x, y, ok := Coords(l.im, lat, lon)
		if !ok {
			continue
		}
		c, rw, err := l.im.ToPixel(x, y)
		if err == nil && l.im.Contains(int(math.Floor(c)), int(math.Floor(rw))) {
			return l.im, l.path
		}
	}
	return nil, ""
}

// Coords are a point's coordinates in a raster's model: longitude and latitude for a geographic raster, World
// Mollweide metres for a projected one in ESRI:54009 or in a user-defined projection (as GHSL's tiles declare
// theirs). ok is false for any other projection, which this reader can't convert to.
func Coords(im *geotiff.Image, lat, lon float64) (x, y float64, ok bool) {
	switch {
	case im.ModelType == 2 || (im.ModelType == 0 && (im.EPSG == 4326 || im.EPSG == 0)):
		return lon, lat, true
	case im.EPSG == 54009 || im.ModelType == 32767:
		x, y := Mollweide(lat, lon)
		return x, y, true
	}
	return 0, 0, false
}

// LandCover is the WorldCover image holding a point (local first).
func (r *Rasters) LandCover(ctx context.Context, lat, lon float64) (*geotiff.Image, Dataset, error) {
	if im, p := r.local("landcover", lat, lon); im != nil {
		d := LocalRaster
		d.Name, d.Version = "WorldCover (local file)", filepath.Base(p)
		d.Licence, d.Attribution, d.DOI = WorldCover.Licence, WorldCover.Attribution, WorldCover.DOI
		return im, d, nil
	}
	tile := WorldCoverTile(lat, lon)
	im, err := r.image("wc:"+tile, func() (*geotiff.Image, error) {
		return geotiff.Open(r.F.Remote(fmt.Sprintf(WorldCoverURL, tile)))
	})
	return im, WorldCover, err
}

// Elevation is the ETOPO image holding a point (local first).
func (r *Rasters) Elevation(ctx context.Context, lat, lon float64) (*geotiff.Image, Dataset, error) {
	if im, p := r.local("elevation", lat, lon); im != nil {
		d := LocalRaster
		d.Name, d.Version = "elevation (local file)", filepath.Base(p)
		return im, d, nil
	}
	tile := ETOPOTile(lat, lon)
	im, err := r.image("etopo:"+tile, func() (*geotiff.Image, error) {
		return geotiff.Open(r.F.Remote(fmt.Sprintf(ETOPOURL, tile)))
	})
	return im, ETOPO, err
}

// Population is the GHSL tile holding a point (local first). The tile is a zip on the server: it is downloaded
// once (a few MB), its GeoTIFF kept in TileDir and the zip dropped.
func (r *Rasters) Population(ctx context.Context, lat, lon float64) (*geotiff.Image, Dataset, error) {
	if im, p := r.local("population", lat, lon); im != nil {
		d := LocalRaster
		d.Name, d.Version = "population (local file)", filepath.Base(p)
		return im, d, nil
	}
	row, col := GHSLTile(lat, lon)
	k := fmt.Sprintf("ghsl:R%d_C%d", row, col)
	im, err := r.image(k, func() (*geotiff.Image, error) {
		if r.F.Dir == "" {
			return nil, errors.New("GHSL tiles need a cache folder")
		}
		// the tile's GeoTIFF sits in the fetcher's cache folder, so the cache bound counts it and evicts it
		path := filepath.Join(r.F.Dir, fmt.Sprintf("ghsl-R%d_C%d.tif", row, col))
		if _, err := os.Stat(path + ".404"); err == nil {
			return nil, ErrNotFound
		}
		if _, err := os.Stat(path); err != nil {
			if r.F.Offline {
				return nil, fmt.Errorf("offline: no GHSL tile R%d_C%d", row, col)
			}
			_, z, err := r.F.do(ctx, fmt.Sprintf(GHSLURL, row, col), nil, 64<<20)
			if errors.Is(err, ErrNotFound) { // a tile of open sea: none on the server
				os.MkdirAll(r.F.Dir, 0o755)
				os.WriteFile(path+".404", nil, 0o644)
				return nil, err
			}
			if err != nil {
				return nil, err
			}
			if err := extractTIF(z, path, r.F); err != nil {
				return nil, err
			}
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		now := time.Now()
		os.Chtimes(path, now, now)
		return geotiff.Open(bytes.NewReader(b))
	})
	return im, GHSL, err
}

func extractTIF(z []byte, path string, f *Fetcher) error {
	zr, err := zip.NewReader(bytes.NewReader(z), int64(len(z)))
	if err != nil {
		return fmt.Errorf("GHSL tile: %w", err)
	}
	for _, m := range zr.File {
		if !strings.HasSuffix(strings.ToLower(m.Name), ".tif") {
			continue
		}
		if m.UncompressedSize64 > 256<<20 {
			return fmt.Errorf("GHSL tile: %s is %d MB", m.Name, m.UncompressedSize64>>20)
		}
		if err := f.CheckFree(filepath.Dir(path), int64(m.UncompressedSize64)); err != nil {
			return err
		}
		rc, err := m.Open()
		if err != nil {
			return err
		}
		b, err := io.ReadAll(io.LimitReader(rc, 256<<20))
		rc.Close()
		if err != nil {
			return err
		}
		tmp := path + ".part"
		if err := os.WriteFile(tmp, b, 0o644); err != nil {
			os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, path); err != nil {
			return err
		}
		return f.Evict()
	}
	return errors.New("GHSL tile: no GeoTIFF in the zip")
}
