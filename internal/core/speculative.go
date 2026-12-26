package core

import (
	"context"
	"sync/atomic"
)

type speculativeKey struct{}

// WithSpeculative marks ctx as speculative work: a warm-up for a title
// nobody has pressed Play on yet. The returned promote clears the mark
// when a Play takes the work over, so from then on it runs as a real play.
func WithSpeculative(ctx context.Context) (context.Context, func()) {
	flag := new(atomic.Bool)
	flag.Store(true)
	return context.WithValue(ctx, speculativeKey{}, flag), func() { flag.Store(false) }
}

// SpeculativePromoted reports whether ctx was speculative work a Play has
// since taken over, for the lane shadow's census.
func SpeculativePromoted(ctx context.Context) bool {
	flag, _ := ctx.Value(speculativeKey{}).(*atomic.Bool)
	return flag != nil && !flag.Load()
}

// IsSpeculative reports whether ctx is still speculative work.
func IsSpeculative(ctx context.Context) bool {
	flag, _ := ctx.Value(speculativeKey{}).(*atomic.Bool)
	return flag != nil && flag.Load()
}

type explicitPlayKey struct{}

// playMark is one explicit-Play flag. A mark made for shared work (a
// preparation flight) also reads as set when the work it runs inside is.
type playMark struct {
	set       atomic.Bool
	parent    *playMark
	downloads atomic.Int64
}

// SharedPlayDownloads is how many NZBs one press of Play may fetch before the
// next ones wait for each other. Indexers count every download, and a title
// with many damaged copies must not use up a day's allowance at once.
const SharedPlayDownloads = 14

// PlayDownloads counts the NZBs fetched for the press of Play that ctx
// belongs to, across every search for a copy it makes. It is nil without one.
func PlayDownloads(ctx context.Context) *atomic.Int64 {
	m := playMarkFrom(ctx)
	if m == nil {
		return nil
	}
	for m.parent != nil {
		m = m.parent
	}
	return &m.downloads
}

func (m *playMark) isSet() bool {
	for ; m != nil; m = m.parent {
		if m.set.Load() {
			return true
		}
	}
	return false
}

// WithExplicitPlay marks ctx as a viewer pressing Play. Work that runs on
// it, or on a context detached from it, reads ExplicitPlay as true.
func WithExplicitPlay(ctx context.Context) context.Context {
	m := &playMark{parent: playMarkFrom(ctx)}
	m.set.Store(true)
	return context.WithValue(ctx, explicitPlayKey{}, m)
}

// WithExplicitPlayLatch gives work several callers share its own mark. It
// reads as set when ctx is an explicit Play, and from the moment the
// returned latch is called (an explicit Play joined). It is never cleared.
func WithExplicitPlayLatch(ctx context.Context) (context.Context, func()) {
	m := &playMark{parent: playMarkFrom(ctx)}
	return context.WithValue(ctx, explicitPlayKey{}, m), func() { m.set.Store(true) }
}

// WithoutExplicitPlay detaches ctx from every explicit-Play mark: work on
// it reads ExplicitPlay as false, whatever the marks ctx was made from do
// later (a latch fired after it).
func WithoutExplicitPlay(ctx context.Context) context.Context {
	return context.WithValue(ctx, explicitPlayKey{}, (*playMark)(nil))
}

// ExplicitPlay reports whether ctx is a viewer's explicit Play, or work an
// explicit Play joined. It is false unless WithExplicitPlay set it.
func ExplicitPlay(ctx context.Context) bool {
	return playMarkFrom(ctx).isSet()
}

func playMarkFrom(ctx context.Context) *playMark {
	m, _ := ctx.Value(explicitPlayKey{}).(*playMark)
	return m
}

type suppressPlayCacheHintsKey struct{}

// WithoutPlayCacheHints skips the extra cache-hint lookup for playback
// negotiation that clients can also send for items they are about to queue.
func WithoutPlayCacheHints(ctx context.Context) context.Context {
	return context.WithValue(ctx, suppressPlayCacheHintsKey{}, true)
}

func PlayCacheHintsSuppressed(ctx context.Context) bool {
	suppressed, _ := ctx.Value(suppressPlayCacheHintsKey{}).(bool)
	return suppressed
}

// ClientQualityCap is the quality ceiling a client declared on the request
// that opened a play (a Plex videoResolution or maxVideoBitrate limit, not a
// server default). Zero fields mean no declared limit.
type ClientQualityCap struct {
	Height      int
	BitrateKbps int
}

// Set reports whether the client declared any ceiling.
func (c ClientQualityCap) Set() bool { return c.Height > 0 || c.BitrateKbps > 0 }

type clientQualityCapKey struct{}

// WithClientQualityCap records the client's declared quality ceiling on ctx.
// A cap with no limits leaves ctx unchanged.
func WithClientQualityCap(ctx context.Context, c ClientQualityCap) context.Context {
	if !c.Set() {
		return ctx
	}
	return context.WithValue(ctx, clientQualityCapKey{}, c)
}

// ClientQualityCapFrom returns the declared ceiling on ctx, or the zero value.
func ClientQualityCapFrom(ctx context.Context) ClientQualityCap {
	c, _ := ctx.Value(clientQualityCapKey{}).(ClientQualityCap)
	return c
}

type viewerChoiceTitleOnlyKey struct{}

// WithViewerChoiceTitleOnly asks RecordViewerChoice to save the title row
// only, leaving the show-level profile preference alone.
func WithViewerChoiceTitleOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, viewerChoiceTitleOnlyKey{}, true)
}

// ViewerChoiceTitleOnly reports whether ctx came from WithViewerChoiceTitleOnly.
func ViewerChoiceTitleOnly(ctx context.Context) bool {
	v, _ := ctx.Value(viewerChoiceTitleOnlyKey{}).(bool)
	return v
}
