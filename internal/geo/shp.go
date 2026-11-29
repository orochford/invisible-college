package geo

// A minimal ESRI shapefile reader for point-in-polygon lookups in files the user provides (WDPA protected
// areas, IUCN range maps): the .shp's polygon records (types 5, 15 and 25), streamed once per lookup with a
// bounding-box test before any ring is read, and the .dbf's attributes of the records that matched. The
// polygons are only ever read, never copied.

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
)

// Point is a longitude and latitude (the shapefiles are in EPSG:4326).
type Point struct{ Lon, Lat float64 }

// Shapefile is an open .shp with its .dbf.
type Shapefile struct {
	Path   string
	shp    *os.File
	dbf    *os.File
	fields []dbfField
	nrec   int
	hdr    int
	reclen int
}

type dbfField struct {
	name   string
	off, n int
}

// OpenShapefile opens path (the .shp) and the .dbf beside it.
func OpenShapefile(path string) (*Shapefile, error) {
	shp, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	s := &Shapefile{Path: path, shp: shp}
	var h [100]byte
	if _, err := io.ReadFull(shp, h[:]); err != nil || binary.BigEndian.Uint32(h[0:4]) != 9994 {
		shp.Close()
		return nil, fmt.Errorf("%s: not a shapefile", path)
	}
	base := strings.TrimSuffix(path, ".shp")
	for _, ext := range []string{".dbf", ".DBF"} {
		if d, err := os.Open(base + ext); err == nil {
			s.dbf = d
			break
		}
	}
	if s.dbf != nil {
		if err := s.readDBFHeader(); err != nil {
			s.Close()
			return nil, err
		}
	}
	return s, nil
}

// Close closes both files.
func (s *Shapefile) Close() {
	s.shp.Close()
	if s.dbf != nil {
		s.dbf.Close()
	}
}

func (s *Shapefile) readDBFHeader() error {
	var h [32]byte
	if _, err := s.dbf.ReadAt(h[:], 0); err != nil {
		return fmt.Errorf("dbf header: %w", err)
	}
	s.nrec = int(binary.LittleEndian.Uint32(h[4:8]))
	s.hdr = int(binary.LittleEndian.Uint16(h[8:10]))
	s.reclen = int(binary.LittleEndian.Uint16(h[10:12]))
	if s.hdr < 33 || s.hdr > 1<<20 {
		return errors.New("dbf header: bad size")
	}
	desc := make([]byte, s.hdr-32)
	if _, err := s.dbf.ReadAt(desc, 32); err != nil {
		return fmt.Errorf("dbf fields: %w", err)
	}
	off := 1 // the deletion flag
	for i := 0; i+32 <= len(desc) && desc[i] != 0x0d; i += 32 {
		name := strings.TrimRight(string(desc[i:i+11]), "\x00 ")
		n := int(desc[i+16])
		s.fields = append(s.fields, dbfField{strings.ToUpper(name), off, n})
		off += n
	}
	return nil
}

// Attrs are a record's attributes (0-based record index), keyed by upper-case field name.
func (s *Shapefile) Attrs(rec int) (map[string]string, error) {
	out := map[string]string{}
	if s.dbf == nil || rec < 0 || rec >= s.nrec {
		return out, nil
	}
	b := make([]byte, s.reclen)
	if _, err := s.dbf.ReadAt(b, int64(s.hdr+rec*s.reclen)); err != nil {
		return nil, err
	}
	for _, f := range s.fields {
		if f.off+f.n <= len(b) {
			out[f.name] = strings.TrimSpace(string(b[f.off : f.off+f.n]))
		}
	}
	return out, nil
}

// Containing streams the polygons and calls fn(record, point index) for each polygon that contains one of the
// points (0-based record index, in file order). fn returning false stops the scan.
func (s *Shapefile) Containing(pts []Point, fn func(rec, pt int) bool) error {
	if len(pts) == 0 {
		return nil
	}
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for _, p := range pts {
		minX, maxX = math.Min(minX, p.Lon), math.Max(maxX, p.Lon)
		minY, maxY = math.Min(minY, p.Lat), math.Max(maxY, p.Lat)
	}
	if _, err := s.shp.Seek(100, io.SeekStart); err != nil {
		return err
	}
	r := bufio.NewReaderSize(s.shp, 1<<20)
	var rh [8]byte
	buf := make([]byte, 0, 1<<16)
	for rec := 0; ; rec++ {
		if _, err := io.ReadFull(r, rh[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		n := int(binary.BigEndian.Uint32(rh[4:8])) * 2
		if n < 4 || n > 1<<30 {
			return fmt.Errorf("%s: record %d: bad length", s.Path, rec)
		}
		// the shape type and bounding box first: most records are skipped there
		head := 4 + 32
		if n < head {
			if _, err := r.Discard(n); err != nil {
				return err
			}
			continue
		}
		var hb [36]byte
		if _, err := io.ReadFull(r, hb[:]); err != nil {
			return err
		}
		typ := binary.LittleEndian.Uint32(hb[0:4])
		f := func(i int) float64 { return math.Float64frombits(binary.LittleEndian.Uint64(hb[4+8*i:])) }
		bx0, by0, bx1, by1 := f(0), f(1), f(2), f(3)
		poly := typ == 5 || typ == 15 || typ == 25
		if !poly || bx1 < minX || bx0 > maxX || by1 < minY || by0 > maxY {
			if _, err := r.Discard(n - head); err != nil {
				return err
			}
			continue
		}
		var inBox []int
		for i, p := range pts {
			if p.Lon >= bx0 && p.Lon <= bx1 && p.Lat >= by0 && p.Lat <= by1 {
				inBox = append(inBox, i)
			}
		}
		if cap(buf) < n-head {
			buf = make([]byte, n-head)
		}
		body := buf[:n-head]
		if _, err := io.ReadFull(r, body); err != nil {
			return err
		}
		if len(inBox) == 0 || len(body) < 8 {
			continue
		}
		nParts, nPoints := int(binary.LittleEndian.Uint32(body[0:4])), int(binary.LittleEndian.Uint32(body[4:8]))
		if nParts <= 0 || nPoints <= 0 || 8+4*nParts+16*nPoints > len(body) {
			continue
		}
		parts := make([]int, nParts+1)
		for i := 0; i < nParts; i++ {
			parts[i] = int(binary.LittleEndian.Uint32(body[8+4*i:]))
		}
		parts[nParts] = nPoints
		xy := body[8+4*nParts:]
		px := func(i int) (float64, float64) {
			return math.Float64frombits(binary.LittleEndian.Uint64(xy[16*i:])), math.Float64frombits(binary.LittleEndian.Uint64(xy[16*i+8:]))
		}
		for _, pi := range inBox {
			p := pts[pi]
			in := false
			for k := 0; k < nParts; k++ {
				a, b := parts[k], parts[k+1]
				if a < 0 || b > nPoints || a >= b {
					continue
				}
				jx, jy := px(b - 1)
				for i := a; i < b; i++ {
					ix, iy := px(i)
					if (iy > p.Lat) != (jy > p.Lat) && p.Lon < (jx-ix)*(p.Lat-iy)/(jy-iy)+ix {
						in = !in
					}
					jx, jy = ix, iy
				}
			}
			if in && !fn(rec, pi) {
				return nil
			}
		}
	}
}
