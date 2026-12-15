//go:build linux

package sysload

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// intelWindow is how long readIntelPMU measures engine busy time.
// intel_gpu_top uses the same one-second period by default.
const intelWindow = time.Second

// intelDevice is one i915 PMU with the engine counters it exposes.
type intelDevice struct {
	name    string
	typ     uint32
	cpu     int
	engines []intelEngine
}

// intelEngine is one "<engine>-busy" event, e.g. rcs0 (render) or vcs0
// (video). The counter is nanoseconds the engine was busy.
type intelEngine struct {
	name   string
	config uint64
}

// readIntelPMU reports Intel GPUs through the i915 driver's perf PMU, the
// same counters intel_gpu_top reads. The counters are system wide, so the
// kernel only opens them for CAP_PERFMON or when
// /proc/sys/kernel/perf_event_paranoid is 0 or lower; otherwise the GPU
// is left out, as before. Util is the busiest engine, which is what
// intel_gpu_top's per-engine bars show. Intel video engines both decode
// and encode, so they are not split into Encoder and Decoder.
func readIntelPMU(ctx context.Context, root string, window time.Duration) []GPU {
	if window <= 0 || ctx.Err() != nil {
		return nil
	}
	devs := findIntelPMUs(root)
	if len(devs) == 0 {
		return nil
	}
	type open struct {
		dev   intelDevice
		fds   []int
		first []uint64
	}
	var opened []open
	defer func() {
		for _, o := range opened {
			for _, fd := range o.fds {
				if fd >= 0 {
					unix.Close(fd)
				}
			}
		}
	}()
	for _, d := range devs {
		o := open{dev: d}
		anyOpen := false
		for _, e := range d.engines {
			fd, err := openPMUCounter(d.typ, e.config, d.cpu)
			if err != nil {
				fd = -1
			} else {
				anyOpen = true
			}
			o.fds = append(o.fds, fd)
		}
		if anyOpen {
			opened = append(opened, o)
		}
	}
	if len(opened) == 0 {
		return nil
	}
	start := time.Now()
	for i := range opened {
		opened[i].first = readPMUCounters(opened[i].fds)
	}
	t := time.NewTimer(window)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return nil
	case <-t.C:
	}
	elapsed := time.Since(start)
	var gpus []GPU
	for _, o := range opened {
		util := busiestEngine(o.first, readPMUCounters(o.fds), elapsed)
		if util == nil {
			continue
		}
		gpus = append(gpus, GPU{Name: o.dev.name, Util: util})
	}
	return gpus
}

// findIntelPMUs lists the i915 PMUs under root
// (/sys/bus/event_source/devices). An integrated GPU's PMU is "i915";
// others carry their PCI address, e.g. "i915_0000_03_00.0".
func findIntelPMUs(root string) []intelDevice {
	dirs, _ := filepath.Glob(filepath.Join(root, "i915*"))
	sort.Strings(dirs)
	var devs []intelDevice
	for _, dir := range dirs {
		base := filepath.Base(dir)
		if base != "i915" && !strings.HasPrefix(base, "i915_") {
			continue
		}
		typ, err := strconv.ParseUint(readTrim(filepath.Join(dir, "type")), 10, 32)
		if err != nil {
			continue
		}
		d := intelDevice{name: "Intel GPU", typ: uint32(typ), cpu: firstCPU(readTrim(filepath.Join(dir, "cpumask")))}
		entries, _ := os.ReadDir(filepath.Join(dir, "events"))
		for _, ent := range entries {
			engine, ok := strings.CutSuffix(ent.Name(), "-busy")
			if !ok {
				continue // "-busy.unit", frequency, rc6, interrupts...
			}
			cfg, ok := parsePMUConfig(readTrim(filepath.Join(dir, "events", ent.Name())))
			if !ok {
				continue
			}
			d.engines = append(d.engines, intelEngine{name: engine, config: cfg})
		}
		if len(d.engines) > 0 {
			devs = append(devs, d)
		}
	}
	return devs
}

// parsePMUConfig reads an event file such as "config=0x100002".
func parsePMUConfig(s string) (uint64, bool) {
	for term := range strings.SplitSeq(s, ",") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(term), "config="); ok {
			n, err := strconv.ParseUint(v, 0, 64)
			return n, err == nil
		}
	}
	return 0, false
}

// firstCPU reads a PMU cpumask ("0", "0-7" or "0,4"); uncore PMUs must be
// opened on that CPU.
func firstCPU(mask string) int {
	first, _, _ := strings.Cut(mask, ",")
	first, _, _ = strings.Cut(first, "-")
	n, err := strconv.Atoi(strings.TrimSpace(first))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func openPMUCounter(typ uint32, config uint64, cpu int) (int, error) {
	attr := unix.PerfEventAttr{Type: typ, Config: config}
	attr.Size = uint32(unsafe.Sizeof(attr))
	return unix.PerfEventOpen(&attr, -1, cpu, -1, unix.PERF_FLAG_FD_CLOEXEC)
}

// readPMUCounters reads each counter; a closed or failed one reads as -1
// (max uint64) so busiestEngine skips it.
func readPMUCounters(fds []int) []uint64 {
	out := make([]uint64, len(fds))
	buf := make([]byte, 8)
	for i, fd := range fds {
		out[i] = ^uint64(0)
		if fd < 0 {
			continue
		}
		if n, err := unix.Read(fd, buf); err == nil && n == 8 {
			out[i] = binary.NativeEndian.Uint64(buf)
		}
	}
	return out
}

// busiestEngine turns two readings of busy nanoseconds into the busiest
// engine's utilisation over elapsed, or nil when no counter was readable.
func busiestEngine(a, b []uint64, elapsed time.Duration) *float64 {
	if elapsed <= 0 {
		return nil
	}
	var best *float64
	for i := range min(len(a), len(b)) {
		if a[i] == ^uint64(0) || b[i] == ^uint64(0) {
			continue
		}
		var v float64
		if b[i] > a[i] {
			v = clampPct(float64(b[i]-a[i]) / float64(elapsed.Nanoseconds()) * 100)
		}
		if best == nil || v > *best {
			best = &v
		}
	}
	return best
}
