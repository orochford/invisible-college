package localmodels

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dixie/internal/gpu"
)

// The unified planner: chat models and the search models on one GPU (the fake 6 GB RTX 4050 of gpu_test.go,
// 5821 MiB free, through the Vulkan build), within one video memory budget.

// chatOnGPU sets up the fake Vulkan device, bge-m3 (its real size and context: ~3.1 GB on the GPU) running
// through Default, and a library chat model of weightsMB with 32 layers and a 4096-token context (512 MB of
// KV cache). It returns the embedding model, the chat model's id and the file its llama-server writes its
// command line to.
func chatOnGPU(t *testing.T, devices string, weightsMB int) (*Model, string, string) {
	t.Helper()
	dir := appHome(t)
	t.Setenv("FAKE_LLAMA_SERVER", "1")
	os.MkdirAll(ModelDir(), 0o755)
	em := fakeModel(t, "embed")
	em.Size, em.Ctx = 1157671200, 8192
	ms := gpuModels(t, devices, em)
	old := Default
	Default = ms
	t.Cleanup(func() { ms.Close(); Default = old })
	p := filepath.Join(dir, "lm", "Chat.gguf")
	chatGGUF(t, p, "qwen3", "{% if tools %}x{% endif %}")
	m, err := AddChatFile(p, "chat", "Chat", "file")
	if err != nil {
		t.Fatal(err)
	}
	m.Size, m.Ctx = int64(weightsMB)<<20, 4096
	if err := PutChat(m); err != nil {
		t.Fatal(err)
	}
	return em, m.ID, filepath.Join(dir, "args.txt")
}

func chatArgs(t *testing.T, argsFile, id string) string {
	t.Helper()
	t.Setenv("FAKE_LLAMA_ARGS", argsFile)
	if reply, _, err := Test(context.Background(), id, "hello"); err != nil || reply != "echo: hello" {
		t.Fatalf("test: %q %v", reply, err)
	}
	t.Setenv("FAKE_LLAMA_ARGS", "")
	b, _ := os.ReadFile(argsFile)
	return string(b)
}

// A 4B-class chat model (2.5 GB + KV) and bge-m3 do not both fit in 6 GB: the chat model takes the GPU through
// the Vulkan build, bge-m3 is moved off it and restarts on the CPU, and the budget holds the chat model's share
// alone, not both.
func TestBudgetChatModelMovesBgeM3OffA6GBCard(t *testing.T) {
	em, id, argsFile := chatOnGPU(t, rtx, 2600)
	ctx := context.Background()
	if _, err := Default.Embed(ctx, em.Name, []string{"abcd"}); err != nil {
		t.Fatal(err)
	}
	es := Default.Server(em)
	if !es.onGPU || committedVRAM() != vramNeed(em) {
		t.Fatalf("bge-m3 first: onGPU=%v vram=%d (want %d)", es.onGPU, committedVRAM(), vramNeed(em))
	}
	args := chatArgs(t, argsFile, id)
	if !strings.Contains(args, "--device Vulkan0 -ngl 999") || !strings.Contains(args, "--jinja") {
		t.Fatalf("chat args %q", args)
	}
	d := Decisions()[id]
	if d.ChatLayers != -1 || d.EmbedOnGPU || d.VRAMMB != 2600+512+350 || !strings.Contains(d.Note, "embeddings on the CPU") ||
		!strings.Contains(d.GPU, "RTX 4050") {
		t.Fatalf("decision %+v", d)
	}
	if es.Where() != "not running" {
		t.Fatalf("bge-m3 still runs: %s", es.Where())
	}
	if committedVRAM() != d.VRAMMB {
		t.Fatalf("budget %d MiB, want the chat model's %d alone", committedVRAM(), d.VRAMMB)
	}
	if _, err := Default.Embed(ctx, em.Name, []string{"abcd"}); err != nil {
		t.Fatal(err)
	}
	if es.onGPU || es.Where() != "CPU" || committedVRAM() != d.VRAMMB {
		t.Fatalf("bge-m3 after: onGPU=%v where=%s vram=%d", es.onGPU, es.Where(), committedVRAM())
	}
	bu := GPUBudget(ctx)
	if len(bu.Shares) != 1 || bu.Shares[0].Model != "local/chat" || bu.BaseMB != 5821 {
		t.Fatalf("budget %+v", bu)
	}
	// the chat model stops: its share goes back, and bge-m3's next start may use the GPU again
	Default.stop("local/chat")
	waitFor(t, func() bool { return committedVRAM() == 0 }, "chat share released")
	es.Stop()
	if _, err := Default.Embed(ctx, em.Name, []string{"abcd"}); err != nil || !es.onGPU {
		t.Fatalf("bge-m3 back on the GPU: %v %v", es.onGPU, err)
	}
}

// The other placements of one chat model beside bge-m3 (already on the GPU): both fit; part of the layers;
// the CPU when the card has almost nothing free.
func TestBudgetPlacements(t *testing.T) {
	for _, c := range []struct {
		name      string
		devices   string
		weightsMB int
		args      string // in the chat server's command line
		layers    int
		embedGPU  bool
	}{
		{"1.5B: both fit", rtx, 1000, "--device Vulkan0 -ngl 999", -1, true},
		{"9B: 27 of 32 layers", rtx, 5400, "--device Vulkan0 -ngl 27", 27, false},
		{"tiny card: CPU", "  Vulkan0: Tiny GPU (512 MiB, 400 MiB free)\n", 2600, "", 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			em, id, argsFile := chatOnGPU(t, c.devices, c.weightsMB)
			ctx := context.Background()
			if _, err := Default.Embed(ctx, em.Name, []string{"abcd"}); err != nil {
				t.Fatal(err)
			}
			embedShare := committedVRAM()
			args := chatArgs(t, argsFile, id)
			d := Decisions()[id]
			if d.ChatLayers != c.layers || d.EmbedOnGPU != c.embedGPU {
				t.Fatalf("decision %+v", d)
			}
			if c.args != "" && !strings.Contains(args, c.args) {
				t.Fatalf("args %q lack %q", args, c.args)
			}
			if c.layers == 0 && strings.Contains(args, "--device") {
				t.Fatalf("on the CPU with %q", args)
			}
			es := Default.Server(em)
			switch {
			case c.embedGPU: // nothing moved: both shares in the budget, within the card
				if !es.onGPU || committedVRAM() != embedShare+d.VRAMMB || committedVRAM() > 5821 {
					t.Fatalf("both: onGPU=%v vram=%d", es.onGPU, committedVRAM())
				}
			case c.layers > 0: // bge-m3 made room
				if es.Where() != "not running" || committedVRAM() != d.VRAMMB || d.VRAMMB > 5821-gpuHeadroomMB {
					t.Fatalf("partial: %s vram=%d plan=%d", es.Where(), committedVRAM(), d.VRAMMB)
				}
			default: // nothing on the GPU (bge-m3 did not fit either)
				if committedVRAM() != 0 || es.onGPU {
					t.Fatalf("cpu: vram=%d", committedVRAM())
				}
			}
		})
	}
}

// The Vulkan build cannot start the chat model: it is started on the CPU at once, the plan says so, the
// failure is recorded for the Models page (gpu.Failed, DeviceStatus), and nothing stays booked on the GPU.
func TestBudgetChatModelFallsBackToCPUWhenTheGPUBuildFails(t *testing.T) {
	_, id, argsFile := chatOnGPU(t, rtx, 2600)
	t.Setenv("FAKE_GPU_FAIL", "1")
	args := chatArgs(t, argsFile, id)
	if strings.Contains(args, "--device") {
		t.Fatalf("still on the GPU: %q", args)
	}
	d := Decisions()[id]
	if d.ChatLayers != 0 || !strings.Contains(d.Note, "GPU build failed") || !strings.Contains(d.Note, "ErrorOutOfDeviceMemory") {
		t.Fatalf("decision %+v", d)
	}
	if f := gpu.Failure("llama-server"); !strings.Contains(f, "local/chat") {
		t.Fatalf("failure %q", f)
	}
	if s := DeviceStatus(); !strings.Contains(s, "CPU: the GPU build failed") {
		t.Fatal(s)
	}
	if committedVRAM() != 0 || len(Devices(context.Background())) != 0 {
		t.Fatalf("vram=%d devices=%v after the failure", committedVRAM(), Devices(context.Background()))
	}
}

// A chat model that crashes on the GPU is replanned on the CPU at its next use.
func TestBudgetChatModelCrashFallsBackToCPU(t *testing.T) {
	_, id, argsFile := chatOnGPU(t, rtx, 2600)
	t.Setenv("FAKE_LLAMA_CRASH_AFTER", "1")
	if args := chatArgs(t, argsFile, id); !strings.Contains(args, "--device Vulkan0") {
		t.Fatalf("not on the GPU first: %q", args)
	}
	waitFor(t, func() bool { return strings.Contains(gpu.Failure("llama-server"), "crashed on the GPU") }, "crash recorded")
	t.Setenv("FAKE_LLAMA_CRASH_AFTER", "")
	waitFor(t, func() bool { return Default.Server(chatModelOf(mustChat(t, id))).Where() == "not running" }, "crashed server gone")
	if args := chatArgs(t, argsFile, id); strings.Contains(args, "--device") {
		t.Fatalf("restarted on the GPU: %q", args)
	}
	if d := Decisions()[id]; d.ChatLayers != 0 || !strings.Contains(d.Note, "GPU build failed") {
		t.Fatalf("decision %+v", d)
	}
}

func mustChat(t *testing.T, id string) ChatModel {
	m, ok := LibraryModel(id)
	if !ok {
		t.Fatal("no " + id)
	}
	return m
}
