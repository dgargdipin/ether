package hoststat

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// cpuAllowanceTTL bounds how long a changed quota or affinity goes unnoticed.
const cpuAllowanceTTL = 30 * time.Second

// CPULimit is how many CPU cores this process may use. Cores is always safe
// to size existing work by. Complete is false when a limit may exist that could
// not be read; optional work must not be added on such a reading.
type CPULimit struct {
	Cores    float64
	Complete bool
}

var cpuAllowance = cpuAllowanceCache{
	now:  time.Now,
	read: func() CPULimit { return readCPUAllowance("", runtime.GOOS, runtime.NumCPU()) },
}

// CPUAllowance reports the process's affinity, lowered by the tightest cgroup
// quota above it. Fractions are kept, unlike GOMAXPROCS, which rounds a quota
// up and never goes below two. Both limits can change while the server runs,
// so the value is read again every 30 seconds. A quota on a parent hidden by a
// private cgroup namespace cannot be detected and does not clear Complete.
func CPUAllowance() CPULimit { return cpuAllowance.get() }

type cpuAllowanceCache struct {
	mu   sync.Mutex
	now  func() time.Time
	read func() CPULimit
	last CPULimit
	at   time.Time
}

func (c *cpuAllowanceCache) get() CPULimit {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.last.Cores > 0 && now.Sub(c.at) < cpuAllowanceTTL {
		return c.last
	}
	next := c.read()
	if !next.Complete && c.last.Cores > 0 {
		// An incomplete reading can tighten the known limit, never relax it.
		next.Cores = min(next.Cores, c.last.Cores)
	}
	c.last, c.at = next, now
	return next
}

// readCPUAllowance reads the limits below root ("" is the host's own root).
func readCPUAllowance(root, goos string, numCPU int) CPULimit {
	limit := CPULimit{Cores: float64(max(1, numCPU)), Complete: true}
	if goos != "linux" {
		return limit
	}
	if root == "" {
		root = "/"
	}
	// NumCPU is fixed when the process starts; the kernel's list is current.
	if n := allowedCPUs(filepath.Join(root, "proc/self/status")); n > 0 {
		limit.Cores = float64(n)
	} else {
		limit.Complete = false
	}
	levels, resolved := controllerLevels(root, "cpu")
	if !resolved {
		limit.Complete = false
	}
	for _, level := range levels {
		quota, state := level.cpuQuota()
		switch state {
		case cpuQuotaLimited:
			limit.Cores = min(limit.Cores, quota)
		case cpuQuotaUnknown:
			limit.Complete = false
		}
	}
	return limit
}

type cpuQuotaState uint8

const (
	cpuQuotaUnknown   cpuQuotaState = iota // missing where one belongs, unreadable or malformed
	cpuQuotaUnlimited                      // stated by the kernel, or this level cannot hold a quota
	cpuQuotaLimited
)

// cpuQuota reads one cgroup's quota in cores.
func (l cgroupLevel) cpuQuota() (float64, cpuQuotaState) {
	read := func(name string) ([]string, error) {
		b, err := os.ReadFile(filepath.Join(l.dir, name))
		return strings.Fields(string(b)), err
	}
	var fields []string
	if l.v1 {
		quota, err := read("cpu.cfs_quota_us")
		if errors.Is(err, os.ErrNotExist) && l.top && l.exists() {
			return 0, cpuQuotaUnlimited // the hierarchy's root holds no quota
		}
		if err != nil || len(quota) != 1 {
			return 0, cpuQuotaUnknown
		}
		if quota[0] == "-1" {
			return 0, cpuQuotaUnlimited
		}
		period, err := read("cpu.cfs_period_us")
		if err != nil {
			return 0, cpuQuotaUnknown
		}
		fields = append(quota, period...)
	} else {
		var err error
		fields, err = read("cpu.max")
		if errors.Is(err, os.ErrNotExist) && l.v2WithoutCPU(read) {
			return 0, cpuQuotaUnlimited
		}
		if err != nil {
			return 0, cpuQuotaUnknown
		}
	}
	if len(fields) != 2 {
		return 0, cpuQuotaUnknown
	}
	period, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil || period == 0 {
		return 0, cpuQuotaUnknown
	}
	if !l.v1 && fields[0] == "max" {
		return 0, cpuQuotaUnlimited
	}
	quota, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil || quota == 0 {
		return 0, cpuQuotaUnknown
	}
	return float64(quota) / float64(period), cpuQuotaLimited
}

// v2WithoutCPU reports a v2 group that rightly has no cpu.max: its cpu
// controller is not enabled, or it is the real root, the only group without
// cgroup.type.
func (l cgroupLevel) v2WithoutCPU(read func(string) ([]string, error)) bool {
	controllers, err := read("cgroup.controllers")
	if err != nil {
		return false
	}
	if !slices.Contains(controllers, "cpu") {
		return true
	}
	_, err = read("cgroup.type")
	return l.top && errors.Is(err, os.ErrNotExist)
}

func (l cgroupLevel) exists() bool {
	info, err := os.Stat(l.dir)
	return err == nil && info.IsDir()
}

// allowedCPUs counts the CPUs in a proc status file's Cpus_allowed_list, or 0
// when it is absent or malformed.
func allowedCPUs(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		list, found := strings.CutPrefix(line, "Cpus_allowed_list:")
		if !found {
			continue
		}
		count := 0
		for part := range strings.SplitSeq(strings.TrimSpace(list), ",") {
			first, last, ranged := strings.Cut(part, "-")
			if !ranged {
				last = first
			}
			from, fromErr := strconv.Atoi(first)
			to, toErr := strconv.Atoi(last)
			if fromErr != nil || toErr != nil || from < 0 || to < from {
				return 0
			}
			count += to - from + 1
		}
		return count
	}
	return 0
}
