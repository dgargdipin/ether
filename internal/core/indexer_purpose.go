package core

import (
	"context"
	"time"
)

// Indexer purposes say why an indexer API request was made. The owner
// console breaks each indexer's real API hits and grabs down by purpose, so
// an owner comparing Ether with the indexer's own counter can see what
// spent the quota. Background warming reuses known releases. Other
// background jobs and viewer detail discovery have their own allowances.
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
	IndexerPurposeKeep         = "keep"         // read-only search for kept titles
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
// detail-page version discovery, or a background availability check.
// Where live searches are allowed, this work asks only the primary query.
// Play and the owner's own console actions are not speculative.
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

// AttendedPlay reports work for a Play somebody is waiting on, as opposed to
// a page, a warm-up or a background check.
func AttendedPlay(ctx context.Context) bool {
	return (IndexerPurpose(ctx) == IndexerPurposePlayback || ExplicitPlay(ctx)) &&
		!SpeculativeIndexerWork(ctx) && !UnattendedIndexerSearch(ctx)
}

type admittedBackgroundSearchKey struct{}

// WithAdmittedBackgroundSearch marks a background search that a quota budget
// (WithQuotaBudget) admits request by request: the season search for an
// episode a viewer is following that the release feeds have not shown. Its
// requests go out live, each one charged to that budget, and as speculative
// work it asks only the primary query.
func WithAdmittedBackgroundSearch(ctx context.Context) context.Context {
	return context.WithValue(ctx, admittedBackgroundSearchKey{}, true)
}

// AdmittedBackgroundSearch reports a search marked
// WithAdmittedBackgroundSearch that carries the quota budget admitting it.
func AdmittedBackgroundSearch(ctx context.Context) bool {
	v, _ := ctx.Value(admittedBackgroundSearchKey{}).(bool)
	return v && HasQuotaBudget(ctx)
}

// UnattendedIndexerSearch identifies work that can reuse known releases, but
// cannot spend an indexer request. An explicit detail search keeps its own
// allowance. A warm-up taken over by Play uses the foreground path. A search
// a quota budget admits request by request may spend.
func UnattendedIndexerSearch(ctx context.Context) bool {
	if AdmittedBackgroundSearch(ctx) {
		return false
	}
	return IsUnattendedSearch(ctx) || IsBackgroundCheck(ctx) || IsBackgroundAnalysis(ctx) ||
		(PrerollPreparation(ctx) && !ExplicitPlay(ctx)) || IndexerPurpose(ctx) == IndexerPurposeAvailability
}

// WarmingUsesKnownSources identifies preparation that can check known
// releases and debrid caches without spending indexer requests.
func WarmingUsesKnownSources(ctx context.Context) bool {
	switch IndexerPurpose(ctx) {
	case IndexerPurposeKeep, IndexerPurposeAvailability, IndexerPurposeFeed:
		return false
	}
	if KeepWork(ctx) || AdmittedBackgroundSearch(ctx) {
		return false
	}
	if IsUnattendedSearch(ctx) {
		return true
	}
	if ExplicitPlay(ctx) {
		return false
	}
	return (IndexerPurpose(ctx) == IndexerPurposeWarmup && !SpeculativePromoted(ctx)) || PrerollPreparation(ctx)
}

// CacheHintSearchPurpose describes an explicit cache-hint dispatch. Warm-up
// and availability dispatches require a quota and charge each plugin.
// Cache-only title searches do not dispatch hints.
func CacheHintSearchPurpose(ctx context.Context) (ask, charged bool) {
	if KeepWork(ctx) {
		return false, false
	}
	switch IndexerPurpose(ctx) {
	case IndexerPurposePlayback, IndexerPurposeDetail, IndexerPurposeConsole, IndexerPurposeRescue:
		return !CachedIndexerSearch(ctx), false
	case IndexerPurposeWarmup, IndexerPurposeAvailability:
		return !CachedIndexerSearch(ctx) && HasQuotaBudget(ctx), true
	}
	return false, false
}

type completeDetailSearchKey struct{}

// WithCompleteDetailSearch enables the normal query fallbacks for an
// opted-in title page. Its requests still spend the detail allowance.
func WithCompleteDetailSearch(ctx context.Context) context.Context {
	return context.WithValue(ctx, completeDetailSearchKey{}, true)
}

func CompleteDetailSearch(ctx context.Context) bool {
	return ctx.Value(completeDetailSearchKey{}) != nil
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
	return ExplicitCachedIndexerSearch(ctx) || UnattendedIndexerSearch(ctx) || WarmingUsesKnownSources(ctx)
}

// ExplicitCachedIndexerSearch reports a request restricted to cached answers
// by its caller, independently of the unattended search policy.
func ExplicitCachedIndexerSearch(ctx context.Context) bool {
	cached, _ := ctx.Value(cachedIndexerSearchKey{}).(bool)
	return cached
}

// BackgroundFileProbeTimeout limits work a viewer is not waiting on.
const BackgroundFileProbeTimeout = 500 * time.Millisecond

// IsBackgroundFileProbe reports whether a local file check can be deferred.
func IsBackgroundFileProbe(ctx context.Context) bool {
	return IsBackgroundCheck(ctx) || IsBackgroundAnalysis(ctx) || SpeculativeIndexerWork(ctx)
}

// LocalFileProbeTimeout lets a sleeping disk wake for playback while
// bounding speculative checks.
func LocalFileProbeTimeout(ctx context.Context) time.Duration {
	if IsBackgroundFileProbe(ctx) {
		return BackgroundFileProbeTimeout
	}
	return 20 * time.Second
}
