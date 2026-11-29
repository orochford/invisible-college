package localmodels

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"dixie/internal/gpu"
)

const rtx = "  Vulkan0: NVIDIA GeForce RTX 4050 Laptop GPU (6141 MiB, 5821 MiB free)\n"

// gpuModels is fakeModels with the test binary as both builds and DIXIE_GPU on: FAKE_DEVICES is what its
// --list-devices prints.
func gpuModels(t *testing.T, devices string, models ...*Model) *Models {
	ms := fakeModels(t, models...)
	self, _ := os.Executable()
	t.Setenv("DIXIE_GPU", "")
	t.Setenv("DIXIE_LLAMA_SERVER_GPU", self)
	t.Setenv("FAKE_DEVICES", devices)
	gpu.Reset()
	ms.Configure = func(s *Server) { s.Binary, s.GPUBinary, s.Threads = self, self, 1 }
	return ms
}

func TestGPUPlan(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	em := fakeModel(t, "embed")
	em.Size = 1157671200 // bge-m3 F16
	em.Ctx = 8192
	gpuModels(t, rtx, em)
	s := &Server{Model: em, Binary: "cpu-llama"}
	l := s.plan()
	if !l.gpu || strings.Join(l.extra, " ") != "--device Vulkan0 -ngl 99" || !strings.Contains(l.device, "RTX 4050") {
		t.Fatalf("6 GB card, 1.1 GB model: %+v", l)
	}
	if !strings.Contains(DeviceStatus(), "GPU: Vulkan, NVIDIA GeForce RTX 4050") {
		t.Fatal(DeviceStatus())
	}
	// a card with less free memory than the model needs: llama.cpp fits what it can
	t.Setenv("FAKE_DEVICES", "  Vulkan0: Intel(R) UHD Graphics (2048 MiB, 1500 MiB free)\n")
	gpu.Reset()
	if l := s.plan(); !l.gpu || !strings.HasSuffix(strings.Join(l.extra, " "), "-ngl auto") {
		t.Fatalf("1.5 GB free: %+v", l)
	}
	// too little: the CPU build
	t.Setenv("FAKE_DEVICES", "  Vulkan0: Tiny GPU (512 MiB, 400 MiB free)\n")
	gpu.Reset()
	if l := s.plan(); l.gpu || l.bin != "cpu-llama" {
		t.Fatalf("400 MiB free: %+v", l)
	}
	// two GPUs: the one with the most free memory, by its own name
	t.Setenv("FAKE_DEVICES", "  Vulkan0: Intel(R) Iris(R) Xe Graphics (8000 MiB, 1000 MiB free)\n"+strings.Replace(rtx, "Vulkan0", "Vulkan1", 1))
	gpu.Reset()
	if l := s.plan(); !l.gpu || l.extra[1] != "Vulkan1" {
		t.Fatalf("iGPU + RTX: %+v", l)
	}
	// no device, a software one, or DIXIE_GPU=off: CPU
	for _, c := range []struct{ devices, off, want string }{
		{"  (none)\n", "", "no Vulkan device"},
		{"  Vulkan0: llvmpipe (LLVM 17.0.6, 256 bits) (32000 MiB, 32000 MiB free)\n", "", "no Vulkan device"},
		{rtx, "off", "DIXIE_GPU=off"},
	} {
		t.Setenv("FAKE_DEVICES", c.devices)
		t.Setenv("DIXIE_GPU", c.off)
		gpu.Reset()
		if l := s.plan(); l.gpu || !strings.Contains(DeviceStatus(), c.want) {
			t.Errorf("%q off=%q: %+v, %s", c.devices, c.off, l, DeviceStatus())
		}
	}
	// forced with no device: every layer, on Vulkan0
	t.Setenv("FAKE_DEVICES", "  (none)\n")
	t.Setenv("DIXIE_GPU", "force")
	gpu.Reset()
	if l := s.plan(); !l.gpu || strings.Join(l.extra, " ") != "--device Vulkan0 -ngl 99" {
		t.Fatalf("force: %+v", l)
	}
	t.Setenv("DIXIE_GPU", "")
	// GPUBinary "-": never
	t.Setenv("FAKE_DEVICES", rtx)
	gpu.Reset()
	if l := (&Server{Model: em, GPUBinary: "-"}).plan(); l.gpu {
		t.Fatalf("GPUBinary=-: %+v", l)
	}
}

func TestGPUServerRunsAndFallsBackWhenItCannotStart(t *testing.T) {
	em := fakeModel(t, "embed")
	ms := gpuModels(t, rtx, em)
	ctx := context.Background()
	if _, err := ms.Embed(ctx, "test/embed", []string{"abcd"}); err != nil {
		t.Fatal(err)
	}
	s := ms.Server(em)
	if !s.onGPU || committedVRAM() == 0 {
		t.Fatalf("not on the GPU: onGPU=%v vram=%d", s.onGPU, committedVRAM())
	}
	ms.Close()
	waitFor(t, func() bool { return committedVRAM() == 0 }, "VRAM released after stop")

	// the GPU build fails to start: the CPU build serves, Device says why
	t.Setenv("FAKE_GPU_FAIL", "1")
	ms2 := gpuModels(t, rtx, em)
	if _, err := ms2.Embed(ctx, "test/embed", []string{"abcd"}); err != nil {
		t.Fatal(err)
	}
	if s := ms2.Server(em); s.onGPU {
		t.Fatal("still on the GPU")
	}
	if d := DeviceStatus(); !strings.Contains(d, "CPU: the GPU build failed") || !strings.Contains(d, "ErrorOutOfDeviceMemory") {
		t.Fatalf("DeviceStatus() = %q", d)
	}
}

func TestGPUServerCrashFallsBackToCPU(t *testing.T) {
	em := fakeModel(t, "embed")
	ms := gpuModels(t, rtx, em)
	t.Setenv("FAKE_LLAMA_CRASH_AFTER", "1") // the GPU server dies after its first request
	ctx := context.Background()
	ms.Embed(ctx, "test/embed", []string{"abcd"})
	waitFor(t, func() bool { return gpu.Failure("llama-server") != "" }, "crash recorded")
	t.Setenv("FAKE_LLAMA_CRASH_AFTER", "")
	if _, err := ms.Embed(ctx, "test/embed", []string{"abcd"}); err != nil {
		t.Fatal(err)
	}
	if s := ms.Server(em); s.onGPU {
		t.Fatal("restarted on the GPU after a crash")
	}
	if !strings.Contains(gpu.Failure("llama-server"), "crashed on the GPU") {
		t.Fatal(gpu.Failure("llama-server"))
	}
}

func waitFor(t *testing.T, ok func() bool, what string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("timed out waiting: " + what)
}
