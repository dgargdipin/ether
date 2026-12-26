package transcode

import (
	"runtime/debug"
	"testing"

	"github.com/braedonsaunders/ether/internal/hoststat"
)

// 4K channels need a machine sold with 16 GB, which reports a little less.
func TestUHDChannelNeedsA16GBMachine(t *testing.T) {
	previous := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(previous) })
	machine := func(reported uint64) int64 {
		limit, _ := hoststat.MemoryLimit("", 0, reported)
		return limit
	}
	container := func(size uint64) int64 {
		limit, _ := hoststat.MemoryLimit("", size, 64<<30)
		return limit
	}
	for _, tc := range []struct {
		name  string
		limit int64 // what Ether may use
		uhd   bool
	}{
		{"5 GiB", 5 << 30, false},
		{"7 GiB", 7 << 30, true},
		{"a machine with 8 GB", machine(7900 << 20), false},
		{"a machine with 12 GB", machine(11700 << 20), false},
		{"a machine that reports 13.6 GiB", machine(13926 << 20), false},
		{"a machine with 16 GB", machine(15400 << 20), true},
		{"a container with 8 GiB", container(8 << 30), false},
		{"a container with 9 GiB", container(9 << 30), false},
		{"a container with 10 GiB", container(10 << 30), true},
	} {
		debug.SetMemoryLimit(tc.limit)
		if got := (&Manager{}).UHDChannelMemory(); got != tc.uhd {
			t.Errorf("%s, Ether may use %d MiB: 4K channels %t, want %t", tc.name, tc.limit>>20, got, tc.uhd)
		}
	}
}
