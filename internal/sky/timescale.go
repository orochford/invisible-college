package sky

import (
	"math"
	"sort"
	"sync"
	"time"
)

const (
	T0         = 2451545.0
	daySec     = 86400.0
	ttMinusTAI = 32.184 / daySec
	asec2rad   = 4.848136811095359935899141e-6
	asec360    = 1296000.0
	tau        = 6.283185307179586476925287
	deg2rad    = math.Pi / 180.0
	rad2deg    = 180.0 / math.Pi
	auM        = 149597870700.0
	auKM       = 149597870.700
	cLight     = 299792458.0
	cAUDay     = cLight * daySec / auM
	gsSun      = 1.32712440017987e+20
	angVel     = 7.2921150e-5
	eradM      = 6378136.6
)

// spline is skyfield's curvelib.Splines: rows lower, upper, then polynomial coefficients (highest power first).
type spline struct {
	lower, upper, width []float64
	coef                [][]float64
	n                   []float64
}

func newSpline(table [][]float64) *spline {
	s := &spline{lower: table[0], upper: table[1], coef: table[2:]}
	s.width = make([]float64, len(s.lower))
	s.n = make([]float64, len(s.lower))
	for i := range s.lower {
		s.width[i] = s.upper[i] - s.lower[i]
		s.n[i] = float64(i)
	}
	return s
}

func (s *spline) at(x float64) float64 {
	i := int(interp(x, s.lower, s.n, nil, nil))
	t := (x - s.lower[i]) / s.width[i]
	v := s.coef[0][i]
	for _, c := range s.coef[1:] {
		v *= t
		v += c[i]
	}
	return v
}

func (s *spline) derivative() *spline {
	cols := [][]float64{s.lower, s.upper}
	coeffs := s.coef[:len(s.coef)-1]
	for i, c := range coeffs {
		n := float64(len(coeffs) - i)
		row := make([]float64, len(c))
		for k := range c {
			row[k] = n * c[k] / s.width[k]
		}
		cols = append(cols, row)
	}
	return newSpline(cols)
}

func splineGivenEnds(x0, y0, slope0, x1, y1, slope1 float64) [6]float64 {
	width := x1 - x0
	slope0 = slope0 * width
	slope1 = slope1 * width
	a0 := y0
	a1 := slope0
	a2 := -2*slope0 - slope1 - 3*y0 + 3*y1
	a3 := slope0 + slope1 + 2*y0 - 2*y1
	return [6]float64{x0, x1, a3, a2, a1, a0}
}

// Timescale holds skyfield's built-in leap seconds and ∆T (iers.npz, delta_t.npz; load.timescale()).
type Timescale struct {
	leapUTC, leapOffsets, leapTAI []float64
	tableTT, tableDT              []float64
	curve                         *spline
}

var (
	tsOnce sync.Once
	tsVal  *Timescale
)

// TS is the timescale skyfield's load.timescale() builds (builtin=True).
func TS() *Timescale {
	tsOnce.Do(func() { tsVal = buildTimescale() })
	return tsVal
}

func buildTimescale() *Timescale {
	iers := loadNPZ("iers.npz")
	n := len(iers["tt_jd_minus_arange"].data)
	tt := make([]float64, n)
	dt := make([]float64, n)
	for i := 0; i < n; i++ {
		tt[i] = iers["tt_jd_minus_arange"].data[i] + float64(i)
		v := iers["delta_t_1e7"].data[i] / 1e7
		dt[i] = math.RoundToEven(v*1e7) / 1e7
	}
	ts := &Timescale{tableTT: tt, tableDT: dt}
	dates, offs := iers["leap_dates"].data, iers["leap_offsets"].data
	for i := range dates {
		for _, oz := range []float64{-1, 0} {
			u := dates[i]*daySec + oz
			o := offs[i] + oz
			ts.leapUTC = append(ts.leapUTC, u)
			ts.leapOffsets = append(ts.leapOffsets, o)
			ts.leapTAI = append(ts.leapTAI, u+o)
		}
	}
	ts.curve = buildDeltaTCurve(tt, dt)
	return ts
}

// buildDeltaTCurve is timelib.build_delta_t's long-term curve: the Stephenson-Morrison-Hohenkerk-Zawilski
// splines (Table S15, 2020), patched to the daily table and to the long-term parabola at both ends.
func buildDeltaTCurve(tableTT, tableDT []float64) *spline {
	p := newSpline([][]float64{{1825.0}, {1925.0}, {0.0}, {32.5}, {0.0}, {-320.0}})
	pd := p.derivative()
	raw := loadNPZ("delta_t.npz")["Table-S15.2020.txt"]
	rows, cols := raw.shape[0], raw.shape[1]
	s15 := make([][]float64, rows)
	for r := 0; r < rows; r++ {
		s15[r] = make([]float64, cols)
		for c := 0; c < cols; c++ {
			s15[r][c] = raw.at(r, c)
		}
	}
	s := newSpline(s15)
	sd := s.derivative()
	width := p.upper[0] - p.lower[0]
	const patch = 800.0

	x1 := s.lower[0]
	x0 := x1 - patch
	left := splineGivenEnds(x0, p.at(x0), pd.at(x0), x1, s.at(x1), sd.at(x1))
	x1 = x0
	x0 = x1 - width
	farLeft := splineGivenEnds(x0, p.at(x0), pd.at(x0), x1, p.at(x1), pd.at(x1))

	x := (tableTT[0] - 1721045.0) / 365.25
	i := sort.SearchFloat64s(s15[0], x) // searchsorted, side left
	trunc := make([][]float64, rows)
	for r := 0; r < rows; r++ {
		trunc[r] = append([]float64(nil), s15[r][:i]...)
	}
	desired := tableDT[0]
	current := s.at(x)
	last := i - 1
	tt := (x - trunc[0][last]) / (trunc[1][last] - trunc[0][last])
	trunc[4][last] = trunc[4][last] + (desired-current)/tt

	x0 = (tableTT[len(tableTT)-1] - 1721045.0) / 365.25
	x1 = math.Floor((x0+patch)/100.0) * 100.0
	y0 := tableDT[len(tableDT)-1]
	look := 366
	if len(tableDT) < look {
		look = len(tableDT)
	}
	slope := (tableDT[len(tableDT)-1] - tableDT[len(tableDT)-look]) * float64(look) / 365.0
	right := splineGivenEnds(x0, y0, slope, x1, p.at(x1), pd.at(x1))
	x0 = x1
	x1 = x0 + width
	farRight := splineGivenEnds(x0, p.at(x0), pd.at(x0), x1, p.at(x1), pd.at(x1))

	table := make([][]float64, 6)
	for r := 0; r < 6; r++ {
		row := []float64{farLeft[r], left[r]}
		row = append(row, trunc[r]...)
		row = append(row, right[r], farRight[r])
		table[r] = row
	}
	return newSpline(table)
}

// DeltaT is skyfield's ∆T (seconds) at a TT Julian date.
func (ts *Timescale) DeltaT(tt float64) float64 {
	nan := math.NaN()
	d := interp(tt, ts.tableTT, ts.tableDT, &nan, &nan)
	if math.IsNaN(d) {
		return ts.curve.at((tt - 1721045.0) / 365.25)
	}
	return d
}

// Time is skyfield's Time: a TT Julian date as whole + fraction, with its TDB fraction.
type Time struct {
	ts     *Timescale
	Whole  float64
	TTFrac float64
	tdb    float64
	hasTDB bool
	b2000  bool // nutation from IAU 2000B (skyfield's sunrise_sunset sets this)

	// computed on first use (skyfield's @reify)
	nutDone    bool
	dpsi, deps float64
	meanOb     float64
	mDone      bool
	m          mat3
	gastDone   bool
	gast       float64
	rotDone    bool
	itrsRot    mat3
}

func julianDay(year, month, day int) int {
	y := floorDivInt(month-1, 12)
	year += y
	month = month - 1 - 12*y + 1
	janfeb := 0
	if month <= 2 {
		janfeb = 1
	}
	g := year + 4716 - janfeb
	f := (month + 9) % 12
	e := floorDivInt(1461*g, 4) + day - 1402
	J := e + floorDivInt(153*f+2, 5)
	J += 38 - floorDivInt(floorDivInt(g+184, 100)*3, 4)
	return J
}

func floorDivInt(a, b int) int {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

func pyModInt(a, b int) int {
	m := a % b
	if m != 0 && ((m < 0) != (b < 0)) {
		m += b
	}
	return m
}

func calendarDate(jd int) (int, int, int) {
	f := jd + 1401
	f += floorDivInt(floorDivInt(4*jd+274277, 146097)*3, 4) - 38
	e := 4*f + 3
	g := floorDivInt(pyModInt(e, 1461), 4)
	h := 5*g + 2
	day := floorDivInt(pyModInt(h, 153), 5) + 1
	month := pyModInt(floorDivInt(h, 153)+2, 12) + 1
	year := floorDivInt(e, 1461) - 4716 + floorDivInt(12+2-month, 12)
	return year, month, day
}

// UTC is ts.utc(...) / ts.from_datetime(): the exact TAI second kept, as skyfield's _utc does.
func (ts *Timescale) UTC(year, month, day, hour, minute int, second float64) *Time {
	seconds := (float64(julianDay(year, month, day)) - 0.5) * daySec
	seconds, sfr := pydivmod(seconds, 1.0)
	seconds += interp(seconds, ts.leapUTC, ts.leapOffsets, nil, nil)
	more := float64(hour)*3600.0 + float64(minute)*60.0 + second
	seconds2, sfr := pydivmod(sfr+more, 1.0)
	seconds += seconds2
	whole, fraction := pydivmod(seconds, daySec)
	fraction += sfr
	fraction /= daySec
	return &Time{ts: ts, Whole: whole, TTFrac: fraction + ttMinusTAI}
}

// FromTime is ts.from_datetime for a Go time (converted to UTC, microseconds kept as Python's datetime does).
func (ts *Timescale) FromTime(t time.Time) *Time {
	u := t.UTC()
	us := u.Nanosecond() / 1000
	return ts.UTC(u.Year(), int(u.Month()), u.Day(), u.Hour(), u.Minute(), float64(u.Second())+float64(us)/1e6)
}

// TTJD is ts.tt_jd(jd).
func (ts *Timescale) TTJD(jd float64) *Time {
	w, f := pydivmod(jd, 1.0)
	return &Time{ts: ts, Whole: w, TTFrac: f}
}

// TTJD2 is ts.tt_jd(whole, fraction).
func (ts *Timescale) TTJD2(whole, frac float64) *Time {
	return &Time{ts: ts, Whole: whole, TTFrac: frac}
}

// TDBJD2 is ts.tdb_jd(whole, fraction).
func (ts *Timescale) TDBJD2(whole, frac float64) *Time {
	return &Time{ts: ts, Whole: whole, TTFrac: frac - tdbMinusTT(whole, frac)/daySec, tdb: frac, hasTDB: true}
}

func tdbMinusTT(jd, frac float64) float64 {
	t := (jd - T0 + frac) / 36525.0
	return 0.001657*math.Sin(628.3076*t+6.2401) +
		0.000022*math.Sin(575.3385*t+4.2970) +
		0.000014*math.Sin(1256.6152*t+6.1969) +
		0.000005*math.Sin(606.9777*t+4.0212) +
		0.000005*math.Sin(52.9691*t+0.4444) +
		0.000002*math.Sin(21.3299*t+5.5431) +
		0.000010*t*math.Sin(628.3076*t+4.2490)
}

func (t *Time) TT() float64 { return t.Whole + t.TTFrac }

func (t *Time) TDBFrac() float64 {
	if !t.hasTDB {
		t.tdb = t.TTFrac + tdbMinusTT(t.Whole, t.TTFrac)/daySec
		t.hasTDB = true
	}
	return t.tdb
}

func (t *Time) TDB() float64 { return t.Whole + t.TDBFrac() }

func (t *Time) DeltaT() float64 { return t.ts.DeltaT(t.TT()) }

func (t *Time) UT1Frac() float64 { return t.TTFrac - t.DeltaT()/daySec }

// Sub is Time - days (skyfield's Time.__sub__ with a float).
func (t *Time) Sub(days float64) *Time {
	w, f := pydivmod(days, 1.0)
	return &Time{ts: t.ts, Whole: t.Whole - w, TTFrac: t.TTFrac - f}
}

// Add is Time + days.
func (t *Time) Add(days float64) *Time {
	w, f := pydivmod(days, 1.0)
	return &Time{ts: t.ts, Whole: t.Whole + w, TTFrac: t.TTFrac + f}
}

// UTCTime is t.utc_datetime(): UTC with microseconds, as skyfield rounds it.
func (t *Time) UTCTime() time.Time {
	ts := t.ts
	taiFrac := t.TTFrac - ttMinusTAI
	seconds, fr := pydivmod(t.Whole*daySec, 1.0)
	seconds2, fr := pydivmod(fr+taiFrac*daySec, 1.0)
	seconds += seconds2
	// _utc_seconds(0.5e-6)
	s2, fr := pydivmod(fr+0.5e-6, 1.0)
	seconds = seconds + s2
	taiMinusUTC := interp(seconds, ts.leapTAI, ts.leapOffsets, nil, nil)
	taiMinusUTC, isLeapF := pydivmod(taiMinusUTC, 1.0)
	isLeap := int64(0)
	if isLeapF > 0 {
		isLeap = 1
	}
	sec := int64(seconds - taiMinusUTC)
	sec -= isLeap
	jd, sec2 := floorDivInt64(sec+43200, 86400)
	year, month, day := calendarDate(int(jd))
	minute, second := floorDivInt64(sec2, 60)
	hour, minute := floorDivInt64(minute, 60)
	second += isLeap
	secf := float64(second) + fr
	micro := int64(secf * 1e6)
	second, micro = floorDivInt64(micro, 1000000)
	leap := second / 60
	second -= leap
	return time.Date(year, time.Month(month), day, int(hour), int(minute), int(second), int(micro)*1000, time.UTC)
}

func floorDivInt64(a, b int64) (int64, int64) {
	q := a / b
	r := a % b
	if r != 0 && ((r < 0) != (b < 0)) {
		q--
		r += b
	}
	return q, r
}
