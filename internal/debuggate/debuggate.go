// Package debuggate answers whether debug output is wanted by a real sink.
//
// The console's Logs buffer enables Debug at every level, so a logger built
// on top of it reports Enabled(Debug) even at the normal Info level, and a
// call site that guards its debug work with logger.Enabled pays for that work
// (allocations, timers) for nothing. The app installs the configured sink's
// level here; call sites ask Enabled instead of the logger alone.
package debuggate

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

var gate atomic.Pointer[func(context.Context) bool]

// Set installs the check for the configured level. Pass nil to remove it.
func Set(fn func(context.Context) bool) {
	if fn == nil {
		gate.Store(nil)
		return
	}
	gate.Store(&fn)
}

// Enabled reports whether a Debug record on log would reach a sink that wants
// it: the installed gate (if any) and log itself must both allow Debug.
func Enabled(ctx context.Context, log *slog.Logger) bool {
	if g := gate.Load(); g != nil && !(*g)(ctx) {
		return false
	}
	return log != nil && log.Enabled(ctx, slog.LevelDebug)
}

// Start samples the clock only for an operation that will emit a debug record.
func Start(ctx context.Context, log *slog.Logger) time.Time {
	if Enabled(ctx, log) {
		return time.Now()
	}
	return time.Time{}
}
