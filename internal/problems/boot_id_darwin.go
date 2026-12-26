package problems

import (
	"context"
	"strconv"

	"github.com/google/uuid"
	"github.com/shirou/gopsutil/v4/host"
	"golang.org/x/sys/unix"
)

func hostBootIDs(ctx context.Context) (boot, session string) {
	if value, err := unix.Sysctl("kern.bootsessionuuid"); err == nil {
		if id, err := uuid.Parse(value); err == nil && id != uuid.Nil {
			session = "darwin:" + id.String()
		}
	}
	// Keep the old wall-clock value for reading markers across upgrades.
	if seconds, err := host.BootTimeWithContext(ctx); err == nil && seconds != 0 {
		boot = strconv.FormatUint(seconds, 10)
	}
	return boot, session
}
