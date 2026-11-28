package sky

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"strings"
)

// SPK reads a JPL SPICE kernel (.bsp) as jplephem does: a DAF file of Chebyshev segments, types 2 and 3.
type SPK struct {
	Path     string
	segments []*segment
}

type segment struct {
	startJD, endJD float64
	center, target int
	dataType       int
	init, intlen   float64
	rsize, n       int
	coeffs         []float64 // the records, n * rsize doubles
}

func (s *segment) String() string {
	return fmt.Sprintf("%d -> %d (type %d)", s.center, s.target, s.dataType)
}

// OpenSPK reads the whole kernel into memory (DE421 is 17 MB).
func OpenSPK(path string) (*SPK, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(raw) < 1024 || !strings.HasPrefix(string(raw[:8]), "DAF/SPK") {
		return nil, fmt.Errorf("%s: not a DAF/SPK file", path)
	}
	var bo binary.ByteOrder = binary.LittleEndian
	if f := string(raw[88:96]); f == "BIG-IEEE" {
		bo = binary.BigEndian
	} else if f != "LTL-IEEE" {
		return nil, fmt.Errorf("%s: unsupported DAF format %q", path, f)
	}
	nd := int(bo.Uint32(raw[8:12]))
	ni := int(bo.Uint32(raw[12:16]))
	fward := int(bo.Uint32(raw[76:80]))
	double := func(i int) float64 { return math.Float64frombits(bo.Uint64(raw[i:])) }
	word := func(addr int) float64 { return double((addr - 1) * 8) } // 1-based double-word address
	sumWords := nd + (ni+1)/2
	k := &SPK{Path: path}
	for rec := fward; rec != 0; {
		base := (rec - 1) * 1024
		if base+1024 > len(raw) {
			return nil, fmt.Errorf("%s: truncated summary record", path)
		}
		next := int(double(base))
		nsum := int(double(base + 16))
		for i := 0; i < nsum; i++ {
			off := base + 24 + i*sumWords*8
			start, end := double(off), double(off+8)
			ioff := off + nd*8
			ints := make([]int, ni)
			for j := 0; j < ni; j++ {
				ints[j] = int(int32(bo.Uint32(raw[ioff+4*j:])))
			}
			s := &segment{startJD: T0 + start/daySec, endJD: T0 + end/daySec, target: ints[0], center: ints[1],
				dataType: ints[3]}
			startI, endI := ints[4], ints[5]
			if s.dataType == 2 || s.dataType == 3 {
				s.init, s.intlen = word(endI-3), word(endI-2)
				s.rsize, s.n = int(word(endI-1)), int(word(endI))
				s.coeffs = make([]float64, s.n*s.rsize)
				for j := range s.coeffs {
					s.coeffs[j] = word(startI + j)
				}
			}
			k.segments = append(k.segments, s)
		}
		rec = next
	}
	return k, nil
}

// segmentFor is the segment skyfield would use for center -> target (the last one loaded wins).
func (k *SPK) segmentFor(center, target int) *segment {
	var found *segment
	for _, s := range k.segments {
		if s.center == center && s.target == target {
			found = s
		}
	}
	return found
}

// compute is jplephem's Segment.generate: position (km) and velocity (km/day) at TDB whole + fraction.
func (s *segment) compute(tdb, tdb2 float64) (vec3, vec3, error) {
	if s.dataType != 2 && s.dataType != 3 {
		return vec3{}, vec3{}, fmt.Errorf("SPK data type %d not yet supported", s.dataType)
	}
	comps := 3
	if s.dataType == 3 {
		comps = 6
	}
	ncoef := (s.rsize - 2) / comps
	index1, offset1 := pydivmod((tdb-T0)*daySec-s.init, s.intlen)
	index2, offset2 := pydivmod(tdb2*daySec, s.intlen)
	index3, offset := pydivmod(offset1+offset2, s.intlen)
	index := int(index1 + index2 + index3)
	if index < 0 || index > s.n {
		return vec3{}, vec3{}, &RangeError{s}
	}
	if index == s.n {
		index--
		offset += s.intlen
	}
	rec := s.coeffs[index*s.rsize+2 : (index+1)*s.rsize]
	sv := 2.0*offset/s.intlen - 1.0
	s2 := 2.0 * sv
	var out [6]float64
	var rates [6]float64
	for c := 0; c < comps; c++ {
		co := rec[c*ncoef : (c+1)*ncoef]
		// coefficients from the highest degree down, as jplephem reverses them
		w0, w1 := 0.0, 0.0
		wlist := make([]float64, 0, ncoef)
		for d := ncoef - 1; d >= 1; d-- {
			w2 := w1
			w1 = w0
			w0 = co[d] + (s2*w1 - w2)
			wlist = append(wlist, w1)
		}
		out[c] = co[0] + (sv*w0 - w1)
		dw0, dw1 := 0.0, 0.0
		for _, w := range wlist {
			dw2 := dw1
			dw1 = dw0
			dw0 = 2.0*w + dw1*s2 - dw2
		}
		r := w0 + sv*dw0 - dw1
		r /= s.intlen
		r *= 2.0
		r *= daySec
		rates[c] = r
	}
	if s.dataType == 3 {
		// skyfield's ChebyshevPositionVelocity: the stored velocity (km/s), not the derivative
		return vec3{out[0], out[1], out[2]}, vec3{out[3] * daySec, out[4] * daySec, out[5] * daySec}, nil
	}
	return vec3{out[0], out[1], out[2]}, vec3{rates[0], rates[1], rates[2]}, nil
}

// RangeError: the date is outside the ephemeris (skyfield's EphemerisRangeError).
type RangeError struct{ s *segment }

func (e *RangeError) Error() string {
	y0, m0, d0 := calendarDate(int(math.Floor(e.s.startJD + 0.5)))
	y1, m1, d1 := calendarDate(int(math.Floor(e.s.endJD + 0.5)))
	return fmt.Sprintf("ephemeris segment only covers dates %04d-%02d-%02d through %04d-%02d-%02d", y0, m0, d0, y1, m1, d1)
}
