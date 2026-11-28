package sky

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"dixie/internal/config"
)

// The astronomy against skyfield itself: the same times and places through skyfield (a Python subprocess with
// the checkout's venv; no database, no .env) and through this package. Skipped without the venv or de421.bsp.

const pyReference = `
import json, sys, math
from datetime import datetime
from pathlib import Path
from skyfield.api import Loader, Star, wgs84
from skyfield import almanac
from skyfield.magnitudelib import planetary_magnitude
load = Loader(sys.argv[1], verbose=False)
ts, eph = load.timescale(), load("de421.bsp")
PLANETS = [("Venus", "venus"), ("Jupiter", "jupiter barycenter"), ("Mars", "mars"), ("Saturn", "saturn barycenter"), ("Mercury", "mercury")]
STARS = [("Sirius", 6.7525, -16.7161), ("Canopus", 6.3992, -52.6957), ("Arcturus", 14.2610, 19.1824),
         ("Alpha Centauri", 14.6600, -60.8340), ("Vega", 18.6156, 38.7837), ("Capella", 5.2782, 45.9980)]
for line in sys.stdin:
    q = json.loads(line)
    t = ts.from_datetime(datetime.fromisoformat(q["utc"]))
    h = (eph["earth"] + wgs84.latlon(q["lat"], q["lon"])).at(t)
    out = {"tt": t.tt, "dt": float(t.delta_t), "gast": float(t.gast)}
    for label, key in [("Sun", "sun"), ("Moon", "moon")] + PLANETS:
        alt, az, _ = h.observe(eph[key]).apparent().altaz()
        mag = None
        if key not in ("sun", "moon"):
            try:
                mag = float(planetary_magnitude(eph["earth"].at(t).observe(eph[key])))
            except Exception:
                pass
        out[label] = [alt.degrees, az.degrees, None if mag is None or math.isnan(mag) else mag]
    out["lit"] = float(almanac.fraction_illuminated(eph, "moon", t))
    for label, ra, dec in STARS:
        alt, az, _ = h.observe(Star(ra_hours=ra, dec_degrees=dec)).apparent().altaz()
        out[label] = [alt.degrees, az.degrees, None]
    if q.get("rise") and q["rise"][0]:
        t0 = ts.from_datetime(datetime.fromisoformat(q["rise"][0]))
        t1 = ts.from_datetime(datetime.fromisoformat(q["rise"][1]))
        times, ups = almanac.find_discrete(t0, t1, almanac.sunrise_sunset(eph, wgs84.latlon(q["lat"], q["lon"])))
        out["rise"] = [[x.utc_datetime().isoformat(), bool(u)] for x, u in zip(times, ups)]
    print(json.dumps(out), flush=True)
`

var refStars = []struct {
	name    string
	ra, dec float64
}{{"Sirius", 6.7525, -16.7161}, {"Canopus", 6.3992, -52.6957}, {"Arcturus", 14.2610, 19.1824},
	{"Alpha Centauri", 14.6600, -60.8340}, {"Vega", 18.6156, 38.7837}, {"Capella", 5.2782, 45.9980}}

var refPlanets = [][2]string{{"Sun", "sun"}, {"Moon", "moon"}, {"Venus", "venus"}, {"Jupiter", "jupiter barycenter"},
	{"Mars", "mars"}, {"Saturn", "saturn barycenter"}, {"Mercury", "mercury"}}

type query struct {
	UTC  string    `json:"utc"`
	Lat  float64   `json:"lat"`
	Lon  float64   `json:"lon"`
	Rise [2]string `json:"rise,omitempty"`
}

func skyDir() string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".cache", "dixie", "sky")
}

func venv(t *testing.T) string {
	py := filepath.Join(config.FindRepo(), ".venv", "bin", "python")
	if _, err := os.Stat(py); err != nil {
		t.Skip("no .venv")
	}
	if _, err := os.Stat(filepath.Join(skyDir(), "de421.bsp")); err != nil {
		t.Skip("no de421.bsp")
	}
	return py
}

func angDiff(a, b float64) float64 {
	d := math.Mod(math.Abs(a-b), 360)
	if d > 180 {
		d = 360 - d
	}
	return d
}

func TestAgainstSkyfield(t *testing.T) {
	py := venv(t)
	s, err := Load(context.Background(), skyDir())
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(42))
	var qs []query
	n := 400
	if testing.Short() {
		n = 40
	}
	start := time.Date(1900, 1, 2, 0, 0, 0, 0, time.UTC)
	span := time.Date(2052, 12, 30, 0, 0, 0, 0, time.UTC).Sub(start)
	for i := 0; i < n; i++ {
		u := start.Add(time.Duration(rng.Int63n(int64(span)))).Truncate(time.Microsecond)
		lat := math.Asin(2*rng.Float64()-1) * rad2deg
		if i%10 == 0 {
			lat = 60 + 30*rng.Float64()
			if i%20 == 0 {
				lat = -lat
			}
		}
		q := query{UTC: u.Format("2006-01-02T15:04:05.999999-07:00"), Lat: lat, Lon: 360*rng.Float64() - 180}
		if i%4 == 0 {
			d := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
			q.Rise = [2]string{d.Format(time.RFC3339), d.Add(24 * time.Hour).Format(time.RFC3339)}
		}
		qs = append(qs, q)
	}
	var in bytes.Buffer
	for _, q := range qs {
		b, _ := json.Marshal(q)
		in.Write(b)
		in.WriteByte('\n')
	}
	cmd := exec.Command(py, "-I", "-c", pyReference, skyDir())
	cmd.Stdin = &in
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("python: %v\n%s", err, errb.String())
	}
	sc := bufio.NewScanner(&out)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var maxAlt, maxAz, maxMag, maxLit, maxDT, maxRise float64
	worst := ""
	i := 0
	for sc.Scan() {
		var ref map[string]any
		if err := json.Unmarshal(sc.Bytes(), &ref); err != nil {
			t.Fatal(err)
		}
		q := qs[i]
		i++
		u, _ := time.Parse(time.RFC3339Nano, q.UTC)
		tm := s.TS.FromTime(u)
		if d := math.Abs(tm.DeltaT() - ref["dt"].(float64)); d > maxDT {
			maxDT = d
		}
		tp := NewTopos(q.Lat, q.Lon)
		here, err := s.Here(tm, tp)
		if err != nil {
			t.Fatal(err)
		}
		check := func(label string, alt, az float64, mag *float64) {
			r := ref[label].([]any)
			da := math.Abs(alt - r[0].(float64))
			dz := angDiff(az, r[1].(float64)) * math.Cos(alt*deg2rad) // on the sky
			if da > maxAlt {
				maxAlt, worst = da, fmt.Sprintf("%s alt at %s %.3f,%.3f", label, q.UTC, q.Lat, q.Lon)
			}
			if dz > maxAz {
				maxAz = dz
			}
			if mag != nil {
				if r[2] == nil {
					if !math.IsNaN(*mag) {
						t.Errorf("%s at %s: magnitude %v, skyfield none", label, q.UTC, *mag)
					}
				} else if d := math.Abs(*mag - r[2].(float64)); d > maxMag {
					maxMag = d
				}
			}
		}
		for _, p := range refPlanets {
			b, _ := s.Body(p[1])
			alt, az, err := s.AltAz(here, b)
			if err != nil {
				t.Fatal(err)
			}
			var mag *float64
			if p[1] != "sun" && p[1] != "moon" {
				m, err := s.Magnitude(b, tm)
				if err != nil {
					t.Fatal(err)
				}
				mag = &m
			}
			check(p[0], alt, az, mag)
		}
		for _, st := range refStars {
			alt, az, err := s.StarAltAz(here, NewStar(st.ra, st.dec))
			if err != nil {
				t.Fatal(err)
			}
			check(st.name, alt, az, nil)
		}
		moon, _ := s.Body("moon")
		lit, _ := s.FractionIlluminated(moon, tm)
		if d := math.Abs(lit - ref["lit"].(float64)); d > maxLit {
			maxLit = d
		}
		if q.Rise[0] != "" {
			a, _ := time.Parse(time.RFC3339, q.Rise[0])
			b, _ := time.Parse(time.RFC3339, q.Rise[1])
			times, ups, err := s.SunriseSunset(s.TS.FromTime(a), s.TS.FromTime(b), tp)
			if err != nil {
				t.Fatal(err)
			}
			rr, _ := ref["rise"].([]any)
			if len(rr) != len(times) {
				t.Errorf("%v: %d sun events, skyfield %d", q, len(times), len(rr))
				continue
			}
			for k, x := range rr {
				e := x.([]any)
				want, _ := time.Parse(time.RFC3339Nano, e[0].(string))
				if d := math.Abs(times[k].UTCTime().Sub(want).Seconds()); d > maxRise {
					maxRise = d
				}
				if ups[k] != e[1].(bool) {
					t.Errorf("%v: event %d up=%v", q, k, ups[k])
				}
			}
		}
	}
	if i != len(qs) {
		t.Fatalf("python answered %d of %d", i, len(qs))
	}
	t.Logf("%d cases: max |Δalt| %.2e°, max Δaz on the sky %.2e°, max Δmag %.2e, max Δlit %.2e, max ΔT diff %.2e s, "+
		"max sunrise/sunset diff %.2e s (worst alt: %s)", len(qs), maxAlt, maxAz, maxMag, maxLit, maxDT, maxRise, worst)
	if maxAlt > 1e-4 || maxAz > 1e-4 || maxMag > 1e-6 || maxLit > 1e-8 || maxRise > 0.01 {
		t.Errorf("too far from skyfield")
	}
}
