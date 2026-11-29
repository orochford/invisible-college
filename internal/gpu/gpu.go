// Package gpu decides whether the local models (internal/localmodels: llama-server; internal/asr: whisper-cli)
// run on a GPU. The packaged Windows app ships two builds of each helper: the CPU one (llama-server.exe,
// whisper-cli.exe) and a Vulkan one (llama-server-vulkan.exe, whisper-cli-vulkan.exe), which runs on NVIDIA,
// AMD and Intel GPUs and needs only the driver's vulkan-1.dll. On macOS the one build uses Metal by itself.
//
// Detection runs the Vulkan llama-server with --list-devices once per process (short timeout) and parses the
// devices it prints. No Vulkan build, no device, a probe that fails or times out, or DIXIE_GPU=off: the CPU
// builds. A GPU build that then fails to start or crashes is reported with Failed, and the callers fall back
// to the CPU build for the rest of the process; Status says so (the System > Models page shows it).
package gpu

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"dixie/internal/paths"
)

// Device is one GPU as llama.cpp lists it ("Vulkan0: NVIDIA GeForce RTX 4050 Laptop GPU (6141 MiB, 5821 MiB free)").
type Device struct {
	Name        string // ggml's device name: "Vulkan0"
	Description string // "NVIDIA GeForce RTX 4050 Laptop GPU"
	TotalMiB    int
	FreeMiB     int
	Index       int  // position in the list: whisper-cli's -dev
	Forced      bool // DIXIE_GPU=force with no device listed: Vulkan0 assumed, memory unknown
}

// Probe is the outcome of detection.
type Probe struct {
	Backend string  // "Vulkan", "Metal" or "CPU"
	Device  *Device // the chosen GPU (most free memory), nil for CPU and Metal
	Devices []Device
	Binary  string // the GPU llama-server that was probed ("" when none was found)
	Reason  string // why CPU: "DIXIE_GPU=off", "no GPU build installed", "no Vulkan device found", ...
}

// GPU reports whether a separate GPU build is to be used.
func (p Probe) GPU() bool { return p.Device != nil }

// Force is DIXIE_GPU=force: use the GPU builds even when --list-devices shows no device (Vulkan0 is assumed;
// for a driver the probe misjudges, and for testing the fallback on a machine without a GPU).
func Force() bool { return strings.EqualFold(strings.TrimSpace(os.Getenv("DIXIE_GPU")), "force") }

// Off is DIXIE_GPU set to off, 0, false, no or cpu.
func Off() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("DIXIE_GPU"))) {
	case "off", "0", "false", "no", "cpu":
		return true
	}
	return false
}

// LlamaBinary is the Vulkan llama-server: $DIXIE_LLAMA_SERVER_GPU (a file or a folder holding it), else
// llama-server-vulkan beside the executable, in Resources, in bin/ or on PATH. "" when there is none.
func LlamaBinary() string { return find("llama-server-vulkan", "DIXIE_LLAMA_SERVER_GPU") }

// WhisperBinary is the Vulkan whisper-cli ($DIXIE_WHISPER_GPU, else whisper-cli-vulkan as above), or "".
func WhisperBinary() string { return find("whisper-cli-vulkan", "DIXIE_WHISPER_GPU") }

func find(name, env string) string {
	if os.Getenv(env) != "" {
		p := paths.Helper(name, env)
		if _, err := os.Stat(p); err == nil {
			return p
		}
		return ""
	}
	p, _ := paths.FindHelper(name)
	return p
}

// ProbeTimeout bounds one --list-devices run (Vulkan start-up enumerates every ICD; a broken driver can hang).
var ProbeTimeout = 20 * time.Second

var (
	mu       sync.Mutex
	cached   *Probe
	failures = map[string]string{} // what -> why the GPU build failed ("llama-server", "whisper-cli")
)

// Detect returns the cached probe, probing on first use.
func Detect() Probe {
	mu.Lock()
	defer mu.Unlock()
	if cached == nil {
		p := detect(context.Background(), LlamaBinary())
		cached = &p
		if p.GPU() {
			log.Printf("gpu: using %s %s (%s): %d MiB free of %d", p.Backend, p.Device.Name, p.Device.Description,
				p.Device.FreeMiB, p.Device.TotalMiB)
		} else {
			log.Printf("gpu: local models run on the %s (%s)", p.Backend, p.Reason)
		}
	}
	return *cached
}

// Reset forgets the probe, the device list and the failures (tests; a later Detect probes again).
func Reset() {
	mu.Lock()
	defer mu.Unlock()
	cached = nil
	failures = map[string]string{}
	listMu.Lock()
	listed, listedAt = nil, time.Time{}
	listMu.Unlock()
}

var (
	listMu   sync.Mutex
	listed   []Device
	listedAt time.Time
)

// Devices is the GPU build's devices with their free memory now: re-listed at most every 30 s (free memory
// moves as other programs take and release it), the probe's list when a re-listing fails. Nil when the GPU
// build is not used (Detect says why); the forced device alone under DIXIE_GPU=force.
func Devices(ctx context.Context) []Device {
	p := Detect()
	if !p.GPU() {
		return nil
	}
	if p.Device.Forced {
		return []Device{*p.Device}
	}
	listMu.Lock()
	defer listMu.Unlock()
	if listed != nil && time.Since(listedAt) < 30*time.Second {
		return append([]Device(nil), listed...)
	}
	devs, _, err := ListDevices(ctx, p.Binary)
	if err != nil || len(devs) == 0 {
		devs = p.Devices
	}
	listed, listedAt = devs, time.Now()
	return append([]Device(nil), devs...)
}

func detect(ctx context.Context, bin string) Probe {
	if runtime.GOOS == "darwin" {
		// one build, Metal on by default (scripts/build_llama.sh); nothing to choose
		if Off() {
			return Probe{Backend: "CPU", Reason: "DIXIE_GPU=off"}
		}
		return Probe{Backend: "Metal", Reason: "the macOS build uses Metal by itself"}
	}
	if Off() {
		return Probe{Backend: "CPU", Binary: bin, Reason: "DIXIE_GPU=off"}
	}
	if bin == "" {
		return Probe{Backend: "CPU", Reason: "no GPU build installed (llama-server-vulkan)"}
	}
	if why := noLoader(); why != "" && !Force() {
		return Probe{Backend: "CPU", Binary: bin, Reason: why}
	}
	devs, out, err := ListDevices(ctx, bin)
	if Force() && (err != nil || len(devs) == 0) {
		d := Device{Name: "Vulkan0", Description: "forced by DIXIE_GPU=force, not detected", Forced: true}
		return Probe{Backend: "Vulkan", Device: &d, Binary: bin}
	}
	if err != nil {
		return Probe{Backend: "CPU", Binary: bin, Reason: "GPU check failed: " + err.Error() + " " + tail(out, 200)}
	}
	if len(devs) == 0 {
		return Probe{Backend: "CPU", Binary: bin, Reason: "no Vulkan device found"}
	}
	best := Best(devs)
	return Probe{Backend: "Vulkan", Device: &best, Devices: devs, Binary: bin}
}

// ListDevices runs bin --list-devices and parses its output.
func ListDevices(ctx context.Context, bin string) ([]Device, string, error) {
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--list-devices")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 2 * time.Second
	hideWindow(cmd)
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, out.String(), fmt.Errorf("%s --list-devices timed out after %v", bin, ProbeTimeout)
	}
	if err != nil {
		return nil, out.String(), fmt.Errorf("%s --list-devices: %v", bin, err)
	}
	return ParseDevices(out.String()), out.String(), nil
}

var deviceRE = regexp.MustCompile(`^\s+([A-Za-z]+\d*): (.*) \((\d+) MiB, (\d+) MiB free\)\s*$`)

// software rasterisers that answer as Vulkan devices: slower than the CPU build
var softwareRE = regexp.MustCompile(`(?i)llvmpipe|lavapipe|swiftshader|software|microsoft basic render`)

// ParseDevices reads llama.cpp's "Available devices:" list (GPUs only; "(none)" when there are none).
func ParseDevices(out string) []Device {
	var devs []Device
	in, n := false, 0
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "Available devices:") {
			in = true
			continue
		}
		if !in {
			continue
		}
		m := deviceRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		total, _ := strconv.Atoi(m[3])
		free, _ := strconv.Atoi(m[4])
		idx := n
		n++
		if softwareRE.MatchString(m[2]) {
			continue
		}
		devs = append(devs, Device{Name: m[1], Description: m[2], TotalMiB: total, FreeMiB: free, Index: idx})
	}
	return devs
}

// Best is a discrete card before an integrated one (whose "memory" is shared system RAM), then the most free
// memory, then the first listed.
func Best(devs []Device) Device {
	s := append([]Device(nil), devs...)
	sort.SliceStable(s, func(i, j int) bool {
		if a, b := Integrated(s[i].Description), Integrated(s[j].Description); a != b {
			return b
		}
		return s[i].FreeMiB > s[j].FreeMiB
	})
	return s[0]
}

var integratedRE = regexp.MustCompile(`(?i)intel.*\b(uhd|iris|hd graphics)|intel.*arc\S* graphics|^amd radeon(\(tm\))? graphics|radeon(\(tm\))? \d{3}m\b|vega \d+ graphics`)

// Integrated guesses from the name whether a GPU is built into the CPU (Intel UHD/Iris/Arc Graphics, AMD
// Radeon Graphics APUs).
func Integrated(desc string) bool { return integratedRE.MatchString(strings.TrimSpace(desc)) }

// Failed records that the GPU build of what ("llama-server", "whisper-cli") failed, and logs it.
func Failed(what string, err error) {
	mu.Lock()
	defer mu.Unlock()
	msg := tail(err.Error(), 300)
	failures[what] = msg
	log.Printf("gpu: WARNING: the GPU build of %s failed, falling back to the CPU: %s", what, msg)
}

// Failure is why the GPU build of what failed in this process ("" if it has not).
func Failure(what string) string {
	mu.Lock()
	defer mu.Unlock()
	return failures[what]
}

// Use reports whether what should run on the GPU build now: a device was found and it has not failed.
func Use(what string) (Probe, bool) {
	p := Detect()
	return p, p.GPU() && Failure(what) == ""
}

// Status describes where what runs, for the Models page and `dixie models status`:
// "GPU: Vulkan0, NVIDIA GeForce RTX 4050 Laptop GPU (5821 of 6141 MiB free)", "CPU (no Vulkan device found)",
// "CPU: the GPU build failed (...)", "GPU: Metal".
func Status(what string) string {
	p := Detect()
	switch {
	case p.Backend == "Metal":
		return "GPU: Metal (macOS build)"
	case !p.GPU():
		return "CPU (" + p.Reason + ")"
	}
	if f := Failure(what); f != "" {
		return "CPU: the GPU build failed and was set aside for this run (" + f + ")"
	}
	d := p.Device
	if d.Forced {
		return "GPU: Vulkan0 (" + d.Description + ")"
	}
	return fmt.Sprintf("GPU: Vulkan, %s (%s, %d of %d MiB free)", d.Description, d.Name, d.FreeMiB, d.TotalMiB)
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) > n {
		s = "..." + s[len(s)-n:]
	}
	return s
}
