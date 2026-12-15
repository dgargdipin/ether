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
	"sync"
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
	if g := gate.Load(); g != nil && !(*g)(ctx) && !focused(ctx) {
		return false
	}
	return log != nil && log.Enabled(ctx, slog.LevelDebug)
}

// Focus lets debug output through for one scope (for example
// "title:12345") until the given time, whatever the configured level. The
// Problems detector uses it to capture more detail the next time a repeated
// problem happens. At most MaxFocus scopes are held; the one ending soonest
// makes room for a new one.
func Focus(scope string, until time.Time) {
	if scope == "" {
		return
	}
	focus.mu.Lock()
	defer focus.mu.Unlock()
	if focus.until == nil {
		focus.until = map[string]time.Time{}
	}
	now := time.Now()
	for s, t := range focus.until {
		if !t.After(now) {
			delete(focus.until, s)
		}
	}
	if _, ok := focus.until[scope]; !ok && len(focus.until) >= MaxFocus {
		var soonest string
		for s, t := range focus.until {
			if soonest == "" || t.Before(focus.until[soonest]) {
				soonest = s
			}
		}
		delete(focus.until, soonest)
	}
	focus.until[scope] = until
	focus.active.Store(int32(len(focus.until)))
}

// Unfocus ends a scope started by Focus.
func Unfocus(scope string) {
	focus.mu.Lock()
	defer focus.mu.Unlock()
	delete(focus.until, scope)
	focus.active.Store(int32(len(focus.until)))
}

// Focused reports whether scope currently has debug output turned on.
func Focused(scope string) bool {
	if focus.active.Load() == 0 {
		return false
	}
	focus.mu.Lock()
	defer focus.mu.Unlock()
	t, ok := focus.until[scope]
	return ok && time.Now().Before(t)
}

// WithScope names the scopes work under ctx belongs to, so Focus can turn
// on its debug output. Cheap when nothing is focused: it only stores values.
func WithScope(ctx context.Context, scopes ...string) context.Context {
	if len(scopes) == 0 {
		return ctx
	}
	prev, _ := ctx.Value(scopeKey{}).([]string)
	return context.WithValue(ctx, scopeKey{}, append(append([]string(nil), prev...), scopes...))
}

// MaxFocus bounds how many scopes can be focused at once.
const MaxFocus = 64

type scopeKey struct{}

var focus struct {
	mu     sync.Mutex
	until  map[string]time.Time
	active atomic.Int32
}

func focused(ctx context.Context) bool {
	if focus.active.Load() == 0 || ctx == nil {
		return false
	}
	scopes, _ := ctx.Value(scopeKey{}).([]string)
	for _, s := range scopes {
		if Focused(s) {
			return true
		}
	}
	return false
}

// Start samples the clock only for an operation that will emit a debug record.
func Start(ctx context.Context, log *slog.Logger) time.Time {
	if Enabled(ctx, log) {
		return time.Now()
	}
	return time.Time{}
}
