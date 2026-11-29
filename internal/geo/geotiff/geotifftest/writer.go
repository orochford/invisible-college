// Package geotifftest writes small GeoTIFFs for tests (fixture tiles for the habitat sampling and the HTTP
// range reader): tiled or stripped, either byte order, BigTIFF, compression none, Deflate, LZW or PackBits,
// predictors 1-3, integer or float samples, pixel scale and tie point, a nodata value and an EPSG code.
package geotifftest

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"math"
	"sort"
	"strconv"
)

// Spec is the raster to write. Values are row-major, W*H.
type Spec struct {
	W, H          int
	Values        []float64
	Bits          int // 8, 16, 32, 64
	Format        int // 1 unsigned, 2 signed, 3 float
	TileW, TileH  int // 0: strips of RowsPerStrip rows
	RowsPerStrip  int
	Compression   int // 1, 5 (LZW), 8 (Deflate), 32773 (PackBits)
	Predictor     int // 1, 2, 3
	BigEndian     bool
	BigTIFF       bool
	Origin        [2]float64 // model X, Y of the upper-left corner
	Scale         [2]float64 // pixel size in X and Y (positive)
	EPSG          int        // 4326 (geographic) or a projected code
	Projected     bool
	ModelType     int // overrides the model type key (32767: user-defined, as GHSL's tiles declare)
	PixelIsPoint  bool
	NoData        *float64
	SparseBlock   int // a block index written with no data (byte count 0), -1 for none
	sparseEnabled bool
}

type entry struct {
	tag, typ uint16
	count    uint64
	data     []byte
}

// Write is the file's bytes.
func Write(s Spec) []byte {
	var order binary.ByteOrder = binary.LittleEndian
	if s.BigEndian {
		order = binary.BigEndian
	}
	if s.Bits == 0 {
		s.Bits = 8
	}
	if s.Format == 0 {
		s.Format = 1
	}
	if s.Compression == 0 {
		s.Compression = 1
	}
	if s.Predictor == 0 {
		s.Predictor = 1
	}
	bw, bh := s.TileW, s.TileH
	tiled := bw > 0
	if !tiled {
		bw = s.W
		bh = s.RowsPerStrip
		if bh <= 0 {
			bh = s.H
		}
	}
	across, down := (s.W+bw-1)/bw, (s.H+bh-1)/bh
	if !tiled {
		across = 1
	}
	bps := s.Bits / 8
	var blocks [][]byte
	for by := 0; by < down; by++ {
		for bx := 0; bx < across; bx++ {
			rows := bh
			if !tiled && (by+1)*bh > s.H {
				rows = s.H - by*bh
			}
			raw := make([]byte, bw*rows*bps)
			for r := 0; r < rows; r++ {
				for c := 0; c < bw; c++ {
					x, y := bx*bw+c, by*bh+r
					v := 0.0
					if x < s.W && y < s.H {
						v = s.Values[y*s.W+x]
					} else if s.NoData != nil {
						v = *s.NoData
					}
					put(raw[(r*bw+c)*bps:], v, s.Bits, s.Format, order)
				}
			}
			switch s.Predictor {
			case 2:
				for r := 0; r < rows; r++ {
					row := raw[r*bw*bps : (r+1)*bw*bps]
					for i := bw - 1; i >= 1; i-- {
						a, b := row[(i-1)*bps:i*bps], row[i*bps:(i+1)*bps]
						switch bps {
						case 1:
							b[0] -= a[0]
						case 2:
							order.PutUint16(b, order.Uint16(b)-order.Uint16(a))
						case 4:
							order.PutUint32(b, order.Uint32(b)-order.Uint32(a))
						case 8:
							order.PutUint64(b, order.Uint64(b)-order.Uint64(a))
						}
					}
				}
			case 3:
				out := make([]byte, len(raw))
				for r := 0; r < rows; r++ {
					row := raw[r*bw*bps : (r+1)*bw*bps]
					dst := out[r*bw*bps : (r+1)*bw*bps]
					for i := 0; i < bw; i++ {
						for b := 0; b < bps; b++ {
							var v byte
							if s.BigEndian {
								v = row[i*bps+b]
							} else {
								v = row[i*bps+(bps-1-b)]
							}
							dst[b*bw+i] = v
						}
					}
					for i := len(dst) - 1; i >= 1; i-- {
						dst[i] -= dst[i-1]
					}
				}
				raw = out
			}
			blocks = append(blocks, compress(s.Compression, raw))
		}
	}
	var es []entry
	short := func(tag uint16, v ...int) {
		b := make([]byte, 2*len(v))
		for i, x := range v {
			order.PutUint16(b[2*i:], uint16(x))
		}
		es = append(es, entry{tag, 3, uint64(len(v)), b})
	}
	doubles := func(tag uint16, v ...float64) {
		b := make([]byte, 8*len(v))
		for i, x := range v {
			order.PutUint64(b[8*i:], math.Float64bits(x))
		}
		es = append(es, entry{tag, 12, uint64(len(v)), b})
	}
	short(256, s.W)
	short(257, s.H)
	short(258, s.Bits)
	short(259, s.Compression)
	short(262, 1)
	short(277, 1)
	short(284, 1)
	short(317, s.Predictor)
	short(339, s.Format)
	if tiled {
		short(322, bw)
		short(323, bh)
	} else {
		short(278, bh)
	}
	sx, sy := s.Scale[0], s.Scale[1]
	if sx == 0 {
		sx, sy = 1, 1
	}
	doubles(33550, sx, sy, 0)
	doubles(33922, 0, 0, 0, s.Origin[0], s.Origin[1], 0)
	raster := 1
	if s.PixelIsPoint {
		raster = 2
	}
	model := 2
	if s.Projected {
		model = 1
	}
	if s.ModelType != 0 {
		model = s.ModelType
	}
	keys := []int{1, 1, 0, 3, 1024, 0, 1, model, 1025, 0, 1, raster}
	if s.Projected {
		keys = append(keys, 3072, 0, 1, s.EPSG)
	} else {
		keys = append(keys, 2048, 0, 1, s.EPSG)
	}
	short(34735, keys...)
	if s.NoData != nil {
		txt := []byte(strconv.FormatFloat(*s.NoData, 'g', -1, 64) + "\x00")
		es = append(es, entry{42113, 2, uint64(len(txt)), txt})
	}
	offTag, cntTag := uint16(324), uint16(325)
	if !tiled {
		offTag, cntTag = 273, 279
	}
	// layout: header, IFD, out-of-line tag data, blocks
	hdr, ent, ptr := 8, 12, 4
	if s.BigTIFF {
		hdr, ent, ptr = 16, 20, 8
	}
	offType := uint16(4)
	if s.BigTIFF {
		offType = 16
	}
	es = append(es, entry{offTag, offType, uint64(len(blocks)), make([]byte, len(blocks)*ptr)},
		entry{cntTag, offType, uint64(len(blocks)), make([]byte, len(blocks)*ptr)})
	sort.Slice(es, func(i, j int) bool { return es[i].tag < es[j].tag })
	nSize := 2
	if s.BigTIFF {
		nSize = 8
	}
	ifdLen := nSize + len(es)*ent + ptr
	extra := hdr + ifdLen
	extOff := map[uint16]int{}
	for _, e := range es {
		if len(e.data) > ptr {
			extOff[e.tag] = extra
			extra += len(e.data)
			extra += extra % 2
		}
	}
	// block offsets and counts
	putPtr := func(b []byte, v uint64) {
		if s.BigTIFF {
			order.PutUint64(b, v)
		} else {
			order.PutUint32(b, uint32(v))
		}
	}
	for i := range es {
		at := extra
		for k, bl := range blocks {
			switch es[i].tag {
			case offTag:
				putPtr(es[i].data[k*ptr:], uint64(at))
			case cntTag:
				n := uint64(len(bl))
				if s.sparseEnabled && k == s.SparseBlock {
					n = 0
				}
				putPtr(es[i].data[k*ptr:], n)
			}
			at += len(bl)
		}
	}
	var buf bytes.Buffer
	if s.BigEndian {
		buf.WriteString("MM")
	} else {
		buf.WriteString("II")
	}
	b := make([]byte, 8)
	if s.BigTIFF {
		order.PutUint16(b, 43)
		buf.Write(b[:2])
		order.PutUint16(b, 8)
		buf.Write(b[:2])
		order.PutUint16(b, 0)
		buf.Write(b[:2])
		order.PutUint64(b, uint64(hdr))
		buf.Write(b[:8])
		order.PutUint64(b, uint64(len(es)))
		buf.Write(b[:8])
	} else {
		order.PutUint16(b, 42)
		buf.Write(b[:2])
		order.PutUint32(b, uint32(hdr))
		buf.Write(b[:4])
		order.PutUint16(b, uint16(len(es)))
		buf.Write(b[:2])
	}
	for _, e := range es {
		order.PutUint16(b, e.tag)
		buf.Write(b[:2])
		order.PutUint16(b, e.typ)
		buf.Write(b[:2])
		v := make([]byte, ptr)
		if s.BigTIFF {
			order.PutUint64(b, e.count)
			buf.Write(b[:8])
		} else {
			order.PutUint32(b, uint32(e.count))
			buf.Write(b[:4])
		}
		if len(e.data) <= ptr {
			copy(v, e.data)
		} else {
			putPtr(v, uint64(extOff[e.tag]))
		}
		buf.Write(v)
	}
	buf.Write(make([]byte, ptr)) // no next IFD
	for _, e := range es {
		if len(e.data) > ptr {
			for buf.Len() < extOff[e.tag] {
				buf.WriteByte(0)
			}
			buf.Write(e.data)
		}
	}
	for buf.Len() < extra {
		buf.WriteByte(0)
	}
	for _, bl := range blocks {
		buf.Write(bl)
	}
	return buf.Bytes()
}

// Sparse marks one block as written with no data (byte count 0).
func (s Spec) Sparse(block int) Spec { s.SparseBlock, s.sparseEnabled = block, true; return s }

func put(b []byte, v float64, bits, format int, order binary.ByteOrder) {
	switch {
	case format == 3 && bits == 32:
		order.PutUint32(b, math.Float32bits(float32(v)))
	case format == 3:
		order.PutUint64(b, math.Float64bits(v))
	case bits == 8:
		b[0] = byte(int64(v))
	case bits == 16:
		order.PutUint16(b, uint16(int64(v)))
	default:
		order.PutUint32(b, uint32(int64(v)))
	}
}

func compress(method int, raw []byte) []byte {
	switch method {
	case 8:
		var b bytes.Buffer
		w := zlib.NewWriter(&b)
		w.Write(raw)
		w.Close()
		return b.Bytes()
	case 5:
		return lzwTIFF(raw)
	case 32773:
		var out []byte
		for i := 0; i < len(raw); {
			n := min(128, len(raw)-i)
			out = append(out, byte(n-1))
			out = append(out, raw[i:i+n]...)
			i += n
		}
		return out
	}
	return raw
}

// lzwTIFF is TIFF's LZW (MSB first, codes widen one code early, clear 256, end 257).
func lzwTIFF(src []byte) []byte {
	var out []byte
	var acc uint32
	var nbits uint
	width := uint(9)
	emit := func(code int) {
		acc = acc<<width | uint32(code)
		nbits += width
		for nbits >= 8 {
			out = append(out, byte(acc>>(nbits-8)))
			nbits -= 8
		}
	}
	dict := map[string]int{}
	reset := func() {
		dict = map[string]int{}
		for i := 0; i < 256; i++ {
			dict[string([]byte{byte(i)})] = i
		}
		width = 9
	}
	reset()
	emit(256)
	next := 258
	w := ""
	for _, c := range src {
		wc := w + string([]byte{c})
		if _, ok := dict[wc]; ok {
			w = wc
			continue
		}
		emit(dict[w])
		dict[wc] = next
		next++
		if next >= 1<<width && width < 12 { // TIFF's early change (the decoder widens one code early)
			width++
		}
		if next >= 4093 {
			emit(256)
			reset()
			next = 258
		}
		w = string([]byte{c})
	}
	if w != "" {
		emit(dict[w])
		if next++; next >= 1<<width && width < 12 {
			width++
		}
	}
	emit(257)
	if nbits > 0 {
		out = append(out, byte(acc<<(8-nbits)))
	}
	return out
}
