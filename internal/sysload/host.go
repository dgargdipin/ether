package sysload

import (
	"context"
	"errors"
	"os"
	"regexp"
	"runtime"
	"strings"

	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
	"github.com/shirou/gopsutil/v4/net"
	"github.com/shirou/gopsutil/v4/process"
)

// hostSource reads the real machine.
type hostSource struct{}

func (hostSource) Counters(ctx context.Context) (Counters, error) {
	var c Counters
	times, err := cpu.TimesWithContext(ctx, false)
	if err != nil {
		return c, err
	}
	if len(times) == 0 {
		return c, errors.New("no CPU times reported")
	}
	c.CPUTotal, c.CPUBusy = cpuTotals(times[0], runtime.GOOS)

	vm, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return c, err
	}
	c.MemTotal = vm.Total
	// Used means "not available": caches the OS would hand back count as free.
	if vm.Available <= vm.Total {
		c.MemUsed = vm.Total - vm.Available
	}
	if sw, err := mem.SwapMemoryWithContext(ctx); err == nil {
		c.SwapUsed, c.SwapTotal = sw.Used, sw.Total
	}

	c.NetworkMissing = true
	if nics, err := net.IOCountersWithContext(ctx, true); err == nil {
		c.NetworkMissing = false
		c.Interfaces = make(map[string]InterfaceCounters, len(nics))
		for _, n := range nics {
			if physical(n.Name) {
				c.Interfaces[n.Name] = InterfaceCounters{Rx: n.BytesRecv, Tx: n.BytesSent}
			}
		}
	}

	c.ProcCPUMissing = true
	if p, err := process.NewProcessWithContext(ctx, int32(os.Getpid())); err == nil {
		if pt, err := p.TimesWithContext(ctx); err == nil {
			c.ProcCPU = pt.User + pt.System
			c.ProcCPUMissing = false
		}
		if mi, err := p.MemoryInfoWithContext(ctx); err == nil {
			c.ProcRSS = mi.RSS
		}
	}

	// Windows has no load average; gopsutil would emulate one with a
	// background counter we don't need.
	if runtime.GOOS != "windows" {
		if l, err := load.AvgWithContext(ctx); err == nil {
			c.Load = []float64{l.Load1, l.Load5, l.Load15}
		}
	}
	return c, nil
}

func cpuTotals(t cpu.TimesStat, goos string) (total, busy float64) {
	if goos == "linux" {
		total, idle := hoststat.LinuxCPUTotals([]float64{
			t.User, t.Nice, t.System, t.Idle, t.Iowait, t.Irq, t.Softirq, t.Steal,
		})
		return total, total - idle
	}
	total = t.User + t.Nice + t.System + t.Idle + t.Iowait + t.Irq +
		t.Softirq + t.Steal + t.Guest + t.GuestNice
	return total, total - t.Idle - t.Iowait
}

func (hostSource) GPUs(ctx context.Context) ([]GPU, error) { return readGPUs(ctx) }

// virtualNICs prefix interfaces whose traffic also crosses a physical one
// (loopback, container bridges, VPN tunnels), so counting them would
// double it.
var virtualNICs = []string{
	"veth", "docker", "br-", "virbr", "vmnet", "vboxnet", "bridge", "cni", "flannel",
	"cali", "kube", "tun", "tap", "utun", "wg", "tailscale", "zt", "awdl", "llw", "anpi", "gif", "stf",
	"isatap", "teredo", "vethernet", "loopback",
}

var loopbackNIC = regexp.MustCompile(`^lo[0-9]*$`)

func physical(name string) bool {
	low := strings.ToLower(name)
	if loopbackNIC.MatchString(low) {
		return false
	}
	for _, p := range virtualNICs {
		if strings.HasPrefix(low, p) {
			return false
		}
	}
	return true
}
