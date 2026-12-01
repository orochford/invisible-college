// Package asr is speech to text without Python: whisper.cpp's whisper-cli run as a subprocess, replacing
// media.transcribe_local (faster-whisper). It is pure Go (no cgo); the packaged app ships whisper-cli per
// platform next to ffmpeg, and scripts/build_whisper.sh builds it and fetches the ggml models.
//
// The pipeline follows the local branch of media.transcribe_pcm: ffmpeg decodes to 16 kHz mono PCM, near-silent
// audio (RMS < 60) gives no segments, and the whole file goes to Whisper (beam 5) with Silero voice detection
// tuned as faster-whisper's vad_filter, so silence is not transcribed into "Thank you." Segments come from
// whisper.cpp's own segmentation and timestamps, as faster-whisper's do; the 30 s windows of transcribe_pcm
// belong to its HF-router branch, which has no timestamps of its own. Known filler lines (WHISPER_JUNK) are
// dropped.
//
// whisper-cli runs once per file rather than whisper-server kept alive per job: loading the small model takes
// about a second against minutes of decoding, the CLI's JSON carries per-segment offsets in milliseconds, and
// there is no port, health check or lifecycle to manage; cancelling the context kills the process.
package asr

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"dixie/internal/extract"
	"dixie/internal/gpu"
	"dixie/internal/paths"
)

// Segment is one spoken segment: start and end in seconds from the start of the file, and its text.
type Segment struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Text  string  `json:"text"`
}

const (
	SampleRate   = 16000
	silenceRMS   = 60.0 // media._rms threshold: below this the audio is near-silence
	vadModelFile = "ggml-silero-v5.1.2.bin"
	defaultModel = "small"
)

// Junk is media.WHISPER_JUNK: lines Whisper produces from noise, matched case-insensitively.
var Junk = map[string]bool{"thank you.": true, "thanks for watching!": true, "thank you for watching.": true,
	"you": true, ".": true, "bye.": true, "[music]": true}

// Options configure a Transcriber. Zero values take the defaults described on each field.
type Options struct {
	Binary string // whisper-cli: $DIXIE_WHISPER, else ~/.local/share/dixie/bin/whisper-cli, else PATH
	// GPUBinary is the GPU (Vulkan) whisper-cli, used while internal/gpu reports a usable device: "" = the
	// installed whisper-cli-vulkan when Binary is the default one too (a caller that names Binary gets only
	// that), "-" = never.
	GPUBinary string
	Model     string  // ggml model name ("small", "medium", "large-v3-turbo-q5_0") or path: $DIXIE_WHISPER_MODEL
	VADModel  string  // Silero VAD ggml file; default next to the model. "off" disables voice detection
	Threads   int     // $DIXIE_ASR_THREADS, else cores-1 (at least 1)
	Language  string  // "auto" (detect, as faster-whisper does) unless set
	Beam      int     // beam size, 5 as in transcribe_local
	MaxSecs   float64 // transcribe only the first MaxSecs seconds (0: all)
	// Progress, if set, receives whisper.cpp's percentage as decoding advances.
	Progress func(percent int)
}

// Transcriber runs whisper-cli with fixed options.
type Transcriber struct{ o Options }

// New resolves defaults; it does not check that the files exist (Check does).
func New(o Options) *Transcriber {
	if o.Binary == "" {
		o.Binary = Binary()
	} else if o.GPUBinary == "" {
		o.GPUBinary = "-"
	}
	if o.Model == "" {
		o.Model = ModelName()
	}
	o.Model = ModelPath(o.Model)
	if o.VADModel == "" {
		o.VADModel = filepath.Join(filepath.Dir(o.Model), vadModelFile)
	}
	if o.Threads <= 0 {
		o.Threads = Threads()
	}
	if o.Language == "" {
		o.Language = "auto"
	}
	if o.Beam <= 0 {
		o.Beam = 5
	}
	return &Transcriber{o: o}
}

// Options returns the resolved options.
func (t *Transcriber) Options() Options { return t.o }

// Label names the model for stored transcripts, as media.asr_label does ("local Whisper small"):
// "whisper.cpp small".
func (t *Transcriber) Label() string { return Label(t.o.Model) }

var (
	defaultOnce sync.Once
	defaultT    *Transcriber
)

// Transcribe transcribes path with the default options.
func Transcribe(ctx context.Context, path string) ([]Segment, error) {
	defaultOnce.Do(func() { defaultT = New(Options{}) })
	return defaultT.Transcribe(ctx, path)
}

// Binary is the whisper-cli to run: $DIXIE_WHISPER (a file, or a directory holding whisper-cli), else
// ~/.local/share/dixie/bin/whisper-cli, else whisper-cli on PATH.
func Binary() string {
	exe := "whisper-cli"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	_ = exe
	return paths.Helper("whisper-cli", "DIXIE_WHISPER")
}

// Device says where speech to text runs ("GPU: Vulkan, NVIDIA ..." or "CPU (...)"), as localmodels.DeviceStatus.
func Device() string {
	if p := gpu.Detect(); p.GPU() && gpu.WhisperBinary() == "" {
		return "CPU (no GPU build of whisper-cli installed: whisper-cli-vulkan)"
	}
	return gpu.Status("whisper-cli")
}

// gpuRun is the GPU whisper-cli and its device flag, or "" for the CPU build.
func (t *Transcriber) gpuRun() (string, []string) {
	if t.o.GPUBinary == "-" {
		return "", nil
	}
	p, ok := gpu.Use("whisper-cli")
	if !ok {
		return "", nil
	}
	bin := t.o.GPUBinary
	if bin == "" {
		bin = gpu.WhisperBinary()
	}
	if bin == "" {
		return "", nil
	}
	return bin, []string{"-dev", strconv.Itoa(p.Device.Index)}
}

// ModelDir is where ggml models live: <cache>/whisper/ggml (~/.cache/dixie/whisper/ggml on Linux).
func ModelDir() string { return paths.CacheSub("whisper", "ggml") }

// ModelName is $DIXIE_WHISPER_MODEL, else the size in DIXIE_ASR_MODEL=faster-whisper/<size> (so a machine set
// up for local faster-whisper keeps its model size), else "small".
func ModelName() string {
	if m := os.Getenv("DIXIE_WHISPER_MODEL"); m != "" {
		return m
	}
	if m, ok := strings.CutPrefix(os.Getenv("DIXIE_ASR_MODEL"), "faster-whisper/"); ok && m != "" {
		return m
	}
	return defaultModel
}

// ModelPath maps a model name to its file in ModelDir ("small" -> .../ggml-small.bin); a path is kept.
func ModelPath(m string) string {
	if strings.ContainsAny(m, `/\`) || strings.HasSuffix(m, ".bin") {
		return m
	}
	return filepath.Join(ModelDir(), "ggml-"+m+".bin")
}

// Label is "whisper.cpp <model>" for a model name or file (ggml-small.bin -> small).
func Label(model string) string {
	name := strings.TrimSuffix(filepath.Base(model), ".bin")
	return "whisper.cpp " + strings.TrimPrefix(name, "ggml-")
}

// Threads is $DIXIE_ASR_THREADS, else one less than the number of CPUs but no more than the physical cores
// (at least 1). On SMT machines the sibling hyperthreads are the headroom: on a 2-core/4-thread i3, 2 threads
// transcribed in 139 s wall and 273 CPU-s what 3 threads took 177 s and 470 CPU-s, ggml's workers spinning
// against each other on shared cores.
func Threads() int {
	if n, err := strconv.Atoi(os.Getenv("DIXIE_ASR_THREADS")); err == nil && n > 0 {
		return n
	}
	return defaultThreads(runtime.NumCPU(), physicalCores())
}

func defaultThreads(logical, physical int) int {
	n := logical - 1
	if physical > 0 && physical < n {
		n = physical
	}
	return max(1, n)
}

// physicalCores counts distinct (physical id, core id) pairs in /proc/cpuinfo; 0 where unknown (macOS and
// Windows, where cores-1 applies; Apple silicon has no SMT).
func physicalCores() int {
	b, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return 0
	}
	return countCores(string(b))
}

func countCores(cpuinfo string) int {
	seen := map[string]bool{}
	var phys, core string
	flush := func() {
		if core != "" {
			seen[phys+"/"+core] = true
		}
		phys, core = "", ""
	}
	for _, line := range strings.Split(cpuinfo, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			if strings.TrimSpace(line) == "" {
				flush()
			}
			continue
		}
		switch strings.TrimSpace(k) {
		case "physical id":
			phys = strings.TrimSpace(v)
		case "core id":
			core = strings.TrimSpace(v)
		}
	}
	flush()
	return len(seen)
}

// Check reports what is missing: the binary, the model, or the VAD model.
func (t *Transcriber) Check() error {
	var missing []string
	if _, err := exec.LookPath(t.o.Binary); err != nil {
		missing = append(missing, "whisper-cli ("+t.o.Binary+"; set DIXIE_WHISPER)")
	}
	if _, err := os.Stat(t.o.Model); err != nil {
		missing = append(missing, "model "+t.o.Model)
	}
	if t.o.VADModel != "off" {
		if _, err := os.Stat(t.o.VADModel); err != nil {
			missing = append(missing, "VAD model "+t.o.VADModel)
		}
	}
	if missing != nil {
		return errors.New("speech to text unavailable: missing " + strings.Join(missing, ", ") +
			" (scripts/build_whisper.sh installs them)")
	}
	return nil
}

// Transcribe decodes path with ffmpeg and transcribes it.
func (t *Transcriber) Transcribe(ctx context.Context, path string) ([]Segment, error) {
	if err := t.Check(); err != nil {
		return nil, err
	}
	pcm, err := PCM16k(ctx, path, t.o.MaxSecs)
	if err != nil {
		return nil, err
	}
	return t.TranscribePCM(ctx, pcm)
}

// PCM16k is media.pcm16k: the audio as 16 kHz mono signed 16-bit little-endian PCM (optionally only the first
// maxSecs seconds).
func PCM16k(ctx context.Context, path string, maxSecs float64) ([]byte, error) {
	ff, err := extract.FFmpeg()
	if err != nil {
		return nil, err
	}
	args := []string{"-loglevel", "error", "-i", path, "-vn", "-ac", "1", "-ar", strconv.Itoa(SampleRate)}
	if maxSecs > 0 {
		args = append(args, "-t", strconv.FormatFloat(maxSecs, 'f', -1, 64))
	}
	cmd := exec.CommandContext(ctx, ff, append(args, "-f", "s16le", "-")...)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil && out.Len() == 0 {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("ffmpeg: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out.Bytes(), nil
}

// RMS is media._rms over 16-bit samples.
func RMS(pcm []byte) float64 {
	n := len(pcm) / 2
	if n == 0 {
		return 0
	}
	var sum float64
	for i := 0; i < n; i++ {
		v := float64(int16(binary.LittleEndian.Uint16(pcm[2*i:])))
		sum += v * v
	}
	return math.Sqrt(sum / float64(n))
}

// WAV wraps PCM in a RIFF header (media._wav).
func WAV(pcm []byte) []byte {
	var b bytes.Buffer
	b.Grow(44 + len(pcm))
	w := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	w(uint32(36 + len(pcm)))
	b.WriteString("WAVEfmt ")
	w(uint32(16))
	w(uint16(1)) // PCM
	w(uint16(1)) // mono
	w(uint32(SampleRate))
	w(uint32(SampleRate * 2))
	w(uint16(2))
	w(uint16(16))
	b.WriteString("data")
	w(uint32(len(pcm)))
	b.Write(pcm)
	return b.Bytes()
}

// Args are the whisper-cli arguments for reading WAV on stdin and writing JSON to out (without .json).
// -sns suppresses non-speech tokens as faster-whisper's suppress_tokens=[-1] does (otherwise whisper.cpp
// writes captions like "[Sounds of a car driving by]" over noisy speech). The VAD settings are faster-whisper's VadOptions (threshold 0.5, no minimum speech, 2 s silence to split,
// 400 ms padding); whisper.cpp's own defaults (100 ms, 30 ms) cut speech into many short pieces.
func (t *Transcriber) Args(out string) []string {
	a := []string{"-m", t.o.Model, "-f", "-", "-t", strconv.Itoa(t.o.Threads), "-l", t.o.Language,
		"-bs", strconv.Itoa(t.o.Beam), "-bo", "5", "-sns", "-oj", "-of", out, "-np", "-pp"}
	if t.o.VADModel != "off" {
		a = append(a, "--vad", "-vm", t.o.VADModel, "-vt", "0.5", "-vspd", "0", "-vsd", "2000", "-vp", "400")
	}
	return a
}

// TranscribePCM transcribes 16 kHz mono PCM. Near-silent audio returns no segments without running Whisper.
func (t *Transcriber) TranscribePCM(ctx context.Context, pcm []byte) ([]Segment, error) {
	if RMS(pcm) < silenceRMS {
		return nil, nil
	}
	dir, err := os.MkdirTemp("", "dixie-asr-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "out")
	if bin, extra := t.gpuRun(); bin != "" {
		segs, err := t.run(ctx, pcm, out, bin, extra)
		if err == nil || ctx.Err() != nil {
			return segs, err
		}
		// the GPU build failed: say so, and do this file (and the rest of the run) on the CPU build
		gpu.Failed("whisper-cli", err)
		os.Remove(out + ".json")
	}
	return t.run(ctx, pcm, out, t.o.Binary, nil)
}

func (t *Transcriber) run(ctx context.Context, pcm []byte, out, bin string, extra []string) ([]Segment, error) {
	cmd := exec.CommandContext(ctx, bin, append(t.Args(out), extra...)...)
	cmd.Stdin = bytes.NewReader(WAV(pcm))
	cmd.Stdout = io.Discard
	cmd.WaitDelay = 5 * time.Second // after a kill, don't wait on pipes held by stray children
	pr, pw := io.Pipe()
	cmd.Stderr = pw
	tail := &tailBuffer{max: 4096}
	done := make(chan struct{})
	go func() {
		defer close(done)
		scanProgress(io.TeeReader(pr, tail), t.o.Progress)
	}()
	runErr := cmd.Run()
	pw.Close()
	<-done
	if runErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("whisper-cli: %v: %s", runErr, strings.TrimSpace(tail.String()))
	}
	data, err := os.ReadFile(out + ".json")
	if err != nil {
		return nil, fmt.Errorf("whisper-cli wrote no JSON: %v: %s", err, strings.TrimSpace(tail.String()))
	}
	return ParseJSON(data)
}

var progressRE = regexp.MustCompile(`progress\s*=\s*(\d+)%`)

func scanProgress(r io.Reader, f func(int)) {
	buf := make([]byte, 4096)
	var line []byte
	for {
		n, err := r.Read(buf)
		for _, c := range buf[:n] {
			if c == '\n' || c == '\r' {
				if m := progressRE.FindSubmatch(line); m != nil && f != nil {
					p, _ := strconv.Atoi(string(m[1]))
					f(p)
				}
				line = line[:0]
			} else if len(line) < 1024 {
				line = append(line, c)
			}
		}
		if err != nil {
			return
		}
	}
}

// tailBuffer keeps the last max bytes written (stderr for error messages).
type tailBuffer struct {
	mu  sync.Mutex
	b   []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = t.b[len(t.b)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { t.mu.Lock(); defer t.mu.Unlock(); return string(t.b) }

type cliJSON struct {
	Result struct {
		Language string `json:"language"`
	} `json:"result"`
	Transcription []struct {
		Offsets struct {
			From int64 `json:"from"`
			To   int64 `json:"to"`
		} `json:"offsets"`
		Text string `json:"text"`
	} `json:"transcription"`
}

// maxCompression is Whisper's compression_ratio_threshold. faster-whisper re-decodes a window whose text
// compresses better than this; whisper.cpp's CLI has no such check, and on radio noise it wrote
// "ألف ألف ألف ..." (one token fourteen times). Such segments are dropped.
const maxCompression = 2.4

// CompressionRatio is len(text)/len(zlib(text)), as Whisper computes it.
func CompressionRatio(text string) float64 {
	var b bytes.Buffer
	// an explicit level: Go 1.27's default level stores short inputs nearly uncompressed, which hid repetition
	w, _ := zlib.NewWriterLevel(&b, zlib.BestCompression)
	_, _ = w.Write([]byte(text))
	_ = w.Close()
	return float64(len(text)) / float64(b.Len())
}

// ParseJSON reads whisper-cli -oj output: segments with offsets in ms, text trimmed; empty, junk and
// degenerate (repeated-token) segments dropped.
// whisper.cpp escapes only quotes and backslashes, so raw control characters are blanked before decoding
// (invalid UTF-8 from a split multibyte token becomes U+FFFD, as Go's decoder does).
func ParseJSON(data []byte) ([]Segment, error) {
	clean := bytes.Map(func(r rune) rune {
		if r < 0x20 {
			return ' '
		}
		return r
	}, data)
	var j cliJSON
	if err := json.Unmarshal(clean, &j); err != nil {
		return nil, fmt.Errorf("whisper-cli JSON: %w", err)
	}
	var out []Segment
	for _, s := range j.Transcription {
		text := strings.TrimSpace(s.Text)
		if text == "" || Junk[strings.ToLower(text)] || CompressionRatio(text) > maxCompression {
			continue
		}
		out = append(out, Segment{Start: float64(s.Offsets.From) / 1000, End: float64(s.Offsets.To) / 1000, Text: text})
	}
	return out, nil
}
