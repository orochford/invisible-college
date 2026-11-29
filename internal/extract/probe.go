package extract

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// FFmpeg is the ffmpeg (or ffprobe) binary: $DIXIE_FFMPEG, else ~/.local/share/dixie/bin/ffmpeg, else ffmpeg or
// ffprobe on PATH. The packaged app
// sets DIXIE_FFMPEG to its bundled binary.
func FFmpeg() (string, error) {
	if p := os.Getenv("DIXIE_FFMPEG"); p != "" {
		if _, err := os.Stat(p); err != nil {
			return "", err
		}
		return p, nil
	}
	if home, err := os.UserHomeDir(); err == nil { // next to whisper-cli (scripts/build_whisper.sh)
		p := home + "/.local/share/dixie/bin/ffmpeg"
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", errors.New("ffmpeg not found: set DIXIE_FFMPEG or put ffmpeg on PATH")
}

var (
	durationRE = regexp.MustCompile(`Duration: (\d+):(\d+):(\d+(?:\.\d+)?)`)
	videoRE    = regexp.MustCompile(`Stream #\S+: Video: (\w+)[^\n]*?(\d{2,5})x(\d{2,5})`)
	fpsRE      = regexp.MustCompile(`([\d.]+) fps`)
	audioRE    = regexp.MustCompile(`Stream #\S+: Audio: (\w+)`)
	probeTags  = []string{"creation_time", "title", "encoder", "comment", "artist", "date", "location",
		"com.apple.quicktime.location.ISO6709"}
	probeTagRE = map[string]*regexp.Regexp{}
)

func init() {
	for _, t := range probeTags {
		probeTagRE[t] = regexp.MustCompile(`(?mi)^\s+` + regexp.QuoteMeta(t) + `\s*:\s*(.+)$`)
	}
}

// Probe reads duration, streams and container tags from ffmpeg's banner (media.probe): duration (seconds,
// float), video_codec, width, height, fps, audio_codec and the creation_time, title, encoder, comment, artist,
// date, location and iso6709 tags. A file ffmpeg cannot read gives an empty map, as in Python.
func Probe(ctx context.Context, path string) (map[string]any, error) {
	bin, err := FFmpeg()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, bin, "-hide_banner", "-i", path)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	_ = cmd.Run() // ffmpeg exits 1 without an output file; the banner is what we want
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return ParseProbe(stderr.String()), nil
}

// ParseProbe parses an ffmpeg -i banner.
func ParseProbe(banner string) map[string]any {
	err := strings.ReplaceAll(strings.ReplaceAll(banner, "\r\n", "\n"), "\r", "\n") // text=True: universal newlines
	info := map[string]any{}
	if m := durationRE.FindStringSubmatch(err); m != nil {
		h, _ := strconv.Atoi(m[1])
		mi, _ := strconv.Atoi(m[2])
		s, _ := strconv.ParseFloat(m[3], 64)
		info["duration"] = float64(h*3600+mi*60) + s
	}
	if m := videoRE.FindStringSubmatch(err); m != nil {
		w, _ := strconv.Atoi(m[2])
		h, _ := strconv.Atoi(m[3])
		info["video_codec"], info["width"], info["height"] = m[1], w, h
	}
	if m := fpsRE.FindStringSubmatch(err); m != nil {
		if f, e := strconv.ParseFloat(m[1], 64); e == nil {
			info["fps"] = f
		}
	}
	if m := audioRE.FindStringSubmatch(err); m != nil {
		info["audio_codec"] = m[1]
	}
	for _, t := range probeTags {
		if m := probeTagRE[t].FindStringSubmatch(err); m != nil {
			key := strings.ToLower(t[strings.LastIndex(t, ".")+1:])
			info[key] = pyStrip(m[1])
		}
	}
	return info
}
