package core

import (
	"context"
	"time"
)

type obfuscatedHealthKey struct{}

type obfuscatedHealthBudget struct {
	parent context.Context
	end    time.Time
	onUse  func()
}

// WithObfuscatedHealthBudget lets stream health use a shared playback cutoff
// for releases whose layout requires multi-file identification. The regular
// candidate deadline still applies to other health checkers and layouts.
func WithObfuscatedHealthBudget(ctx, parent context.Context, end time.Time, onUse func()) context.Context {
	return context.WithValue(ctx, obfuscatedHealthKey{}, obfuscatedHealthBudget{parent, end, onUse})
}

// HasObfuscatedHealthBudget reports whether this check can keep planning
// beyond the ordinary health deadline.
func HasObfuscatedHealthBudget(ctx context.Context) bool {
	_, ok := ctx.Value(obfuscatedHealthKey{}).(obfuscatedHealthBudget)
	return ok
}

// ObfuscatedHealthContext retains the check's values and uses the lifetime of
// the candidate rather than the ordinary health timer. A nil cancel means
// the original context still applies.
func ObfuscatedHealthContext(ctx context.Context) (context.Context, context.CancelFunc) {
	budget, ok := ctx.Value(obfuscatedHealthKey{}).(obfuscatedHealthBudget)
	if !ok || ctx.Err() != nil {
		return ctx, nil
	}
	if end, ok := budget.parent.Deadline(); ok && end.Before(budget.end) {
		budget.end = end
	}
	if budget.onUse != nil {
		budget.onUse()
	}
	work, cancel := withUsenetHealthDeadline(context.WithoutCancel(ctx), budget.end, nil)
	end := func() {
		if budget.parent.Err() == context.DeadlineExceeded {
			cancel(limitReached{context.DeadlineExceeded})
		} else {
			cancel(nil)
		}
	}
	stop := context.AfterFunc(budget.parent, end)
	if budget.parent.Err() != nil {
		end()
	}
	return work, func() {
		stop()
		cancel(nil)
	}
}
