package core

import "context"

type sourceSelectionTimingKey struct{}
type preferredDebridHoldKey struct{}

// WithPreferredDebridHoldObserver attaches the current Play's discovery hold observer.
func WithPreferredDebridHoldObserver(ctx context.Context, observe func()) context.Context {
	return context.WithValue(ctx, preferredDebridHoldKey{}, observe)
}

// NotePreferredDebridHold reports that discovery used the extra Debrid window.
func NotePreferredDebridHold(ctx context.Context) {
	if observe, ok := ctx.Value(preferredDebridHoldKey{}).(func()); ok {
		observe()
	}
}

// WithSourceSelectionTiming carries the current Play's timing observer
// through the resolver without coupling it to a frontend or timeline.
func WithSourceSelectionTiming(ctx context.Context, stage func(string) func()) context.Context {
	return context.WithValue(ctx, sourceSelectionTimingKey{}, stage)
}

func SourceSelectionStage(ctx context.Context, stage string) func() {
	if observe, ok := ctx.Value(sourceSelectionTimingKey{}).(func(string) func()); ok {
		return observe(stage)
	}
	return func() {}
}
