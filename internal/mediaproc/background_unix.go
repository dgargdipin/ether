//go:build !windows

package mediaproc

import (
	"context"
	"time"
)

// BackgroundCommandContext runs an owned media tool at reduced CPU priority.
func BackgroundCommandContext(ctx context.Context, timeout time.Duration, name string, args ...string) *Cmd {
	return CommandContext(ctx, timeout, "nice", append([]string{"-n", "10", name}, args...)...)
}
