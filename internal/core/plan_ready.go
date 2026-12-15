package core

import (
	"context"
	"time"
)

// PlanReadyFunc is told by a foreground release health check that the
// stream plan of releaseID (the main file, its layout and head bytes) is
// built while the article sample is still running. planAfter is how long
// the check took to reach that point.
//
// It may start work that only warms caches; it must not publish anything,
// since the release has not passed yet. It returns the function the check
// calls exactly once with its verdict and total duration, or nil when it
// started nothing. Both run on the health check's goroutine and must not
// block.
type PlanReadyFunc func(releaseID string, nzb []byte, planAfter time.Duration) (verdict func(healthy bool, elapsed time.Duration))

type planReadyKey struct{}

// WithPlanReady makes health checks run under ctx report a ready stream
// plan to fn.
func WithPlanReady(ctx context.Context, fn PlanReadyFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, planReadyKey{}, fn)
}

// PlanReady returns the hook installed by WithPlanReady, or nil.
func PlanReady(ctx context.Context) PlanReadyFunc {
	fn, _ := ctx.Value(planReadyKey{}).(PlanReadyFunc)
	return fn
}
