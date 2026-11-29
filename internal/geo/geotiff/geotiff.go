// Package geotiff reads single values out of GeoTIFF rasters, in pure Go (no GDAL, no cgo: the main binary is
// built with CGO_ENABLED=0). It reads only what a lookup needs: the first image (full resolution) of a classic
// TIFF or BigTIFF, its georeferencing (pixel scale and tie point, or a model transformation, and the EPSG code
// from the GeoKey directory), the nodata value, and the one tile or strip that holds a pixel. Over an
// io.ReaderAt that does HTTP range requests this reads a cloud-optimised GeoTIFF (ESA WorldCover, ETOPO) a few
// tens of kilobytes at a time instead of downloading the file.
//
// Supported: tiles and strips, chunky or planar samples (the first sample is read), compression none, LZW,
// Deflate (8 and 32946) and PackBits, predictors 1 (none), 2 (horizontal) and 3 (floating point), unsigned and
// signed integers of 8, 16 and 32 bits, 32- and 64-bit floats, either byte order. Anything else is an error
// that names what is missing.
package geotiff

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/image/tiff/lzw"
)

// TIFF tags used here.
const (
	tImageWidth      = 256
	tImageLength     = 257
	tBitsPerSample   = 258
	tCompression     = 259
	tStripOffsets    = 273
	tSamplesPerPixel = 277
	tRowsPerStrip    = 278
	tStripByteCounts = 279
	tPlanarConfig    = 284
	tPredictor       = 317
	tTileWidth       = 322
	tTileLength      = 323
	tTileOffsets     = 324
	tTileByteCounts  = 325
	tSampleFormat    = 339
	tModelPixelScale = 33550
	tModelTiepoint   = 33922
	tModelTransform  = 34264
	tGeoKeyDirectory = 34735
	tGDALNoData      = 42113
)

// Image is the first image of a GeoTIFF, ready for pixel reads.
type Image struct {
	r     io.ReaderAt
	order binary.ByteOrder

	Width, Height int
	// BlockW, BlockH are the tile size (a strip is the full width and RowsPerStrip rows)
	BlockW, BlockH int
	tiled          bool
	offsets        []uint64
	counts         []uint64
	Compression    int
	Predictor      int
	Bits           int
	SampleFormat   int // 1 unsigned, 2 signed, 3 float
	Samples        int
	Planar         int

	// georeferencing: pixel (col, row) -> model (X, Y) = A*col + B*row + C, D*col + E*row + F, at the pixel's
	// corner (PixelIsArea) or centre (PixelIsPoint, shifted here so that (col+0.5, row+0.5) is the centre)
	A, B, C, D, E, F float64
	Georef           bool
	// EPSG is the model's coordinate system: the geographic (2048) or projected (3072) code, 0 when not given
	EPSG       int
	ModelType  int // 1 projected, 2 geographic
	PixelPoint bool
	NoData     *float64

	mu    sync.Mutex
	cache map[int][]float64
	lru   []int // block ids, oldest first
	// MaxBlocks is how many decoded blocks are kept (default 16)
	MaxBlocks int
}

// Open reads the header and first image directory.
func Open(r io.ReaderAt) (*Image, error) {
	head := make([]byte, 16)
	if _, err := r.ReadAt(head[:8], 0); err != nil {
		return nil, fmt.Errorf("geotiff: header: %w", err)
	}
	im := &Image{r: r, MaxBlocks: 16, cache: map[int][]float64{}}
	switch string(head[:2]) {
	case "II":
		im.order = binary.LittleEndian
	case "MM":
		im.order = binary.BigEndian
	default:
		return nil, errors.New("geotiff: not a TIFF file")
	}
	var ifd uint64
	big := false
	switch im.order.Uint16(head[2:4]) {
	case 42:
		ifd = uint64(im.order.Uint32(head[4:8]))
	case 43:
		big = true
		if _, err := r.ReadAt(head, 0); err != nil {
			return nil, fmt.Errorf("geotiff: BigTIFF header: %w", err)
		}
		ifd = im.order.Uint64(head[8:16])
	default:
		return nil, errors.New("geotiff: not a TIFF file")
	}
	tags, err := im.readIFD(ifd, big)
	if err != nil {
		return nil, err
	}
	if err := im.setup(tags); err != nil {
		return nil, err
	}
	return im, nil
}

type field struct {
	typ   uint16
	count uint64
	data  []byte
}

var typeSize = map[uint16]int{1: 1, 2: 1, 3: 2, 4: 4, 5: 8, 6: 1, 7: 1, 8: 2, 9: 4, 10: 8, 11: 4, 12: 8, 16: 8, 17: 8, 18: 8}

func (im *Image) readIFD(off uint64, big bool) (map[uint16]field, error) {
	nSize, entSize, ptrSize := 2, 12, 4
	if big {
		nSize, entSize, ptrSize = 8, 20, 8
	}
	nb := make([]byte, nSize)
	if _, err := im.r.ReadAt(nb, int64(off)); err != nil {
		return nil, fmt.Errorf("geotiff: directory: %w", err)
	}
	var n uint64
	if big {
		n = im.order.Uint64(nb)
	} else {
		n = uint64(im.order.Uint16(nb))
	}
	if n == 0 || n > 4096 {
		return nil, fmt.Errorf("geotiff: implausible directory of %d entries", n)
	}
	ents := make([]byte, int(n)*entSize)
	if _, err := im.r.ReadAt(ents, int64(off)+int64(nSize)); err != nil {
		return nil, fmt.Errorf("geotiff: directory entries: %w", err)
	}
	tags := map[uint16]field{}
	for i := 0; i < int(n); i++ {
		e := ents[i*entSize : (i+1)*entSize]
		tag, typ := im.order.Uint16(e[0:2]), im.order.Uint16(e[2:4])
		var count uint64
		var val []byte
		if big {
			count, val = im.order.Uint64(e[4:12]), e[12:20]
		} else {
			count, val = uint64(im.order.Uint32(e[4:8])), e[8:12]
		}
		sz := typeSize[typ]
		if sz == 0 {
			continue // a type this reader has no use for
		}
		total := uint64(sz) * count
		if total > 64<<20 {
			return nil, fmt.Errorf("geotiff: tag %d too large (%d bytes)", tag, total)
		}
		var data []byte
		if total <= uint64(ptrSize) {
			data = append([]byte{}, val[:total]...)
		} else {
			var at uint64
			if big {
				at = im.order.Uint64(val)
			} else {
				at = uint64(im.order.Uint32(val))
			}
			data = make([]byte, total)
			if _, err := im.r.ReadAt(data, int64(at)); err != nil {
				return nil, fmt.Errorf("geotiff: tag %d: %w", tag, err)
			}
		}
		tags[tag] = field{typ, count, data}
	}
	return tags, nil
}

func (im *Image) ints(f field) []uint64 {
	sz := typeSize[f.typ]
	out := make([]uint64, 0, f.count)
	for i := 0; i < int(f.count); i++ {
		b := f.data[i*sz : (i+1)*sz]
		switch f.typ {
		case 1, 6, 7:
			out = append(out, uint64(b[0]))
		case 3, 8:
			out = append(out, uint64(im.order.Uint16(b)))
		case 4, 9:
			out = append(out, uint64(im.order.Uint32(b)))
		case 16, 17, 18:
			out = append(out, im.order.Uint64(b))
		}
	}
	return out
}

func (im *Image) floats(f field) []float64 {
	sz := typeSize[f.typ]
	out := make([]float64, 0, f.count)
	for i := 0; i < int(f.count); i++ {
		b := f.data[i*sz : (i+1)*sz]
		switch f.typ {
		case 12:
			out = append(out, math.Float64frombits(im.order.Uint64(b)))
		case 11:
			out = append(out, float64(math.Float32frombits(im.order.Uint32(b))))
		case 5:
			out = append(out, float64(im.order.Uint32(b[:4]))/float64(im.order.Uint32(b[4:])))
		default:
			out = append(out, float64(im.ints(field{f.typ, 1, b})[0]))
		}
	}
	return out
}

func (im *Image) one(tags map[uint16]field, tag uint16, def int) int {
	f, ok := tags[tag]
	if !ok || f.count == 0 {
		return def
	}
	return int(im.ints(f)[0])
}

func (im *Image) setup(tags map[uint16]field) error {
	im.Width, im.Height = im.one(tags, tImageWidth, 0), im.one(tags, tImageLength, 0)
	if im.Width <= 0 || im.Height <= 0 {
		return errors.New("geotiff: no image size")
	}
	im.Compression = im.one(tags, tCompression, 1)
	im.Predictor = im.one(tags, tPredictor, 1)
	im.Bits = im.one(tags, tBitsPerSample, 1)
	im.SampleFormat = im.one(tags, tSampleFormat, 1)
	im.Samples = im.one(tags, tSamplesPerPixel, 1)
	im.Planar = im.one(tags, tPlanarConfig, 1)
	switch im.Compression {
	case 1, 5, 8, 32946, 32773:
	default:
		return fmt.Errorf("geotiff: compression %d is not supported (none, LZW, Deflate and PackBits are)", im.Compression)
	}
	switch {
	case im.SampleFormat == 3 && (im.Bits == 32 || im.Bits == 64):
	case (im.SampleFormat == 1 || im.SampleFormat == 2) && (im.Bits == 8 || im.Bits == 16 || im.Bits == 32):
	default:
		return fmt.Errorf("geotiff: %d-bit samples of format %d are not supported", im.Bits, im.SampleFormat)
	}
	if im.Predictor != 1 && im.Predictor != 2 && im.Predictor != 3 {
		return fmt.Errorf("geotiff: predictor %d is not supported", im.Predictor)
	}
	if _, ok := tags[tTileOffsets]; ok {
		im.tiled = true
		im.BlockW, im.BlockH = im.one(tags, tTileWidth, 0), im.one(tags, tTileLength, 0)
		im.offsets, im.counts = im.ints(tags[tTileOffsets]), im.ints(tags[tTileByteCounts])
	} else {
		im.BlockW, im.BlockH = im.Width, im.one(tags, tRowsPerStrip, im.Height)
		if im.BlockH <= 0 || im.BlockH > im.Height {
			im.BlockH = im.Height
		}
		im.offsets, im.counts = im.ints(tags[tStripOffsets]), im.ints(tags[tStripByteCounts])
	}
	if im.BlockW <= 0 || im.BlockH <= 0 || len(im.offsets) == 0 || len(im.offsets) != len(im.counts) {
		return errors.New("geotiff: no tile or strip layout")
	}
	need := im.blocksDown()
	if im.tiled {
		need *= im.blocksAcross()
	}
	if len(im.offsets) < need {
		return fmt.Errorf("geotiff: %d blocks listed, %d needed", len(im.offsets), need)
	}
	if f, ok := tags[tGDALNoData]; ok {
		s := strings.TrimRight(string(f.data), "\x00 ")
		if v, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			im.NoData = &v
		}
	}
	if f, ok := tags[tGeoKeyDirectory]; ok {
		k := im.ints(f)
		for i := 4; i+3 < len(k); i += 4 {
			if k[i+1] != 0 { // a value stored in another tag: not one of the codes read here
				continue
			}
			switch k[i] {
			case 1024:
				im.ModelType = int(k[i+3])
			case 1025:
				im.PixelPoint = k[i+3] == 2
			case 2048:
				if im.EPSG == 0 {
					im.EPSG = int(k[i+3])
				}
			case 3072:
				im.EPSG = int(k[i+3])
			}
		}
		if im.ModelType == 1 && k != nil { // projected: the projected code wins over the geographic one
			for i := 4; i+3 < len(k); i += 4 {
				if k[i] == 3072 && k[i+1] == 0 {
					im.EPSG = int(k[i+3])
				}
			}
		}
	}
	if f, ok := tags[tModelTransform]; ok && f.count >= 16 {
		m := im.floats(f)
		im.A, im.B, im.C, im.D, im.E, im.F = m[0], m[1], m[3], m[4], m[5], m[7]
		im.Georef = true
	} else if s, ok := tags[tModelPixelScale]; ok {
		if tp, ok := tags[tModelTiepoint]; ok && tp.count >= 6 {
			sc, t := im.floats(s), im.floats(tp)
			im.A, im.B, im.D, im.E = sc[0], 0, 0, -sc[1]
			im.C, im.F = t[3]-t[0]*sc[0], t[4]+t[1]*sc[1]
			im.Georef = true
		}
	}
	if im.Georef && im.PixelPoint { // the tie point is a pixel centre: move the origin to the corner
		im.C -= (im.A + im.B) / 2
		im.F -= (im.D + im.E) / 2
	}
	return nil
}

func (im *Image) blocksAcross() int { return (im.Width + im.BlockW - 1) / im.BlockW }
func (im *Image) blocksDown() int   { return (im.Height + im.BlockH - 1) / im.BlockH }

// ToPixel is the pixel (column, row, fractional) at model coordinates X, Y (longitude and latitude for a
// geographic image).
func (im *Image) ToPixel(x, y float64) (col, row float64, err error) {
	if !im.Georef {
		return 0, 0, errors.New("geotiff: the image has no georeferencing")
	}
	det := im.A*im.E - im.B*im.D
	if det == 0 {
		return 0, 0, errors.New("geotiff: degenerate georeferencing")
	}
	dx, dy := x-im.C, y-im.F
	return (im.E*dx - im.B*dy) / det, (im.A*dy - im.D*dx) / det, nil
}

// ToModel is the model coordinates of a pixel's centre.
func (im *Image) ToModel(col, row int) (x, y float64) {
	c, r := float64(col)+0.5, float64(row)+0.5
	return im.A*c + im.B*r + im.C, im.D*c + im.E*r + im.F
}

// Contains reports whether the pixel is inside the image.
func (im *Image) Contains(col, row int) bool {
	return col >= 0 && row >= 0 && col < im.Width && row < im.Height
}

// ErrOutside is a pixel outside the image.
var ErrOutside = errors.New("geotiff: outside the image")

// At is the value of the first sample at pixel (col, row), and whether it is a value (not nodata or NaN).
func (im *Image) At(col, row int) (float64, bool, error) {
	if !im.Contains(col, row) {
		return 0, false, ErrOutside
	}
	bx, by := col/im.BlockW, row/im.BlockH
	id := by*im.blocksAcross() + bx
	if !im.tiled {
		id = by
	}
	blk, err := im.block(id)
	if err != nil {
		return 0, false, err
	}
	v := blk[(row-by*im.BlockH)*im.BlockW+(col-bx*im.BlockW)]
	if math.IsNaN(v) || (im.NoData != nil && v == *im.NoData) {
		return v, false, nil
	}
	return v, true, nil
}

// Sample is the value at model coordinates X, Y (the pixel that holds the point).
func (im *Image) Sample(x, y float64) (float64, bool, error) {
	c, r, err := im.ToPixel(x, y)
	if err != nil {
		return 0, false, err
	}
	return im.At(int(math.Floor(c)), int(math.Floor(r)))
}

// block decodes one tile or strip (of the first plane) into float64 values, row-major, BlockW wide.
func (im *Image) block(id int) ([]float64, error) {
	im.mu.Lock()
	if b, ok := im.cache[id]; ok {
		im.mu.Unlock()
		return b, nil
	}
	im.mu.Unlock()
	if id >= len(im.offsets) {
		return nil, fmt.Errorf("geotiff: block %d missing", id)
	}
	rows := im.BlockH
	if !im.tiled && (id+1)*im.BlockH > im.Height {
		rows = im.Height - id*im.BlockH
	}
	spp := im.Samples
	if im.Planar == 2 {
		spp = 1
	}
	bps := im.Bits / 8
	want := im.BlockW * rows * spp * bps
	out := make([]float64, im.BlockW*im.BlockH)
	if im.counts[id] == 0 { // a sparse block: all nodata (GDAL writes none for empty tiles)
		fill := math.NaN()
		if im.NoData != nil {
			fill = *im.NoData
		}
		for i := range out {
			out[i] = fill
		}
		return im.keep(id, out), nil
	}
	if im.counts[id] > 256<<20 {
		return nil, fmt.Errorf("geotiff: block %d too large", id)
	}
	raw := make([]byte, im.counts[id])
	if _, err := im.r.ReadAt(raw, int64(im.offsets[id])); err != nil && !(errors.Is(err, io.EOF) && len(raw) > 0) {
		return nil, fmt.Errorf("geotiff: block %d: %w", id, err)
	}
	data, err := decompress(im.Compression, raw, want)
	if err != nil {
		return nil, fmt.Errorf("geotiff: block %d: %w", id, err)
	}
	if len(data) < want {
		return nil, fmt.Errorf("geotiff: block %d: %d bytes, want %d", id, len(data), want)
	}
	data = data[:want]
	rowBytes := im.BlockW * spp * bps
	switch im.Predictor {
	case 2:
		undoHorizontal(data, rowBytes, rows, spp, bps, im.order)
	case 3:
		if data, err = undoFloat(data, im.BlockW, rows, spp, bps, im.order); err != nil {
			return nil, err
		}
	}
	for r := 0; r < rows; r++ {
		for c := 0; c < im.BlockW; c++ {
			o := r*rowBytes + c*spp*bps
			out[r*im.BlockW+c] = im.decode(data[o : o+bps])
		}
	}
	return im.keep(id, out), nil
}

func (im *Image) keep(id int, b []float64) []float64 {
	im.mu.Lock()
	defer im.mu.Unlock()
	if _, ok := im.cache[id]; !ok {
		im.cache[id] = b
		im.lru = append(im.lru, id)
		max := im.MaxBlocks
		if max <= 0 {
			max = 16
		}
		for len(im.lru) > max {
			delete(im.cache, im.lru[0])
			im.lru = im.lru[1:]
		}
	}
	return b
}

func (im *Image) decode(b []byte) float64 {
	switch im.SampleFormat {
	case 3:
		if im.Bits == 32 {
			return float64(math.Float32frombits(im.order.Uint32(b)))
		}
		return math.Float64frombits(im.order.Uint64(b))
	case 2:
		switch im.Bits {
		case 8:
			return float64(int8(b[0]))
		case 16:
			return float64(int16(im.order.Uint16(b)))
		default:
			return float64(int32(im.order.Uint32(b)))
		}
	default:
		switch im.Bits {
		case 8:
			return float64(b[0])
		case 16:
			return float64(im.order.Uint16(b))
		default:
			return float64(im.order.Uint32(b))
		}
	}
}

func decompress(method int, raw []byte, want int) ([]byte, error) {
	switch method {
	case 1:
		return raw, nil
	case 8, 32946:
		zr, err := zlib.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		return readUpTo(zr, want)
	case 5:
		lr := lzw.NewReader(bytes.NewReader(raw), lzw.MSB, 8)
		defer lr.Close()
		return readUpTo(lr, want)
	case 32773:
		return unpackBits(raw, want)
	}
	return nil, fmt.Errorf("compression %d", method)
}

// readUpTo reads want bytes (a stream that ends early, as some LZW writers' do, keeps what it gave).
func readUpTo(r io.Reader, want int) ([]byte, error) {
	buf := make([]byte, want)
	n, err := io.ReadFull(r, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:n], nil
}

func unpackBits(src []byte, want int) ([]byte, error) {
	out := make([]byte, 0, want)
	for i := 0; i < len(src) && len(out) < want; {
		n := int(int8(src[i]))
		i++
		switch {
		case n >= 0:
			if i+n+1 > len(src) {
				return nil, errors.New("packbits: short literal run")
			}
			out = append(out, src[i:i+n+1]...)
			i += n + 1
		case n != -128:
			if i >= len(src) {
				return nil, errors.New("packbits: short repeat run")
			}
			for k := 0; k < 1-n; k++ {
				out = append(out, src[i])
			}
			i++
		}
	}
	return out, nil
}

// undoHorizontal reverses predictor 2: each sample is the difference from the one to its left (per sample
// position), in the file's byte order.
func undoHorizontal(data []byte, rowBytes, rows, spp, bps int, order binary.ByteOrder) {
	for r := 0; r < rows; r++ {
		row := data[r*rowBytes : (r+1)*rowBytes]
		n := len(row) / bps
		for i := spp; i < n; i++ {
			a, b := row[(i-spp)*bps:(i-spp+1)*bps], row[i*bps:(i+1)*bps]
			switch bps {
			case 1:
				b[0] += a[0]
			case 2:
				order.PutUint16(b, order.Uint16(b)+order.Uint16(a))
			case 4:
				order.PutUint32(b, order.Uint32(b)+order.Uint32(a))
			case 8:
				order.PutUint64(b, order.Uint64(b)+order.Uint64(a))
			}
		}
	}
}

// undoFloat reverses predictor 3 (Adobe's floating point predictor): per row, the bytes were split into planes
// (most significant first) and differenced bytewise; the result is in the file's byte order again.
func undoFloat(data []byte, width, rows, spp, bps int, order binary.ByteOrder) ([]byte, error) {
	rowBytes := width * spp * bps
	out := make([]byte, len(data))
	tmp := make([]byte, rowBytes)
	for r := 0; r < rows; r++ {
		row := data[r*rowBytes : (r+1)*rowBytes]
		copy(tmp, row)
		for i := spp; i < rowBytes; i++ {
			tmp[i] += tmp[i-spp]
		}
		n := width * spp
		dst := out[r*rowBytes : (r+1)*rowBytes]
		for i := 0; i < n; i++ {
			for b := 0; b < bps; b++ {
				v := tmp[b*n+i] // plane b holds byte b, most significant first
				if order == binary.LittleEndian {
					dst[i*bps+(bps-1-b)] = v
				} else {
					dst[i*bps+b] = v
				}
			}
		}
	}
	return out, nil
}
