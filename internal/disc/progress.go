package disc

import "context"

type preparationProgressKey struct{}

type preparationProgressFunc func(string, *float64)

func withPreparationProgress(ctx context.Context, report preparationProgressFunc) context.Context {
	return context.WithValue(ctx, preparationProgressKey{}, report)
}

// ReportPreparation updates the visible preparing scene when ctx belongs to a
// disc session. A negative progress value omits the optional numeric fraction.
func ReportPreparation(ctx context.Context, hint string, progress float64) {
	report, _ := ctx.Value(preparationProgressKey{}).(preparationProgressFunc)
	if report == nil {
		return
	}
	if progress < 0 {
		report(hint, nil)
		return
	}
	progress = min(max(progress, 0), 1)
	report(hint, &progress)
}
