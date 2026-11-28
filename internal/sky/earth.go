package sky

import (
	"math"
	"sync"
)

type vec3 [3]float64
type mat3 [3][3]float64

func (m mat3) mul(n mat3) mat3 {
	var r mat3
	for i := 0; i < 3; i++ {
		for k := 0; k < 3; k++ {
			var s float64
			for j := 0; j < 3; j++ {
				s += m[i][j] * n[j][k]
			}
			r[i][k] = s
		}
	}
	return r
}

func (m mat3) mulv(v vec3) vec3 {
	var r vec3
	for i := 0; i < 3; i++ {
		r[i] = m[i][0]*v[0] + m[i][1]*v[1] + m[i][2]*v[2]
	}
	return r
}

func (m mat3) T() mat3 {
	var r mat3
	for i := 0; i < 3; i++ {
		for j := 0; j < 3; j++ {
			r[i][j] = m[j][i]
		}
	}
	return r
}

func (a vec3) add(b vec3) vec3      { return vec3{a[0] + b[0], a[1] + b[1], a[2] + b[2]} }
func (a vec3) sub(b vec3) vec3      { return vec3{a[0] - b[0], a[1] - b[1], a[2] - b[2]} }
func (a vec3) scale(k float64) vec3 { return vec3{a[0] * k, a[1] * k, a[2] * k} }
func (a vec3) neg() vec3            { return vec3{-a[0], -a[1], -a[2]} }
func (a vec3) dot(b vec3) float64   { return a[0]*b[0] + a[1]*b[1] + a[2]*b[2] }
func (a vec3) length() float64      { return math.Sqrt(a[0]*a[0] + a[1]*a[1] + a[2]*a[2]) }

func rotZ(th float64) mat3 {
	c, s := math.Cos(th), math.Sin(th)
	return mat3{{c, -s, 0}, {s, c, 0}, {0, 0, 1}}
}

func rotY(th float64) mat3 {
	c, s := math.Cos(th), math.Sin(th)
	return mat3{{c, 0, s}, {0, 1, 0}, {-s, 0, c}}
}

// angleBetween is skyfield's functions.angle_between (Kahan's formula).
func angleBetween(u, v vec3) float64 {
	a := u.scale(v.length())
	b := v.scale(u.length())
	return 2.0 * math.Atan2(a.sub(b).length(), a.add(b).length())
}

// toSpherical: (r, theta above the xy-plane, phi around z in [0, tau)).
func toSpherical(v vec3) (float64, float64, float64) {
	r := v.length()
	theta := math.Atan2(v[2], math.Hypot(v[0], v[1]))
	phi := pymod(math.Atan2(v[1], v[0]), tau)
	return r, theta, phi
}

// frame bias ICRS -> J2000 (framelib.ICRS_to_J2000)
var frameBias = func() mat3 {
	xi0 := -0.0166170 * asec2rad
	eta0 := -0.0068192 * asec2rad
	da0 := -0.01460 * asec2rad
	yx, zx, xy, zy, xz, yz := -da0, xi0, da0, eta0, -xi0, -eta0
	xx := 1.0 - 0.5*(yx*yx+zx*zx)
	yy := 1.0 - 0.5*(yx*yx+zy*zy)
	zz := 1.0 - 0.5*(zy*zy+zx*zx)
	return mat3{{xx, xy, xz}, {yx, yy, yz}, {zx, zy, zz}}
}()

// precession matrix for a TDB date (precessionlib.compute_precession, Capitaine et al. 2003)
func precession(jdTDB float64) mat3 {
	eps0 := 84381.406
	t := (jdTDB - T0) / 36525.0
	psia := ((((-0.0000000951*t+0.000132851)*t-0.00114045)*t-1.0790069)*t + 5038.481507) * t
	omegaa := ((((+0.0000003337*t-0.000000467)*t-0.00772503)*t+0.0512623)*t-0.025754)*t + eps0
	chia := ((((-0.0000000560*t+0.000170663)*t-0.00121197)*t-2.3814292)*t + 10.556403) * t
	eps0 = eps0 * asec2rad
	psia = psia * asec2rad
	omegaa = omegaa * asec2rad
	chia = chia * asec2rad
	sa, ca := math.Sin(eps0), math.Cos(eps0)
	sb, cb := math.Sin(-psia), math.Cos(-psia)
	sc, cc := math.Sin(-omegaa), math.Cos(-omegaa)
	sd, cd := math.Sin(chia), math.Cos(chia)
	return mat3{
		{cd*cb - sb*sd*cc, cd*sb*ca + sd*cc*cb*ca - sa*sd*sc, cd*sb*sa + sd*cc*cb*sa + ca*sd*sc},
		{-sd*cb - sb*cd*cc, -sd*sb*ca + cd*cc*cb*ca - sa*cd*sc, -sd*sb*sa + cd*cc*cb*sa + ca*cd*sc},
		{sb * sc, -sc*cb*ca - sa*cc, -sc*cb*sa + cc*ca},
	}
}

func meanObliquity(jdTDB float64) float64 {
	t := (jdTDB - T0) / 36525.0
	return ((((-0.0000000434*t-0.000000576)*t+0.00200340)*t-0.0001831)*t-46.836769)*t + 84381.406
}

func nutationMatrix(meanOb, trueOb, psi float64) mat3 {
	cobm, sobm := math.Cos(meanOb), math.Sin(meanOb)
	cobt, sobt := math.Cos(trueOb), math.Sin(trueOb)
	cpsi, spsi := math.Cos(psi), math.Sin(psi)
	return mat3{
		{cpsi, -spsi * cobm, -spsi * sobm},
		{spsi * cobt, cpsi*cobm*cobt + sobm*sobt, cpsi*sobm*cobt - cobm*sobt},
		{spsi * sobt, cpsi*cobm*sobt - sobm*cobt, cpsi*sobm*sobt + cobm*cobt},
	}
}

type nutTables struct {
	ke0t         [][]float64 // 33 x 14
	ke1          []float64   // 14
	lsLon, lsObl [][3]float64
	nals         [][5]float64
	napl         [][14]float64
	plLon, plObl [][2]float64
	se0t0, se0t1 []float64
}

var (
	nutOnce sync.Once
	nut     nutTables
)

func nutation() *nutTables {
	nutOnce.Do(func() {
		a := loadNPZ("nutation.npz")
		k := a["ke0_t"]
		for i := 0; i < k.shape[0]; i++ {
			row := make([]float64, k.shape[1])
			for j := range row {
				row[j] = k.at(i, j)
			}
			nut.ke0t = append(nut.ke0t, row)
		}
		nut.ke1 = a["ke1"].data
		for i := 0; i < a["nals_t"].shape[0]; i++ {
			var r [5]float64
			for j := 0; j < 5; j++ {
				r[j] = a["nals_t"].at(i, j)
			}
			nut.nals = append(nut.nals, r)
			nut.lsLon = append(nut.lsLon, [3]float64{a["lunisolar_longitude_coefficients"].at(i, 0),
				a["lunisolar_longitude_coefficients"].at(i, 1), a["lunisolar_longitude_coefficients"].at(i, 2)})
			nut.lsObl = append(nut.lsObl, [3]float64{a["lunisolar_obliquity_coefficients"].at(i, 0),
				a["lunisolar_obliquity_coefficients"].at(i, 1), a["lunisolar_obliquity_coefficients"].at(i, 2)})
		}
		for i := 0; i < a["napl_t"].shape[0]; i++ {
			var r [14]float64
			for j := 0; j < 14; j++ {
				r[j] = a["napl_t"].at(i, j)
			}
			nut.napl = append(nut.napl, r)
			nut.plLon = append(nut.plLon, [2]float64{a["nutation_coefficients_longitude"].at(i, 0),
				a["nutation_coefficients_longitude"].at(i, 1)})
			nut.plObl = append(nut.plObl, [2]float64{a["nutation_coefficients_obliquity"].at(i, 0),
				a["nutation_coefficients_obliquity"].at(i, 1)})
		}
		nut.se0t0 = a["se0_t_0"].data
		nut.se0t1 = a["se0_t_1"].data
	})
	return &nut
}

// fundamental arguments (nutationlib.fundamental_arguments): rows fa0..fa4 per argument
var faCoef = [5][5]float64{
	{485868.249036, 1717915923.2178, 31.8792, 0.051635, -.00024470},
	{1287104.79305, 129596581.0481, -0.5532, 0.000136, -0.00001149},
	{335779.526232, 1739527262.8478, -12.7512, -0.001037, 0.00000417},
	{1072260.70369, 1602961601.2090, -6.3706, 0.006593, -0.00003169},
	{450160.398036, -6962890.5431, 7.4722, 0.007702, -0.00005939},
}

func fundamentalArgs(t float64, terms int) [5]float64 {
	var out [5]float64
	for k := 0; k < 5; k++ {
		c := faCoef[k]
		// fa = (fa4, fa3, fa2, fa1)[-terms+1:]; a = first*t; then a += next; a *= t
		order := []float64{c[4], c[3], c[2], c[1]}[4-(terms-1):]
		a := order[0] * t
		for _, x := range order[1:] {
			a += x
			a *= t
		}
		a += c[0]
		a = math.Mod(a, asec360)
		out[k] = a * asec2rad
	}
	return out
}

var anomalyConst = [14]float64{2.35555598, 6.24006013, 1.627905234, 5.198466741, 2.18243920, 4.402608842,
	3.176146697, 1.753470314, 6.203480913, 0.599546497, 0.874016757, 5.481293871, 5.321159000, 0.02438175}
var anomalyCoef = [14]float64{8328.6914269554, 628.301955, 8433.466158131, 7771.3771468121, -33.757045,
	2608.7903141574, 1021.3285546211, 628.3075849991, 334.0612426700, 52.9690962641, 21.3299104960,
	7.4781598567, 3.8127774000, 0.00000538691}

// iau2000a returns delta-psi and delta-epsilon in tenths of a micro-arcsecond.
func iau2000a(jdTT float64, faTerms, lsTerms, plTerms int) (float64, float64) {
	n := nutation()
	t := (jdTT - T0) / 36525.0
	a := fundamentalArgs(t, faTerms)
	if lsTerms > len(n.nals) {
		lsTerms = len(n.nals)
	}
	var dpsi0, dpsi1, dpsi2, deps0, deps1, deps2 float64
	for i := 0; i < lsTerms; i++ {
		r := n.nals[i]
		arg := r[0]*a[0] + r[1]*a[1] + r[2]*a[2] + r[3]*a[3] + r[4]*a[4]
		s, c := math.Sin(arg), math.Cos(arg)
		dpsi0 += s * n.lsLon[i][0]
		dpsi1 += s * n.lsLon[i][1]
		dpsi2 += c * n.lsLon[i][2]
		deps0 += c * n.lsObl[i][0]
		deps1 += c * n.lsObl[i][1]
		deps2 += s * n.lsObl[i][2]
	}
	dpsi := dpsi0
	dpsi += dpsi1 * t
	dpsi += dpsi2
	deps := deps0
	deps += deps1 * t
	deps += deps2
	if plTerms == 0 {
		return dpsi, deps
	}
	var an [14]float64
	for k := 0; k < 14; k++ {
		an[k] = t*anomalyCoef[k] + anomalyConst[k]
	}
	an[13] *= t
	if plTerms > len(n.napl) {
		plTerms = len(n.napl)
	}
	var p0, p1, e0, e1 float64
	for i := 0; i < plTerms; i++ {
		r := n.napl[i]
		var arg float64
		for k := 0; k < 14; k++ {
			arg += r[k] * an[k]
		}
		s, c := math.Sin(arg), math.Cos(arg)
		p0 += s * n.plLon[i][0]
		p1 += c * n.plLon[i][1]
		e0 += s * n.plObl[i][0]
		e1 += c * n.plObl[i][1]
	}
	dpsi += p0
	dpsi += p1
	deps += e0
	deps += e1
	return dpsi, deps
}

func iau2000b(jdTT float64) (float64, float64) {
	dpsi, deps := iau2000a(jdTT, 2, 77, 0)
	dpsi += -0.000135e7
	deps += 0.000388e7
	return dpsi, deps
}

// eqeqComplementary is nutationlib.equation_of_the_equinoxes_complimentary_terms (radians).
func eqeqComplementary(jdTT float64) float64 {
	n := nutation()
	t := (jdTT - T0) / 36525.0
	var fa [14]float64
	fa[0] = (485868.249036+(715923.2178+(31.8792+(0.051635+(-0.00024470)*t)*t)*t)*t)*asec2rad + pymod(1325.0*t, 1.0)*tau
	fa[1] = (1287104.793048+(1292581.0481+(-0.5532+(+0.000136+(-0.00001149)*t)*t)*t)*t)*asec2rad + pymod(99.0*t, 1.0)*tau
	fa[2] = (335779.526232+(295262.8478+(-12.7512+(-0.001037+(0.00000417)*t)*t)*t)*t)*asec2rad + pymod(1342.0*t, 1.0)*tau
	fa[3] = (1072260.703692+(1105601.2090+(-6.3706+(0.006593+(-0.00003169)*t)*t)*t)*t)*asec2rad + pymod(1236.0*t, 1.0)*tau
	fa[4] = (450160.398036+(-482890.5431+(7.4722+(0.007702+(-0.00005939)*t)*t)*t)*t)*asec2rad + pymod(-5.0*t, 1.0)*tau
	fa[5] = 4.402608842 + 2608.7903141574*t
	fa[6] = 3.176146697 + 1021.3285546211*t
	fa[7] = 1.753470314 + 628.3075849991*t
	fa[8] = 6.203480913 + 334.0612426700*t
	fa[9] = 0.599546497 + 52.9690962641*t
	fa[10] = 0.874016757 + 21.3299104960*t
	fa[11] = 5.481293872 + 7.4781598567*t
	fa[12] = 5.311886287 + 3.8133035638*t
	fa[13] = (0.024381750 + 0.00000538691*t) * t
	for i := range fa {
		fa[i] = pymod(fa[i], tau)
	}
	var a float64
	for i := 0; i < 14; i++ {
		a += n.ke1[i] * fa[i]
	}
	const se10, se11 = -0.87e-6, 0.00e-6
	c := se10 * math.Sin(a)
	c += se11 * math.Cos(a)
	c *= t
	var s0, s1 float64
	for k, row := range n.ke0t {
		var arg float64
		for i := 0; i < 14; i++ {
			arg += row[i] * fa[i]
		}
		s0 += n.se0t0[k] * math.Sin(arg)
		s1 += n.se0t1[k] * math.Cos(arg)
	}
	c += s0
	c += s1
	c *= asec2rad
	return c
}

func (t *Time) nutationAngles() {
	if t.nutDone {
		return
	}
	var dpsi, deps float64
	if t.b2000 {
		dpsi, deps = iau2000b(t.TT())
	} else {
		dpsi, deps = iau2000a(t.TT(), 5, 687, 687)
	}
	t.dpsi = dpsi * asec2rad / 1e7
	t.deps = deps * asec2rad / 1e7
	t.meanOb = meanObliquity(t.TDB()) * asec2rad
	t.nutDone = true
}

// M is the rotation ICRS -> true equator and equinox of date (N P B).
func (t *Time) M() mat3 {
	if !t.mDone {
		t.nutationAngles()
		N := nutationMatrix(t.meanOb, t.meanOb+t.deps, t.dpsi)
		P := precession(t.TDB())
		t.m = N.mul(P).mul(frameBias)
		t.mDone = true
	}
	return t.m
}

func earthRotationAngle(jdUT1, fracUT1 float64) float64 {
	th := 0.7790572732640 + 0.00273781191135448*(jdUT1-T0+fracUT1)
	return pymod(pymod(th, 1.0)+pymod(jdUT1, 1.0)+fracUT1, 1.0)
}

func (t *Time) gmst() float64 {
	theta := earthRotationAngle(t.Whole, t.UT1Frac())
	tc := (t.Whole - T0 + t.TDBFrac()) / 36525.0
	st := 0.014506 + ((((-0.0000000368*tc-0.000029956)*tc-0.00000044)*tc+1.3915817)*tc+4612.156534)*tc
	return pymod(st/54000.0+theta*24.0, 24.0)
}

// GAST is Greenwich apparent sidereal time in hours.
func (t *Time) GAST() float64 {
	if !t.gastDone {
		t.nutationAngles()
		c := eqeqComplementary(t.TT())
		eqeq := t.dpsi*math.Cos(t.meanOb) + c
		t.gast = pymod(t.gmst()+eqeq/tau*24.0, 24.0)
		t.gastDone = true
	}
	return t.gast
}

// ITRSRotation is framelib.itrs.rotation_at(t) without polar motion: GCRS -> ITRS.
func (t *Time) ITRSRotation() mat3 {
	if !t.rotDone {
		t.itrsRot = rotZ(-t.GAST() * tau / 24.0).mul(t.M())
		t.rotDone = true
	}
	return t.itrsRot
}
