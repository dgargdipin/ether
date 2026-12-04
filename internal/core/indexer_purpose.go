package core

import "context"

// Indexer purposes say why an indexer API request was made. The owner
// console breaks each indexer's real API hits and grabs down by purpose, so
// an owner comparing Ether with the indexer's own counter can see what
// spent the quota. Speculative work (SpeculativeIndexerWork: warm-ups,
// detail discovery, availability) searches narrowly. Unattended work and
// viewer detail discovery have separate small daily allowances, leaving
// the rest of each indexer's limit to playback.
const (
	IndexerPurposeFeed         = "feed"         // release-feed polls
	IndexerPurposeAvailability = "availability" // background availability checks
	IndexerPurposePlayback     = "playback"     // a viewer pressed Play (incl. failover)
	IndexerPurposeDetail       = "detail"       // a viewer opened a playable detail page
	IndexerPurposeWarmup       = "warmup"       // warm-ups, prefetch, managed cache, watchlist
	IndexerPurposeRescue       = "rescue"       // second-pass rescue searches
	IndexerPurposeCaps         = "caps"         // capability (t=caps) fetches
	IndexerPurposeTest         = "test"         // the owner's "Test" button
	IndexerPurposeConsole      = "console"      // owner release searches and checks in the console
	IndexerPurposeOther        = "other"        // untagged callers
)

type indexerPurposeKey struct{}

// WithIndexerPurpose tags ctx's indexer requests with purpose. The
// innermost tag wins, so a rescue fan-out started by playback counts as
// rescue; speculative work is never re-tagged out of its class.
func WithIndexerPurpose(ctx context.Context, purpose string) context.Context {
	if purpose == "" {
		return ctx
	}
	return context.WithValue(ctx, indexerPurposeKey{}, purpose)
}

// IndexerPurpose returns ctx's purpose tag, or IndexerPurposeOther.
func IndexerPurpose(ctx context.Context) string {
	if p, ok := ctx.Value(indexerPurposeKey{}).(string); ok && p != "" {
		return p
	}
	return IndexerPurposeOther
}

// InheritIndexerPurpose carries src's purpose tag into dst, for work
// detached from the caller's cancellation (a search that keeps filling the
// cache after Play started).
func InheritIndexerPurpose(dst, src context.Context) context.Context {
	if p, ok := src.Value(indexerPurposeKey{}).(string); ok && p != "" {
		return context.WithValue(dst, indexerPurposeKey{}, p)
	}
	return dst
}

// SpeculativeIndexerWork reports whether ctx's indexer requests are work no
// viewer pressed Play on: a warm-up not yet promoted to Play, a preload,
// prefetch, watchlist or cache-fill search (WithUnattendedSearch), a
// detail-page version discovery, or a background availability check. Such
// work uses its class's small slice of each indexer's daily limit, asks only
// the primary query and never fans out into rescue searches. Play and the
// owner's own console actions are not speculative.
func SpeculativeIndexerWork(ctx context.Context) bool {
	if IsUnattendedSearch(ctx) {
		return true
	}
	switch IndexerPurpose(ctx) {
	case IndexerPurposeDetail, IndexerPurposeAvailability:
		return true
	}
	return false
}

// CacheHintSearchPurpose reports whether a completed search for ctx's
// purpose asks the search-time cache-hint plugins: playback, detail,
// console and rescue searches do; warm-up and availability searches only
// with a quota-bearing background budget (HasQuotaBudget), charged per
// plugin first (charged); feed polls, caps, tests and untagged callers
// never do.
func CacheHintSearchPurpose(ctx context.Context) (ask, charged bool) {
	switch IndexerPurpose(ctx) {
	case IndexerPurposePlayback, IndexerPurposeDetail, IndexerPurposeConsole, IndexerPurposeRescue:
		return true, false
	case IndexerPurposeWarmup, IndexerPurposeAvailability:
		return HasQuotaBudget(ctx), true
	}
	return false, false
}

type cachedIndexerSearchKey struct{}
type continuationSearchKey struct{}

// WithContinuationSearch lets a bounded recent-viewing prefetch query the
// eligible indexers under the unattended allowance.
func WithContinuationSearch(ctx context.Context) context.Context {
	return context.WithValue(ctx, continuationSearchKey{}, true)
}

func ContinuationSearch(ctx context.Context) bool {
	return ctx.Value(continuationSearchKey{}) != nil
}

// WithCachedIndexerSearch marks detached preparation that only needs already
// discovered releases. A real Play can promote the request and search again.
func WithCachedIndexerSearch(ctx context.Context) context.Context {
	return context.WithValue(ctx, cachedIndexerSearchKey{}, true)
}

func CachedIndexerSearch(ctx context.Context) bool {
	return IndexerPurpose(ctx) == IndexerPurposeDetail ||
		(ctx.Value(cachedIndexerSearchKey{}) != nil && IsUnattendedSearch(ctx))
}

// IndexerSearchCacheOnly reports whether the request is restricted to cached
// answers across the fleet. A fresh viewer detail search may use its live share.
func IndexerSearchCacheOnly(ctx context.Context, fresh bool) bool {
	detailRefresh := fresh && IndexerPurpose(ctx) == IndexerPurposeDetail && !IsUnattendedSearch(ctx)
	return !detailRefresh && CachedIndexerSearch(ctx)
}
