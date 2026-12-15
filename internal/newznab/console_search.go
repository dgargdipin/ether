package newznab

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

type searchFallbackKey struct{}

type searchFallbacks struct {
	stop         context.Context
	cancel       context.CancelFunc
	accept       func([]core.Release) bool
	prowlarrOnly bool
}

// UntilConsoleMatch lets a console search cancel alternate queries once a
// completed source answer contains a release the resolver can use. Every
// source still gets its initial query, including those waiting for a slot.
func UntilConsoleMatch(ctx context.Context, accept func([]core.Release) bool) (context.Context, context.CancelFunc, func() bool) {
	return untilSearchMatch(ctx, accept, false)
}

// UntilPlaybackMatch cancels Prowlarr alternates once a completed source
// answer contains a playback candidate. Primary queries keep running.
func UntilPlaybackMatch(ctx context.Context, accept func([]core.Release) bool) (context.Context, context.CancelFunc, func() bool) {
	return untilSearchMatch(ctx, accept, true)
}

func untilSearchMatch(ctx context.Context, accept func([]core.Release) bool, prowlarrOnly bool) (context.Context, context.CancelFunc, func() bool) {
	stop, cancel := context.WithCancel(ctx)
	return context.WithValue(ctx, searchFallbackKey{}, searchFallbacks{stop: stop, cancel: cancel, accept: accept, prowlarrOnly: prowlarrOnly}), cancel, func() bool { return stop.Err() != nil }
}

func (f searchFallbacks) appliesTo(c *Client) bool {
	return f.stop != nil && (!f.prowlarrOnly || c.isProwlarr())
}

func (f searchFallbacks) answered(rs []core.Release) {
	if f.stop.Err() == nil && len(rs) > 0 && f.accept(rs) {
		f.cancel()
	}
}

func (f searchFallbacks) context(ctx context.Context) (context.Context, func()) {
	alt, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(f.stop, cancel)
	if f.stop.Err() != nil {
		cancel()
	}
	return alt, func() {
		stop()
		cancel()
	}
}
