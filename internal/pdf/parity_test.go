package pdf

// The parity run against PyMuPDF on real files: skipped unless DIXIE_PDF_PARITY names a sample JSON
// ([{id, path, pages, quotes: [{page, quote}]}]). It writes DIXIE_PDF_PARITY_OUT (go.json) and the 144 dpi
// renders into DIXIE_PDF_PARITY_DIR. Files are only read.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func rss() (cur, peak int) {
	b, _ := os.ReadFile("/proc/self/status")
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 && (f[0] == "VmRSS:" || f[0] == "VmHWM:") {
			n, _ := strconv.Atoi(f[1])
			if f[0] == "VmRSS:" {
				cur = n / 1024
			} else {
				peak = n / 1024
			}
		}
	}
	return
}

func TestParity(t *testing.T) {
	src := os.Getenv("DIXIE_PDF_PARITY")
	if src == "" {
		t.Skip("DIXIE_PDF_PARITY not set")
	}
	outDir := os.Getenv("DIXIE_PDF_PARITY_DIR")
	outJSON := os.Getenv("DIXIE_PDF_PARITY_OUT")
	size, _ := strconv.Atoi(os.Getenv("DIXIE_PDF_POOL"))
	if size <= 0 {
		size = 1
	}
	var sample []struct {
		ID     int    `json:"id"`
		Path   string `json:"path"`
		Pages  []int  `json:"pages"`
		Quotes []struct {
			Page  int    `json:"page"`
			Quote string `json:"quote"`
		} `json:"quotes"`
	}
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &sample); err != nil {
		t.Fatal(err)
	}
	ms := func(t0 time.Time) float64 { return float64(time.Since(t0).Microseconds()) / 1000 }
	r0, _ := rss()
	p := NewPool(Config{Size: size, Reuse: os.Getenv("DIXIE_PDF_REUSE") != "0", CacheDir: os.Getenv("DIXIE_PDF_CACHE_DIR")})
	defer p.Close()
	ctx := context.Background()
	t0 := time.Now()
	if _, err := p.Info(ctx, sample[0].Path); err != nil {
		t.Fatal(err)
	}
	r1, _ := rss()
	res := map[string]any{"recycled": 0, "first_call_ms": ms(t0), "rss_before_mb": r0, "rss_after_first_mb": r1, "pool": size}
	var docs []map[string]any
	for _, d := range sample {
		r := map[string]any{"id": d.ID}
		t0 := time.Now()
		info, err := p.Info(ctx, d.Path)
		if err != nil {
			r["error"] = err.Error()
			docs = append(docs, r)
			continue
		}
		r["info_ms"] = ms(t0)
		r["labels"], r["page_count"], r["title"], r["author"], r["year"], r["producer"], r["toc_len"] =
			info.Labels, info.PageCount, info.Title, info.Author, info.Year, info.Producer, len(info.TOC)
		t0 = time.Now()
		sc, err := p.ScannedPages(ctx, d.Path)
		if err != nil {
			t.Errorf("%d scanned: %v", d.ID, err)
		}
		r["alltext_ms"] = ms(t0)
		r["scanned"] = sc
		pages := map[string]any{}
		for _, i := range d.Pages {
			pg := map[string]any{}
			for _, dpi := range []int{96, 144, 200} {
				t0 := time.Now()
				jpg, err := p.Render(ctx, d.Path, i, dpi)
				pg[fmt.Sprintf("render%d_ms", dpi)] = ms(t0)
				if err != nil {
					pg["error"] = err.Error()
					break
				}
				pg[fmt.Sprintf("bytes%d", dpi)] = len(jpg)
				if dpi == 144 && outDir != "" {
					os.WriteFile(filepath.Join(outDir, fmt.Sprintf("%d-%d-144.jpg", d.ID, i)), jpg, 0o644)
				}
			}
			t0 := time.Now()
			txt, err := p.PageText(ctx, d.Path, i)
			pg["text_ms"] = ms(t0)
			if err != nil {
				pg["text_error"] = err.Error()
			}
			pg["text"] = txt
			pages[strconv.Itoa(i)] = pg
		}
		r["pages"] = pages
		var boxes []map[string]any
		for _, q := range d.Quotes {
			t0 := time.Now()
			bx, err := p.Boxes(ctx, d.Path, q.Page, q.Quote)
			e := ""
			if err != nil {
				e = err.Error()
			}
			boxes = append(boxes, map[string]any{"page": q.Page, "boxes": bx, "ms": ms(t0), "error": e})
		}
		r["boxes"] = boxes
		cur, peak := rss()
		r["rss_mb"], r["rss_peak_mb"] = cur, peak
		docs = append(docs, r)
		t.Logf("%d done rss %d peak %d", d.ID, cur, peak)
	}
	runtime.GC()
	cur, peak := rss()
	res["rss_end_mb"], res["rss_peak_mb"], res["docs"], res["recycled"] = cur, peak, docs, p.Recycled()
	if outJSON != "" {
		js, _ := json.Marshal(res)
		if err := os.WriteFile(outJSON, js, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPoolMemory loads a pool of DIXIE_PDF_POOL instances with 2x as many goroutines rendering (144 dpi),
// reading text and finding boxes over the sample, and reports RSS: skipped unless DIXIE_PDF_MEMTEST names
// the sample JSON.
func TestPoolMemory(t *testing.T) {
	src := os.Getenv("DIXIE_PDF_MEMTEST")
	if src == "" {
		t.Skip("DIXIE_PDF_MEMTEST not set")
	}
	size, _ := strconv.Atoi(os.Getenv("DIXIE_PDF_POOL"))
	if size <= 0 {
		size = 2
	}
	var sample []struct {
		Path   string `json:"path"`
		Pages  []int  `json:"pages"`
		Quotes []struct {
			Page  int    `json:"page"`
			Quote string `json:"quote"`
		} `json:"quotes"`
	}
	b, _ := os.ReadFile(src)
	if err := json.Unmarshal(b, &sample); err != nil {
		t.Fatal(err)
	}
	type job struct {
		path, quote string
		page        int
	}
	var jobs []job
	for _, d := range sample {
		for _, pg := range d.Pages {
			jobs = append(jobs, job{d.Path, "", pg})
		}
		for _, q := range d.Quotes {
			jobs = append(jobs, job{d.Path, q.Quote, q.Page})
		}
	}
	p := NewPool(Config{Size: size, Reuse: os.Getenv("DIXIE_PDF_REUSE") != "0", CacheDir: os.Getenv("DIXIE_PDF_CACHE_DIR")})
	defer p.Close()
	ctx := context.Background()
	r0, _ := rss()
	p.PageText(ctx, sample[0].Path, 0)
	r1, _ := rss()
	ch := make(chan job)
	done := make(chan struct{})
	var peakSeen int
	go func() { // sample RSS while the load runs
		for {
			select {
			case <-done:
				return
			case <-time.After(200 * time.Millisecond):
				if c, _ := rss(); c > peakSeen {
					peakSeen = c
				}
			}
		}
	}()
	t0 := time.Now()
	var wg sync.WaitGroup
	for range 2 * size {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range ch {
				if j.quote != "" {
					p.Boxes(ctx, j.path, j.page, j.quote)
				} else {
					p.Render(ctx, j.path, j.page, 144)
					p.PageText(ctx, j.path, j.page)
				}
			}
		}()
	}
	for _, j := range jobs {
		ch <- j
	}
	close(ch)
	wg.Wait()
	close(done)
	el := time.Since(t0)
	runtime.GC()
	debug.FreeOSMemory()
	rEnd, peak := rss()
	t.Logf("pool=%d reuse=%v jobs=%d in %v; rss start %d MB, after first call %d MB, peak sampled %d MB, peak %d MB, after load+GC %d MB; recycled %d",
		size, os.Getenv("DIXIE_PDF_REUSE") != "0", len(jobs), el.Round(time.Millisecond), r0, r1, peakSeen, peak, rEnd, p.Recycled())
}
