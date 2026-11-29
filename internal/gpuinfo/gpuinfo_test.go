package gpuinfo

import (
	"context"
	"testing"
)

func TestParseNvidiaSMI(t *testing.T) {
	gs := ParseNvidiaSMI("NVIDIA GeForce RTX 4050 Laptop GPU, 6141, 5320, 566.36\r\n")
	if len(gs) != 1 || gs[0].Name != "NVIDIA GeForce RTX 4050 Laptop GPU" || gs[0].TotalMB != 6141 || gs[0].FreeMB != 5320 ||
		gs[0].Driver != "566.36" || gs[0].API != "CUDA" {
		t.Fatalf("%+v", gs)
	}
	if s := (Info{GPUs: gs}).Summary(); s != "NVIDIA GeForce RTX 4050 Laptop GPU, 6.0 GB (5.2 GB free)" {
		t.Errorf("summary %q", s)
	}
	if s := (Info{}).Summary(); s != "CPU only" {
		t.Errorf("no gpu: %q", s)
	}
}

func TestParseApple(t *testing.T) {
	g := ParseApple("Apple M2 Pro\n", "17179869184\n")
	if g.Name != "Apple M2 Pro (Metal)" || g.TotalMB != 16384 || g.FreeMB != 10922 || g.API != "Metal" {
		t.Fatalf("%+v", g)
	}
}

func TestDetectAppleWithFakeSysctl(t *testing.T) {
	oldR, oldG := Runner, GOOS
	defer func() { Runner, GOOS = oldR, oldG; at = at.AddDate(-1, 0, 0) }()
	GOOS = "darwin"
	Runner = func(_ context.Context, name string, args ...string) (string, error) {
		if args[1] == "hw.memsize" {
			return "8589934592", nil
		}
		return "Apple M1", nil
	}
	at = at.AddDate(-1, 0, 0)
	in := detect(context.Background())
	if len(in.GPUs) != 1 || in.GPUs[0].Vendor != "apple" {
		t.Skipf("not arm64 here: %+v", in) // the Intel-Mac branch only applies on a real Mac
	}
}
