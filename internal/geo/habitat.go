package geo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// LandCoverClasses are ESA WorldCover's classes.
var LandCoverClasses = map[int]string{10: "tree cover", 20: "shrubland", 30: "grassland", 40: "cropland", 50: "built-up",
	60: "bare or sparse vegetation", 70: "snow and ice", 80: "permanent water", 90: "herbaceous wetland", 95: "mangroves",
	100: "moss and lichen"}

// Habitat is what one report point gets. A nil field was not found (no data there, or its source is missing);
// Notes say why.
type Habitat struct {
	Lat, Lon float64
	// WaterKM is the distance to the nearest WorldCover "permanent water" pixel, searched up to WaterMaxKM
	WaterKM, WaterMaxKM *float64
	LandCover           *string
	LandCoverCode       *int
	// TreeShare is the share of tree cover (and mangroves) within TreeRadiusM of the point
	TreeShare    *float64
	TreeRadiusM  float64
	ElevationM   *float64
	PopulationKM *float64 // people per km² (GHSL's 1 km cell)
	Protected    *bool
	ProtectedAs  string // the protected area's name and designation
	Sources      map[string]Dataset
	Notes        []string
}

// Options for sampling.
type Options struct {
	WaterMaxKM  float64 // default 3
	TreeRadiusM float64 // default 500
}

func fp(v float64) *float64 { return &v }

// Sample fills a point's habitat from the rasters (land cover, water, trees, elevation, population). Protected
// areas are a separate pass over all points (Protected), as the shapefile is streamed once.
func Sample(ctx context.Context, r *Rasters, lat, lon float64, o Options) *Habitat {
	if o.WaterMaxKM <= 0 {
		o.WaterMaxKM = 3
	}
	if o.TreeRadiusM <= 0 {
		o.TreeRadiusM = 500
	}
	h := &Habitat{Lat: lat, Lon: lon, Sources: map[string]Dataset{}, TreeRadiusM: o.TreeRadiusM}
	note := func(format string, a ...any) { h.Notes = append(h.Notes, fmt.Sprintf(format, a...)) }
	if im, ds, err := r.LandCover(ctx, lat, lon); err != nil {
		note("land cover: %s", short(err))
	} else {
		h.Sources["land_cover"] = ds
		c, rw, _ := im.ToPixel(lon, lat)
		col, row := int(math.Floor(c)), int(math.Floor(rw))
		if v, ok, err := im.At(col, row); err != nil {
			note("land cover: %s", short(err))
		} else if ok {
			code := int(v)
			h.LandCoverCode = &code
			if name, known := LandCoverClasses[code]; known {
				h.LandCover = &name
			} else {
				s := fmt.Sprintf("class %d", code)
				h.LandCover = &s
			}
			// one pass over the window: the nearest water pixel and the tree share around the point
			mPerRow := math.Abs(im.E) * 111320
			mPerCol := math.Abs(im.A) * 111320 * math.Cos(lat*math.Pi/180)
			if im.EPSG == 54009 || (im.ModelType == 1) { // a projected local file: metres already
				mPerRow, mPerCol = math.Abs(im.E), math.Abs(im.A)
			}
			if mPerRow > 0 && mPerCol > 0 {
				maxM := o.WaterMaxKM * 1000
				dr, dc := int(maxM/mPerRow)+1, int(maxM/mPerCol)+1
				best := math.Inf(1)
				trees, all := 0, 0
				clipped := false
				for y := row - dr; y <= row+dr; y++ {
					for x := col - dc; x <= col+dc; x++ {
						if !im.Contains(x, y) {
							clipped = true
							continue
						}
						dy, dx := float64(y-row)*mPerRow, float64(x-col)*mPerCol
						d := math.Hypot(dx, dy)
						if d > maxM {
							continue
						}
						v, ok, err := im.At(x, y)
						if err != nil {
							note("land cover window: %s", short(err))
							y = row + dr + 1
							break
						}
						if !ok {
							continue
						}
						if int(v) == 80 && d < best {
							best = d
						}
						if d <= o.TreeRadiusM {
							all++
							if int(v) == 10 || int(v) == 95 {
								trees++
							}
						}
					}
				}
				h.WaterMaxKM = fp(o.WaterMaxKM)
				h.Sources["water"] = ds
				if !math.IsInf(best, 1) {
					h.WaterKM = fp(math.Round(best) / 1000)
				}
				if all > 0 {
					h.TreeShare = fp(math.Round(1000*float64(trees)/float64(all)) / 1000)
					h.Sources["tree_cover"] = ds
				}
				if clipped {
					note("the search window reached the edge of the land-cover tile; water beyond it was not looked for")
				}
			}
		}
	}
	if im, ds, err := r.Elevation(ctx, lat, lon); err != nil {
		note("elevation: %s", short(err))
	} else if v, ok, err := im.Sample(lon, lat); err != nil {
		note("elevation: %s", short(err))
	} else if ok {
		h.ElevationM = fp(math.Round(v))
		h.Sources["elevation"] = ds
	}
	if im, ds, err := r.Population(ctx, lat, lon); errors.Is(err, ErrNotFound) {
		note("population: no GHSL tile there (open sea)")
	} else if err != nil {
		note("population: %s", short(err))
	} else {
		x, y, known := Coords(im, lat, lon)
		if !known {
			note("population: the raster's projection is not one this reader converts to")
		} else if v, ok, err := im.Sample(x, y); err != nil {
			note("population: %s", short(err))
		} else {
			if !ok || v < 0 {
				v = 0
			}
			h.PopulationKM = fp(math.Round(v*10) / 10)
			h.Sources["population"] = ds
		}
	}
	return h
}

func short(err error) string {
	s := err.Error()
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

var wdpaVersion = regexp.MustCompile(`(?i)WDPA_(?:WDOECM_)?([A-Z][a-z]{2})(\d{4})`)

// WDPAFiles are the user's protected-area shapefiles in local/wdpa (polygon files; WDPA comes in parts).
func WDPAFiles(local string) []string {
	if local == "" {
		return nil
	}
	var out []string
	filepath.WalkDir(filepath.Join(local, "wdpa"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(strings.ToLower(p), ".shp") &&
			!strings.Contains(strings.ToLower(filepath.Base(p)), "point") {
			out = append(out, p)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// Protected marks each habitat inside a protected area of the user's WDPA files (the first one found, by
// name and designation). Without the files it does nothing.
func Protected(local string, hs []*Habitat) error {
	files := WDPAFiles(local)
	if len(files) == 0 || len(hs) == 0 {
		return nil
	}
	pts := make([]Point, len(hs))
	for i, h := range hs {
		pts[i] = Point{h.Lon, h.Lat}
		no := false
		h.Protected = &no
	}
	for _, f := range files {
		s, err := OpenShapefile(f)
		if err != nil {
			return err
		}
		ds := WDPA
		ds.Version = filepath.Base(f)
		if m := wdpaVersion.FindStringSubmatch(filepath.Base(f)); m != nil {
			ds.Version = m[1] + " " + m[2]
		}
		ds.Attribution = strings.ReplaceAll(ds.Attribution, "{version}", ds.Version)
		err = s.Containing(pts, func(rec, pt int) bool {
			h := hs[pt]
			h.Sources["protected"] = ds
			if *h.Protected {
				return true
			}
			yes := true
			h.Protected = &yes
			a, _ := s.Attrs(rec)
			name := a["NAME"]
			if d := a["DESIG_ENG"]; d != "" {
				name += " (" + d + ")"
			}
			h.ProtectedAs = strings.TrimSpace(name)
			return true
		})
		s.Close()
		if err != nil {
			return err
		}
	}
	for _, h := range hs {
		if _, ok := h.Sources["protected"]; !ok {
			ds := WDPA
			ds.Version = strings.TrimSuffix(filepath.Base(files[0]), ".shp")
			if m := wdpaVersion.FindStringSubmatch(filepath.Base(files[0])); m != nil {
				ds.Version = m[1] + " " + m[2]
			}
			ds.Attribution = strings.ReplaceAll(ds.Attribution, "{version}", ds.Version)
			h.Sources["protected"] = ds
		}
	}
	return nil
}
