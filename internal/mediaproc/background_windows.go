package mediaproc

import (
	"context"
	"time"

	"golang.org/x/sys/windows"
)

// BackgroundCommandContext runs an owned media tool at reduced CPU priority.
func BackgroundCommandContext(ctx context.Context, timeout time.Duration, name string, args ...string) *Cmd {
	cmd := CommandContext(ctx, timeout, name, args...)
	cmd.SysProcAttr.CreationFlags |= windows.BELOW_NORMAL_PRIORITY_CLASS
	return cmd
}
