package store

import (
	"context"
	"log/slog"
	"time"
)

// restorePhase logs how long one step of a logical restore took. A restore
// of a large library runs for minutes; the debug log shows which table,
// index or component hook the time went to.
func restorePhase(ctx context.Context, phase, name string, start time.Time) {
	slog.DebugContext(ctx, "logical restore phase", "phase", phase, "name", name, "seconds", time.Since(start).Seconds())
}
