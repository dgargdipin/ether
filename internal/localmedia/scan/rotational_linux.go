//go:build linux

package scan

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// rotationalClass reads /sys/block/*/queue/rotational via the device node
// holding path. 1 = spinning disk, 0 = SSD.
func rotationalClass(path string) DeviceClass {
	info, err := os.Stat(path)
	if err != nil {
		return ClassUnknown
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ClassUnknown
	}
	major, minor := linuxDevMajorMinor(uint64(st.Dev))
	dev := filepath.Join("/sys/dev/block", fmt.Sprintf("%d:%d", major, minor))
	// /sys/dev/block/M:m is a symlink into /sys/devices/.../block/<disk>/<part>.
	// Resolve it first so walking up reaches the parent disk's queue directory.
	if resolved, err := filepath.EvalSymlinks(dev); err == nil {
		dev = resolved
	}
	dir := dev
	for range 4 {
		data, err := os.ReadFile(filepath.Join(dir, "queue", "rotational"))
		if err == nil {
			if strings.TrimSpace(string(data)) == "1" {
				return ClassRotational
			}
			return ClassSSD
		}
		dir = filepath.Dir(dir)
	}
	return ClassUnknown
}
