package clijobs

import (
	"errors"
	"math"
)

// MGRS grid references to latitude/longitude, for geocode's "coordinates written in the text". Python uses the
// mgrs package (1.6, NGA's GeoTrans 3.10 C++ kernels); the grid rules here are GeoTrans 3.10's MGRS::toUTM and
// breakMGRSString (WGS84 "AA" lettering, the latitude band table, the centre of the square, the same errors,
// a point just outside its band accepted when it lies in the next band). UTM to latitude/longitude is the
// Krüger series (6th order), as GeoTrans's TransverseMercator; it agrees with GeoTrans to about 1e-9 degrees,
// far below the precision of the REAL columns the result is stored in. UPS (bands A, B, Y, Z) isn't needed:
// geocode's pattern only takes bands C-X.

var errMGRS = errors.New("MGRS string error")

type latBand struct {
	minNorthing, north, south, offset float64
}

// GeoTrans Latitude_Band_Table: min northing, north and south latitude, northing offset.
var latBands = map[byte]latBand{
	'C': {1100000, -72, -80.5, 0}, 'D': {2000000, -64, -72, 2000000}, 'E': {2800000, -56, -64, 2000000},
	'F': {3700000, -48, -56, 2000000}, 'G': {4600000, -40, -48, 4000000}, 'H': {5500000, -32, -40, 4000000},
	'J': {6400000, -24, -32, 6000000}, 'K': {7300000, -16, -24, 6000000}, 'L': {8200000, -8, -16, 8000000},
	'M': {9100000, 0, -8, 8000000}, 'N': {0, 8, 0, 0}, 'P': {800000, 16, 8, 0}, 'Q': {1700000, 24, 16, 0},
	'R': {2600000, 32, 24, 2000000}, 'S': {3500000, 40, 32, 2000000}, 'T': {4400000, 48, 40, 4000000},
	'U': {5300000, 56, 48, 4000000}, 'V': {6200000, 64, 56, 6000000}, 'W': {7000000, 72, 64, 6000000},
	'X': {7900000, 84.5, 72, 6000000},
}

// mgrsToLatLon converts "37SFU271345" (zone, band, two square letters, an even number of digits).
func mgrsToLatLon(s string) (float64, float64, error) {
	i := 0
	for i < len(s) && i < 2 && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 || len(s) < i+3 {
		return 0, 0, errMGRS
	}
	zone := 0
	for _, c := range s[:i] {
		zone = zone*10 + int(c-'0')
	}
	band, l1, l2 := s[i], s[i+1], s[i+2]
	digits := s[i+3:]
	for _, c := range []byte{band, l1, l2} {
		if c < 'A' || c > 'Z' || c == 'I' || c == 'O' {
			return 0, 0, errMGRS
		}
	}
	if len(digits)%2 != 0 || len(digits) > 10 {
		return 0, 0, errMGRS
	}
	for _, c := range []byte(digits) {
		if c < '0' || c > '9' {
			return 0, 0, errMGRS
		}
	}
	if zone < 1 || zone > 60 {
		return 0, 0, errMGRS
	}
	b, ok := latBands[band]
	if !ok {
		return 0, 0, errMGRS
	}
	if band == 'X' && (zone == 32 || zone == 34 || zone == 36) {
		return 0, 0, errMGRS
	}
	prec := len(digits) / 2
	mult := math.Pow(10, float64(5-prec))
	east, north := 50000.0, 50000.0 // the centre of the square (NGA.SIG.0012)
	if prec > 0 {
		east = float64(atoiPy(digits[:prec]))*mult + mult*0.5
		north = float64(atoiPy(digits[prec:]))*mult + mult*0.5
	}
	if band == 'V' && zone == 31 && l1 > 'D' {
		return 0, 0, errMGRS
	}
	set := zone % 6
	if set == 0 {
		set = 6
	}
	var low, high byte
	switch set {
	case 1, 4:
		low, high = 'A', 'H'
	case 2, 5:
		low, high = 'J', 'R'
	default:
		low, high = 'S', 'Z'
	}
	pattern := 0.0
	if set%2 == 0 {
		pattern = 500000
	}
	if l1 < low || l1 > high || l2 > 'V' {
		return 0, 0, errMGRS
	}
	gridE := float64(l1-low+1) * 100000
	if low == 'J' && l1 > 'O' {
		gridE -= 100000
	}
	row := float64(l2-'A') * 100000
	if l2 > 'O' {
		row -= 100000
	}
	if l2 > 'I' {
		row -= 100000
	}
	if row >= 2000000 {
		row -= 2000000
	}
	gridN := row - pattern
	if gridN < 0 {
		gridN += 2000000
	}
	gridN += b.offset
	if gridN < b.minNorthing {
		gridN += 2000000
	}
	east += gridE
	north += gridN
	// UTM::convertToGeodetic's range checks
	if east < 100000 || east > 900000 || north < 0 || north > 10000000 {
		return 0, 0, errMGRS
	}
	south := band < 'N'
	lat, lon := utmToLatLon(zone, south, east, north)
	const eps = 1.75e-7 * 180 / math.Pi
	if lat < -80.5-eps || lat >= 84.5+eps {
		return 0, 0, errMGRS
	}
	// the point must lie in its latitude band, give or take one unit of the reference's precision in degrees,
	// or in the next band (GeoTrans then only warns)
	border := 1 / (100000 / math.Pow(10, float64(5-prec)))
	if !inBand(band, lat, border) {
		prev, next := band-1, band+1
		if band == 'C' {
			prev = band
		}
		if band == 'X' {
			next = band
		}
		if prev == 'I' || prev == 'O' {
			prev--
		}
		if next == 'I' || next == 'O' {
			next++
		}
		if !inBand(prev, lat, border) && !inBand(next, lat, border) {
			return 0, 0, errMGRS
		}
	}
	return lat, lon, nil
}

func inBand(band byte, lat, border float64) bool {
	b, ok := latBands[band]
	return ok && b.south-border <= lat && lat <= b.north+border
}

// utmToLatLon: inverse Transverse Mercator on WGS84 (Krüger n-series, Karney's tau iteration).
func utmToLatLon(zone int, south bool, easting, northing float64) (float64, float64) {
	const (
		a  = 6378137.0
		f  = 1 / 298.257223563
		k0 = 0.9996
	)
	n := f / (2 - f)
	n2, n3 := n*n, n*n*n
	n4, n5, n6 := n2*n2, n2*n3, n3*n3
	A := a / (1 + n) * (1 + n2/4 + n4/64 + n6/256)
	beta := [6]float64{
		n/2 - 2*n2/3 + 37*n3/96 - n4/360 - 81*n5/512 + 96199*n6/604800,
		n2/48 + n3/15 - 437*n4/1440 + 46*n5/105 - 1118711*n6/3870720,
		17*n3/480 - 37*n4/840 - 209*n5/4480 + 5569*n6/90720,
		4397*n4/161280 - 11*n5/504 - 830251*n6/7257600,
		4583*n5/161280 - 108847*n6/3991680,
		20648693 * n6 / 638668800,
	}
	x := easting - 500000
	y := northing
	if south {
		y -= 10000000
	}
	xi, eta := y/(k0*A), x/(k0*A)
	xi1, eta1 := xi, eta
	for j := 1; j <= 6; j++ {
		jj := float64(2 * j)
		xi1 -= beta[j-1] * math.Sin(jj*xi) * math.Cosh(jj*eta)
		eta1 -= beta[j-1] * math.Cos(jj*xi) * math.Sinh(jj*eta)
	}
	lon0 := float64(zone-1)*6 - 180 + 3
	lon := lon0 + math.Atan2(math.Sinh(eta1), math.Cos(xi1))*180/math.Pi
	if lon > 180 {
		lon -= 360
	} else if lon <= -180 {
		lon += 360
	}
	// conformal latitude chi, then tau = tan(phi) by Newton's method
	tauP := math.Sin(xi1) / math.Sqrt(math.Pow(math.Sinh(eta1), 2)+math.Pow(math.Cos(xi1), 2))
	e2 := f * (2 - f)
	e := math.Sqrt(e2)
	tau := tauP
	for i := 0; i < 10; i++ {
		s1 := math.Sqrt(1 + tau*tau)
		sigma := math.Sinh(e * math.Atanh(e*tau/s1))
		taui := tau*math.Sqrt(1+sigma*sigma) - sigma*s1
		d := (tauP - taui) / math.Sqrt(1+taui*taui) * (1 + (1-e2)*tau*tau) / ((1 - e2) * s1)
		tau += d
		if math.Abs(d) < 1e-14 {
			break
		}
	}
	lat := math.Atan(tau) * 180 / math.Pi
	return lat, lon
}
