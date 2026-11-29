package clijobs

// knownanimals (the creatures module, phase 2): the known-animal check for reports that have a place and no check
// yet. For each report: the creature categories (from its linked register creatures, else from how it names its
// animal), the look-alike table's rows for them (internal/creatures/lookalikes.json), GBIF's occurrence records
// of those taxa near the place, in the report's month ±1 and in any month, in rings of 5, 15 and R km (2R for
// wide-ranging animals), the datasets and licences behind the counts, the GBIF citation, and the light at the
// report's time from the ephemeris (context only: the area has no sky module). Stored in report_checks and
// report_candidates; a list of possibilities, never a verdict.
//
// GBIF is asked through a disk cache (<workspace>/cache/gbif, bounded) with a pause of a second between
// requests and the User-Agent "dixie-flatline/0.1 (personal research tool)"; --offline uses the cache only.
// IUCN range maps are not fetched or shipped: with --iucn DIR (or <workspace>/geo/local/iucn) the candidates are
// marked in or out of the ranges in the user's own shapefiles.

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"dixie/internal/creatures"
	"dixie/internal/gbif"
	"dixie/internal/geo"
	"dixie/internal/sky"
)

// gbifPause is the pause between two GBIF requests (tests shorten it).
var gbifPause = time.Second

func init() {
	register(&Command{
		Name: "knownanimals",
		Opts: []Opt{Int("--sighting", nil), Int("--limit", 50), Bool("--redo"), Float("--radius", 50), Bool("--offline"),
			Int("--cache-mb", 100), Str("--iucn", nil)},
		Run: runKnownAnimals,
	})
}

type kaReport struct {
	id                  int64
	lat, lon            float64
	date, tod, creature *string
	summary             string
	categories          []string
}

func runKnownAnimals(ctx context.Context, env *Env, a Args) (any, error) {
	cond := []string{"s.lat IS NOT NULL", "s.lon IS NOT NULL", "s.review IS DISTINCT FROM 'dropped'"}
	var args []any
	if p := a.IntPtr("sighting"); p != nil {
		args = append(args, *p)
		cond = append(cond, "s.id = $1")
	} else if !a.Bool("redo") {
		cond = append(cond, "NOT EXISTS (SELECT 1 FROM report_checks rc WHERE rc.sighting_id = s.id)")
	}
	limit := a.Int("limit")
	if limit <= 0 {
		limit = 50
	}
	var waiting int64
	if err := env.Pool.QueryRow(ctx, "SELECT count(*) FROM sightings s WHERE "+strings.Join(cond, " AND "), args...).Scan(&waiting); err != nil {
		return nil, err
	}
	var noPlace int64
	env.Pool.QueryRow(ctx, `SELECT count(*) FROM sightings s WHERE (s.lat IS NULL OR s.lon IS NULL) AND s.review IS DISTINCT FROM 'dropped'
		AND EXISTS (SELECT 1 FROM creature_reports cr WHERE cr.sighting_id = s.id)`).Scan(&noPlace)
	rows, err := env.Pool.Query(ctx, `SELECT s.id, s.lat::float8, s.lon::float8, s.date, s.time_of_day, cr.creature, s.summary,
		coalesce((SELECT array_agg(DISTINCT c.category) FROM creature_sightings cs JOIN creatures c ON c.id = cs.creature_id
		          WHERE cs.sighting_id = s.id), '{}')
		FROM sightings s LEFT JOIN creature_reports cr ON cr.sighting_id = s.id WHERE `+strings.Join(cond, " AND ")+
		` ORDER BY s.id LIMIT `+strconv.Itoa(limit), args...)
	if err != nil {
		return nil, err
	}
	var todo []kaReport
	for rows.Next() {
		var r kaReport
		if err := rows.Scan(&r.id, &r.lat, &r.lon, &r.date, &r.tod, &r.creature, &r.summary, &r.categories); err != nil {
			rows.Close()
			return nil, err
		}
		todo = append(todo, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(todo) == 0 {
		env.Sayf("no report to check (reports without a place: %d; geocode them first)", noPlace)
		return map[string]any{"checked": 0, "waiting": 0, "no_place": noPlace}, nil
	}
	f := geo.NewFetcher(filepath.Join(env.Workspace, "cache", "gbif"))
	f.MaxBytes = int64(max(10, a.Int("cache_mb"))) << 20
	f.Offline = a.Bool("offline")
	f.Interval = gbifPause
	if env.HTTP != nil && env.HTTP.Transport != nil {
		f.HTTP.Transport = env.HTTP.Transport
	}
	client := &gbif.Client{F: f}
	tbl := creatures.LookAlikes()
	iucnDir := filepath.Join(env.Workspace, "geo", "local", "iucn")
	if a.Has("iucn") {
		iucnDir = a.Str("iucn")
	}
	radius := a.Float("radius")
	if radius <= 0 {
		radius = 50
	}
	env.Sayf("checking %d report(s) against the look-alike table (version %d) and GBIF records within %g km", len(todo), tbl.Version, radius)
	var done, failed, nocat, candidates int
	for _, r := range todo {
		if env.Stopped() {
			env.Say("stopped")
			break
		}
		cats := r.categories
		if len(cats) == 0 {
			if c := creatures.CategoryOf(strp(r.creature) + " " + r.summary); c != "" {
				cats = []string{c}
			}
		}
		lat, lon := r.lat, r.lon
		chk := &creatures.ReportCheck{SightingID: r.id, Categories: cats, Lat: &lat, Lon: &lon, Months: creatures.Months(strp(r.date)),
			RadiusKM: &radius, TableVersion: &tbl.Version}
		chk.Light = reportLight(strp(r.date), r.tod, lat, lon)
		if len(cats) == 0 {
			chk.Status = "no category"
			nocat++
			if err := creatures.SaveCheck(ctx, env.Pool, chk); err != nil {
				return nil, err
			}
			env.Sayf("#%d: no category (link it to a register creature, or name the animal); light: %s", r.id, chk.Light.Summary)
			continue
		}
		res, err := creatures.Check(ctx, client, tbl, creatures.CheckInput{SightingID: r.id, Lat: lat, Lon: lon, Categories: cats,
			Months: chk.Months, RadiusKM: radius}, time.Now())
		if err != nil {
			failed++
			msg := Trunc(err.Error(), 300)
			chk.Status, chk.Error = "error", &msg
			if err := creatures.SaveCheck(ctx, env.Pool, chk); err != nil {
				return nil, err
			}
			env.Sayf("#%d: %s", r.id, msg)
			continue
		}
		chk.Status, chk.Candidates, chk.Datasets, chk.Licences = "done", res.Candidates, res.Datasets, res.Licences
		if res.Citation != "" {
			chk.Citation = &res.Citation
		}
		if err := markRanges(iucnDir, lat, lon, chk.Candidates); err != nil {
			env.Sayf("IUCN ranges: %v", err)
		}
		if err := creatures.SaveCheck(ctx, env.Pool, chk); err != nil {
			return nil, err
		}
		done++
		candidates += len(res.Candidates)
		var top []string
		for i, c := range res.Candidates {
			if i == 3 {
				break
			}
			n := c.Name
			if c.Common != "" {
				n = c.Common
			}
			top = append(top, n)
		}
		env.Sayf("#%d (%s): %d possible misidentification(s); first: %s", r.id, strings.Join(cats, ", "), len(res.Candidates),
			strings.Join(top, "; "))
	}
	env.Sayf("%d report(s) checked, %d candidate(s); %d without a category, %d failed; %d GBIF request(s), cache %d KB",
		done, candidates, nocat, failed, f.Requests(), f.CacheSize()>>10)
	return map[string]any{"checked": done, "candidates": candidates, "no_category": nocat, "failed": failed,
		"waiting": waiting - int64(len(todo)), "no_place": noPlace, "requests": f.Requests()}, nil
}

// markRanges sets in_range on the GBIF candidates from the user's IUCN range shapefiles (field SCI_NAME or
// BINOMIAL), when there are any.
func markRanges(dir string, lat, lon float64, cands []creatures.Candidate) error {
	files, _ := filepath.Glob(filepath.Join(dir, "*.shp"))
	if len(files) == 0 {
		return nil
	}
	want := map[string][]int{}
	for i, c := range cands {
		if c.Basis == "gbif" {
			want[strings.ToLower(c.Name)] = append(want[strings.ToLower(c.Name)], i)
			no := false
			cands[i].InRange = &no
		}
	}
	for _, p := range files {
		s, err := geo.OpenShapefile(p)
		if err != nil {
			return err
		}
		err = s.Containing([]geo.Point{{Lon: lon, Lat: lat}}, func(rec, _ int) bool {
			at, _ := s.Attrs(rec)
			name := at["SCI_NAME"]
			if name == "" {
				name = at["BINOMIAL"]
			}
			for _, i := range want[strings.ToLower(name)] {
				yes := true
				cands[i].InRange = &yes
			}
			return true
		})
		s.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// reportLight is the sun and moon at the report's time and place, from the ephemeris (de421, the sky module's
// file, used here only if it is already on this machine) and the time zone polygons (likewise; else the
// nautical offset from the longitude). Context for the reader, never a verdict.
func reportLight(date string, tod *string, lat, lon float64) *creatures.Light {
	day, err := time.Parse("2006-01-02", strings.TrimSpace(headN(date, 10)))
	if err != nil {
		return &creatures.Light{Basis: "no full date", Summary: "no light context: the report has no full date"}
	}
	if _, err := os.Stat(filepath.Join(skyDataDir(), "de421.bsp")); err != nil {
		return &creatures.Light{Basis: "no ephemeris", Summary: "no light context: the ephemeris (de421.bsp) is not on this machine"}
	}
	s, err := skyData()
	if err != nil {
		return &creatures.Light{Basis: "ephemeris error", Summary: "no light context: " + Trunc(err.Error(), 120)}
	}
	tr := parseTime(tod)
	zone, toUTCf := lightZone(tr.offset, lat, lon)
	l := &creatures.Light{Basis: tr.basis, Zone: zone}
	moonAt := func(utc time.Time) (float64, int, float64, error) {
		t := s.TS.FromTime(utc)
		here, err := s.Here(t, sky.NewTopos(lat, lon))
		if err != nil {
			return 0, 0, 0, err
		}
		sun, err := s.SunAlt(here)
		if err != nil {
			return 0, 0, 0, err
		}
		alt, _, err := s.MoonAltAz(here)
		if err != nil {
			return 0, 0, 0, err
		}
		moon, _ := s.Body("moon")
		lit, err := s.FractionIlluminated(moon, t)
		if err != nil {
			return 0, 0, 0, err
		}
		return alt, int(math.Round(100 * lit)), sun, nil
	}
	if tr.hours != nil {
		utc := toUTCf(localWall(day, *tr.hours))
		alt, lit, sun, err := moonAt(utc)
		if err != nil {
			l.Summary = "no light context: " + Trunc(err.Error(), 120)
			return l
		}
		sa, ma := pyRound(sun, 1), pyRound(alt, 1)
		l.UTC, l.SunAlt, l.MoonAlt, l.MoonLit = utc.Format("2006-01-02T15:04Z"), &sa, &ma, &lit
		switch {
		case sun > 0:
			l.Light = "day"
		case sun > -6:
			l.Light = "civil twilight"
		case sun > -12:
			l.Light = "nautical twilight"
		case sun > -18:
			l.Light = "astronomical twilight"
		default:
			l.Light = "night"
		}
		moon := "the moon below the horizon"
		if alt > 0 {
			moon = fmt.Sprintf("the moon %d%% lit, %.0f° up", lit, alt)
		}
		l.Summary = fmt.Sprintf("%s (sun %.1f°), %s, at %s local (%s; %s)", l.Light, sa, moon, fmtH(*tr.hours), zone, tr.basis)
		return l
	}
	// no clock time: the day's sunrise and sunset, and the moon that night
	start, end := toUTCf(day), toUTCf(day.AddDate(0, 0, 1))
	times, ups, err := s.SunriseSunset(s.TS.FromTime(start), s.TS.FromTime(end), sky.NewTopos(lat, lon))
	if err == nil {
		for i, t := range times {
			local := t.UTCTime().Sub(start)
			hh := fmtH(local.Hours())
			if ups[i] {
				l.Sunrise = hh
			} else {
				l.Sunset = hh
			}
		}
	}
	_, lit, _, err := moonAt(toUTCf(localWall(day, 22)))
	if err != nil {
		l.Summary = "no light context: " + Trunc(err.Error(), 120)
		return l
	}
	l.MoonLit = &lit
	sun := ""
	if l.Sunrise != "" || l.Sunset != "" {
		sun = fmt.Sprintf("sunrise %s, sunset %s local (%s); ", orDash(l.Sunrise), orDash(l.Sunset), zone)
	}
	l.Summary = fmt.Sprintf("time not stated: %sthe moon %d%% lit that night", sun, lit)
	return l
}

func orDash(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func headN(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// lightZone is the zone of a report's local times: the offset the text gives, else the IANA zone at the place
// (only if the time-zone file is already here: nothing is downloaded for this), else the nautical offset.
func lightZone(offset *int, lat, lon float64) (string, func(time.Time) time.Time) {
	if offset != nil {
		o := *offset
		return fmt.Sprintf("UTC%+d", o), func(w time.Time) time.Time { return w.Add(-time.Duration(o) * time.Hour) }
	}
	if _, err := os.Stat(filepath.Join(skyDataDir(), "tz-"+sky.TZRelease+".bin")); err == nil {
		if name, err := tzName(lat, lon); err == nil && name != "" {
			return name, func(w time.Time) time.Time {
				u, err := zoneUTC(name, w)
				if err != nil {
					return w
				}
				return u
			}
		}
	}
	o := int(math.RoundToEven(lon / 15))
	return fmt.Sprintf("nautical UTC%+d", o), func(w time.Time) time.Time { return w.Add(-time.Duration(o) * time.Hour) }
}
