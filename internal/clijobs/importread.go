package clijobs

// The readers of an import (dixie/media.py read_any): PDFs with OCR for pages without a usable text layer,
// images (metadata plus a vision description), video and audio (whisper transcript plus keyframe descriptions,
// one page per time window), and the formats internal/extract reads itself (DOCX, PPTX, XLSX, EPUB, text, HTML).
//
// What differs from Python, by design: PDF pages are rendered by PDFium (internal/pdf) instead of MuPDF, images
// are scaled with Catmull-Rom instead of Pillow's bicubic, ffmpeg is the system's (or $DIXIE_FFMPEG) instead of
// imageio-ffmpeg's, and speech goes to whisper.cpp (internal/asr) instead of faster-whisper. Local OCR
// (--ocr local) is Tesseract (internal/localocr, LocalOCR) instead of RapidOCR, or with
// DIXIE_MODELS_BACKEND=worker RapidOCR in the Python worker (POST /ocr); hosted OCR and descriptions go to the
// 'vision' alias with the prompts copied verbatim.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	xdraw "golang.org/x/image/draw"

	"dixie/internal/httperr"
	"dixie/internal/asr"
	"dixie/internal/extract"
	"dixie/internal/fetcherr"
	"dixie/internal/llm"
	"dixie/internal/pdf"
)

// mediaOpts is media.MediaOptions.
type mediaOpts struct {
	OCR        string // local | hosted | off
	Vision     bool
	Transcribe bool
	MaxFrames  int
	FramesDir  string // keyframes: <workspace>/media/<hash>
}

func defaultMedia() mediaOpts {
	return mediaOpts{OCR: "local", Vision: true, Transcribe: true, MaxFrames: 24}
}

const (
	visionAlias = "vision"
	ocrMinChars = 40

	ocrPrompt = "Transcribe all text in this scanned page exactly, in reading order, keeping line breaks. " +
		"Mark redactions as [REDACTED] and illegible words as [illegible]. Output only the text."
	imagePrompt = "You are cataloguing an image from a document release for an archive.\n" +
		"TEXT: transcribe every word visible in the image exactly (stamps, captions, labels, readouts, " +
		"handwriting); write 'none' if there is none.\n" +
		"DESCRIPTION: describe factually what the image shows: type (photo, scan, chart, map, diagram, screenshot), " +
		"subjects, setting, notable details. No speculation about meaning.\n" +
		"Answer in exactly that two-part format."
	framePrompt = "Frames from a video, in time order, labelled with timestamps. For each frame write one line " +
		"'HH:MM:SS: <what is visible, including any on-screen text, numbers and instrument readouts " +
		"transcribed exactly>'. Factual, no speculation."
)

var leadingThinkRe = regexp.MustCompile(`^<think>[\s\S]*?</think>\s*`)

// readAny is media.read_any.
func (e *Env) readAny(ctx context.Context, path string, o mediaOpts) (*extract.Source, error) {
	return extract.ReadAny(ctx, path, extract.Readers{
		PDF:   func(ctx context.Context, p string) (*extract.Source, error) { return e.readPDFOCR(ctx, p, o) },
		Image: func(ctx context.Context, p string) (*extract.Source, error) { return e.readImage(ctx, p, o) },
		AV:    func(ctx context.Context, p string) (*extract.Source, error) { return e.readAV(ctx, p, o) },
	})
}

// ── exceptions as Python names them ────────────────────────────────────────────────────────────────────────

// pyExcName is type(exc).__name__ for an error as the Python call would have raised it (LiteLLM's exception
// classes for model errors).
func excName(err error) string {
	var pe *PyError
	if errors.As(err, &pe) {
		return pe.Type
	}
	var se *fetcherr.StatusError
	if errors.As(err, &se) { // the class name the Python app put in a book's missing-chapter placeholder
		return "HTTPStatusError"
	}
	var ae *llm.APIError
	if errors.As(err, &ae) {
		switch ae.Status {
		case 400:
			return "BadRequestError"
		case 401:
			return "AuthenticationError"
		case 403:
			return "PermissionDeniedError"
		case 404:
			return "NotFoundError"
		case 408:
			return "Timeout"
		case 422:
			return "UnprocessableEntityError"
		case 429:
			return "RateLimitError"
		case 500:
			return "InternalServerError"
		case 503:
			return "ServiceUnavailableError"
		}
		return "APIError"
	}
	var ce *llm.ConnError
	if errors.As(err, &ce) {
		return "APIConnectionError"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Timeout"
	}
	if errors.Is(err, llm.ErrModelUnavailable) {
		return "ModelUnavailable"
	}
	if errors.Is(err, os.ErrNotExist) {
		return "FileNotFoundError"
	}
	return "Exception"
}

// pyExcText is f"{type(exc).__name__}: {exc}".
func pyExcText(err error) string {
	var pe *PyError
	if errors.As(err, &pe) {
		return pe.Error()
	}
	if s := fetchErrText(err); s != "" { // a failed fetch: the plain sentence, not a Python exception name
		return s
	}
	return excName(err) + ": " + err.Error()
}

// ── vision ─────────────────────────────────────────────────────────────────────────────────────────────────

// vision is media.vision: the prompt and the images as data URLs in one user message to the 'vision' alias,
// temperature 0.1, usage kind "vision"; a leading <think> block is removed.
func (e *Env) vision(ctx context.Context, prompt string, images [][]byte, maxTokens int) (string, error) {
	ref, err := e.resolve(ctx, visionAlias)
	if err != nil {
		return "", err
	}
	parts := []llm.Part{{Type: "text", Text: prompt}}
	for _, img := range images {
		mime := "image/jpeg"
		if bytes.HasPrefix(img, []byte("\x89PNG")) {
			mime = "image/png"
		}
		parts = append(parts, llm.Part{Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:" + mime + ";base64," +
			base64.StdEncoding.EncodeToString(img)}})
	}
	res, err := e.model().Complete(ctx, ref, []llm.Message{{Role: "user", Parts: parts}},
		llm.Options{Temperature: llm.Temp(0.1), MaxTokens: maxTokens, Meta: llm.Meta{Kind: "vision"}})
	if err != nil {
		return "", err
	}
	return leadingThinkRe.ReplaceAllString(PyStrip(res.Text), ""), nil
}

// opaque shows an image with its alpha channel dropped, as Pillow's convert("RGB") does.
type opaque struct{ image.Image }

func (o opaque) ColorModel() color.Model { return color.RGBAModel }
func (o opaque) At(x, y int) color.Color {
	c := color.NRGBAModel.Convert(o.Image.At(x, y)).(color.NRGBA)
	return color.RGBA{c.R, c.G, c.B, 255}
}

// shrinkImage is media.shrink_for_model / _image_bytes_for_model: the (first frame of the) image as an RGB
// JPEG at quality 88, no larger than maxSide px (Image.thumbnail: aspect kept, rounded to the nearest pixel).
func shrinkImage(data []byte, maxSide int) ([]byte, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, &PyError{"UnidentifiedImageError", "cannot identify image file: " + err.Error()}
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w > maxSide || h > maxSide {
		if w >= h {
			h = max(1, int(float64(h)*float64(maxSide)/float64(w)+0.5))
			w = maxSide
		} else {
			w = max(1, int(float64(w)*float64(maxSide)/float64(h)+0.5))
			h = maxSide
		}
	}
	src := opaque{img}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	if w == b.Dx() && h == b.Dy() {
		draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
	} else {
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, b, xdraw.Src, nil)
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 88}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// ── PDF ────────────────────────────────────────────────────────────────────────────────────────────────────

var pdfPool = func() *pdf.Pool { return pdf.Default() }

// readPDF is sources.read_pdf: one page per PDF page (printed labels where the PDF has its own, unless they
// repeat), title, author and year from the metadata, page count, outline, producer and book hints.
func readPDF(ctx context.Context, path string) (*extract.Source, error) {
	p := pdfPool()
	info, err := p.Info(ctx, path)
	if err != nil {
		return nil, err
	}
	texts, err := p.Text(ctx, path)
	if err != nil {
		return nil, err
	}
	pages := make([]extract.Page, len(texts))
	for i, t := range texts {
		lab := strconv.Itoa(i + 1)
		if i < len(info.Labels) {
			lab = info.Labels[i]
		}
		pages[i] = extract.Page{Label: lab, Text: t}
	}
	toc := []any{}
	for _, t := range info.TOC {
		toc = append(toc, []any{t.Level, t.Title, t.Page})
	}
	meta := map[string]any{"page_count": len(pages), "toc": toc, "producer": info.Producer}
	if info.Printed {
		meta["printed_page_numbers"] = true
	}
	if book := extract.HintsFromPages(texts); len(book) > 0 {
		meta["book"] = book
	}
	return &extract.Source{Title: info.Title, Kind: "pdf", Pages: pages, Author: info.Author, Published: info.Year,
		Path: path, Meta: meta}, nil
}

// readPDFOCR is media.read_pdf_ocr: pages with fewer than 40 characters of text are rendered at 200 dpi and
// read by OCR (local RapidOCR in the worker, or the vision model with --ocr hosted); pages still without text
// are described by the vision model.
func (e *Env) readPDFOCR(ctx context.Context, path string, o mediaOpts) (*extract.Source, error) {
	src, err := readPDF(ctx, path)
	if err != nil {
		return nil, err
	}
	if o.OCR == "off" {
		return src, nil
	}
	var ocrPages, described []any
	name := filepath.Base(path)
	need := 0
	for i := range src.Pages {
		if runeLen(PyStrip(src.Pages[i].Text)) < ocrMinChars {
			need++
		}
	}
	if need > 0 {
		e.Sayf("%s: %d of %d pages have little or no text and may be scans; checking them", name, need, len(src.Pages))
	}
	seen := 0
	for i := range src.Pages {
		page := &src.Pages[i]
		if runeLen(PyStrip(page.Text)) >= ocrMinChars || i >= len(src.Pages) {
			continue
		}
		seen++
		// some text but no image on the page: a short page of an ebook (a title, a watermark), not a scan
		if PyStrip(page.Text) != "" {
			if img, err := pdfPool().HasImage(ctx, path, i); err == nil && !img {
				continue
			}
		}
		png, err := pdfPool().RenderPNG(ctx, path, i, 200)
		if err != nil {
			return nil, err
		}
		var text string
		if o.OCR == "hosted" {
			small, err := shrinkImage(png, 2000)
			if err != nil {
				return nil, err
			}
			if text, err = e.vision(ctx, ocrPrompt, [][]byte{small}, 3000); err != nil {
				return nil, err
			}
		} else if text, err = e.ocrImage(ctx, png); err != nil {
			return nil, err
		}
		t := PyStrip(text)
		switch {
		case t != "" && runeLen(t) >= ocrMinChars:
			page.Text = t
			ocrPages = append(ocrPages, i+1)
		case o.Vision:
			// no readable text even after OCR: a photo, sketch or diagram. Describe it instead.
			desc := ""
			if small, err := shrinkImage(png, 1800); err == nil {
				if d, err := e.vision(ctx, imagePrompt, [][]byte{small}, 900); err == nil {
					desc = d
				}
			}
			if d := PyStrip(desc); d != "" {
				prefix := ""
				if t != "" {
					prefix = t + "\n\n"
				}
				page.Text = prefix + "[page image]\n" + d
				described = append(described, i+1)
			}
		case t != "":
			page.Text = t
			ocrPages = append(ocrPages, i+1)
		}
		e.Sayf("%s: read page %d by OCR (%d of %d pages to check)", name, i+1, seen, need)
	}
	if len(ocrPages) > 0 {
		src.Meta["ocr_pages"] = ocrPages
		src.Meta["ocr"] = o.OCR
	}
	if len(described) > 0 {
		src.Meta["described_pages"] = described
	}
	return src, nil
}

// ── images ─────────────────────────────────────────────────────────────────────────────────────────────────

// imageMetaKeys is the order media.image_metadata fills its dict in.
var imageMetaKeys = []string{"width", "height", "format", "DateTimeOriginal", "DateTime", "Make", "Model", "Software",
	"Artist", "ImageDescription", "gps"}

// orderedMeta lists a reader's dict in Python's insertion order (keys not in order come last, sorted).
func orderedMeta(m map[string]any, order []string) jdict {
	out := jdict{}
	for _, k := range order {
		if v, ok := m[k]; ok {
			out = append(out, jkv{k, v})
		}
	}
	for _, k := range sortedKeys(m) {
		if !contains(order, k) {
			out = append(out, jkv{k, m[k]})
		}
	}
	return out
}

// pyValStr is str(v) for a reader's metadata value.
func pyValStr(v any) string {
	switch x := v.(type) {
	case float64:
		return PyFloatRepr(x)
	case PyFloat:
		return PyFloatRepr(float64(x))
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case string:
		return x
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(v)
}

func facts(meta jdict, skip string) string {
	var parts []string
	for _, kv := range meta {
		if kv.K != skip {
			parts = append(parts, kv.K+" "+pyValStr(kv.V))
		}
	}
	return strings.Join(parts, ", ")
}

func stemSpaces(path string) string {
	base := filepath.Base(path)
	return strings.ReplaceAll(strings.TrimSuffix(base, extOf(base)), "_", " ")
}

// extOf is Path.suffix: "" for ".bashrc" and names without a dot.
func extOf(name string) string {
	i := strings.LastIndex(name, ".")
	if i <= 0 || i == len(name)-1 {
		return ""
	}
	return name[i:]
}

// readImage is media.read_image: "[image NAME: facts]" then the vision model's TEXT/DESCRIPTION (or, without
// vision, the OCR'd text), with the EXIF date as the published date.
func (e *Env) readImage(ctx context.Context, path string, o mediaOpts) (*extract.Source, error) {
	m, err := extract.ImageMetadata(path)
	if err != nil {
		return nil, &PyError{"UnidentifiedImageError", err.Error()}
	}
	meta := orderedMeta(m, imageMetaKeys)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	data, err := shrinkImage(raw, 1600)
	if err != nil {
		return nil, err
	}
	var parts []string
	method := []any{}
	if o.Vision {
		if d, err := e.vision(ctx, imagePrompt, [][]byte{data}, 900); err == nil {
			parts = append(parts, d)
			method = append(method, "vision")
		} else {
			parts = append(parts, "(vision model failed: "+excName(err)+")")
		}
	}
	if len(method) == 0 && o.OCR != "off" {
		text, err := e.ocrImage(ctx, data)
		if err != nil {
			return nil, err
		}
		if text == "" {
			text = "none"
		}
		parts = append(parts, "TEXT (OCR):\n"+text)
		method = append(method, "ocr")
	}
	body := "[image " + filepath.Base(path) + ": " + facts(meta, "") + "]\n\n" + strings.Join(parts, "\n\n")
	published := ""
	for _, k := range []string{"DateTimeOriginal", "DateTime"} {
		if v, _ := meta.get(k); v != nil && v != "" {
			published = strings.ReplaceAll(Trunc(pyValStr(v), 10), ":", "-")
			break
		}
	}
	author, _ := meta.get("Artist")
	as, _ := author.(string)
	return &extract.Source{Title: stemSpaces(path), Kind: "image", Pages: []extract.Page{{Label: "image", Text: PyStrip(body)}},
		Author: as, Published: published, Path: path, Meta: map[string]any{"media": meta, "method": method}}, nil
}

// ── video and audio ────────────────────────────────────────────────────────────────────────────────────────

// probeKeys is the order media.probe fills its dict in.
var probeKeys = []string{"duration", "video_codec", "width", "height", "fps", "audio_codec", "creation_time", "title",
	"encoder", "comment", "artist", "date", "location", "iso6709"}

// fmtTime is media.fmt_time: HH:MM:SS of the whole seconds.
func fmtTime(seconds float64) string {
	s := int(seconds)
	return fmt.Sprintf("%02d:%02d:%02d", s/3600, s%3600/60, s%60)
}

type timed struct {
	T    float64
	Text string
}

func asrModel() string {
	if m := os.Getenv("DIXIE_ASR_MODEL"); m != "" {
		return m
	}
	return "openai/whisper-large-v3"
}

// asrLabel is media.asr_label.
func asrLabel() string {
	m := asrModel()
	if rest, ok := strings.CutPrefix(m, "faster-whisper/"); ok {
		return "local Whisper " + rest
	}
	return m + " (HF)"
}

// transcribe is media.transcribe_pcm: whisper on this machine (whisper.cpp) when DIXIE_ASR_MODEL is
// faster-whisper/<size>, else Whisper on the Hugging Face router 30 s at a time, skipping near-silence.
func (e *Env) transcribe(ctx context.Context, pcm []byte, name string) ([]timed, error) {
	model := asrModel()
	if strings.HasPrefix(model, "faster-whisper/") {
		if asr.RMS(pcm) < 60 {
			return nil, nil
		}
		e.Sayf("%s: transcribing on this machine (%s)", name, asrLabel())
		run := e.ASR
		if run == nil {
			t := asr.New(asr.Options{})
			if err := t.Check(); err != nil {
				return nil, &PyError{"RuntimeError", err.Error()}
			}
			run = t.TranscribePCM
		}
		segs, err := run(ctx, pcm)
		if err != nil {
			return nil, err
		}
		var out []timed
		for _, s := range segs {
			text := PyStrip(s.Text)
			if text != "" && !asr.Junk[PyLower(text)] {
				out = append(out, timed{s.Start, text})
			}
		}
		return out, nil
	}
	return e.transcribeHF(ctx, pcm, model, name)
}

// transcribeHF is transcribe_pcm's Hugging Face branch: 30 s windows, 12 at a time (3 in flight), retried on
// 429/5xx.
func (e *Env) transcribeHF(ctx context.Context, pcm []byte, model, name string) ([]timed, error) {
	token := os.Getenv("HF_TOKEN")
	if token == "" {
		token = os.Getenv("HUGGINGFACE_API_KEY")
	}
	if token == "" {
		return nil, &PyError{"RuntimeError", "HF_TOKEN is needed for transcription"}
	}
	const window = 30
	step := window * 16000 * 2
	n := (len(pcm) + step - 1) / step
	client := &http.Client{Timeout: 180 * time.Second}
	one := func(i int) (*timed, error) {
		chunk := pcm[i*step : min((i+1)*step, len(pcm))]
		if asr.RMS(chunk) < 60 {
			return nil, nil
		}
		for attempt := 0; attempt < 3; attempt++ {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost,
				"https://router.huggingface.co/hf-inference/models/"+model, bytes.NewReader(asr.WAV(chunk)))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "audio/wav")
			resp, err := client.Do(req)
			if err != nil {
				return nil, &PyError{"ConnectError", err.Error()}
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				var r struct {
					Text string `json:"text"`
				}
				json.Unmarshal(body, &r)
				text := PyStrip(r.Text)
				if text != "" && !asr.Junk[PyLower(text)] {
					return &timed{float64(i * window), text}, nil
				}
				return nil, nil
			}
			switch resp.StatusCode {
			case 429, 500, 502, 503, 504:
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(time.Duration(3*(attempt+1)) * time.Second):
				}
				continue
			}
			return nil, &PyError{"RuntimeError", httperr.Format("Whisper", resp.StatusCode, body, httperr.AuthHint("huggingface"))}
		}
		return nil, nil
	}
	var out []timed
	for start := 0; start < n; start += 12 {
		end := min(n, start+12)
		got := make([]*timed, end-start)
		errs := make([]error, end-start)
		sem := make(chan struct{}, 3)
		done := make(chan struct{})
		for i := start; i < end; i++ {
			go func(i int) {
				sem <- struct{}{}
				got[i-start], errs[i-start] = one(i)
				<-sem
				done <- struct{}{}
			}(i)
		}
		for i := start; i < end; i++ {
			<-done
		}
		for i := range got {
			if errs[i] != nil {
				return nil, errs[i]
			}
			if got[i] != nil {
				out = append(out, *got[i])
			}
		}
		if n > 12 {
			e.Sayf("%s: transcribed %d of %d min", name, end*window/60, n*window/60)
		}
	}
	return out, nil
}

// extractFrames is media.extract_frames: up to maxFrames keyframes spread over the video (at least 2 s apart),
// scaled to at most 960 px wide, kept as frame_<second>.jpg.
func extractFrames(ctx context.Context, path string, duration float64, maxFrames int, outDir string) ([]timed, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}
	ff, err := extract.FFmpeg()
	if err != nil {
		return nil, err
	}
	every := max(duration/float64(max(maxFrames, 1)), 2.0)
	n := max(1, int(floorDivF(duration, every)))
	var times []float64
	for i := 0; i < n && len(times) < maxFrames; i++ {
		times = append(times, min(duration-0.1, every*(float64(i)+0.5)))
	}
	var frames []timed
	for _, t := range times {
		f := filepath.Join(outDir, fmt.Sprintf("frame_%06d.jpg", int(t)))
		if _, err := os.Stat(f); err != nil {
			cmd := exec.CommandContext(ctx, ff, "-loglevel", "error", "-y", "-ss", fmt.Sprintf("%.2f", t), "-i", path,
				"-frames:v", "1", "-vf", "scale='min(960,iw)':-2", "-q:v", "4", f)
			_ = cmd.Run()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		if st, err := os.Stat(f); err == nil && st.Size() > 0 {
			frames = append(frames, timed{t, f})
		}
	}
	return frames, nil
}

func floorDivF(a, b float64) float64 {
	q := a / b
	f := float64(int64(q))
	if f > q {
		f--
	}
	return f
}

// describeFrames is media.describe_frames: four frames per vision call, the reply's lines matched back to
// their timestamps.
func (e *Env) describeFrames(ctx context.Context, frames []timed, name string) []timed {
	var out []timed
	for i := 0; i < len(frames); i += 4 {
		group := frames[i:min(i+4, len(frames))]
		labels := make([]string, len(group))
		var imgs [][]byte
		var rerr error
		for j, f := range group {
			labels[j] = fmtTime(f.T)
			b, err := os.ReadFile(f.Text)
			if err != nil && rerr == nil {
				rerr = err
			}
			imgs = append(imgs, b)
		}
		text, err := "", rerr
		if err == nil {
			text, err = e.vision(ctx, framePrompt+"\nTimestamps: "+strings.Join(labels, ", "), imgs, 250*len(group))
		}
		if err != nil {
			out = append(out, timed{group[0].T, "(vision failed: " + excName(err) + ")"})
			continue
		}
		var lines []string
		for _, ln := range strings.Split(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text), "\n") {
			if l := PyStrip(ln); l != "" {
				lines = append(lines, l)
			}
		}
		first := len(out)
		for _, f := range group {
			stamp := fmtTime(f.T)
			hit := ""
			found := false
			for _, ln := range lines {
				if strings.Contains(ln, stamp) {
					hit, found = ln, true
					break
				}
			}
			d := ""
			if found {
				d = pyre(`^\W*` + regexp.QuoteMeta(stamp) + `\W*`).ReplaceAllString(hit, "")
			}
			out = append(out, timed{f.T, d})
		}
		anyDesc := false
		for _, o := range out[first:] {
			anyDesc = anyDesc || o.Text != ""
		}
		if !anyDesc && len(lines) > 0 { // the model ignored the format: keep its text
			out[first] = timed{group[0].T, strings.Join(lines, " ")}
		}
		e.Sayf("%s: described frames %d/%d", name, i+len(group), len(frames))
	}
	var kept []timed
	for _, o := range out {
		if o.Text != "" {
			kept = append(kept, o)
		}
	}
	return kept
}

// readAV is media.read_av: one page per minute (five minutes past half an hour) holding what was said
// (TRANSCRIPT) and what the keyframes show (VISUAL), the first page headed by the file's facts.
func (e *Env) readAV(ctx context.Context, path string, o mediaOpts) (*extract.Source, error) {
	m, err := extract.Probe(ctx, path)
	if err != nil {
		return nil, err
	}
	info := orderedMeta(m, probeKeys)
	duration := 0.0
	if d, ok := m["duration"].(float64); ok {
		duration = d
	}
	_, hasVideo := m["video_codec"]
	isVideo := hasVideo && !extract.Audio[extract.Suffix(path)]
	name := filepath.Base(path)
	var speech, visuals []timed
	notes := []any{}
	audio, _ := m["audio_codec"].(string)
	if o.Transcribe && audio != "" {
		e.Sayf("%s: transcribing %s", name, fmtTime(duration))
		pcm, err := asr.PCM16k(ctx, path, 0)
		if err == nil {
			speech, err = e.transcribe(ctx, pcm, name)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			notes = append(notes, "transcription failed: "+pyExcText(err))
		}
	} else if audio == "" {
		notes = append(notes, "no audio track")
	}
	var frames []timed
	if isVideo && duration != 0 {
		dir := o.FramesDir
		if dir == "" {
			dir = filepath.Join(filepath.Dir(path), "."+strings.TrimSuffix(name, extOf(name))+"_frames")
		}
		if frames, err = extractFrames(ctx, path, duration, o.MaxFrames, dir); err != nil {
			return nil, err
		}
		if o.Vision && len(frames) > 0 {
			e.Sayf("%s: describing %d keyframes", name, len(frames))
			visuals = e.describeFrames(ctx, frames, name)
		}
	}
	window := 60
	if duration > 1800 {
		window = 300
	}
	var pages []extract.Page
	for start := 0; start < max(int(duration), 1); start += window {
		end := start + window
		var said, seen []string
		for _, s := range speech {
			if float64(start) <= s.T && s.T < float64(end) {
				said = append(said, s.Text)
			}
		}
		for _, v := range visuals {
			if float64(start) <= v.T && v.T < float64(end) {
				seen = append(seen, fmtTime(v.T)+" "+v.Text)
			}
		}
		if len(said) == 0 && len(seen) == 0 {
			continue
		}
		body := ""
		if len(said) > 0 {
			body += "TRANSCRIPT:\n" + strings.Join(said, " ")
		}
		if len(seen) > 0 {
			if body != "" {
				body += "\n\n"
			}
			body += "VISUAL:\n" + strings.Join(seen, "\n")
		}
		pages = append(pages, extract.Page{Label: fmtTime(float64(start)) + "-" + fmtTime(min(float64(end), duration)), Text: body})
	}
	kind := "audio"
	if isVideo {
		kind = "video"
	}
	header := "[" + kind + " " + name + ": " + fmtTime(duration) + ", " + facts(info, "duration") + "]"
	if len(notes) > 0 {
		ns := make([]string, len(notes))
		for i, n := range notes {
			ns[i] = n.(string)
		}
		header += "\n(" + strings.Join(ns, "; ") + ")"
	}
	if len(pages) > 0 {
		pages[0].Text = header + "\n\n" + pages[0].Text
	} else {
		pages = []extract.Page{{Label: "00:00:00", Text: header + "\n\n(no speech or described frames)"}}
	}
	published := ""
	for _, k := range []string{"creation_time", "date"} {
		if v, _ := m[k].(string); v != "" {
			published = Trunc(v, 10)
			break
		}
	}
	title, _ := m["title"].(string)
	if title == "" {
		title = stemSpaces(path)
	}
	artist, _ := m["artist"].(string)
	framePaths := []any{}
	for _, f := range frames {
		framePaths = append(framePaths, f.Text)
	}
	return &extract.Source{Title: title, Kind: kind, Pages: pages, Author: artist, Published: published, Path: path,
		Meta: map[string]any{"media": info, "frames": framePaths, "speech_segments": len(speech), "notes": notes}}, nil
}
