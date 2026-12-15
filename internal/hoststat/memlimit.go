package hoststat

import (
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
)

// Memory limit sources, in the order they win. Logged once at startup.
const (
	LimitSourceEnv      = "GOMEMLIMIT environment variable"
	LimitSourceCgroupV2 = "cgroup v2 memory.max"
	LimitSourceCgroupV1 = "cgroup v1 memory.limit_in_bytes"
	LimitSourceRAM      = "physical RAM"
	LimitSourceNone     = "none (memory size unknown)"
)

const (
	// Budget about 256 MiB for each of the two encodes and two remuxes
	// allowed by default, and another GiB for kernel memory and file cache.
	// This is a planning allowance. FFmpeg usage varies with the workload.
	containerMinReserve  = 2 << 30
	containerSwapReserve = 512 << 20
	// ramFloor keeps a tiny machine from GC-thrashing: the soft limit
	// only paces collection, so a floor above half of a very small
	// RAM avoids pathological collection when the live heap alone
	// approaches it. The physical bound still applies.
	ramFloor = 1 << 30
	// ramReserve is left for the OS and everything else on the box.
	ramReserve = 1 << 30
	// unlimitedSentinel: cgroup v1 reports an unlimited limit as a
	// page-rounded value near 2^63; anything this large is not a cap.
	unlimitedSentinel = 1 << 62
)

// MemoryLimit computes the Go soft memory limit to install. A zero limit
// means "do not call SetMemoryLimit" (the environment already set one, or
// the machine size is unknown); source says why. Pure: inputs are the
// GOMEMLIMIT environment value, the container limit in bytes (0 = none)
// and physical RAM in bytes (0 = unknown). This calculation assumes swap is disabled.
func MemoryLimit(goMemLimitEnv string, cgroupLimit, physicalRAM uint64) (limit int64, source string) {
	return memoryLimit(goMemLimitEnv, cgroupLimit, physicalRAM, "", swapDisabled)
}

func memoryLimit(goMemLimitEnv string, cgroupLimit, physicalRAM uint64, cgroupSource string, swap swapAvailability) (int64, string) {
	if strings.TrimSpace(goMemLimitEnv) != "" {
		// The runtime already applied it; env always wins.
		return 0, LimitSourceEnv
	}
	capacity := MemoryCapacity{Physical: physicalRAM, Cgroup: cgroupLimit}
	if cgroupLimit > 0 && capacity.Effective() == cgroupLimit && cgroupLimit < unlimitedSentinel {
		if cgroupSource == "" {
			cgroupSource = LimitSourceCgroupV2
		}
		return containerMemoryLimit(cgroupLimit, swap), cgroupSource
	}
	if physicalRAM > 0 {
		// Half of RAM, but never so much that the OS is starved, and
		// never below the floor. On a big box (128 GiB) this is far
		// above Ether's steady heap, so behaviour there is unchanged;
		// on an 8 GiB box it caps the heap target at 4 GiB instead of
		// letting it drift to the machine's edge.
		limit := physicalRAM / 2
		if physicalRAM > ramReserve && physicalRAM-ramReserve < limit {
			limit = physicalRAM - ramReserve
		}
		if limit < ramFloor {
			limit = ramFloor
		}
		return int64(min(limit, physicalRAM)), LimitSourceRAM
	}
	return 0, LimitSourceNone
}

type swapAvailability string

const (
	swapDisabled swapAvailability = "disabled"
	swapAllowed  swapAvailability = "allowed"
	swapUnknown  swapAvailability = "unknown"
)

// Keep more space for memory outside Go when anonymous pages can be swapped.
// Small containers still leave at least half their memory for Go.
func containerMemoryLimit(cgroupLimit uint64, swap swapAvailability) int64 {
	reserve := max(cgroupLimit/4, containerMinReserve)
	if swap != swapDisabled {
		reserve = max(cgroupLimit/3, reserve+containerSwapReserve)
	}
	return int64(cgroupLimit - min(reserve, cgroupLimit/2))
}

// cgroupSwap reports how the cap can use swap. An unreadable or malformed
// value calls for the same reserve as an explicitly permitted swap budget.
func cgroupSwap(groups []cacheMemoryGroup, cgroupSource string) swapAvailability {
	if cgroupSource == LimitSourceCgroupV2 {
		allowed := false
		for _, group := range groups {
			if group.limit != "memory.max" {
				continue
			}
			data, err := os.ReadFile(filepath.Join(group.dir, "memory.swap.max"))
			if err != nil {
				continue
			}
			raw := strings.TrimSpace(string(data))
			if n, err := strconv.ParseUint(raw, 10, 64); err == nil {
				if n == 0 {
					// An ancestor can block swap even when the leaf permits it.
					return swapDisabled
				}
				allowed = true
			} else if raw == "max" {
				allowed = true
			}
		}
		if allowed {
			// A cgroup swap allowance means nothing on a host with no swap.
			if hostSwap() == swapDisabled {
				return swapDisabled
			}
			return swapAllowed
		}
	}
	// The v1 memory+swap limit is a combined budget, not a swap allowance.
	// Use swap availability on the host when no explicit v2 budget is known.
	return hostSwap()
}

// hostSwap reports whether the host has any swap configured.
func hostSwap() swapAvailability {
	data, _ := os.ReadFile("/proc/meminfo")
	for line := range strings.SplitSeq(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "SwapTotal:"); ok {
			fields := strings.Fields(rest)
			if len(fields) == 2 && fields[1] == "kB" {
				if n, err := strconv.ParseUint(fields[0], 10, 64); err == nil {
					if n == 0 {
						return swapDisabled
					}
					return swapAllowed
				}
			}
			break
		}
	}
	return swapUnknown
}

// ParseCgroupV2 reads a memory.max value: "max" or a byte count.
func ParseCgroupV2(content string) (uint64, bool) {
	s := strings.TrimSpace(content)
	if s == "" || s == "max" {
		return 0, false
	}
	return parseCgroupBytes(s)
}

// ParseCgroupV1 reads a memory.limit_in_bytes value, rejecting the
// near-2^63 sentinel an unlimited v1 cgroup reports.
func ParseCgroupV1(content string) (uint64, bool) {
	return parseCgroupBytes(strings.TrimSpace(content))
}

func parseCgroupBytes(s string) (uint64, bool) {
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || n == 0 || n >= unlimitedSentinel {
		return 0, false
	}
	return n, true
}

// CgroupLimit returns the tightest finite limit in the process's memory
// hierarchy under root. An empty root selects the live filesystem.
func CgroupLimit(root string) (uint64, string) {
	return cgroupLimit(memoryGroups(root))
}

func cgroupLimit(groups []cacheMemoryGroup) (uint64, string) {
	var v1, v2 uint64
	var hasV2 bool
	for _, group := range groups {
		isV2 := group.limit == "memory.max"
		hasV2 = hasV2 || isV2
		b, err := os.ReadFile(filepath.Join(group.dir, group.limit))
		if err != nil {
			continue
		}
		if n, ok := parseCgroupBytes(strings.TrimSpace(string(b))); ok {
			if isV2 {
				v2 = smallerMemoryBound(v2, n)
			} else {
				v1 = smallerMemoryBound(v1, n)
			}
		}
	}
	switch {
	case v2 > 0:
		return v2, LimitSourceCgroupV2
	case !hasV2 && v1 > 0:
		return v1, LimitSourceCgroupV1
	default:
		return 0, ""
	}
}

// MemoryCapacity describes the known bounds on process memory, in bytes.
// Zero means unknown or unlimited.
type MemoryCapacity struct {
	Physical, Cgroup uint64
	CgroupSource     string
}

// ResolveMemoryCapacity accepts a fixture root and a physical-memory reading.
func ResolveMemoryCapacity(root string, physical uint64) MemoryCapacity {
	cgroup, source := CgroupLimit(root)
	return MemoryCapacity{Physical: physical, Cgroup: cgroup, CgroupSource: source}
}

func (c MemoryCapacity) Effective() uint64 {
	if c.Cgroup >= unlimitedSentinel {
		return c.Physical
	}
	return smallerMemoryBound(c.Cgroup, c.Physical)
}

func smallerMemoryBound(a, b uint64) uint64 {
	if a == 0 || b == 0 {
		return max(a, b)
	}
	return min(a, b)
}

// PhysicalMemory returns total physical RAM in bytes, or 0 when the
// platform cannot say. Implemented per-OS in pure Go.
func PhysicalMemory() uint64 { return physicalMemory() }

// ParseMemTotal extracts MemTotal (KiB in /proc/meminfo) as bytes.
func ParseMemTotal(meminfo string) uint64 {
	for _, line := range strings.Split(meminfo, "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok || key != "MemTotal" {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0
		}
		kb, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return 0
		}
		return kb * 1024
	}
	return 0
}

var applyMemoryLimitOnce sync.Once

// ApplyMemoryLimit installs the soft limit once per process and logs the
// choice. Explicit GOMEMLIMIT or GOGC settings take precedence.
func ApplyMemoryLimit(log *slog.Logger) {
	applyMemoryLimitOnce.Do(func() {
		if log == nil {
			log = slog.Default()
		}
		env := os.Getenv("GOMEMLIMIT")
		if gc := os.Getenv("GOGC"); strings.TrimSpace(env) == "" && strings.TrimSpace(gc) != "" {
			// A soft memory limit can force collection even with GOGC=off.
			log.Info("memory limit: GOGC from the environment is in effect; leaving the Go memory limit unchanged", "gogc", gc)
			return
		}
		groups := memoryGroups("")
		cgroup, cgroupSource := cgroupLimit(groups)
		ram := PhysicalMemory()
		swap := swapUnknown
		if cgroup > 0 {
			swap = cgroupSwap(groups, cgroupSource)
		}
		limit, source := memoryLimit(env, cgroup, ram, cgroupSource, swap)
		switch {
		case source == LimitSourceEnv:
			log.Info("memory limit: GOMEMLIMIT from the environment is in effect; not overriding", "gomemlimit", env)
			go watchMemoryLimit(log, false, 0)
		case limit <= 0:
			log.Warn("memory limit: could not determine container limit or physical RAM; leaving the Go default (set GOMEMLIMIT to bound the heap)")
		default:
			// Go targets less than this limit when returning unused heap
			// pages and also scavenges on allocations that would exceed it.
			debug.SetMemoryLimit(limit)
			if source == LimitSourceCgroupV1 || source == LimitSourceCgroupV2 {
				log.Info("Go memory limit settled with room for video processing, the system, and file cache",
					"limit_bytes", limit, "limit_mib", limit>>20, "source", source,
					"cgroup_limit_bytes", cgroup, "swap", swap, "reserve_bytes", cgroup-uint64(limit))
			} else {
				log.Info("memory limit set", "limit_bytes", limit, "limit_mib", limit>>20, "source", source,
					"cgroup_limit_bytes", cgroup, "physical_ram_bytes", ram)
			}
			go watchMemoryLimit(log, true, memoryCeiling(cgroup, ram, swap))
		}
	})
}
