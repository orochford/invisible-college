package localmodels

// Where a chat model's layers go: all on the GPU, some, or none; and whether the search models still fit
// beside it, in the one video memory budget every llama-server of this process shares (gpuRoom). On a 6 GB
// card a small chat model and bge-m3 fit together; a 4B one or bigger leaves bge-m3 on the CPU.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"dixie/internal/gpu"
)

// Plan is one start's placement.
type Plan struct {
	GPU         string `json:"gpu"`         // the device llama-server offloads to ("" = none: a CPU build, or no GPU)
	FreeMB      int    `json:"free_mb"`     // the memory the app's models could use on it when planned
	NeedMB      int    `json:"need_mb"`     // the chat model: weights, KV cache and compute buffers
	VRAMMB      int    `json:"vram_mb"`     // what the chat model's server takes on the GPU (its share of the budget)
	EmbedMB     int    `json:"embed_mb"`    // the search models (embedding, reranking) on the GPU
	ChatLayers  int    `json:"chat_layers"` // -1 = all, 0 = CPU only, n = the first n layers
	TotalLayers int    `json:"total_layers"`
	EmbedOnGPU  bool   `json:"embed_on_gpu"`
	Note        string `json:"note"`
}

const (
	gpuHeadroomMB = 300 // the desktop, the driver
	computeMB     = 350 // llama.cpp's compute buffers for one sequence
)

// PlanGPU decides the placement for a chat model needing weightsMB + kvMB over layers layers, on a device where
// the app's models can use freeMB ("" device = no offload), beside search models taking embedMB there. The chat
// model comes first: the search models go to the CPU when both do not fit.
func PlanGPU(device string, freeMB, weightsMB, kvMB, layers, embedMB int) Plan {
	need := weightsMB + kvMB + computeMB
	p := Plan{GPU: device, FreeMB: freeMB, NeedMB: need, TotalLayers: layers}
	if device == "" || freeMB <= 0 {
		p.GPU, p.Note = "", "everything on the CPU (no GPU this llama-server can use)"
		return p
	}
	avail := freeMB - gpuHeadroomMB
	switch {
	case need+embedMB <= avail:
		p.ChatLayers, p.EmbedOnGPU, p.VRAMMB, p.EmbedMB = -1, true, need, embedMB
		p.Note = fmt.Sprintf("chat model and embeddings on %s (%s of %s free)", device, mb(need+embedMB), mb(freeMB))
	case need <= avail:
		p.ChatLayers, p.VRAMMB = -1, need
		p.Note = fmt.Sprintf("chat model on %s (%s); embeddings on the CPU: not enough GPU memory for both (%s free)",
			device, mb(need), mb(freeMB))
	default:
		n := 0
		per := 0.0
		if layers > 0 && weightsMB+kvMB > 0 {
			per = float64(weightsMB+kvMB) / float64(layers)
			n = int(float64(avail-computeMB) / per)
		}
		n = max(0, min(n, layers-1))
		p.ChatLayers = n
		if n == 0 {
			p.Note = fmt.Sprintf("chat model on the CPU: it needs %s, %s has %s free", mb(need), device, mb(freeMB))
		} else {
			p.VRAMMB = int(per*float64(n)) + computeMB
			p.Note = fmt.Sprintf("%d of %d layers on %s, the rest on the CPU (the model needs %s, %s free); embeddings on the CPU",
				n, layers, device, mb(need), mb(freeMB))
		}
	}
	return p
}

func mb(n int) string { return strconv.FormatFloat(float64(n)/1024, 'f', 1, 64) + " GB" }

// Device is a GPU llama-server can offload to.
type Device struct {
	ID      string `json:"id"` // Vulkan0, CUDA0, MTL0
	Name    string `json:"name"`
	TotalMB int    `json:"total_mb"`
	FreeMB  int    `json:"free_mb"`
	// Vulkan: offloaded through the separate GPU build (internal/gpu), with --device ID; else the normal
	// llama-server's own backend (Metal on macOS, a CUDA build made with scripts/build_llama.sh).
	Vulkan bool `json:"vulkan"`
	Forced bool `json:"forced,omitempty"` // DIXIE_GPU=force: assumed, its memory unknown
}

// Devices lists what the local models can offload to; tests replace it.
var Devices = BinaryDevices

// BinaryDevices is the one list of GPUs for every llama-server this app starts (search models and chat
// models): DIXIE_GPU=off gives none; when the GPU (Vulkan) build is installed, the devices it lists
// (internal/gpu: DIXIE_GPU=force, the software rasterisers left out, none after it failed in this process);
// only without one (and on macOS, Metal) the normal llama-server's own --list-devices.
func BinaryDevices(ctx context.Context) []Device {
	if gpu.Off() || gpu.Failure("llama-server") != "" {
		return nil
	}
	if runtime.GOOS != "darwin" && gpu.LlamaBinary() != "" {
		var out []Device
		for _, d := range gpu.Devices(ctx) {
			out = append(out, Device{ID: d.Name, Name: d.Description, TotalMB: d.TotalMiB, FreeMB: d.FreeMiB,
				Vulkan: true, Forced: d.Forced})
		}
		return out
	}
	return nativeDevices(ctx)
}

var (
	devMu  sync.Mutex
	devAt  time.Time
	devBin string
	devs   []Device
)

// nativeDevices runs the normal llama-server --list-devices (cached for 30 s: free memory moves).
func nativeDevices(ctx context.Context) []Device {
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

// resetDevices forgets the cached native listing (tests).
func resetDevices() {
	devMu.Lock()
	devBin, devs = "", nil
	devMu.Unlock()
}

// ParseDevices reads llama-server --list-devices ("  CUDA0: NVIDIA GeForce RTX 3060 (12287 MiB, 11203 MiB
// free)" under "Available devices:"), as internal/gpu does: software rasterisers are left out.
func ParseDevices(out string) []Device {
	var ds []Device
	for _, d := range gpu.ParseDevices(out) {
		ds = append(ds, Device{ID: d.Name, Name: d.Description, TotalMB: d.TotalMiB, FreeMB: d.FreeMiB})
	}
	return ds
}

// bestDevice is where the local models go: a discrete card before an integrated one, then the most free
// memory (gpu.Best's rule, for both kinds of build).
func bestDevice(ctx context.Context) (Device, bool) {
	ds := Devices(ctx)
	if len(ds) == 0 {
		return Device{}, false
	}
	best := ds[0]
	for _, d := range ds[1:] {
		bi, di := gpu.Integrated(best.Name), gpu.Integrated(d.Name)
		if (bi && !di) || (bi == di && d.FreeMB > best.FreeMB) {
			best = d
		}
	}
	return best, true
}

// ── the one video memory budget ──────────────────────────────────────────────────────────────────────────
//
// Every llama-server this process starts on the GPU (search models and chat models alike) takes a share of
// one budget: the device's free memory at the time none of ours held any, less the shares. A share is taken
// when the server starts and given back when its process exits. A chat model planned with the search models
// on the CPU takes an exclusive share: while it runs, they start on the CPU.

type vramShare struct {
	model     string
	kind      string
	mb        int
	exclusive bool
}

var (
	vramMu   sync.Mutex
	vramBase int // MiB free on the device when the ledger was last empty
	vramNext int
	vramBy   = map[int]vramShare{}
)

func commitVRAM(sh vramShare) int {
	vramMu.Lock()
	defer vramMu.Unlock()
	vramNext++
	vramBy[vramNext] = sh
	return vramNext
}

func releaseVRAM(id int) { vramMu.Lock(); delete(vramBy, id); vramMu.Unlock() }

// committedVRAM is the MiB taken by this process's GPU servers.
func committedVRAM() int {
	vramMu.Lock()
	defer vramMu.Unlock()
	return usedLocked(func(vramShare) bool { return true })
}

func usedLocked(which func(vramShare) bool) int {
	n := 0
	for _, sh := range vramBy {
		if which(sh) {
			n += sh.mb
		}
	}
	return n
}

// gpuRoom is what is left of the budget on d for one more server. The device's free memory now caps it (other
// programs take memory too); while none of ours runs it is the budget's new base.
func gpuRoom(d Device) int {
	vramMu.Lock()
	defer vramMu.Unlock()
	if len(vramBy) == 0 {
		vramBase = d.FreeMB
	}
	return max(0, min(vramBase-usedLocked(func(vramShare) bool { return true }), d.FreeMB))
}

// reclaimable is the budget the shares of which give back: the search models (a chat plan may send them to
// the CPU) and the model itself (a restart).
func reclaimable(model string) int {
	vramMu.Lock()
	defer vramMu.Unlock()
	return usedLocked(func(sh vramShare) bool { return sh.kind != "chat" || sh.model == model })
}

func vramExclusive() (string, bool) {
	vramMu.Lock()
	defer vramMu.Unlock()
	for _, sh := range vramBy {
		if sh.exclusive {
			return sh.model, true
		}
	}
	return "", false
}

// Share is one server's part of the GPU budget.
type Share struct {
	Model string `json:"model"`
	MB    int    `json:"mb"`
}

// Budget is the video memory budget now, for the Models page: the device, its base, and who holds what.
type Budget struct {
	Device string  `json:"device"` // "" = no GPU
	BaseMB int     `json:"base_mb"`
	UsedMB int     `json:"used_mb"`
	Shares []Share `json:"shares"`
}

// GPUBudget reports the budget (device listing cached, so cheap after the first call).
func GPUBudget(ctx context.Context) Budget {
	d, ok := bestDevice(ctx)
	if !ok {
		return Budget{}
	}
	vramMu.Lock()
	defer vramMu.Unlock()
	b := Budget{Device: d.Name + " (" + d.ID + ")", BaseMB: vramBase}
	if len(vramBy) == 0 {
		b.BaseMB = d.FreeMB
	}
	for _, sh := range vramBy {
		b.UsedMB += sh.mb
		b.Shares = append(b.Shares, Share{Model: sh.model, MB: sh.mb})
	}
	sort.Slice(b.Shares, func(i, j int) bool { return b.Shares[i].Model < b.Shares[j].Model })
	return b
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

// PlanFor plans a start of library model m on the device the search models use, within the one budget: the
// search models' shares count as free (they move to the CPU if the plan says so), the other chat models' do
// not. The search models' footprint is vramNeed of those downloaded.
func PlanFor(ctx context.Context, m ChatModel) Plan {
	in, _ := cachedInfo(m.Path)
	layers := in.Layers
	kv := in.KVMB(max(m.Ctx, 2048))
	weights := int(m.Size >> 20)
	embed := 0
	for _, md := range All() {
		if md.Kind != "chat" {
			if _, err := os.Stat(md.Path()); err == nil {
				embed += vramNeed(md)
			}
		}
	}
	d, ok := bestDevice(ctx)
	if !ok {
		p := PlanGPU("", 0, weights, kv, layers, embed)
		if f := gpu.Failure("llama-server"); f != "" {
			p.Note = "everything on the CPU: the GPU build failed in this run (" + f + ")"
		}
		return p
	}
	name := d.Name + " (" + d.ID + ")"
	if d.Forced {
		need := weights + kv + computeMB
		return Plan{GPU: name, NeedMB: need, VRAMMB: need, EmbedMB: embed, ChatLayers: -1, TotalLayers: layers,
			EmbedOnGPU: true, Note: "chat model and embeddings on " + name + " (memory not known)"}
	}
	return PlanGPU(name, gpuRoom(d)+reclaimable(chatModelOf(m).Name), weights, kv, layers, embed)
}
