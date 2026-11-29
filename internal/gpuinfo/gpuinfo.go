// Package gpuinfo says which GPU this computer has, for display and for how many layers of a local model to
// put on it: NVIDIA cards through nvidia-smi (Windows and Linux), Apple Silicon (Metal) on macOS, else "CPU".
// Nothing here needs a GPU build of llama-server; localmodels decides what to offload with the answer.
package gpuinfo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GPU is one graphics device.
type GPU struct {
	Vendor  string `json:"vendor"`  // nvidia | apple | ""
	Name    string `json:"name"`    // "NVIDIA GeForce RTX 3060 Laptop GPU", "Apple M2"
	TotalMB int    `json:"total_mb"` // dedicated memory (Apple: the unified memory)
	FreeMB  int    `json:"free_mb"`  // free right now (Apple: an estimate, two thirds of the total)
	Driver  string `json:"driver,omitempty"`
	API     string `json:"api"` // CUDA | Metal | CPU: what a matching llama-server build would use
}

// Info is what was found.
type Info struct {
	GPUs []GPU  `json:"gpus"`
	Note string `json:"note,omitempty"` // why nothing was found, when that is known
}

// Summary is one line: "NVIDIA GeForce RTX 4050 Laptop GPU, 6 GB (5.2 GB free)", or "CPU only".
func (i Info) Summary() string {
	if len(i.GPUs) == 0 {
		return "CPU only"
	}
	var parts []string
	for _, g := range i.GPUs {
		s := g.Name
		if g.TotalMB > 0 {
			s += ", " + gb(g.TotalMB)
			if g.FreeMB > 0 && g.Vendor == "nvidia" {
				s += " (" + gb(g.FreeMB) + " free)"
			}
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

// Best is the GPU with the most free memory (ok=false: none).
func (i Info) Best() (GPU, bool) {
	var best GPU
	for _, g := range i.GPUs {
		if g.FreeMB > best.FreeMB {
			best = g
		}
	}
	return best, len(i.GPUs) > 0
}

func gb(mb int) string {
	return strconv.FormatFloat(float64(mb)/1024, 'f', 1, 64) + " GB"
}

var (
	mu     sync.Mutex
	cached Info
	at     time.Time
)

// Detect returns what was found, re-checked at most every 30 s (free memory changes).
func Detect(ctx context.Context) Info {
	mu.Lock()
	defer mu.Unlock()
	if !at.IsZero() && time.Since(at) < 30*time.Second {
		return cached
	}
	cached, at = detect(ctx), time.Now()
	return cached
}

// Runner runs a command and returns its stdout (tests replace it).
var Runner = func(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	hideWindow(cmd)
	b, err := cmd.Output()
	return string(b), err
}

// GOOS is runtime.GOOS (tests replace it).
var GOOS = runtime.GOOS

func detect(ctx context.Context) Info {
	if GOOS == "darwin" {
		return apple(ctx)
	}
	smi := nvidiaSMI()
	if smi == "" {
		return Info{Note: "no NVIDIA driver (nvidia-smi) found"}
	}
	out, err := Runner(ctx, smi, "--query-gpu=name,memory.total,memory.free,driver_version", "--format=csv,noheader,nounits")
	if err != nil {
		return Info{Note: "nvidia-smi failed: " + err.Error()}
	}
	return Info{GPUs: ParseNvidiaSMI(out)}
}

// nvidiaSMI finds nvidia-smi: on PATH, or where the Windows driver puts it.
func nvidiaSMI() string {
	if p, err := exec.LookPath("nvidia-smi"); err == nil {
		return p
	}
	if GOOS == "windows" {
		for _, d := range []string{os.Getenv("SystemRoot") + `\System32`, os.Getenv("ProgramFiles") + `\NVIDIA Corporation\NVSMI`} {
			p := filepath.Join(d, "nvidia-smi.exe")
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	return ""
}

// ParseNvidiaSMI reads `nvidia-smi --query-gpu=name,memory.total,memory.free,driver_version --format=csv,noheader,nounits`.
func ParseNvidiaSMI(out string) []GPU {
	var gs []GPU
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r", ""), "\n") {
		f := strings.Split(line, ",")
		if len(f) < 3 {
			continue
		}
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		total, _ := strconv.Atoi(f[1])
		free, _ := strconv.Atoi(f[2])
		g := GPU{Vendor: "nvidia", Name: f[0], TotalMB: total, FreeMB: free, API: "CUDA"}
		if len(f) > 3 {
			g.Driver = f[3]
		}
		gs = append(gs, g)
	}
	return gs
}

func apple(ctx context.Context) Info {
	if runtime.GOARCH != "arm64" {
		return Info{Note: "Intel Mac: no Metal offload in llama.cpp builds for this machine"}
	}
	brand, _ := Runner(ctx, "sysctl", "-n", "machdep.cpu.brand_string")
	mem, _ := Runner(ctx, "sysctl", "-n", "hw.memsize")
	return Info{GPUs: []GPU{ParseApple(brand, mem)}}
}

// ParseApple builds the Apple Silicon GPU from sysctl's brand string and memory size: Metal can use about two
// thirds of the unified memory (macOS's default limit for the GPU on machines up to 36 GB).
func ParseApple(brand, memsize string) GPU {
	n, _ := strconv.ParseInt(strings.TrimSpace(memsize), 10, 64)
	total := int(n >> 20)
	name := strings.TrimSpace(brand)
	if name == "" {
		name = "Apple Silicon"
	}
	return GPU{Vendor: "apple", Name: name + " (Metal)", TotalMB: total, FreeMB: total * 2 / 3, API: "Metal"}
}
