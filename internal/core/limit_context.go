package core

import (
	"context"
	"errors"
	"sync"
)

// limitReached is the cause of a context that ended because its time limit
// (usenetHealthDeadline, localStartupDeadline) was used up.
type limitReached struct{ cause error }

func (e limitReached) Error() string { return e.cause.Error() }
func (e limitReached) Unwrap() error { return e.cause }

// limitSource ends with a timeout when its cause is limitReached, and like
// its parent otherwise. It has one derived context, made by newLimitContext.
type limitSource struct {
	context.Context
	// done is a channel of its own: with the parent's, the derived context
	// would register there and copy its plain cancellation.
	done     chan struct{}
	end      func() // ends the derived context
	finished sync.Once
}

func (l *limitSource) Done() <-chan struct{} { return l.done }

func (l *limitSource) Err() error {
	if errors.As(context.Cause(l.Context), new(limitReached)) {
		return context.DeadlineExceeded
	}
	return l.Context.Err()
}

// AfterFunc is how the context package registers the derived context, once,
// before newLimitContext returns. finish calls f, whoever ends first.
func (l *limitSource) AfterFunc(f func()) func() bool {
	l.end = f
	return func() bool { return false }
}

// finish returns once the derived context has ended with the reason.
func (l *limitSource) finish() {
	l.finished.Do(func() {
		l.end()
		close(l.done)
	})
}

// newLimitContext returns a context for a time limit that can stand still
// for a while. The standard library lets only its own contexts report a
// timeout to everything derived from them; from any other one the steps of a
// check copy a plain cancellation, and an expired limit looks like a viewer
// who left. So the result is a standard context, which takes the reason
// from a limitSource behind it.
func newLimitContext(parent context.Context) (context.Context, context.CancelCauseFunc) {
	inner, cancel := context.WithCancelCause(parent)
	source := &limitSource{Context: inner, done: make(chan struct{})}
	ctx, stop := context.WithCancel(source)
	context.AfterFunc(inner, source.finish) // the parent ended
	if inner.Err() != nil {
		source.finish()
	}
	return ctx, func(cause error) {
		cancel(cause)
		source.finish()
		stop() // it has ended; this releases nothing more
	}
}
