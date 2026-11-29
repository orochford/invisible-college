package localmodels

// Where a chat model's layers go: all on the GPU, some, or none; and whether the embedding model still fits
// beside it. On a 6 GB card a 4B chat model and bge-m3 fit together; an 8B one leaves bge-m3 on the CPU.

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Plan is one start's placement.
type Plan struct {
	GPU         string `json:"gpu"`     // the device llama-server offloads to ("" = none: a CPU build, or no GPU)
	FreeMB      int    `json:"free_mb"` // its free memory when planned
	NeedMB      int    `json:"need_mb"` // the chat model: weights, KV cache and compute buffers
	ChatLayers  int    `json:"chat_layers"` // -1 = all, 0 = CPU only, n = the first n layers
	TotalLayers int    `json:"total_layers"`
	EmbedOnGPU  bool   `json:"embed_on_gpu"`
	Note        string `json:"note"`
}

const (
	gpuHeadroomMB = 300 // the desktop, the driver
	computeMB     = 350 // llama.cpp's compute buffers for one sequence
	// EmbedFootprintMB is bge-m3 (F16, 8192-token batches) on the GPU.
	EmbedFootprintMB = 1500
)

// PlanGPU decides the placement for a chat model needing weightsMB + kvMB over layers layers, on a device with
// freeMB free ("" device = no offload).
func PlanGPU(device string, freeMB, weightsMB, kvMB, layers int) Plan {
	need := weightsMB + kvMB + computeMB
	p := Plan{GPU: device, FreeMB: freeMB, NeedMB: need, TotalLayers: layers}
	if device == "" || freeMB <= 0 {
		p.GPU, p.Note = "", "everything on the CPU (no GPU this llama-server can use)"
		return p
	}
	avail := freeMB - gpuHeadroomMB
	switch {
	case need+EmbedFootprintMB <= avail:
		p.ChatLayers, p.EmbedOnGPU = -1, true
		p.Note = fmt.Sprintf("chat model and embeddings on %s (%s of %s free)", device, mb(need+EmbedFootprintMB), mb(freeMB))
	case need <= avail:
		p.ChatLayers = -1
		p.Note = fmt.Sprintf("chat model on %s (%s); embeddings on the CPU: not enough GPU memory for both (%s free)",
			device, mb(need), mb(freeMB))
	default:
		n := 0
		if layers > 0 && weightsMB+kvMB > 0 {
			per := float64(weightsMB+kvMB) / float64(layers)
			n = int(float64(avail-computeMB) / per)
		}
		n = max(0, min(n, layers-1))
		p.ChatLayers = n
		if n == 0 {
			p.Note = fmt.Sprintf("chat model on the CPU: it needs %s, %s has %s free", mb(need), device, mb(freeMB))
		} else {
			p.Note = fmt.Sprintf("%d of %d layers on %s, the rest on the CPU (the model needs %s, %s free); embeddings on the CPU",
				n, layers, device, mb(need), mb(freeMB))
		}
	}
	return p
}

func mb(n int) string { return strconv.FormatFloat(float64(n)/1024, 'f', 1, 64) + " GB" }

func nglFlag(layers int, gpu bool) string {
	switch {
	case !gpu:
		return ""
	case layers < 0:
		return "999"
	default:
		return strconv.Itoa(layers)
	}
}

// Device is a GPU llama-server can offload to.
type Device struct {
	ID      string `json:"id"` // CUDA0, Vulkan0, Metal
	Name    string `json:"name"`
	TotalMB int    `json:"total_mb"`
	FreeMB  int    `json:"free_mb"`
}

// Devices lists what the llama-server binary can offload to (`llama-server --list-devices`); none for a CPU
// build. A variable so tests (and a GPU-aware build, see docs/packaging.md) can replace it.
var Devices = BinaryDevices

var (
	devMu  sync.Mutex
	devAt  time.Time
	devBin string
	devs   []Device
)

// BinaryDevices runs llama-server --list-devices (cached for 30 s: free memory moves).
func BinaryDevices(ctx context.Context) []Device {
	devMu.Lock()
	defer devMu.Unlock()
	bin := Binary()
	if bin == devBin && time.Since(devAt) < 30*time.Second {
		return devs
	}
	devBin, devAt, devs = bin, time.Now(), nil
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--list-devices")
	setChildAttrs(cmd)
	out, _ := cmd.CombinedOutput()
	devs = ParseDevices(string(out))
	return devs
}

var deviceLine = regexp.MustCompile(`^\s*([A-Za-z]+\d*):\s*(.+?)\s*\((\d+) MiB,\s*(\d+) MiB free\)`)

// ParseDevices reads llama-server --list-devices: "  CUDA0: NVIDIA GeForce RTX 3060 (12287 MiB, 11203 MiB free)".
func ParseDevices(out string) []Device {
	var ds []Device
	for _, l := range strings.Split(strings.ReplaceAll(out, "\r", ""), "\n") {
		m := deviceLine.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		t, _ := strconv.Atoi(m[3])
		f, _ := strconv.Atoi(m[4])
		ds = append(ds, Device{ID: m[1], Name: m[2], TotalMB: t, FreeMB: f})
	}
	return ds
}

// Version is llama-server --version's first line ("version: 6871 (a1b2c3d)"), "" when it does not run.
func Version(ctx context.Context) string {
	bin := Binary()
	if v, ok := versions.Load(bin); ok {
		return v.(string)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--version")
	setChildAttrs(cmd)
	out, _ := cmd.CombinedOutput()
	v := ""
	for _, l := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "version:") {
			v = strings.TrimSpace(l)
			break
		}
	}
	versions.Store(bin, v)
	return v
}

var versions sync.Map // binary -> its version line

var infoCache sync.Map // path -> GGUFInfo

func cachedInfo(path string) (GGUFInfo, bool) {
	if v, ok := infoCache.Load(path); ok {
		return v.(GGUFInfo), true
	}
	in, err := ReadGGUFInfo(path)
	if err != nil {
		return GGUFInfo{}, false
	}
	infoCache.Store(path, in)
	return in, true
}

// PlanFor plans a start of library model m on this machine's best device. The embedding servers' memory is
// counted as free when they are on the GPU now (they move to the CPU if the plan says so).
func PlanFor(ctx context.Context, m ChatModel) Plan {
	var best Device
	for _, d := range Devices(ctx) {
		if d.FreeMB > best.FreeMB {
			best = d
		}
	}
	in, _ := cachedInfo(m.Path)
	layers := in.Layers
	kv := in.KVMB(max(m.Ctx, 2048))
	free := best.FreeMB
	for name := range Default.Running() {
		if md := Lookup(name); md != nil && md.Kind == "embed" && best.Name != "" {
			if s := Default.Server(md); s.Model.NGL != "0" {
				free += EmbedFootprintMB
			}
		}
	}
	name := best.Name
	if name != "" && best.ID != "" {
		name = best.Name + " (" + best.ID + ")"
	}
	return PlanGPU(name, free, int(m.Size>>20), kv, layers)
}
