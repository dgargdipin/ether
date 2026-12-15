//go:build !windows

package problems

import (
	"context"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/shirou/gopsutil/v4/host"
)

func hostBootID(ctx context.Context) string {
	if runtime.GOOS == "linux" {
		data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(data))
	}
	bootTime, err := host.BootTimeWithContext(ctx)
	if err != nil || bootTime == 0 {
		return ""
	}
	return strconv.FormatUint(bootTime, 10)
}
