package pdf

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/klippa-app/go-pdfium"
)

// testPage is one page of a generated PDF: its size in points, /Rotate, and text lines drawn in Helvetica
// 12 pt from (72, top-72) down, 14 pt apart.
type testPage struct {
	w, h   float64
	rotate int
	lines  []string
	label  string // a /PageLabels prefix for this page ("" for none)
	raw    string // the content stream as is, instead of lines
	stamp  string // text drawn by a Stamp annotation's appearance
}

// makePDF writes a small valid PDF (with a correct xref table) so the tests need no fixture files.
func makePDF(t *testing.T, title string, pages []testPage) string {
	t.Helper()
	var objs []string
	add := func(s string) int { objs = append(objs, s); return len(objs) }
	catalog := add("") // filled in below
	pagesObj := add("")
	font := add("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	var kids []string
	var nums []string
	for i, p := range pages {
		var cs strings.Builder
		cs.WriteString("BT /F1 12 Tf 14 TL ")
		fmt.Fprintf(&cs, "72 %.0f Td ", p.h-72)
		for _, l := range p.lines {
			l = strings.NewReplacer(`\`, `\\`, "(", `\(`, ")", `\)`).Replace(l)
			fmt.Fprintf(&cs, "(%s) Tj T* ", l)
		}
		cs.WriteString("ET")
		if p.raw != "" {
			cs.Reset()
			cs.WriteString(p.raw)
		}
		content := add(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", cs.Len(), cs.String()))
		annots := ""
		if p.stamp != "" {
			ap := fmt.Sprintf("BT /F1 12 Tf 2 4 Td (%s) Tj ET", p.stamp)
			form := add(fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 200 20] /Resources << /Font << /F1 %d 0 R >> >> /Length %d >>\nstream\n%s\nendstream", font, len(ap), ap))
			annot := add(fmt.Sprintf("<< /Type /Annot /Subtype /Stamp /Rect [300 100 500 120] /F 4 /AP << /N %d 0 R >> >>", form))
			annots = fmt.Sprintf(" /Annots [%d 0 R]", annot)
		}
		pg := add(fmt.Sprintf("<< /Type /Page /Parent %d 0 R /MediaBox [0 0 %g %g] /Rotate %d /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R%s >>",
			pagesObj, p.w, p.h, p.rotate, font, content, annots))
		kids = append(kids, fmt.Sprintf("%d 0 R", pg))
		if p.label != "" {
			nums = append(nums, fmt.Sprintf("%d << /S /D /P (%s) >>", i, p.label))
		} else if i == 0 || pages[i-1].label != "" {
			nums = append(nums, fmt.Sprintf("%d << /S /D >>", i))
		}
	}
	labels := ""
	if len(nums) > 0 && strings.Contains(strings.Join(nums, ""), "/P") {
		labels = " /PageLabels << /Nums [" + strings.Join(nums, " ") + "] >>"
	}
	objs[catalog-1] = fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R%s >>", pagesObj, labels)
	objs[pagesObj-1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pages))
	info := add(fmt.Sprintf("<< /Title (%s) /Author (Test Author) /CreationDate (D:19730415120000Z) /Producer (dixie test) >>", title))

	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offs := make([]int, len(objs))
	for i, o := range objs {
		offs[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, o := range offs {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root %d 0 R /Info %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, catalog, info, xref)
	path := filepath.Join(t.TempDir(), "test_doc.pdf")
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

var (
	testPoolOnce sync.Once
	testPool     *Pool
)

func pool() *Pool {
	testPoolOnce.Do(func() { testPool = NewPool(Config{Size: 1, Reuse: true}) })
	return testPool
}

func fixture(t *testing.T) string {
	return makePDF(t, "A Test Title", []testPage{
		{w: 612, h: 792, lines: []string{"The quick brown fox jumps over", "the lazy dog near the inter-", "national airport at dawn."}},
		{w: 612, h: 792, rotate: 90, lines: []string{"Rotated page with a flying saucer report"}},
		{w: 612, h: 792}, // no text layer: a scan
	})
}

func TestRenderSize(t *testing.T) {
	path := fixture(t)
	ctx := context.Background()
	for _, c := range []struct{ page, dpi, w, h int }{
		{0, 144, 1224, 1584}, {0, 96, 816, 1056}, {0, 200, 1700, 2200}, {1, 144, 1584, 1224},
	} {
		jpg, err := pool().Render(ctx, path, c.page, c.dpi)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(jpg))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Width != c.w || cfg.Height != c.h {
			t.Errorf("page %d at %d dpi: %dx%d, want %dx%d", c.page, c.dpi, cfg.Width, cfg.Height, c.w, c.h)
		}
	}
	if _, err := pool().Render(ctx, path, 3, 144); !errors.Is(err, ErrPageRange) {
		t.Errorf("page 4 of 3: err %v, want ErrPageRange", err)
	}
}

func TestPixelSizeRounding(t *testing.T) {
	// 595.276 pt (A4) at 144 dpi is 1190.55 px: MuPDF rounds up to 1191.
	if w, _ := pixelSize(595.276, 841.89, 144); w != 1191 {
		t.Errorf("A4 width at 144 dpi: %d, want 1191", w)
	}
	if w, h := pixelSize(612, 792, 144); w != 1224 || h != 1584 {
		t.Errorf("letter at 144 dpi: %dx%d", w, h)
	}
}

func TestTextAndScanned(t *testing.T) {
	path := fixture(t)
	ctx := context.Background()
	text, err := pool().PageText(ctx, path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "quick brown fox") || !strings.Contains(text, "international airport") {
		t.Errorf("page 1 text: %q (want the hyphenated word re-joined)", text)
	}
	pages, err := pool().ScannedPages(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	// page 2's "Rotated page with a flying saucer report" is exactly 40 characters, so it is not a scan
	if len(pages) != 1 || pages[0] != 2 {
		t.Errorf("scanned pages %v, want [2]", pages)
	}
	if s, _ := pool().IsScanned(ctx, path, 0); s {
		t.Error("page 1 counted as scanned")
	}
}

func TestInfo(t *testing.T) {
	path := makePDF(t, "", []testPage{
		{w: 300, h: 300, label: "x"}, {w: 300, h: 300, label: "y"}, {w: 300, h: 300},
	})
	info, err := pool().Info(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if info.PageCount != 3 || info.Author != "Test Author" || info.Year != "1973" || info.Producer != "dixie test" {
		t.Errorf("info %+v", info)
	}
	if info.Title != "test doc" {
		t.Errorf("title %q, want the file name with spaces", info.Title)
	}
	// labels x1, y1, 1: distinct, printed
	if strings.Join(info.Labels, ",") != "x1,y1,1" || !info.Printed {
		t.Errorf("labels %v printed %v", info.Labels, info.Printed)
	}
	dup := makePDF(t, "T", []testPage{{w: 300, h: 300, label: "a"}, {w: 300, h: 300}, {w: 300, h: 300, label: "a"}})
	info, err = pool().Info(context.Background(), dup)
	if err != nil {
		t.Fatal(err)
	}
	// a1, 1, a1: duplicates fall back to positions
	if strings.Join(info.Labels, ",") != "1,2,3" || info.Printed || info.Title != "T" {
		t.Errorf("dup labels %v printed %v title %q", info.Labels, info.Printed, info.Title)
	}
}

func TestBoxes(t *testing.T) {
	path := fixture(t)
	ctx := context.Background()
	b, err := pool().Boxes(ctx, path, 0, "quick  brown fox jumps")
	if err != nil {
		t.Fatal(err)
	}
	if len(b) != 4 {
		t.Fatalf("boxes %v, want 4 words", b)
	}
	// first line: baseline at 720 pt from the bottom, so the top of the words is about 72/792 down the page
	for _, x := range b {
		if x[0] < 0.1 || x[2] > 0.7 || x[1] < 0.07 || x[3] > 0.11 || x[0] >= x[2] || x[1] >= x[3] {
			t.Errorf("box %v not on the first line", x)
		}
	}
	// two words: every occurrence of either
	b, _ = pool().Boxes(ctx, path, 0, "The dog")
	if len(b) != 4 { // The, the, dog, the
		t.Errorf("short query boxes %v, want 4", b)
	}
	// rotated 90°: the text runs top to bottom near the right edge of the displayed page
	b, _ = pool().Boxes(ctx, path, 1, "flying saucer report")
	if len(b) != 3 {
		t.Fatalf("rotated boxes %v", b)
	}
	for _, x := range b {
		if x[0] < 0.8 || x[3]-x[1] < x[2]-x[0] {
			t.Errorf("rotated box %v: want a tall box near the right edge", x)
		}
	}
	// a line-end hyphen ends the word, as on MuPDF's text layer: "inter-" and "national" are two words
	if b, _ := pool().Boxes(ctx, path, 0, "near the inter- national airport"); len(b) != 5 {
		t.Errorf("hyphenated boxes %v, want 5 (the, near, inter-, national, airport)", b)
	}
	if b, _ := pool().Boxes(ctx, path, 9, "fox"); len(b) != 0 {
		t.Errorf("page out of range gave %v", b)
	}
}

func TestMatchWords(t *testing.T) {
	ws := []Word{{"U.S.", [4]float64{0, 0, .1, .1}}, {"Air", [4]float64{.1, 0, .2, .1}}, {"Force,", [4]float64{.2, 0, .3, .1}},
		{"report", [4]float64{.3, 0, .4, .1}}, {"inter-", [4]float64{0, .2, .1, .3}}, {"national", [4]float64{0, .3, .1, .4}}}
	// "U.S." normalises to "u s", which matches no single quote word
	if got := MatchWords(ws, "U.S. Air Force report", 60); len(got) != 3 {
		t.Errorf("got %v, want Air Force report", got)
	}
	if got := MatchWords(ws, "the international", 60); len(got) != 0 {
		t.Errorf("hyphenated word split across lines matched %v", got)
	}
	if got := MatchWords(ws, "   ", 60); len(got) != 0 {
		t.Errorf("empty quote gave %v", got)
	}
	if Norm("Hello,  WORLD—Ünïcode_x") != "hello world ünïcode_x" {
		t.Errorf("norm %q", Norm("Hello,  WORLD—Ünïcode_x"))
	}
}

func TestClean(t *testing.T) {
	in := "a  \r\nfoo-\nbar Foo-\nBar\n\n\n\nend \t\n"
	if got := Clean(in); got != "a\nfoobar Foo-\nBar\n\nend" {
		t.Errorf("clean %q", got)
	}
	if SnapDPI(220) != 200 || SnapDPI(120) != 96 || SnapDPI(1000) != 300 {
		t.Error("SnapDPI")
	}
	if Year("D:20190314") != "2019" || Year("") != "" || Year("undated") != "undated" {
		t.Error("Year")
	}
}

func TestParallel(t *testing.T) {
	path := fixture(t)
	p := NewPool(Config{Size: 2, Reuse: true})
	defer p.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := p.Render(context.Background(), path, i%3, 96); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestMemoryRecycle(t *testing.T) {
	path := fixture(t)
	p := NewPool(Config{Size: 1, Reuse: true, MaxMemory: 1}) // any instance is "too big": every call recycles
	defer p.Close()
	var size uint64
	p.withInstance(context.Background(), func(in pdfium.Pdfium) error { size = memorySize(in); return nil })
	if size == 0 {
		t.Fatal("could not read the instance's memory size")
	}
	for range 3 {
		if _, err := p.PageText(context.Background(), path, 0); err != nil {
			t.Fatal(err)
		}
	}
	if p.Recycled() != 4 {
		t.Errorf("recycled %d instances, want 4", p.Recycled())
	}
}

func TestSpuriousSpaces(t *testing.T) {
	// Text squeezed to 50% (Tz, as OCR text layers do): "unide" ends at 86.68 pt and "ntified" starts 1 pt
	// later. PDFium generates a space in that gap, MuPDF does not, and neither should we. "real gap" has real
	// spaces.
	path := makePDF(t, "T", []testPage{{w: 612, h: 792, raw: "BT /F1 12 Tf 50 Tz 72 700 Td (unide) Tj ET BT /F1 12 Tf 50 Tz 87.68 700 Td (ntified and real gap) Tj ET"}})
	text, err := pool().PageText(context.Background(), path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if text != "unidentified and real gap" {
		t.Errorf("text %q", text)
	}
	ws, err := pool().Words(context.Background(), path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 4 || ws[0].Text != "unidentified" {
		t.Errorf("words %v", ws)
	}
	// a wider gap (3 pt) stays a word break
	path = makePDF(t, "T", []testPage{{w: 612, h: 792, raw: "BT /F1 12 Tf 50 Tz 72 700 Td (unide) Tj ET BT /F1 12 Tf 50 Tz 89.68 700 Td (ntified) Tj ET"}})
	if text, _ := pool().PageText(context.Background(), path, 0); text != "unide ntified" {
		t.Errorf("wide gap text %q", text)
	}
}

func TestStampText(t *testing.T) {
	// MuPDF's text includes what annotations draw (declassification stamps); so must ours, text and boxes
	path := makePDF(t, "T", []testPage{{w: 612, h: 792, lines: []string{"Body text of the page"}, stamp: "CLEARED For Open Publication"}})
	text, err := pool().PageText(context.Background(), path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "Body text of the page") || !strings.Contains(text, "CLEARED For Open Publication") {
		t.Errorf("text %q", text)
	}
	b, err := pool().Boxes(context.Background(), path, 0, "cleared for open")
	if err != nil || len(b) != 3 {
		t.Fatalf("stamp boxes %v %v", b, err)
	}
	// the stamp sits at x 302 pt, y 104 pt from the bottom: about 0.49 across, 0.86 down
	if b[0][0] < 0.48 || b[0][0] > 0.5 || b[0][3] < 0.85 || b[0][3] > 0.88 {
		t.Errorf("stamp box %v", b[0])
	}
}
