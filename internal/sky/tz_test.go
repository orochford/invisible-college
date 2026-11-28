package sky

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Time zones against timezonefinder and zoneinfo (the Python side's libraries, run in the venv without the
// checkout's code or .env). DIXIE_PARITY_SOURCE (a database DSN, opened read-only) adds every distinct
// coordinate of its dated, geocoded sightings to the points compared.

func loadTZ(t *testing.T) *TZFinder {
	t.Helper()
	f, err := LoadTZ(context.Background(), skyDir())
	if err != nil {
		t.Skipf("time-zone polygons: %v", err)
	}
	return f
}

func sourcePoints(t *testing.T) [][2]float64 {
	dsn := os.Getenv("DIXIE_PARITY_SOURCE")
	if dsn == "" {
		return nil
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RuntimeParams["default_transaction_read_only"] = "on"
	c, err := pgx.ConnectConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	rs, err := c.Query(context.Background(), `SELECT DISTINCT lat, lon FROM sightings WHERE lat IS NOT NULL AND lon IS NOT NULL
		AND date ~ '^\d{4}-\d{2}-\d{2}$'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out [][2]float64
	for rs.Next() {
		var lat, lon float32
		rs.Scan(&lat, &lon)
		out = append(out, [2]float64{float64(lat), float64(lon)})
	}
	return out
}

func TestTZAgainstTimezonefinder(t *testing.T) {
	py := venv(t)
	f := loadTZ(t)
	rng := rand.New(rand.NewSource(7))
	pts := sourcePoints(t)
	nsrc := len(pts)
	for i := 0; i < 20000; i++ {
		pts = append(pts, [2]float64{math.Asin(2*rng.Float64()-1) * rad2deg, 360*rng.Float64() - 180})
	}
	var in bytes.Buffer
	for _, p := range pts {
		fmt.Fprintf(&in, "%s %s\n", pyFloat(p[0]), pyFloat(p[1]))
	}
	code := `
import sys
from timezonefinder import TimezoneFinder
tf = TimezoneFinder()
for line in sys.stdin:
    lat, lon = map(float, line.split())
    print(tf.timezone_at(lat=lat, lng=lon) or "-")
`
	cmd := exec.Command("systemd-run", "--user", "--scope", "-q", "-p", "MemoryMax=1500M", py, "-I", "-c", code)
	cmd.Stdin = &in
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("python: %v\n%s", err, errb.String())
	}
	sc := bufio.NewScanner(&out)
	i, bad, badSrc := 0, 0, 0
	for sc.Scan() {
		want := sc.Text()
		if want == "-" {
			want = ""
		}
		p := pts[i]
		got, err := f.ZoneAt(p[0], p[1])
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			bad++
			if i < nsrc {
				badSrc++
			}
			if bad <= 20 {
				t.Logf("%.7f,%.7f: go %q, timezonefinder %q", p[0], p[1], got, want)
			}
		}
		i++
	}
	if i != len(pts) {
		t.Fatalf("python answered %d of %d", i, len(pts))
	}
	t.Logf("%d points (%d from the source database): %d differ (%d of the database's)", len(pts), nsrc, bad, badSrc)
	if bad > 0 {
		t.Errorf("%d time zones differ from timezonefinder", bad)
	}
}

func TestLocalToUTCAgainstZoneinfo(t *testing.T) {
	py := venv(t)
	f := loadTZ(t)
	rng := rand.New(rand.NewSource(11))
	type c struct {
		zone                 string
		y, mo, d, h, mi, sec int
	}
	var cases []c
	for _, name := range f.Names() {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for k := 0; k < 30; k++ {
			u := time.Unix(int64(rng.Int63n(int64(4.8e9)))-2208988800, 0).In(loc) // 1900..2052
			cases = append(cases, c{name, u.Year(), int(u.Month()), u.Day(), u.Hour(), u.Minute(), 0})
		}
		// around transitions: every offset change seen at 6-hour steps in a few sample years
		for _, year := range []int{1900, 1916, 1918, 1940, 1942, 1945, 1950, 1968, 1971, 1976, 1985, 1996, 2007, 2011, 2016, 2026, 2040} {
			u := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
			_, prev := time.Unix(u, 0).In(loc).Zone()
			for s := u; s < u+366*86400; s += 6 * 3600 {
				_, o := time.Unix(s, 0).In(loc).Zone()
				if o == prev {
					continue
				}
				a, b := s-6*3600, s
				for b-a > 1 {
					m := (a + b) / 2
					if _, om := time.Unix(m, 0).In(loc).Zone(); om == prev {
						a = m
					} else {
						b = m
					}
				}
				for _, dm := range []int64{-90, -61, -60, -59, -30, -1, 0, 1, 29, 30, 31, 59, 60, 61, 89, 120} {
					w := time.Unix(b+int64(max(prev, o))+dm*60, 0).UTC()
					cases = append(cases, c{name, w.Year(), int(w.Month()), w.Day(), w.Hour(), w.Minute(), w.Second()})
				}
				prev = o
			}
		}
	}
	var in bytes.Buffer
	for _, x := range cases {
		fmt.Fprintf(&in, "%s %d %d %d %d %d %d\n", x.zone, x.y, x.mo, x.d, x.h, x.mi, x.sec)
	}
	code := `
import sys
from datetime import datetime, timezone
from zoneinfo import ZoneInfo
for line in sys.stdin:
    z, *v = line.split()
    print(datetime(*map(int, v)).replace(tzinfo=ZoneInfo(z)).astimezone(timezone.utc).isoformat())
`
	cmd := exec.Command(py, "-I", "-c", code)
	cmd.Stdin = &in
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("python: %v\n%s", err, errb.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != len(cases) {
		t.Fatalf("python answered %d of %d", len(lines), len(cases))
	}
	bad := 0
	for i, x := range cases {
		loc, _ := time.LoadLocation(x.zone)
		got := LocalToUTC(loc, x.y, time.Month(x.mo), x.d, x.h, x.mi, x.sec, 0).Format("2006-01-02T15:04:05+00:00")
		if got != lines[i] {
			bad++
			if bad <= 20 {
				t.Logf("%v: go %s, zoneinfo %s", x, got, lines[i])
			}
		}
	}
	t.Logf("%d local times in %d zones: %d differ", len(cases), len(f.Names()), bad)
	if bad > 0 {
		t.Errorf("%d conversions differ from zoneinfo", bad)
	}
}
