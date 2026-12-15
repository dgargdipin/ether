//go:build !linux

package sysload

import (
	"context"
	"time"
)

const intelWindow = time.Second

// readIntelPMU reads Intel GPUs through the Linux i915 PMU only.
func readIntelPMU(context.Context, string, time.Duration) []GPU { return nil }
