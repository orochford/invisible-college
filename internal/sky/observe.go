package sky

import (
	"fmt"
	"math"
	"strings"
	"sync"
)

// Ephemeris is a loaded kernel with skyfield's naming of bodies (eph["earth"], eph["jupiter barycenter"], ...).
type Ephemeris struct {
	spk    *SPK
	mu     sync.Mutex
	bodies map[int]*Body
}

func LoadEphemeris(path string) (*Ephemeris, error) {
	k, err := OpenSPK(path)
	if err != nil {
		return nil, err
	}
	return &Ephemeris{spk: k}, nil
}

var bodyCodes = map[string]int{"sun": 10, "moon": 301, "earth": 399, "mercury": 199, "venus": 299, "mars": 499,
	"mercury barycenter": 1, "venus barycenter": 2, "earth barycenter": 3, "mars barycenter": 4,
	"jupiter barycenter": 5, "saturn barycenter": 6, "uranus barycenter": 7, "neptune barycenter": 8,
	"pluto barycenter": 9, "solar system barycenter": 0}

// Body is a chain of segments from the solar system barycenter to a target (skyfield's VectorSum).
type Body struct {
	Target int
	chain  []*segment
}

// Body returns eph[name] or eph[code]: the segments from 0 to the target.
func (e *Ephemeris) Body(name string) (*Body, error) {
	code, ok := bodyCodes[strings.ToLower(name)]
	if !ok {
		return nil, fmt.Errorf("unknown body %q", name)
	}
	return e.BodyCode(code)
}

func (e *Ephemeris) BodyCode(code int) (*Body, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if b, ok := e.bodies[code]; ok {
		return b, nil
	}
	var chain []*segment
	for t := code; t != 0; {
		var s *segment
		for _, c := range e.spk.segments {
			if c.target == t {
				s = c
			}
		}
		if s == nil {
			return nil, fmt.Errorf("ephemeris has no segment for %d", t)
		}
		chain = append([]*segment{s}, chain...)
		t = s.center
	}
	b := &Body{Target: code, chain: chain}
	if e.bodies == nil {
		e.bodies = map[int]*Body{}
	}
	e.bodies[code] = b
	return b, nil
}

// HasCode: the kernel has a segment ending at this code (skyfield's `code in ephemeris`).
func (e *Ephemeris) HasCode(code int) bool {
	for _, s := range e.spk.segments {
		if s.target == code || s.center == code {
			return true
		}
	}
	return false
}

// at: barycentric position (au) and velocity (au/day) at t.
func (b *Body) at(t *Time) (vec3, vec3, error) {
	var p, v vec3
	for _, s := range b.chain {
		p2, v2, err := s.compute(t.Whole, t.TDBFrac())
		if err != nil {
			return p, v, err
		}
		p = p.add(kmToAU(p2))
		v = v.add(kmToAU(v2))
	}
	return p, v, nil
}

// kmToAU divides as skyfield does (position / AU_KM).
func kmToAU(x vec3) vec3 { return vec3{x[0] / auKM, x[1] / auKM, x[2] / auKM} }

// Topos is wgs84.latlon(lat, lon) at sea level.
type Topos struct {
	Lat, Lon float64 // degrees
	itrs     vec3    // au
	vel      vec3    // au/day, in the ITRS
	rLatLon  mat3
}

func NewTopos(latDeg, lonDeg float64) *Topos {
	const radiusM, invF = 6378137.0, 298.257223563
	lat, lon := latDeg*deg2rad, lonDeg*deg2rad
	omf := (invF - 1.0) / invF
	omf2 := omf * omf
	radiusAU := radiusM / auM
	sinphi, cosphi := math.Sin(lat), math.Cos(lat)
	c := 1.0 / math.Sqrt(cosphi*cosphi+sinphi*sinphi*omf2)
	s := omf2 * c
	xy := (radiusAU*c + 0) * cosphi
	x := xy * math.Cos(lon)
	y := xy * math.Sin(lon)
	z := (radiusAU*s + 0) * sinphi
	tp := &Topos{Lat: latDeg, Lon: lonDeg, itrs: vec3{x, y, z}}
	k := angVel * daySec
	tp.vel = vec3{k * -y, k * x, k * 0.0 * z}
	ry := rotY(lat)
	rlat := mat3{ry[2], ry[1], ry[0]} // rot_y(lat)[::-1]
	tp.rLatLon = rlat.mul(rotZ(-lon))
	return tp
}

// gcrs: the observer's GCRS position and velocity at t.
func (tp *Topos) gcrs(t *Time) (vec3, vec3) {
	RT := t.ITRSRotation().T()
	return RT.mulv(tp.itrs), RT.mulv(tp.vel)
}

// Observer is (earth + topos).at(t), or earth.at(t) when Topos is nil: a barycentric position.
type Observer struct {
	t        *Time
	pos, vel vec3
	gcrs     *vec3 // the observer's GCRS position (topocentric observers only)
	topos    *Topos
	eph      *Ephemeris
}

func (e *Ephemeris) ObserverAt(earth *Body, tp *Topos, t *Time) (*Observer, error) {
	p, v, err := earth.at(t)
	if err != nil {
		return nil, err
	}
	o := &Observer{t: t, pos: p, vel: v, topos: tp, eph: e}
	if tp != nil {
		gp, gv := tp.gcrs(t)
		o.pos = o.pos.add(gp)
		o.vel = o.vel.add(gv)
		o.gcrs = &gp
	}
	return o, nil
}

// Astrometric is an observed position: light-time corrected vector from the observer, in au.
type Astrometric struct {
	obs       *Observer
	Pos, Vel  vec3
	LightTime float64
	target    int
}

// Observe is observer.observe(body) with skyfield's light-time iteration.
func (o *Observer) Observe(b *Body) (*Astrometric, error) {
	t := o.t
	ts := t.ts
	whole, tdbFrac := t.Whole, t.TDBFrac()
	tp, tv, err := b.at(t)
	if err != nil {
		return nil, err
	}
	distance := tp.sub(o.pos).length()
	lt0 := 0.0
	var lt float64
	converged := false
	for i := 0; i < 10; i++ {
		lt = distance / cAUDay
		if math.Abs(lt-lt0) < 1e-12 {
			converged = true
			break
		}
		t2 := ts.TDBJD2(whole, tdbFrac-lt)
		tp, tv, err = b.at(t2)
		if err != nil {
			return nil, err
		}
		distance = tp.sub(o.pos).length()
		lt0 = lt
	}
	if !converged {
		return nil, fmt.Errorf("light-travel time failed to converge")
	}
	return &Astrometric{obs: o, Pos: tp.sub(o.pos), Vel: tv.sub(o.vel), LightTime: lt, target: b.Target}, nil
}

// Star is a fixed ICRS star (skyfield Star(ra_hours, dec_degrees)): no proper motion, parallax 0.
type Star struct{ pos vec3 }

func NewStar(raHours, decDeg float64) Star {
	parallax := 1.0e-6
	dist := 1.0 / math.Sin(parallax*1.0e-3*asec2rad)
	r := raHours * (tau / 24.0)
	d := decDeg * deg2rad
	return Star{pos: vec3{dist * math.Cos(d) * math.Cos(r), dist * math.Cos(d) * math.Sin(r), dist * math.Sin(d)}}
}

func (o *Observer) ObserveStar(s Star) *Astrometric {
	vector := s.pos.sub(o.pos)
	return &Astrometric{obs: o, Pos: vector, Vel: o.vel, LightTime: vector.length() / cAUDay, target: -1}
}

var rmass = map[int]float64{10: 1.0, 599: 1047.3486, 699: 3497.898, 399: 332946.050895}

// Apparent applies deflection by the Sun, Jupiter and Saturn (and the Earth for a surface observer) and
// aberration, as skyfield's Astrometric.apparent().
func (a *Astrometric) Apparent() (vec3, error) {
	o := a.obs
	t := o.t
	target := a.Pos
	tlt := target.length() / cAUDay
	for _, code := range []int{10, 599, 699} {
		rm := rmass[code]
		c := code
		if c%100 == 99 && !o.eph.HasCode(c) {
			c /= 100
		}
		d, err := o.eph.BodyCode(c)
		if err != nil {
			return vec3{}, err
		}
		pe, err := deflectorPosition(t, o.pos, target, d, tlt)
		if err != nil {
			return vec3{}, err
		}
		target = target.add(deflection(target, pe, rm))
	}
	if o.gcrs != nil {
		g := *o.gcrs
		d := deflection(target, g, rmass[399])
		_, nadir := limbAngle(target, g)
		if nadir >= 0.8 {
			target = target.add(d)
		}
	}
	return aberration(target, o.vel, a.LightTime), nil
}

func deflectorPosition(t *Time, observer, position vec3, d *Body, tlt float64) (vec3, error) {
	bp, _, err := d.at(t)
	if err != nil {
		return vec3{}, err
	}
	gpv := bp.sub(observer)
	dis := position.length()
	u1 := position.scale(1 / (dis + tiny))
	dlt := u1.dot(gpv) / cAUDay
	dlt = math.Max(0.0, math.Min(dlt, tlt))
	tc := t.Sub(dlt)
	bp, _, err = d.at(tc)
	if err != nil {
		return vec3{}, err
	}
	return observer.sub(bp), nil
}

const tiny = 2.2250738585072014e-308 // finfo(float64).tiny

func where1(x float64) float64 {
	if x != 0 {
		return x
	}
	return 1.0
}

func deflection(position, pe vec3, rm float64) vec3 {
	pq := position.add(pe)
	pmag, qmag, emag := position.length(), pq.length(), pe.length()
	phat := position.scale(1 / where1(pmag))
	qhat := pq.scale(1 / where1(qmag))
	ehat := pe.scale(1 / where1(emag))
	pdotq := phat.dot(qhat)
	qdote := qhat.dot(ehat)
	edotp := ehat.dot(phat)
	if !(math.Abs(edotp) <= 0.99999999999) {
		return vec3{}
	}
	fac1 := 2.0 * gsSun / (cLight * cLight * emag * auM * rm)
	fac2 := 1.0 + qdote
	k := fac1 / fac2 * pmag
	return vec3{(pdotq*ehat[0] - edotp*qhat[0]) * k, (pdotq*ehat[1] - edotp*qhat[1]) * k,
		(pdotq*ehat[2] - edotp*qhat[2]) * k}
}

func limbAngle(position, observer vec3) (float64, float64) {
	earthRadiusAU := eradM / auM
	disobj := position.length()
	disobs := observer.length()
	aprad := math.Asin(math.Min(earthRadiusAU/disobs, 1.0))
	zdlim := math.Pi - aprad
	coszd := position.dot(observer) / (disobj * disobs)
	coszd = math.Max(-1.0, math.Min(coszd, 1.0))
	zdobj := math.Acos(coszd)
	return (zdlim - zdobj) * rad2deg, (math.Pi - zdobj) / aprad
}

func aberration(position, velocity vec3, lightTime float64) vec3 {
	p1mag := lightTime * cAUDay
	vemag := velocity.length()
	beta := vemag / cAUDay
	dot := position.dot(velocity)
	cosd := dot / (p1mag*vemag + tiny)
	gammai := math.Sqrt(1.0 - beta*beta)
	p := beta * cosd
	q := (1.0 + p/(1.0+gammai)) * lightTime
	r := 1.0 + p
	out := position.scale(gammai)
	out = out.add(velocity.scale(q))
	return vec3{out[0] / r, out[1] / r, out[2] / r}
}

// AltAz: altitude and azimuth (degrees) of an apparent GCRS-oriented vector for the observer's topos.
func (o *Observer) AltAz(apparent vec3) (alt, az, dist float64) {
	R := o.topos.rLatLon.mul(o.t.ITRSRotation())
	r, th, ph := toSpherical(R.mulv(apparent))
	return th * rad2deg, ph * rad2deg, r
}
