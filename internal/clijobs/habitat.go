package clijobs

// habitat (the creatures module, phase 2): the habitat at each report's point that has none yet: land cover,
// distance to open water and the tree cover around it (ESA WorldCover, CC BY 4.0), elevation (ETOPO 2022), people
// per km² (GHSL GHS-POP 2020, CC BY 4.0), and whether the point is in a protected area (only from the user's own
// WDPA shapefiles in <geo>/local/wdpa: never fetched, never shipped). The user's own GeoTIFFs in
// <geo>/local/{landcover,elevation,population} are used first; otherwise only the blocks of the remote rasters
// that hold report points are read (HTTP range requests, 64 KB at a time) into a bounded cache, after a free disk
// check. <geo> is <workspace>/geo (--geo-dir).

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"dixie/internal/creatures"
	"dixie/internal/geo"
)

// habitatPause is the pause between two range requests to one host (tests shorten it).
var habitatPause = 250 * time.Millisecond

func init() {
	register(&Command{
		Name: "habitat",
		Opts: []Opt{Int("--sighting", nil), Int("--limit", 50), Bool("--redo"), Bool("--offline"), Int("--cache-mb", 300),
			Int("--min-free-mb", 1024), Float("--water-km", 3), Str("--geo-dir", nil)},
		Run: runHabitat,
	})
}

func runHabitat(ctx context.Context, env *Env, a Args) (any, error) {
	cond := []string{"s.lat IS NOT NULL", "s.lon IS NOT NULL", "s.review IS DISTINCT FROM 'dropped'"}
	var args []any
	if p := a.IntPtr("sighting"); p != nil {
		args = append(args, *p)
		cond = append(cond, "s.id = $1")
	} else if !a.Bool("redo") {
		cond = append(cond, "NOT EXISTS (SELECT 1 FROM report_habitat rh WHERE rh.sighting_id = s.id)")
	}
	limit := a.Int("limit")
	if limit <= 0 {
		limit = 50
	}
	rows, err := env.Pool.Query(ctx, "SELECT s.id, s.lat::float8, s.lon::float8 FROM sightings s WHERE "+strings.Join(cond, " AND ")+
		" ORDER BY s.id LIMIT "+strconv.Itoa(limit), args...)
	if err != nil {
		return nil, err
	}
	type pt struct {
		id       int64
		lat, lon float64
	}
	var todo []pt
	for rows.Next() {
		var p pt
		if err := rows.Scan(&p.id, &p.lat, &p.lon); err != nil {
			rows.Close()
			return nil, err
		}
		todo = append(todo, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(todo) == 0 {
		env.Say("no report to sample (each needs a place; geocode first)")
		return map[string]any{"sampled": 0}, nil
	}
	dir := filepath.Join(env.Workspace, "geo")
	if a.Has("geo_dir") {
		dir = a.Str("geo_dir")
	}
	f := geo.NewFetcher(filepath.Join(dir, "cache"))
	f.MaxBytes = int64(max(20, a.Int("cache_mb"))) << 20
	f.MinFree = int64(max(100, a.Int("min_free_mb"))) << 20
	f.Interval = habitatPause
	f.Offline = a.Bool("offline")
	if env.HTTP != nil && env.HTTP.Transport != nil {
		f.HTTP.Transport = env.HTTP.Transport
	}
	if !f.Offline {
		if err := f.CheckFree(f.Dir, 50<<20); err != nil {
			return nil, err
		}
	}
	r := &geo.Rasters{F: f, Local: filepath.Join(dir, "local")}
	defer r.Close()
	env.Sayf("sampling the habitat of %d report(s) (geo folder %s)", len(todo), dir)
	var hs []*geo.Habitat
	for _, p := range todo {
		if env.Stopped() {
			env.Say("stopped")
			break
		}
		hs = append(hs, geo.Sample(ctx, r, p.lat, p.lon, geo.Options{WaterMaxKM: a.Float("water_km")}))
	}
	if err := geo.Protected(r.Local, hs); err != nil {
		env.Sayf("protected areas: %v", err)
	}
	fields := 0
	for i, h := range hs {
		row := &creatures.HabitatRow{SightingID: todo[i].id, Lat: h.Lat, Lon: h.Lon, WaterKM: h.WaterKM, WaterMaxKM: h.WaterMaxKM,
			LandCover: h.LandCover, LandCoverCode: h.LandCoverCode, TreeShare: h.TreeShare, ElevationM: h.ElevationM,
			PopulationKM2: h.PopulationKM, Protected: h.Protected, Notes: h.Notes, Sources: map[string]creatures.HabitatSource{}}
		if h.TreeShare != nil {
			tr := h.TreeRadiusM
			row.TreeRadiusM = &tr
		}
		if h.ProtectedAs != "" {
			n := h.ProtectedAs
			row.ProtectedName = &n
		}
		for k, d := range h.Sources {
			row.Sources[k] = creatures.HabitatSource{Name: d.Name, Version: d.Version, Licence: d.Licence, Attribution: d.Attribution,
				DOI: d.DOI, Checked: d.Checked, Note: d.Note}
		}
		if err := creatures.SaveHabitat(ctx, env.Pool, row); err != nil {
			return nil, err
		}
		var got []string
		add := func(ok bool, s string) {
			if ok {
				got = append(got, s)
				fields++
			}
		}
		add(h.LandCover != nil, "land cover "+strp(h.LandCover))
		add(h.WaterMaxKM != nil, "water")
		add(h.ElevationM != nil, "elevation")
		add(h.PopulationKM != nil, "population")
		add(h.Protected != nil, "protected area")
		line := "#" + strconv.FormatInt(todo[i].id, 10) + ": " + strings.Join(got, ", ")
		if len(got) == 0 {
			line += "nothing"
		}
		if len(h.Notes) > 0 {
			line += " (" + Trunc(strings.Join(h.Notes, "; "), 200) + ")"
		}
		env.Say(line)
	}
	env.Sayf("%d report(s) sampled, %d field(s) found; %d request(s), %d KB fetched, cache %d KB", len(hs), fields, f.Requests(),
		f.Bytes()>>10, f.CacheSize()>>10)
	return map[string]any{"sampled": len(hs), "fields": fields, "requests": f.Requests(), "fetched_bytes": f.Bytes()}, nil
}
