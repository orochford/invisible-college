package extract

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPyFloat(t *testing.T) {
	a, b := 0.1, 0.2
	if got := pyFloat(a + b); got != "0.30000000000000004" {
		t.Errorf("pyFloat(0.1+0.2) = %q", got)
	}
	for in, want := range map[float64]string{1.5: "1.5", 1e16: "1e+16", 1e15: "1000000000000000.0",
		1e-7: "1e-07", 0.0001: "0.0001", -2.5e-5: "-2.5e-05", 3: "3.0", 123456789012345678: "1.2345678901234568e+17"} {
		if got := pyFloat(in); got != want {
			t.Errorf("pyFloat(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestDecodeUTF8LikePython(t *testing.T) {
	// b"a\xe2\x82b\xffc\xf0\x9f\x98".decode("utf-8", "replace") == "a�b�c�"
	if got := decodeUTF8([]byte("a\xe2\x82b\xffc\xf0\x9f\x98")); got != "a�b�c�" {
		t.Errorf("got %q", got)
	}
	if got := decodeUTF8([]byte("\xed\xa0\x80")); got != "���" { // a surrogate: three replacements
		t.Errorf("surrogate: got %q", got)
	}
}

func TestRatio(t *testing.T) {
	a := strings.Fields("the quick brown fox jumps over the lazy dog")
	b := strings.Fields("the quick brown cat jumps over the lazy dog")
	if r := Ratio(a, b); r < 0.88 || r > 0.89 { // difflib: 2*8/18
		t.Errorf("ratio %v", r)
	}
	if Ratio(nil, nil) != 1 || Ratio(a, a) != 1 || Ratio(a, nil) != 0 {
		t.Error("ratio edge cases")
	}
}

const banner = `Input #0, mov,mp4,m4a,3gp,3g2,mj2, from 'clip.mp4':
  Metadata:
    major_brand     : isom
    creation_time   : 2021-07-04T18:22:01.000000Z
    title           : Gimbal
    encoder         : Lavf58.29.100
    com.apple.quicktime.location.ISO6709: +36.1234-115.5678/
  Duration: 00:01:02.53, start: 0.000000, bitrate: 1205 kb/s
  Stream #0:0[0x1](und): Video: h264 (High) (avc1 / 0x31637661), yuv420p(progressive), 1280x720 [SAR 1:1 DAR 16:9], 1072 kb/s, 29.97 fps, 29.97 tbr, 30k tbn (default)
  Stream #0:1[0x2](und): Audio: aac (LC) (mp4a / 0x6134706D), 48000 Hz, stereo, fltp, 128 kb/s (default)
At least one output file must be specified
`

func TestParseProbe(t *testing.T) {
	got := ParseProbe(strings.ReplaceAll(banner, "\n", "\r\n"))
	want := map[string]any{"duration": 62.53, "video_codec": "h264", "width": 1280, "height": 720, "fps": 29.97,
		"audio_codec": "aac", "creation_time": "2021-07-04T18:22:01.000000Z", "title": "Gimbal",
		"encoder": "Lavf58.29.100", "iso6709": "+36.1234-115.5678/"}
	for k, v := range want {
		if g, ok := got[k]; !ok || (g != v && !(k == "duration" && g.(float64)-62.53 < 1e-9)) {
			t.Errorf("%s: got %v, want %v", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("extra keys: %v", got)
	}
}

func TestFFmpegFromEnv(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "ffprobe")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DIXIE_FFMPEG", exe)
	if p, err := FFmpeg(); err != nil || p != exe {
		t.Errorf("FFmpeg() = %q, %v", p, err)
	}
	t.Setenv("DIXIE_FFMPEG", exe+".missing")
	if _, err := FFmpeg(); err == nil {
		t.Error("a missing DIXIE_FFMPEG should be an error")
	}
}

func TestReadAnyDispatch(t *testing.T) {
	ctx := context.Background()
	if _, err := ReadAny(ctx, "old.doc", Readers{}); err == nil || !strings.Contains(err.Error(), "save it as .docx first") {
		t.Errorf("legacy office: %v", err)
	}
	for _, p := range []string{"a.pdf", "b.JPG", "c.mp4", "d.mp3"} {
		if _, err := ReadAny(ctx, p, Readers{}); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: %v", p, err)
		}
	}
	called := ""
	rd := Readers{Image: func(_ context.Context, p string) (*Source, error) { called = p; return &Source{Kind: "image"}, nil }}
	if s, err := ReadAny(ctx, "x.png", rd); err != nil || s.Kind != "image" || called != "x.png" {
		t.Errorf("image hook: %v %v", s, err)
	}
	s, err := ReadAny(ctx, "testdata/sample.pptx", Readers{})
	if err != nil || s.Kind != "pptx" || len(s.Pages) != 4 {
		t.Fatalf("pptx: %+v %v", s, err)
	}
}

func TestReadWebMockedFetch(t *testing.T) {
	page := `<html><head><meta charset="iso-8859-1"><title>Caf` + "\xe9" + ` report</title>
<meta name="author" content="R. Porter"><meta property="article:published_time" content="2024-02-03"></head>
<body><nav><a href="/">Home</a></nav><article><h1>Caf` + "\xe9" + ` report</h1>` +
		strings.Repeat("<p>Lights were seen over the caf\xe9 for several minutes by many witnesses who wrote it down.</p>", 6) +
		`</article><footer>Footer links</footer></body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/story" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=iso-8859-1")
		_, _ = w.Write([]byte(page))
	}))
	defer srv.Close()
	src, err := ReadWeb(context.Background(), srv.URL+"/story")
	if err != nil {
		t.Fatal(err)
	}
	if src.Kind != "web" || src.Title != "Café report" || src.Author != "R Porter" || src.Published != "2024-02-03" {
		t.Errorf("metadata: %+v", src)
	}
	if !strings.Contains(src.Pages[0].Text, "over the café for several minutes") || strings.Contains(src.Pages[0].Text, "Footer") {
		t.Errorf("text: %q", src.Pages[0].Text)
	}
	if strings.Count(src.Pages[0].Text, "\n") < 1 {
		t.Errorf("paragraphs should be on their own lines: %q", src.Pages[0].Text)
	}
	if _, err := ReadWeb(context.Background(), srv.URL+"/missing"); err == nil {
		t.Error("a 404 should not read")
	}
}

func TestSHA256File(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	_ = os.WriteFile(p, []byte("abc"), 0o644)
	if h, _ := SHA256File(p); h != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Errorf("sha256 %s", h)
	}
}
