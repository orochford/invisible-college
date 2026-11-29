package asr

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"dixie/internal/gpu"
)

const sampleJSON = `{
	"systeminfo": "AVX = 1",
	"model": {"type": "small"},
	"params": {"language": "auto"},
	"result": {"language": "en"},
	"transcription": [
		{"timestamps": {"from": "00:00:00,000", "to": "00:00:04,200"}, "offsets": {"from": 0, "to": 4200},
		 "text": " Houston, we've had a problem."},
		{"timestamps": {"from": "00:00:04,200", "to": "00:00:05,000"}, "offsets": {"from": 4200, "to": 5000},
		 "text": " Thank you."},
		{"timestamps": {"from": "00:00:05,000", "to": "00:00:06,000"}, "offsets": {"from": 5000, "to": 6000},
		 "text": "   "},
		{"timestamps": {"from": "00:01:02,500", "to": "00:01:09,010"}, "offsets": {"from": 62500, "to": 69010},
		 "text": " He said \"go\"	and C:\\path tab	inside."}
	]
}`

func TestParseJSON(t *testing.T) {
	segs, err := ParseJSON([]byte(sampleJSON))
	if err != nil {
		t.Fatal(err)
	}
	want := []Segment{
		{0, 4.2, "Houston, we've had a problem."},
		{62.5, 69.01, `He said "go" and C:\path tab inside.`},
	}
	if len(segs) != len(want) {
		t.Fatalf("got %d segments %+v", len(segs), segs)
	}
	for i := range want {
		if segs[i] != want[i] {
			t.Errorf("segment %d: %+v, want %+v", i, segs[i], want[i])
		}
	}
}

func TestCompressionRatio(t *testing.T) {
	loop := strings.Repeat("ألف ", 14)
	if r := CompressionRatio(loop); r <= maxCompression {
		t.Errorf("repetition ratio %.2f", r)
	}
	for _, ok := range []string{"Roger. Roger.", "Houston, we've had a problem.",
		"Well, I feel that there have been a large number of fairly well-qualified, or exceptionally well-qualified, I should say, people"} {
		if r := CompressionRatio(ok); r > maxCompression {
			t.Errorf("%q ratio %.2f", ok, r)
		}
	}
	segs, _ := ParseJSON([]byte(`{"transcription":[{"offsets":{"from":0,"to":1},"text":"` + loop + `"}]}`))
	if len(segs) != 0 {
		t.Error("degenerate segment kept")
	}
}

func TestParseJSONBad(t *testing.T) {
	if _, err := ParseJSON([]byte(`{"transcription": [`)); err == nil {
		t.Fatal("want error")
	}
	segs, err := ParseJSON([]byte(`{"transcription": []}`))
	if err != nil || len(segs) != 0 {
		t.Fatalf("%v %v", segs, err)
	}
	// invalid UTF-8 from a split multibyte token
	segs, err = ParseJSON([]byte("{\"transcription\":[{\"offsets\":{\"from\":10,\"to\":20},\"text\":\" caf\xc3\"}]}"))
	if err != nil || len(segs) != 1 || segs[0].Text != "caf\uFFFD" {
		t.Fatalf("%+v %v", segs, err)
	}
}

func pcmOf(samples ...int16) []byte {
	b := make([]byte, 2*len(samples))
	for i, s := range samples {
		binary.LittleEndian.PutUint16(b[2*i:], uint16(s))
	}
	return b
}

func TestRMS(t *testing.T) {
	if RMS(nil) != 0 {
		t.Fatal("empty")
	}
	if got := RMS(pcmOf(3, -4, 3, -4)); math.Abs(got-math.Sqrt(12.5)) > 1e-9 {
		t.Fatal(got)
	}
	if got := RMS(pcmOf(-32768)); got != 32768 {
		t.Fatal(got)
	}
}

func TestWAV(t *testing.T) {
	pcm := pcmOf(1, 2, 3)
	w := WAV(pcm)
	if len(w) != 44+6 || string(w[:4]) != "RIFF" || string(w[8:16]) != "WAVEfmt " || string(w[36:40]) != "data" {
		t.Fatalf("header %q", w[:44])
	}
	if binary.LittleEndian.Uint32(w[4:]) != 42 || binary.LittleEndian.Uint32(w[24:]) != 16000 ||
		binary.LittleEndian.Uint32(w[40:]) != 6 || binary.LittleEndian.Uint16(w[34:]) != 16 {
		t.Fatal("fields")
	}
}

func TestDefaults(t *testing.T) {
	t.Setenv("DIXIE_WHISPER_MODEL", "")
	t.Setenv("DIXIE_ASR_MODEL", "faster-whisper/medium")
	if ModelName() != "medium" {
		t.Fatal(ModelName())
	}
	t.Setenv("DIXIE_ASR_MODEL", "openai/whisper-large-v3")
	if ModelName() != "small" {
		t.Fatal(ModelName())
	}
	t.Setenv("DIXIE_WHISPER_MODEL", "large-v3-turbo-q5_0")
	tr := New(Options{Binary: "x"})
	if tr.Label() != "whisper.cpp large-v3-turbo-q5_0" || filepath.Base(tr.Options().Model) != "ggml-large-v3-turbo-q5_0.bin" {
		t.Fatal(tr.Label(), tr.Options().Model)
	}
	if filepath.Base(tr.Options().VADModel) != vadModelFile || tr.Options().Language != "auto" || tr.Options().Beam != 5 {
		t.Fatalf("%+v", tr.Options())
	}
	if ModelPath("/m/ggml-x.bin") != "/m/ggml-x.bin" || Label("/m/ggml-small.bin") != "whisper.cpp small" {
		t.Fatal("paths")
	}
	t.Setenv("DIXIE_ASR_THREADS", "7")
	if Threads() != 7 {
		t.Fatal(Threads())
	}
	t.Setenv("DIXIE_ASR_THREADS", "")
	if n := Threads(); n < 1 || n > max(1, runtime.NumCPU()-1) {
		t.Fatal(n)
	}
	for _, c := range [][3]int{{4, 2, 2}, {8, 8, 7}, {16, 8, 8}, {1, 1, 1}, {4, 0, 3}, {2, 0, 1}} {
		if got := defaultThreads(c[0], c[1]); got != c[2] {
			t.Errorf("defaultThreads(%d, %d) = %d, want %d", c[0], c[1], got, c[2])
		}
	}
	info := "processor\t: 0\nphysical id\t: 0\ncore id\t\t: 0\n\nprocessor\t: 1\nphysical id\t: 0\ncore id\t\t: 1\n\n" +
		"processor\t: 2\nphysical id\t: 0\ncore id\t\t: 0\n\nprocessor\t: 3\nphysical id\t: 0\ncore id\t\t: 1\n"
	if countCores(info) != 2 || countCores("processor : 0\n") != 0 {
		t.Error("countCores")
	}
	dir := t.TempDir()
	t.Setenv("DIXIE_WHISPER", dir)
	if filepath.Dir(Binary()) != dir {
		t.Fatal(Binary())
	}
}

func TestArgs(t *testing.T) {
	tr := New(Options{Binary: "w", Model: "/m/ggml-small.bin", Threads: 3})
	a := strings.Join(tr.Args("/tmp/o"), " ")
	for _, want := range []string{"-m /m/ggml-small.bin", "-f -", "-t 3", "-l auto", "-bs 5", "-oj -of /tmp/o",
		"--vad -vm /m/" + vadModelFile, "-vsd 2000", "-vp 400"} {
		if !strings.Contains(a, want) {
			t.Errorf("args %q lack %q", a, want)
		}
	}
	tr = New(Options{Binary: "w", Model: "/m/ggml-small.bin", VADModel: "off"})
	if strings.Contains(strings.Join(tr.Args("o"), " "), "--vad") {
		t.Error("vad off")
	}
}

// fakeBinary writes a whisper-cli stand-in: it checks it got a WAV on stdin, reports progress on stderr and
// writes canned JSON to the -of path. With FAKE_FAIL set it exits 3 after an error message.
func fakeBinary(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fake")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "out.json"), []byte(sampleJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
out=""
while [ $# -gt 0 ]; do [ "$1" = "-of" ] && out="$2"; shift; done
head -c 4 | grep -q RIFF || { echo "not a wav" >&2; exit 2; }
cat >/dev/null
[ -n "$FAKE_FAIL" ] && { echo "error: failed to load model" >&2; exit 3; }
[ -n "$FAKE_SLEEP" ] && exec sleep "$FAKE_SLEEP"
echo "whisper_print_progress_callback: progress =  50%" >&2
echo "whisper_print_progress_callback: progress = 100%" >&2
echo "[00:00:00.000 --> 00:00:04.200]   Houston"
cp "` + filepath.Join(dir, "out.json") + `" "$out.json"
`
	bin := filepath.Join(dir, "whisper-cli")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"ggml-small.bin", vadModelFile} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

func loud(seconds float64) []byte {
	n := int(seconds * SampleRate)
	s := make([]int16, n)
	for i := range s {
		s[i] = int16(3000 * math.Sin(2*math.Pi*440*float64(i)/SampleRate))
	}
	return pcmOf(s...)
}

func TestTranscribePCMFake(t *testing.T) {
	bin := fakeBinary(t)
	var progress []int
	tr := New(Options{Binary: bin, Model: filepath.Join(filepath.Dir(bin), "ggml-small.bin"),
		Progress: func(p int) { progress = append(progress, p) }})
	segs, err := tr.TranscribePCM(context.Background(), loud(1))
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 2 || segs[0].Text != "Houston, we've had a problem." || segs[1].Start != 62.5 {
		t.Fatalf("%+v", segs)
	}
	if len(progress) != 2 || progress[1] != 100 {
		t.Fatalf("progress %v", progress)
	}
	// near-silence never reaches the binary
	segs, err = New(Options{Binary: "/nonexistent", Model: "m"}).TranscribePCM(context.Background(), make([]byte, 32000))
	if err != nil || segs != nil {
		t.Fatalf("%v %v", segs, err)
	}
}

func TestTranscribePCMFakeErrors(t *testing.T) {
	bin := fakeBinary(t)
	tr := New(Options{Binary: bin, Model: filepath.Join(filepath.Dir(bin), "ggml-small.bin")})
	t.Setenv("FAKE_FAIL", "1")
	_, err := tr.TranscribePCM(context.Background(), loud(0.5))
	if err == nil || !strings.Contains(err.Error(), "failed to load model") {
		t.Fatalf("want stderr in error, got %v", err)
	}
	t.Setenv("FAKE_FAIL", "")
	t.Setenv("FAKE_SLEEP", "5")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = tr.TranscribePCM(ctx, loud(0.5))
	if err != context.DeadlineExceeded || time.Since(start) > 3*time.Second {
		t.Fatalf("cancel: %v after %v", err, time.Since(start))
	}
}

func TestCheck(t *testing.T) {
	err := New(Options{Binary: "/nonexistent/whisper-cli", Model: "/nonexistent/ggml-small.bin"}).Check()
	if err == nil || !strings.Contains(err.Error(), "whisper-cli") || !strings.Contains(err.Error(), "VAD model") {
		t.Fatal(err)
	}
}

// TestRealBinary runs the installed whisper-cli on a generated tone plus silence; it skips without the
// binary, model or ffmpeg (CI has none of them).
func TestRealBinary(t *testing.T) {
	tr := New(Options{})
	if err := tr.Check(); err != nil {
		t.Skip(err)
	}
	if testing.Short() {
		t.Skip("short")
	}
	pcm := append(make([]byte, 2*SampleRate), loud(2)...)
	segs, err := tr.TranscribePCM(context.Background(), pcm)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range segs { // a pure tone may yield nothing or a filler line; timestamps must be sane
		if s.Start < 0 || s.End < s.Start || s.Start > 4.5 {
			t.Errorf("segment %+v", s)
		}
	}
	if _, err := exec.LookPath("ffmpeg"); err == nil || os.Getenv("DIXIE_FFMPEG") != "" {
		wav := filepath.Join(t.TempDir(), "a.wav")
		if err := os.WriteFile(wav, WAV(pcm), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := PCM16k(context.Background(), wav, 1)
		if err != nil || len(got) != 2*SampleRate {
			t.Fatalf("PCM16k: %d bytes, %v", len(got), err)
		}
	}
}

// The GPU build is used when internal/gpu finds a device; when it fails, the CPU build transcribes the file and
// the failure is recorded (and shown by Device).
func TestTranscribeGPUFallback(t *testing.T) {
	bin := fakeBinary(t)
	dir := filepath.Dir(bin)
	lister := filepath.Join(dir, "llama-server-vulkan")
	os.WriteFile(lister, []byte("#!/bin/sh\nprintf 'Available devices:\\n  Vulkan0: NVIDIA GeForce RTX 4050 Laptop GPU (6141 MiB, 5821 MiB free)\\n'\n"), 0o755)
	gpuBin := filepath.Join(dir, "whisper-cli-vulkan")
	// records that it ran with -dev 0, then fails as a broken driver would
	os.WriteFile(gpuBin, []byte("#!/bin/sh\necho \"$@\" > "+filepath.Join(dir, "gpu-args")+"\ncat >/dev/null\necho 'ggml_vulkan: device lost' >&2\nexit 1\n"), 0o755)
	t.Setenv("DIXIE_GPU", "")
	t.Setenv("DIXIE_LLAMA_SERVER_GPU", lister)
	t.Setenv("DIXIE_WHISPER_GPU", gpuBin)
	gpu.Reset()
	t.Cleanup(gpu.Reset)
	if d := Device(); !strings.HasPrefix(d, "GPU: Vulkan, NVIDIA GeForce RTX 4050") {
		t.Fatal(d)
	}
	tr := New(Options{Binary: bin, GPUBinary: gpuBin, Model: filepath.Join(dir, "ggml-small.bin")})
	segs, err := tr.TranscribePCM(context.Background(), loud(1))
	if err != nil || len(segs) != 2 {
		t.Fatalf("fallback: %v %+v", err, segs)
	}
	if a, _ := os.ReadFile(filepath.Join(dir, "gpu-args")); !strings.Contains(string(a), "-dev 0") {
		t.Fatalf("GPU build not tried with -dev 0: %q", a)
	}
	if d := Device(); !strings.Contains(d, "CPU: the GPU build failed") || !strings.Contains(d, "device lost") {
		t.Fatal(d)
	}
	// the next file goes straight to the CPU build
	os.Remove(filepath.Join(dir, "gpu-args"))
	if _, err := tr.TranscribePCM(context.Background(), loud(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "gpu-args")); err == nil {
		t.Fatal("GPU build run again after it failed")
	}
	// a caller that names Binary only never gets the GPU build
	gpu.Reset()
	if b, _ := New(Options{Binary: bin}).gpuRun(); b != "" {
		t.Fatal("explicit Binary got the GPU build", b)
	}
}
