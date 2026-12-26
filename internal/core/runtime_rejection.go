package core

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// RejectedRuntime returns the measured length and the expected length from a
// runtime verdict. Older verdicts kept only the rounded lengths in the reason.
func (r Release) RejectedRuntime() (measured, expected time.Duration) {
	var actual, want int
	reason := strings.ReplaceAll(r.RuntimeRejection, "doesn't", "doesn’t")
	if n, err := fmt.Sscanf(reason, "Runtime %d min doesn’t match the expected %d min", &actual, &want); n != 2 || err != nil || actual <= 0 || want <= 0 {
		return 0, 0
	}
	measured = r.RuntimeRejectionDuration
	if measured <= 0 {
		measured = time.Duration(actual) * time.Minute
	}
	return measured, time.Duration(want) * time.Minute
}

type runtimeReprobeKey struct{}

type runtimeReprobe struct {
	key   RatingKey
	allow func(Release) bool
}

// WithRuntimeReprobe lets one source selection recheck eligible runtime
// verdicts without removing them from Availability before new probes agree.
func WithRuntimeReprobe(ctx context.Context, key RatingKey, allow func(Release) bool) context.Context {
	return context.WithValue(ctx, runtimeReprobeKey{}, runtimeReprobe{key, allow})
}

func CanReprobeRuntime(ctx context.Context, key RatingKey, rejected Release) bool {
	reprobe, ok := ctx.Value(runtimeReprobeKey{}).(runtimeReprobe)
	return ok && reprobe.key == key && reprobe.allow(rejected)
}
