package sky

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// DE421URL is where skyfield's Loader fetches de421.bsp when it isn't on disk.
var DE421URL = "https://ssd.jpl.nasa.gov/ftp/eph/planets/bsp/de421.bsp"

// Sky is the ephemeris and timescale for sky positions (skycheck._sky(): load.timescale(), load("de421.bsp")).
type Sky struct {
	TS               *Timescale
	Eph              *Ephemeris
	earth, sun, moon *Body
}

// Load opens de421.bsp in dir (the skyfield loader directory, ~/.cache/dixie/sky), downloading it only when
// it is missing.
func Load(ctx context.Context, dir string) (*Sky, error) {
	path := filepath.Join(dir, "de421.bsp")
	if _, err := os.Stat(path); err != nil {
		if err := download(ctx, DE421URL, path); err != nil {
			return nil, err
		}
	}
	eph, err := LoadEphemeris(path)
	if err != nil {
		return nil, err
	}
	s := &Sky{TS: TS(), Eph: eph}
	if s.earth, err = eph.Body("earth"); err != nil {
		return nil, err
	}
	if s.sun, err = eph.Body("sun"); err != nil {
		return nil, err
	}
	if s.moon, err = eph.Body("moon"); err != nil {
		return nil, err
	}
	return s, nil
}

func download(ctx context.Context, url, path string) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	c := &http.Client{Timeout: 10 * time.Minute}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	tmp := path + ".download"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Body is eph[name].
func (s *Sky) Body(name string) (*Body, error) { return s.Eph.Body(name) }

// Here is (eph["earth"] + wgs84.latlon(lat, lon)).at(t).
func (s *Sky) Here(t *Time, tp *Topos) (*Observer, error) { return s.Eph.ObserverAt(s.earth, tp, t) }

// AltAz: here.observe(body).apparent().altaz() in degrees.
func (s *Sky) AltAz(here *Observer, b *Body) (alt, az float64, err error) {
	a, err := here.Observe(b)
	if err != nil {
		return 0, 0, err
	}
	ap, err := a.Apparent()
	if err != nil {
		return 0, 0, err
	}
	alt, az, _ = here.AltAz(ap)
	return alt, az, nil
}

// StarAltAz: here.observe(Star(...)).apparent().altaz().
func (s *Sky) StarAltAz(here *Observer, st Star) (alt, az float64, err error) {
	ap, err := here.ObserveStar(st).Apparent()
	if err != nil {
		return 0, 0, err
	}
	alt, az, _ = here.AltAz(ap)
	return alt, az, nil
}

// SunAlt is the Sun's apparent altitude in degrees.
func (s *Sky) SunAlt(here *Observer) (float64, error) {
	alt, _, err := s.AltAz(here, s.sun)
	return alt, err
}

// MoonAltAz is the Moon's apparent altitude and azimuth.
func (s *Sky) MoonAltAz(here *Observer) (float64, float64, error) { return s.AltAz(here, s.moon) }

// FractionIlluminated is almanac.fraction_illuminated(eph, body, t): seen from the Earth's center.
func (s *Sky) FractionIlluminated(b *Body, t *Time) (float64, error) {
	geo, err := s.Eph.ObserverAt(s.earth, nil, t)
	if err != nil {
		return 0, err
	}
	p, err := geo.Observe(b)
	if err != nil {
		return 0, err
	}
	sun, _, err := s.sun.at(t)
	if err != nil {
		return 0, err
	}
	u := p.Pos
	v := u.sub(sun).add(geo.pos)
	a := angleBetween(u, v)
	return 0.5 * (1.0 + math.Cos(a)), nil
}

// Magnitude is magnitudelib.planetary_magnitude(eph["earth"].at(t).observe(body)); NaN where the formula has
// no value (Saturn beyond a 6.5° phase angle).
func (s *Sky) Magnitude(b *Body, t *Time) (float64, error) {
	geo, err := s.Eph.ObserverAt(s.earth, nil, t)
	if err != nil {
		return 0, err
	}
	p, err := geo.Observe(b)
	if err != nil {
		return 0, err
	}
	sunToObserver := geo.pos
	observerToPlanet := p.Pos
	sunToPlanet := sunToObserver.add(observerToPlanet)
	r := sunToPlanet.length()
	delta := observerToPlanet.length()
	ph := angleBetween(sunToPlanet, observerToPlanet) * rad2deg
	switch b.Target {
	case 199, 1:
		return mercuryMag(r, delta, ph), nil
	case 299, 2:
		return venusMag(r, delta, ph), nil
	case 499, 4:
		return marsMag(r, delta, ph), nil
	case 599, 5:
		return jupiterMag(r, delta, ph), nil
	case 699, 6:
		pole := vec3{0.08547883, 0.07323576, 0.99364475}
		sunSub := angleBetween(pole, sunToPlanet)*rad2deg - 90.0
		obsSub := angleBetween(pole, observerToPlanet)*rad2deg - 90.0
		return saturnMag(r, delta, ph, sunSub, obsSub), nil
	}
	return 0, fmt.Errorf("cannot compute the magnitude of target %d", b.Target)
}

func mercuryMag(r, delta, ph float64) float64 {
	dist := 5 * math.Log10(r*delta)
	f := 6.3280e-02*ph - 1.6336e-03*ph*ph + 3.3644e-05*math.Pow(ph, 3) - 3.4265e-07*math.Pow(ph, 4) +
		1.6893e-09*math.Pow(ph, 5) - 3.0334e-12*math.Pow(ph, 6)
	return -0.613 + dist + f
}

func venusMag(r, delta, ph float64) float64 {
	dist := 5 * math.Log10(r*delta)
	var a0, a1, a2, a3, a4 float64
	if ph < 163.7 {
		a0, a1, a2, a3, a4 = 0.0, -1.044e-03, +3.687e-04, -2.814e-06, +8.938e-09
	} else {
		a0, a1, a2, a3, a4 = 236.05828+4.384, -2.81914e+00, +8.39034e-03, 0.0, 0.0
	}
	f := a4
	for _, a := range []float64{a3, a2, a1, a0} {
		f *= ph
		f += a
	}
	return -4.384 + dist + f
}

func marsMag(r, delta, ph float64) float64 {
	dist := 2.5*math.Log10(r*r) + 2.5*math.Log10(delta*delta)
	a, b, base := 2.267e-02, -1.302e-04, -1.601
	if !(ph <= 50.0) {
		a, b, base = -0.02573, 0.0003445, -0.367
	}
	f := a*ph + b*ph*ph
	m := base
	m += dist + f + 0.0 + 0.0
	return m
}

func jupiterMag(r, delta, ph float64) float64 {
	dist := 5 * math.Log10(r*delta)
	p := ph / 180.0
	if ph <= 12.0 {
		return -9.395 + dist + (6.16e-04*ph-3.7e-04)*ph
	}
	f := -2.5 * math.Log10(((((-1.876*p+2.809)*p-0.062)*p-0.363)*p-1.507)*p+1.0)
	return -9.428 + dist + f
}

func saturnMag(r, delta, ph, sunSub, earthSub float64) float64 {
	dist := 2.5*math.Log10(r*r) + 2.5*math.Log10(delta*delta)
	product := sunSub * earthSub
	sub := 0.0
	if product >= 0.0 {
		sub = math.Sqrt(product)
	}
	if ph <= 6.5 && sub <= 27.0 {
		m := -8.914 - 1.825*math.Sin(sub/rad2deg) + 0.026*ph - 0.378*math.Sin(sub/rad2deg)*math.Exp(-2.25*ph)
		return m + dist
	}
	return math.NaN()
}

// SunriseSunset is almanac.find_discrete(t0, t1, almanac.sunrise_sunset(eph, topos)): the times the Sun's
// center crosses -0.8333° (IAU 2000B nutation, as skyfield's search uses), and whether it is up after each.
func (s *Sky) SunriseSunset(t0, t1 *Time, tp *Topos) ([]*Time, []bool, error) {
	ts := s.TS
	up := func(jd float64) (bool, error) {
		t := ts.TTJD(jd)
		t.b2000 = true
		here, err := s.Here(t, tp)
		if err != nil {
			return false, err
		}
		alt, err := s.SunAlt(here)
		if err != nil {
			return false, err
		}
		return alt >= -0.8333, nil
	}
	jd0, jd1 := t0.TT(), t1.TT()
	if jd0 >= jd1 {
		return nil, nil, fmt.Errorf("your start_time is later than your end_time")
	}
	const stepDays, epsilon, num = 0.04, 0.001 / daySec, 12
	count := int((jd1-jd0)/stepDays) + 2
	jd := linspace(jd0, jd1, count)
	endMask := linspace(0.0, 1.0, num)
	startMask := make([]float64, num)
	for i := range endMask {
		startMask[i] = endMask[num-1-i]
	}
	for {
		y := make([]bool, len(jd))
		for i, x := range jd {
			v, err := up(x)
			if err != nil {
				return nil, nil, err
			}
			y[i] = v
		}
		var idx []int
		for i := 0; i+1 < len(y); i++ {
			if y[i] != y[i+1] {
				idx = append(idx, i)
			}
		}
		if len(idx) == 0 {
			return nil, nil, nil
		}
		maxw := math.Inf(-1)
		for _, i := range idx {
			if w := jd[i+1] - jd[i]; w > maxw {
				maxw = w
			}
		}
		if maxw <= epsilon {
			var times []*Time
			var ups []bool
			for _, i := range idx {
				times = append(times, ts.TTJD(jd[i+1]))
				ups = append(ups, y[i+1])
			}
			return times, ups, nil
		}
		next := make([]float64, 0, len(idx)*num)
		for _, i := range idx {
			a, b := jd[i], jd[i+1]
			for k := 0; k < num; k++ {
				next = append(next, a*startMask[k]+b*endMask[k])
			}
		}
		jd = next
	}
}

// linspace is numpy.linspace(start, stop, n) with its endpoint.
func linspace(start, stop float64, n int) []float64 {
	out := make([]float64, n)
	if n == 1 {
		out[0] = start
		return out
	}
	div := float64(n - 1)
	delta := stop - start
	step := delta / div
	for i := range out {
		if step == 0 {
			out[i] = float64(i)/div*delta + start
		} else {
			out[i] = float64(i)*step + start
		}
	}
	out[n-1] = stop
	return out
}
