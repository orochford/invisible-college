// Package pdf reads PDFs in Go with PDFium compiled to WebAssembly (go-pdfium's webassembly runtime on
// wazero; no cgo). It replaces what PyMuPDF does for Dixie:
//
//   - Render: a page as JPEG at a DPI (dixie/pageview.py render_pdf_page, dixie/pagefix.py _render)
//   - Boxes: where a quote sits on a page's text layer, as 0–1 fractions (pageview.pdf_boxes)
//   - PageText, Info: per-page text, page labels, metadata (dixie/sources.py read_pdf)
//   - IsScanned, ScannedPages: which pages have no usable text layer (dixie/media.py read_pdf_ocr)
//
// PDFium instances are WebAssembly modules with their own linear memory, so they are kept in a small pool
// (Pool), created on first use. The package-level functions use a default pool sized by DIXIE_PDF_POOL
// (default 2).
package pdf

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/webassembly"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
)

// DPI are the resolutions the page cache keeps (pageview.DPI); SnapDPI picks the nearest.
var DPI = []int{96, 144, 200, 300}

// JPEGQuality is what pageview.render_pdf_page writes (jpg_quality=82).
const JPEGQuality = 82

// OCRMinChars: a page with less (cleaned, trimmed) text than this is a scan (media.OCR_MIN_CHARS).
const OCRMinChars = 40

// ErrPageRange is returned for a page index outside the document.
var ErrPageRange = errors.New("page out of range")

// SnapDPI returns the entry of DPI nearest to dpi (ties go to the lower one, as Python's min does).
func SnapDPI(dpi int) int {
	best := DPI[0]
	for _, d := range DPI[1:] {
		if abs(d-dpi) < abs(best-dpi) {
			best = d
		}
	}
	return best
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// Config sizes a Pool.
type Config struct {
	// Size is the most PDFium instances alive at once (and so the most PDF calls running in parallel).
	// Each holds its own WebAssembly memory. Default 2.
	Size int
	// Reuse keeps instances between calls (fast: no instantiation per call) at the cost of keeping each
	// instance's memory, which grows to the largest page it has handled and is not given back. Without it,
	// every call instantiates a fresh module and drops it afterwards.
	Reuse bool
	// Wait is how long a call waits for a free instance. Default 2 minutes.
	Wait time.Duration
	// MaxMemory recycles an instance whose WebAssembly memory has grown past this many bytes (PDFium caches
	// a document's fonts and images while it is open, and a module's memory never shrinks). Default 512 MiB.
	MaxMemory uint64
	// CacheDir keeps wazero's compiled PDFium module on disk, so a restart takes well under a second instead
	// of compiling it again (several seconds). Empty: compile in memory each start.
	CacheDir string
}

// ConfigFromEnv reads DIXIE_PDF_POOL (size, default 2), DIXIE_PDF_REUSE ("0" turns reuse off; default on)
// DIXIE_PDF_MAX_MB (recycle an instance past this much memory, default 512) and DIXIE_PDF_CACHE_DIR (the
// compiled-module cache; default <user cache dir>/dixie/wazero, "off" for none).
func ConfigFromEnv() Config {
	c := Config{Size: 2, Reuse: true}
	switch d := os.Getenv("DIXIE_PDF_CACHE_DIR"); d {
	case "off":
	case "":
		if base, err := os.UserCacheDir(); err == nil {
			c.CacheDir = filepath.Join(base, "dixie", "wazero")
		}
	default:
		c.CacheDir = d
	}
	if n, err := strconv.Atoi(os.Getenv("DIXIE_PDF_POOL")); err == nil && n > 0 {
		c.Size = n
	}
	if n, err := strconv.Atoi(os.Getenv("DIXIE_PDF_MAX_MB")); err == nil && n > 0 {
		c.MaxMemory = uint64(n) << 20
	}
	if os.Getenv("DIXIE_PDF_REUSE") == "0" {
		c.Reuse = false
	}
	return c
}

// Pool is a lazily created pool of PDFium WebAssembly instances. The zero value is not usable; use NewPool.
type Pool struct {
	cfg  Config
	once sync.Once
	pool pdfium.Pool
	err  error

	recycled atomic.Int64
}

// NewPool returns a pool; nothing is compiled or instantiated until the first call.
func NewPool(cfg Config) *Pool {
	if cfg.Size <= 0 {
		cfg.Size = 2
	}
	if cfg.Wait <= 0 {
		cfg.Wait = 2 * time.Minute
	}
	if cfg.MaxMemory == 0 {
		cfg.MaxMemory = 512 << 20
	}
	return &Pool{cfg: cfg}
}

func (p *Pool) init() error {
	p.once.Do(func() {
		idle := 0
		if p.cfg.Reuse {
			idle = p.cfg.Size
		}
		// The bundled module needs WebAssembly exception handling (go-pdfium's default runtime config).
		rc := wazero.NewRuntimeConfig().WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling)
		if p.cfg.CacheDir != "" {
			if cache, err := wazero.NewCompilationCacheWithDir(p.cfg.CacheDir); err == nil {
				rc = rc.WithCompilationCache(cache)
			}
		}
		p.pool, p.err = webassembly.Init(webassembly.Config{
			RuntimeConfig: rc,
			MinIdle:       0, // lazily: instances are created when a call needs one
			MaxIdle:       idle,
			MaxTotal:      p.cfg.Size,
			ReuseWorkers:  p.cfg.Reuse,
			Stdout:        discard{},
			Stderr:        discard{},
		})
		if p.err != nil {
			p.err = fmt.Errorf("pdfium: %w", p.err)
		}
	})
	return p.err
}

type discard struct{}

func (discard) Write(b []byte) (int, error) { return len(b), nil }

// Close drops every instance and the compiled module.
func (p *Pool) Close() error {
	if p.pool == nil {
		return nil
	}
	return p.pool.Close()
}

// withInstance borrows an instance for fn. Afterwards an instance whose memory grew past MaxMemory is
// dropped (Kill) rather than returned, so the next call gets a fresh one.
func (p *Pool) withInstance(ctx context.Context, fn func(in pdfium.Pdfium) error) error {
	if err := p.init(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, p.cfg.Wait)
	defer cancel()
	in, err := p.pool.GetInstanceWithContext(ctx)
	if err != nil {
		return fmt.Errorf("pdfium instance: %w", err)
	}
	err = fn(in)
	if p.cfg.Reuse && memorySize(in) > p.cfg.MaxMemory {
		in.Kill()
		p.recycled.Add(1)
	} else {
		in.Close()
	}
	return err
}

// Recycled counts instances dropped for using too much memory.
func (p *Pool) Recycled() int64 { return p.recycled.Load() }

// memorySize is the instance's WebAssembly linear memory in bytes (0 if it can't be read). go-pdfium keeps
// the module in an internal type, so it is reached by reflection: impl.Module.Memory().Size().
func memorySize(in pdfium.Pdfium) (n uint64) {
	defer func() {
		if recover() != nil {
			n = 0
		}
	}()
	v := reflect.ValueOf(in.GetImplementation())
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	mod := v.FieldByName("Module")
	if !mod.IsValid() || mod.IsNil() {
		return 0
	}
	mem := mod.MethodByName("Memory").Call(nil)[0]
	return mem.MethodByName("Size").Call(nil)[0].Uint()
}

// openDoc opens path in the instance; close it with the returned function.
func openDoc(in pdfium.Pdfium, path string) (references.FPDF_DOCUMENT, func(), error) {
	f, err := os.Open(path)
	if err != nil {
		return "", nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return "", nil, err
	}
	// A reader rather than a path: the WebAssembly file system only sees the mounted root (one volume on
	// Windows); a reader works for any path the process can open.
	od, err := in.OpenDocument(&requests.OpenDocument{FileReader: f, FileReaderSize: st.Size()})
	if err != nil {
		f.Close()
		return "", nil, fmt.Errorf("open %s: %w", path, err)
	}
	return od.Document, func() {
		in.FPDF_CloseDocument(&requests.FPDF_CloseDocument{Document: od.Document})
		f.Close()
	}, nil
}

// withDoc borrows an instance, opens path and runs fn with the document.
func (p *Pool) withDoc(ctx context.Context, path string, fn func(in pdfium.Pdfium, doc references.FPDF_DOCUMENT) error) error {
	return p.withInstance(ctx, func(in pdfium.Pdfium) error {
		doc, closeDoc, err := openDoc(in, path)
		if err != nil {
			return err
		}
		defer closeDoc()
		return fn(in, doc)
	})
}

func pageCount(in pdfium.Pdfium, doc references.FPDF_DOCUMENT) (int, error) {
	r, err := in.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: doc})
	if err != nil {
		return 0, err
	}
	return r.PageCount, nil
}

func checkPage(in pdfium.Pdfium, doc references.FPDF_DOCUMENT, idx int) (int, error) {
	n, err := pageCount(in, doc)
	if err != nil {
		return 0, err
	}
	if idx < 0 || idx >= n {
		return n, fmt.Errorf("%w: page %d of %d", ErrPageRange, idx+1, n)
	}
	return n, nil
}

// ── default pool ─────────────────────────────────────────────────────────────────────────────────────────

var (
	defOnce sync.Once
	def     *Pool
)

// Default is the process-wide pool (ConfigFromEnv), created on first use.
func Default() *Pool {
	defOnce.Do(func() { def = NewPool(ConfigFromEnv()) })
	return def
}

// Render, PageText, Text, Info, Boxes, IsScanned and ScannedPages run the Pool method of the same name on
// the Default pool, without a deadline beyond the pool's wait for an instance.
func Render(path string, page, dpi int) ([]byte, error) {
	return Default().Render(context.Background(), path, page, dpi)
}
func PageText(path string, page int) (string, error) {
	return Default().PageText(context.Background(), path, page)
}
func Text(path string) ([]string, error) { return Default().Text(context.Background(), path) }
func Info(path string) (*DocInfo, error) { return Default().Info(context.Background(), path) }
func Boxes(path string, page int, quote string) ([][4]float64, error) {
	return Default().Boxes(context.Background(), path, page, quote)
}
func IsScanned(path string, page int) (bool, error) {
	return Default().IsScanned(context.Background(), path, page)
}
func ScannedPages(path string) ([]int, error) {
	return Default().ScannedPages(context.Background(), path)
}
