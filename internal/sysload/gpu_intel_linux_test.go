//go:build linux

package sysload

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestFindIntelPMUs(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dev := "i915_0000_03_00.0"
	write(dev+"/type", "16")
	write(dev+"/cpumask", "2-7")
	write(dev+"/events/rcs0-busy", "config=0x0")
	write(dev+"/events/rcs0-busy.unit", "ns")
	write(dev+"/events/vcs0-busy", "config=0x100000")
	write(dev+"/events/actual-frequency", "config=0x100000000000")
	write(dev+"/events/broken-busy", "event=0x1")
	// Not i915, and an i915 PMU without busy counters.
	write("cpu/type", "4")
	write("i915/type", "17")

	devs := findIntelPMUs(root)
	if len(devs) != 1 {
		t.Fatalf("devices = %+v, want one", devs)
	}
	d := devs[0]
	if d.typ != 16 || d.cpu != 2 || d.name != "Intel GPU" {
		t.Fatalf("device = %+v", d)
	}
	want := []intelEngine{{"rcs0", 0}, {"vcs0", 0x100000}}
	if len(d.engines) != len(want) {
		t.Fatalf("engines = %+v, want %+v", d.engines, want)
	}
	for i := range want {
		if d.engines[i] != want[i] {
			t.Fatalf("engines = %+v, want %+v", d.engines, want)
		}
	}
}

func TestFirstCPU(t *testing.T) {
	for in, want := range map[string]int{"0": 0, "3": 3, "2-7": 2, "4,8": 4, "": 0, "x": 0} {
		if got := firstCPU(in); got != want {
			t.Errorf("firstCPU(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestBusiestEngine(t *testing.T) {
	bad := ^uint64(0)
	sec := time.Second
	// render 10%, video 60%, copy unreadable, compute went backwards.
	got := busiestEngine(
		[]uint64{0, 1_000_000_000, bad, 500},
		[]uint64{100_000_000, 1_600_000_000, 7, 100},
		sec)
	if got == nil || *got != 60 {
		t.Fatalf("busiest = %v, want 60", got)
	}
	// Rounding past the window clamps to 100.
	if got := busiestEngine([]uint64{0}, []uint64{1_100_000_000}, sec); got == nil || *got != 100 {
		t.Fatalf("over-full = %v, want 100", got)
	}
	if got := busiestEngine([]uint64{bad}, []uint64{bad}, sec); got != nil {
		t.Fatalf("no readable counter = %v, want nil", *got)
	}
	if got := busiestEngine([]uint64{0}, []uint64{5}, 0); got != nil {
		t.Fatalf("zero window = %v, want nil", *got)
	}
}

// TestReadIntelPMUHardware reads a real i915 PMU when the machine has one
// and the kernel lets this process open it.
func TestReadIntelPMUHardware(t *testing.T) {
	root := "/sys/bus/event_source/devices"
	devs := findIntelPMUs(root)
	if len(devs) == 0 {
		t.Skip("no i915 PMU")
	}
	fd, err := openPMUCounter(devs[0].typ, devs[0].engines[0].config, devs[0].cpu)
	if err != nil {
		t.Skipf("i915 PMU not readable here: %v", err)
	}
	_ = unix.Close(fd)
	gpus := readIntelPMU(context.Background(), root, 200*time.Millisecond)
	if len(gpus) != len(devs) {
		t.Fatalf("gpus = %+v, want %d", gpus, len(devs))
	}
	for _, g := range gpus {
		if g.Util == nil || *g.Util < 0 || *g.Util > 100 {
			t.Fatalf("gpu = %+v", g)
		}
		t.Logf("%s: %.1f%%", g.Name, *g.Util)
	}
	// A cancelled context returns at once with nothing.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if gpus := readIntelPMU(ctx, root, time.Hour); gpus != nil {
		t.Fatalf("cancelled read = %+v", gpus)
	}
}
