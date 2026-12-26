package newznab

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
)

// capsRequest reads the caps carrier: the caller's context and background
// class. A caps fetch is never nested in another.
func capsRequest(ctx context.Context) (caller context.Context, background, caps bool) {
	if caller, ok := ctx.Value(capsRequestKey{true}).(context.Context); ok {
		return caller, true, true
	}
	caller, caps = ctx.Value(capsRequestKey{false}).(context.Context)
	return caller, false, caps
}

// indexerLane is the caller's lane at the indexer budgets: through a caps
// fetch, which is re-tagged caps, the lane of its caller.
func indexerLane(ctx context.Context) lane.Read {
	if caller, _, caps := capsRequest(ctx); caps {
		ctx = caller
	}
	r := lane.Of(ctx)
	r.KnownSourcesOnly = core.WarmingUsesKnownSources(ctx) && !core.NextEpisodeDownload(ctx)
	return r
}

// paceLane is the lane the pacer class is read from. It reads the
// request's own context, as the pacer always has: a caps fetch's fallback
// request is paced as a caps request, not as its caller. It leaves out the
// next-episode mark, which the pacer has never read: a first-play probe for
// the next episode is paced as the Play it is tagged as.
func paceLane(ctx context.Context) lane.Read {
	r := lane.Of(ctx)
	return lane.FromMarks(r.Marks&^lane.MarkNextEpisode, r.Purpose)
}

// paceShadowRead is r as the pace site reports it. Whether a Play is
// vouched for comes from the caller's lane, as at the other indexer sites,
// so a caps fallback for a detail, availability or feed caller, which r
// reads as an untagged Play, is not counted as an unmarked Play.
func paceShadowRead(ctx context.Context, r lane.Read) lane.Read {
	carried := indexerLane(ctx)
	r.Marked = carried.Marked || carried.Lane != lane.Play
	return r
}

// liveSearchRefused reports the cached-answers-only decision.
func liveSearchRefused(ctx context.Context, cacheOnly bool) bool {
	r := indexerLane(ctx)
	r.CachedOnly = cacheOnly
	lane.Shadow(lane.SiteCacheOnly, r, lane.LiveSearch, lane.Indexer, lane.Bool(!cacheOnly))
	return cacheOnly
}

// rescueAllowed applies the same gate at fleet and client entry points.
func rescueAllowed(ctx context.Context, site lane.Site) bool {
	r := indexerLane(ctx)
	r.CachedOnly = core.CachedIndexerSearch(ctx)
	// The indexer does not use the next-episode account acquisition lane.
	r.Lane = paceLane(ctx).Lane
	allowed := lane.Decide(r, lane.Rescue, lane.Indexer)
	lane.Shadow(site, r, lane.Rescue, lane.Indexer, allowed)
	return allowed == lane.Yes
}

// Kept background reads cannot spend a grab, even with a speculative
// grant. The lane is read before
// that check, so a promotion between the two shows as a difference without
// the promoted mark.
func grabPermitted(ctx context.Context) bool {
	r := indexerLane(ctx)
	allowed := !backgroundSearch(ctx)
	if !allowed && !core.KeptBackground(ctx) {
		r.Granted = core.SpeculativeGrabsAllowed(ctx)
		allowed = r.Granted
	}
	lane.Shadow(lane.SiteGrab, r, lane.Grab, lane.Indexer, lane.Bool(allowed))
	return allowed
}

// shareCell is the speculative share speculativeRoom holds a request to.
func shareCell(ctx context.Context, kind string) lane.Cell {
	if core.WarmingUsesKnownSources(ctx) && !(kind == "grab" && core.NextEpisodeDownload(ctx)) {
		return lane.ShareNone
	}
	switch usagePurpose(ctx) {
	case core.IndexerPurposeDetail:
		return lane.ShareDetail
	case core.IndexerPurposeWarmup:
		return lane.ShareWarm
	case core.IndexerPurposeAvailability:
		if kind == "grab" {
			return lane.ShareWarm
		}
	}
	return lane.ShareNone
}
