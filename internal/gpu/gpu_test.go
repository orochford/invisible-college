package gpu

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// llama-server b12427 --list-devices on a laptop with an Intel iGPU and an RTX card, with Windows line ends
const listing = "load_backend: loaded Vulkan backend\r\nAvailable devices:\r\n" +
	"  Vulkan0: Intel(R) UHD Graphics 770 (16217 MiB, 15800 MiB free)\r\n" +
	"  Vulkan1: NVIDIA GeForce RTX 3060 Laptop GPU (6144 MiB, 5900 MiB free)\r\n"

func TestParseDevices(t *testing.T) {
	d := ParseDevices(listing)
	if len(d) != 2 || d[1].Name != "Vulkan1" || d[1].Description != "NVIDIA GeForce RTX 3060 Laptop GPU" ||
		d[1].TotalMiB != 6144 || d[1].FreeMiB != 5900 || d[1].Index != 1 {
		t.Fatalf("%+v", d)
	}
	if b := Best(d); b.Name != "Vulkan1" { // the RTX, though the iGPU reports more (shared) memory
		t.Fatalf("best %+v", b)
	}
	for desc, want := range map[string]bool{"Intel(R) UHD Graphics 770": true, "Intel(R) Iris(R) Xe Graphics": true,
		"Intel(R) Arc(TM) Graphics": true, "Intel(R) Arc(TM) A770 Graphics": false, "AMD Radeon(TM) Graphics": true,
		"AMD Radeon 780M": true, "AMD Radeon RX 7600": false, "NVIDIA GeForce RTX 4050 Laptop GPU": false} {
		if Integrated(desc) != want {
			t.Errorf("Integrated(%q) = %v", desc, !want)
		}
	}
	if b := Best([]Device{{Name: "Vulkan0", FreeMiB: 4000}, {Name: "Vulkan1", FreeMiB: 8000}}); b.Name != "Vulkan1" {
		t.Fatalf("most free: %+v", b)
	}
	if d := ParseDevices("Available devices:\n  (none)\n"); len(d) != 0 {
		t.Fatalf("none: %+v", d)
	}
	// llvmpipe is skipped, but the next device keeps its index (whisper-cli's -dev counts it)
	d = ParseDevices("Available devices:\n  Vulkan0: llvmpipe (LLVM 15.0.7, 256 bits) (32000 MiB, 32000 MiB free)\n" +
		"  Vulkan1: AMD Radeon RX 6600 (8176 MiB, 8000 MiB free)\n")
	if len(d) != 1 || d[0].Name != "Vulkan1" || d[0].Index != 1 {
		t.Fatalf("llvmpipe: %+v", d)
	}
	if d := ParseDevices("  Vulkan0: no header (1 MiB, 1 MiB free)\n"); len(d) != 0 {
		t.Fatalf("no header: %+v", d)
	}
}

func TestOff(t *testing.T) {
	for v, want := range map[string]bool{"off": true, "OFF": true, "0": true, "cpu": true, "": false, "auto": false, "on": false} {
		t.Setenv("DIXIE_GPU", v)
		if Off() != want {
			t.Errorf("DIXIE_GPU=%q: Off()=%v", v, Off())
		}
	}
}

// fake writes a shell stand-in for llama-server-vulkan.
func fake(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fake")
	}
	p := filepath.Join(t.TempDir(), "llama-server-vulkan")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDetect(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("macOS: Metal, no probe")
	}
	t.Cleanup(Reset)
	t.Setenv("DIXIE_GPU", "")
	ctx := context.Background()

	bin := fake(t, `[ "$1" = --list-devices ] || exit 9; printf 'Available devices:\n  Vulkan0: NVIDIA GeForce RTX 4050 Laptop GPU (6141 MiB, 5821 MiB free)\n'`)
	p := detect(ctx, bin)
	if !p.GPU() || p.Backend != "Vulkan" || p.Device.Name != "Vulkan0" || p.Binary != bin {
		t.Fatalf("%+v", p)
	}
	// through the cache and the environment variable; a failure is recorded per helper
	Reset()
	t.Setenv("DIXIE_LLAMA_SERVER_GPU", bin)
	if pr, ok := Use("llama-server"); !ok || pr.Device.FreeMiB != 5821 {
		t.Fatalf("Use: %+v %v", pr, ok)
	}
	if s := Status("whisper-cli"); !strings.HasPrefix(s, "GPU: Vulkan, NVIDIA GeForce RTX 4050") {
		t.Fatal(s)
	}
	Failed("llama-server", os.ErrDeadlineExceeded)
	if _, ok := Use("llama-server"); ok {
		t.Fatal("still used after a failure")
	}
	if _, ok := Use("whisper-cli"); !ok {
		t.Fatal("a llama-server failure turned off whisper-cli")
	}
	if s := Status("llama-server"); !strings.HasPrefix(s, "CPU: the GPU build failed") {
		t.Fatal(s)
	}

	for _, c := range []struct{ body, want string }{
		{`printf 'Available devices:\n  (none)\n'`, "no Vulkan device found"},
		{`echo "vulkan-1.dll was not found" >&2; exit 53`, "GPU check failed"},
	} {
		if p := detect(ctx, fake(t, c.body)); p.GPU() || p.Backend != "CPU" || !strings.Contains(p.Reason, c.want) {
			t.Errorf("%s: %+v", c.body, p)
		}
	}
	if p := detect(ctx, ""); p.GPU() || !strings.Contains(p.Reason, "no GPU build installed") {
		t.Errorf("no binary: %+v", p)
	}
	t.Setenv("DIXIE_GPU", "off")
	if p := detect(ctx, bin); p.GPU() || p.Reason != "DIXIE_GPU=off" {
		t.Errorf("off: %+v", p)
	}
	// force: no device listed (or the probe failed), the GPU build all the same
	t.Setenv("DIXIE_GPU", "force")
	for _, body := range []string{`printf 'Available devices:\n  (none)\n'`, "exit 53"} {
		if p := detect(ctx, fake(t, body)); !p.GPU() || !p.Device.Forced || p.Device.Name != "Vulkan0" {
			t.Errorf("force, %s: %+v", body, p)
		}
	}
	if p := detect(ctx, ""); p.GPU() {
		t.Errorf("force without a GPU build: %+v", p)
	}
	t.Setenv("DIXIE_GPU", "")

	// a probe that hangs is cut off
	old := ProbeTimeout
	ProbeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { ProbeTimeout = old })
	start := time.Now()
	if p := detect(ctx, fake(t, "exec sleep 10")); p.GPU() || !strings.Contains(p.Reason, "timed out") || time.Since(start) > 5*time.Second {
		t.Errorf("hang: %+v after %v", p, time.Since(start))
	}
}
