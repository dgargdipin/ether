package core

import "context"

type usenetReadKey struct{}
type usenetReadAheadKey struct{}
type interruptiblePrefetchKey struct{}

// WithInterruptiblePrefetch allows playback to reclaim a socket held by this
// prefetch. The fetcher requeues interrupted work behind waiting playback.
func WithInterruptiblePrefetch(ctx context.Context) context.Context {
	return context.WithValue(ctx, interruptiblePrefetchKey{}, true)
}

// InterruptiblePrefetch reports whether the caller opted into yielding.
func InterruptiblePrefetch(ctx context.Context) bool {
	return ctx.Value(interruptiblePrefetchKey{}) == true
}

// WithUsenetRead installs a playback admission callback for a foreground
// article fetch. Cached reads never call it.
func WithUsenetRead(ctx context.Context, admit func(context.Context) error) context.Context {
	return context.WithValue(ctx, usenetReadKey{}, admit)
}

// UsenetRead returns the admission callback for a foreground article fetch.
func UsenetRead(ctx context.Context) func(context.Context) error {
	admit, _ := ctx.Value(usenetReadKey{}).(func(context.Context) error)
	return admit
}

// WithUsenetReadAhead allows playback read-ahead only once a cache miss has
// obtained admission. Explicit background jobs use their own scheduling.
func WithUsenetReadAhead(ctx context.Context, allowed func() bool) context.Context {
	return context.WithValue(ctx, usenetReadAheadKey{}, allowed)
}

func UsenetReadAheadAllowed(ctx context.Context) bool {
	allowed, _ := ctx.Value(usenetReadAheadKey{}).(func() bool)
	return allowed == nil || allowed()
}

// UsenetArticleSource identifies sources that report foreground network use
// through WithUsenetRead. Their origin alone does not establish network use.
type UsenetArticleSource interface {
	UsesUsenetReadCallback() bool
}

type usenetWindowHeadKey struct{}

// WithUsenetWindowHead supplies a predicate for the oldest outstanding
// article of a foreground read whose near read-ahead window is full.
func WithUsenetWindowHead(ctx context.Context, ready func() bool) context.Context {
	return context.WithValue(ctx, usenetWindowHeadKey{}, ready)
}

// UsenetWindowHead returns the predicate, if this fetch can block a read.
func UsenetWindowHead(ctx context.Context) func() bool {
	ready, _ := ctx.Value(usenetWindowHeadKey{}).(func() bool)
	return ready
}

type independentUsenetLiveKey struct{}

// WithIndependentUsenetLive gives a demand hedge its own live BODY instead
// of joining the speculative transfer that already used its share window.
func WithIndependentUsenetLive(ctx context.Context) context.Context {
	return context.WithValue(ctx, independentUsenetLiveKey{}, true)
}

func IndependentUsenetLive(ctx context.Context) bool {
	return ctx.Value(independentUsenetLiveKey{}) == true
}
