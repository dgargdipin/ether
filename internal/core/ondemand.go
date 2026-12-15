package core

import (
	"context"
	"sync"
)

// On-demand stream links (Release.StreamOnDemand) make their source fetch
// the release when opened: a Stremio add-on that resolves a torrent on its
// debrid account, or queues and imports an NZB, on every request. Ether
// opens one such link at a time and only for work a viewer or the owner is
// waiting on, so a Play costs the source one release while it plays.

// OpensOnDemand reports whether reading r opens an on-demand stream link.
func (r Release) OpensOnDemand() bool {
	return r.StreamOnDemand && r.StreamURL != "" && r.Protocol == ProtocolHTTP
}

type noOnDemandKey struct{}

// WithoutOnDemandStreams marks ctx as work that must not open on-demand
// stream links although it is not speculative, such as a client's
// file-availability check on a detail page.
func WithoutOnDemandStreams(ctx context.Context) context.Context {
	return context.WithValue(ctx, noOnDemandKey{}, true)
}

type onDemandAvailabilityKey struct{}

// WithOnDemandStreamsForAvailability marks ctx as the client's
// file-availability check with the owner's "let availability checks open
// add-on streams" setting on. That one check may open on-demand add-on
// stream links within its existing timeouts and concurrency limits even
// though it is speculative warm-up work that otherwise must not. The mark is
// granted to no other work — not warm-ups, prefetch, discovery or background
// checks — and the caller sets it only when the setting is on. When off, the
// check is marked WithoutOnDemandStreams instead and answers ErrForegroundOnly.
func WithOnDemandStreamsForAvailability(ctx context.Context) context.Context {
	return context.WithValue(ctx, onDemandAvailabilityKey{}, true)
}

// onDemandStreamsForAvailability reports whether ctx is that one check.
func onDemandStreamsForAvailability(ctx context.Context) bool {
	v, _ := ctx.Value(onDemandAvailabilityKey{}).(bool)
	return v
}

// MarkedWithoutOnDemand reports the WithoutOnDemandStreams mark, for the
// lane shadow.
func MarkedWithoutOnDemand(ctx context.Context) bool {
	v, _ := ctx.Value(noOnDemandKey{}).(bool)
	return v
}

// MarkedOnDemandForAvailability reports the WithOnDemandStreamsForAvailability
// mark, for the lane shadow.
func MarkedOnDemandForAvailability(ctx context.Context) bool {
	return onDemandStreamsForAvailability(ctx)
}

// OnDemandStreamsAllowed reports whether ctx may open an on-demand stream
// link: Play, failover and the owner's own checks may, and a
// WithOnDemandStreamsForAvailability file-availability check may when the
// owner enabled it. Speculative indexer work (warm-ups, prefetch, detail
// discovery), background checks and work marked WithoutOnDemandStreams may
// not; they answer ErrForegroundOnly.
func OnDemandStreamsAllowed(ctx context.Context) bool {
	if v, _ := ctx.Value(noOnDemandKey{}).(bool); v {
		return false
	}
	if onDemandStreamsForAvailability(ctx) {
		return true
	}
	return !SpeculativeIndexerWork(ctx) && !IsBackgroundCheck(ctx)
}

// onDemandWarm is the one add-on stream a warm-up with strong play intent
// may open (WithOnDemandWarm). It is granted at most once per warm-up.
type onDemandWarm struct {
	mu      sync.Mutex
	admit   func(Release) bool
	used    bool
	granted string
}

type onDemandWarmKey struct{}

// WithOnDemandWarm marks speculative work that follows a strong play intent
// (an Up Next or next-episode warm-up, a detail page held by a device with
// known caps). Such work may open exactly one on-demand stream link: the
// top-ranked candidate, only when its add-on reports the release cached on
// a debrid service (no import or download is queued), and only when admit
// (the caller's per-viewer and per-add-on budgets; nil admits) agrees.
// Nothing else changes: a failed or refused add-on stream is never followed
// by a second one in the background.
func WithOnDemandWarm(ctx context.Context, admit func(Release) bool) context.Context {
	return context.WithValue(ctx, onDemandWarmKey{}, &onDemandWarm{admit: admit})
}

// OnDemandCached reports whether an add-on marks r cached on a debrid
// service and nothing about it is uncached: opening it queues no import or
// download. A Usenet-importing add-on never marks its streams that way, so
// such streams are never warmed or hedged.
func OnDemandCached(r Release) bool {
	return r.OpensOnDemand() && len(r.DebridCached) > 0 && !r.AddonMarkedUncached()
}

// OnDemandAllowedAt reports whether ctx may open r, an on-demand stream link
// ranked at position rank (0 is the top candidate) of a Resolve. Work
// OnDemandStreamsAllowed admits may; a WithOnDemandWarm warm-up may open the
// one top-ranked, cached candidate its budgets admit; nothing else may.
func OnDemandAllowedAt(ctx context.Context, r Release, rank int) bool {
	if OnDemandStreamsAllowed(ctx) {
		return true
	}
	if v, _ := ctx.Value(noOnDemandKey{}).(bool); v || IsBackgroundCheck(ctx) {
		return false
	}
	w, _ := ctx.Value(onDemandWarmKey{}).(*onDemandWarm)
	if w == nil || rank != 0 || r.ID == "" || !OnDemandCached(r) {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.used {
		return w.granted == r.ID
	}
	if w.admit != nil && !w.admit(r) {
		w.used = true // refused once: never a later or lower candidate
		return false
	}
	w.used, w.granted = true, r.ID
	return true
}

// OnDemandWarmGranted reports whether ctx's warm-up was granted r's link by
// OnDemandAllowedAt; the source opening the link checks it.
func OnDemandWarmGranted(ctx context.Context, r Release) bool {
	if v, _ := ctx.Value(noOnDemandKey{}).(bool); v || IsBackgroundCheck(ctx) {
		return false
	}
	w, _ := ctx.Value(onDemandWarmKey{}).(*onDemandWarm)
	if w == nil || r.ID == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.used && w.granted == r.ID
}

// OnDemandPlay owns add-on acquisition state across resolution, startup
// fallback and recovery for one Play.
type OnDemandPlay struct {
	mu      sync.Mutex
	seen    map[string]bool
	active  context.CancelFunc
	stopped bool
	pending bool
	opaque  bool
}

type onDemandPlayKey struct{}

func WithOnDemandPlay(ctx context.Context, play *OnDemandPlay) context.Context {
	return context.WithValue(ctx, onDemandPlayKey{}, play)
}

func OnDemandPlayFrom(ctx context.Context) *OnDemandPlay {
	play, _ := ctx.Value(onDemandPlayKey{}).(*OnDemandPlay)
	return play
}

// Cancel stops the current acquisition and closes admission for this Play.
func (p *OnDemandPlay) Cancel() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	if p.active != nil {
		p.active()
	}
}

// BeginOnDemandOpen reserves the only acquisition slot and remembers identities
// before issuing the GET. An opaque link may be the first acquisition, since
// there is no way to rule out a duplicate submission behind a second link.
func BeginOnDemandOpen(ctx context.Context, r Release) (context.Context, func(bool), error) {
	if err := ctx.Err(); err != nil {
		return ctx, nil, err
	}
	p := OnDemandPlayFrom(ctx)
	if p == nil {
		return ctx, func(bool) {}, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped || ctx.Err() != nil {
		return ctx, nil, context.Canceled
	}
	if p.pending {
		return ctx, nil, ErrPreparing
	}
	keys := make([]string, 0, 2)
	for _, key := range []string{r.InfoHash, r.ContentID} {
		if key != "" {
			keys = append(keys, key)
		}
	}
	if p.active != nil || p.opaque || (len(keys) == 0 && len(p.seen) > 0) {
		return ctx, nil, ErrNotAvailable
	}
	for _, key := range keys {
		if p.seen[key] {
			return ctx, nil, ErrNotAvailable
		}
	}
	if p.seen == nil {
		p.seen = make(map[string]bool)
	}
	for _, key := range keys {
		p.seen[key] = true
	}
	p.opaque = len(keys) == 0
	work, cancel := context.WithCancel(ctx)
	p.active = cancel
	return work, func(pending bool) {
		cancel()
		p.mu.Lock()
		p.pending = pending
		p.active = nil
		p.mu.Unlock()
	}, nil
}

// AddonMarkedUncached includes explicit cache hints and provider labels
// already carried by older release records.
func (r Release) AddonMarkedUncached() bool {
	return r.StreamUncached || len(r.DebridUncached) > 0
}

// SingleOnDemandAddon identifies a pool consisting entirely of one add-on's
// playback links.
func SingleOnDemandAddon(releases []Release) string {
	if len(releases) == 0 || releases[0].IndexerID == "" {
		return ""
	}
	id := releases[0].IndexerID
	for _, r := range releases {
		if !r.OpensOnDemand() || r.IndexerID != id {
			return ""
		}
	}
	return id
}
