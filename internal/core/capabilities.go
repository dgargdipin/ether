package core

// These named extension contracts describe optional cross-component capabilities.
// Consumers may select a capability without inflating the base interfaces or
// hiding method signatures in call sites. Implementations retain their base
// contracts; capability absence has an explicit fallback at each consumer.

import (
	"context"
	"time"
)

// ActiveUserSource checks current server membership for delegated stream access.
type ActiveUserSource interface {
	ActiveUser(context.Context, int64) (*User, error)
}

// ArtworkAccessPolicy exposes the optional Restricted capability.
type ArtworkAccessPolicy interface{ Restricted(*User) bool }

// AvailabilitySource exposes the optional Available capability.
type AvailabilitySource interface {
	Available(context.Context, RatingKey) (bool, bool)
}

// BitrateAccessPolicy exposes the optional BitrateLimit capability.
type BitrateAccessPolicy interface{ BitrateLimit(*User) int }

// CachePlayRecorder exposes the optional RecordPlay capability.
type CachePlayRecorder interface{ RecordPlay(string, string, int64) }

// CachedTitleSource exposes the optional CachedTitles capability.
type CachedTitleSource interface {
	CachedTitles(context.Context, []RatingKey) ([]Title, error)
}

// ChannelPreparer exposes the optional PrepareChannel capability.
type ChannelPreparer interface {
	PrepareChannel(context.Context, *User, RatingKey, ClientCaps, string) (*PlaySession, error)
}

// CollectionArtworkSource exposes the optional CollectionArtwork capability.
type CollectionArtworkSource interface {
	CollectionArtwork(context.Context, *User, RatingKey, string, int) ([]byte, string, bool, error)
}

// CollectionLayoutSource exposes the optional LayoutRow capability.
type CollectionLayoutSource interface {
	LayoutRow(context.Context, *User, HubContext, string) (*CollectionRow, error)
}

// CollectionSpecSource exposes the optional ListSpecs capability.
type CollectionSpecSource interface {
	ListSpecs(context.Context) ([]CollectionSpec, error)
}

// ContextReaderAt reads source bytes with request cancellation.
type ContextReaderAt interface {
	ReadAtContext(context.Context, []byte, int64) (int, error)
}

// ViewReaderAt reads like ContextReaderAt but may lend bytes the source
// already holds instead of copying them into p. ReadViewsAtContext returns
// either views (in order, n bytes in all; p unwritten) or nil views with the
// n bytes in p. Views are read-only and stay valid and unchanged for as long
// as the caller holds them.
type ViewReaderAt interface {
	ReadViewsAtContext(ctx context.Context, p []byte, off int64) (int, [][]byte, error)
}

// DamageReporter exposes the optional SetDamageHandler capability.
type DamageReporter interface{ SetDamageHandler(func(int64, int64) bool) }

// ReadAheadGapReporter reports the media offset of an article found missing
// by playback read-ahead. The handler must return promptly and returns whether
// advance fallback preparation is handling the gap.
type ReadAheadGapReporter interface{ SetReadAheadGapHandler(func(offset int64) bool) }

// DirectPlayRetrier exposes the optional RetryDirectPlay capability.
type DirectPlayRetrier interface{ RetryDirectPlay() bool }

// DownloadAllowance is what one viewer may download: the owner's server-wide
// defaults with that viewer's overrides applied. LimitUnit is "" for no
// limit, "titles" or "gb"; LimitPeriod is "day" or "month".
type DownloadAllowance struct {
	LimitUnit   string
	LimitAmount int
	LimitPeriod string
	MaxHeight   int  // 0 = the server's download resolution cap only
	NoTranscode bool // downloads come only from a release needing no video re-encode
}

// DownloadBooking identifies one outstanding attempt on its original UTC day.
type DownloadBooking struct {
	ID  string
	Day string
}

type DownloadLimitDecision struct {
	Allowed  bool
	Reserved bool // this attempt was the first to count for its title and day
	Booking  DownloadBooking
	Unit     string
	Period   string
	ResetAt  time.Time
}

// DownloadLimitPolicy tracks attempts separately from completed usage. Every
// admitted booking must be completed or released, including repeat downloads.
type DownloadLimitPolicy interface {
	DownloadAllowance(*User) DownloadAllowance
	AdmitDownload(ctx context.Context, u *User, key RatingKey, estimatedBytes int64) DownloadLimitDecision
	ReconcileDownloadBytes(ctx context.Context, u *User, key RatingKey, booking DownloadBooking, actualBytes int64) DownloadLimitDecision
	RecordDownloadBytes(ctx context.Context, u *User, key RatingKey, booking DownloadBooking, bytes int64)
	ReleaseDownloadReservation(ctx context.Context, u *User, key RatingKey, booking DownloadBooking)
}

// OfflineDownloadBinding identifies bytes already admitted for an offline grant.
// VersionID is the version the viewer asked for, empty for Auto. Day is the
// UTC day of the usage row the receipt was charged on, set by the store and
// empty for receipts admitted before it was recorded. PreviousRelease is the
// release the receipt's one rebind replaced, set by the store and empty
// until it rebinds. HandleIssued records that a grant before the rebind
// answered an unpinned receipt with its release's own handle, not the Auto
// slot's, so after the rebind it is about PreviousRelease. A grant sets it on
// the binding it admits; the store keeps it, false on receipts stored before
// it was recorded.
type OfflineDownloadBinding struct {
	Release, VersionID, ETag, Day string
	PreviousRelease               string
	HandleIssued                  bool
}

// DownloadAccessPolicy exposes the optional AllowDownloads capability.
type DownloadAccessPolicy interface{ AllowDownloads(*User) bool }

// DurablePrefetcher exposes the optional DurablePrefetch capability.
type DurablePrefetcher interface {
	DurablePrefetch(context.Context, string, []byte, int64, int64) error
}

// HomeCandidateSource exposes the optional HomeCandidatesFor capability.
type HomeCandidateSource interface {
	HomeCandidatesFor(context.Context, *User, HubContext, int) ([]Hub, error)
}

// PolicyHomeCandidateSource filters a viewer's candidate pool before ranking
// and row limits. The caller supplies a fail-closed visibility predicate.
type PolicyHomeCandidateSource interface {
	HomeCandidatesWithPolicy(context.Context, *User, HubContext, int, func(context.Context, *User, *Title) bool) ([]Hub, error)
	SectionCandidatesWithPolicy(context.Context, *User, MediaType, HubContext, int, func(context.Context, *User, *Title) bool) ([]Hub, error)
}

// HubItemSource exposes the optional HubItemsFor capability for resolving a
// specific hub by identifier even after a model or window transition.
type HubItemSource interface {
	HubItemsFor(context.Context, *User, HubContext, string, int) (Hub, bool)
}

// HomeCollectionSource edits a bounded Home or library hub before an adapter
// records its paging snapshot.
type HomeCollectionSource interface {
	ApplyEtherHubCollection(context.Context, *User, HubContext, Hub) Hub
}

// HomeLayoutSource exposes the optional FinalizeHome capability.
type HomeLayoutSource interface {
	FinalizeHome(context.Context, *User, HubContext, string, []Hub) ([]Hub, error)
}

// MetadataReaderAt reads container metadata without advancing playback or read-ahead.
type MetadataReaderAt interface {
	ReadMetadataAtContext(context.Context, []byte, int64) (int, error)
}

// PlaybackAccessPolicy exposes the optional CanPlay capability.
type PlaybackAccessPolicy interface {
	CanPlay(*User, bool, time.Time) bool
}

// PlaybackDurationSetter exposes the optional SetPlaybackDuration capability:
// playback reports a probed title's running time so the source can read ahead
// of the viewer by time (minutes of media) rather than by bytes.
type PlaybackDurationSetter interface{ SetPlaybackDuration(time.Duration) }

// PlaybackRateSetter accepts the peak source bytes per second estimated from
// media facts. Sources can use it to size playback read-ahead.
type PlaybackRateSetter interface{ SetPlaybackRate(bytesPerSecond int64) }

// ReadAheadLeadSetter accepts the reported playhead byte offset and the
// number of bytes to fill ahead of the reader. A nonpositive lead withdraws
// it. Playback keeps its reserve until the source both accepts the lead
// and selects a reader that can cover this playback session's demand.
type ReadAheadLeadSetter interface {
	SetReadAheadLead(position, n int64) bool
	DrivingReadAhead(playID string, position, n int64) bool
}

// PlaybackPosition exposes the optional RequestedPosition capability.
type PlaybackPosition interface{ RequestedPosition() time.Duration }

// BufferedSource reports contiguous bytes downloaded ahead of the reader.
type BufferedSource interface{ BufferedAhead() int64 }

// SourceDelivery accounts decoded article-fetch completions owned by this source,
// including demand, near read-ahead and disk play-ahead. Engine cache hits and
// joined engine flights do not count. Fetcher-level coalescing can share wire work;
// these bytes must not be summed across sources as unique provider traffic.
// Difference Bytes across snapshots and divide by elapsed wall time for delivery.
// Busy excludes idle gaps, includes queue wait, and is diagnostic only.
type SourceDelivery struct {
	Bytes   int64         // decoded bytes fetched from the network
	Fetches int64         // completed network fetches
	Busy    time.Duration // wall time with at least one fetch outstanding
	// Diagnostics of the moment.
	InFlight      int     // fetches outstanding now, including source/pool queue wait
	Parallel      int     // shared speculative fetch budget (not sockets)
	PipelineDepth int     // normal (non-burst) read-ahead BODY depth ceiling
	PerFetchBps   float64 // recent fetch completion rate including queue wait
}

// SourceDeliveryReporter exposes the optional SourceDelivery capability.
type SourceDeliveryReporter interface{ SourceDelivery() SourceDelivery }

// PlaybackPreparer warms a title without reserving playback or changing history.
type PlaybackPreparer interface {
	PreResolve(context.Context, *User, RatingKey, ClientCaps) bool
}

// PrefetchReaderAt reads speculative bytes at background priority.
type PrefetchReaderAt interface {
	ReadAtPrefetchContext(context.Context, []byte, int64) (int, error)
}

// ProcessCPUTime exposes the optional CPUTime capability.
type ProcessCPUTime interface {
	CPUTime() (time.Duration, time.Duration)
}

// ProcessIdentity exposes the optional PID capability.
type ProcessIdentity interface{ PID() int }

// ProcessPeakMemory exposes the optional PeakRSSBytes capability.
type ProcessPeakMemory interface{ PeakRSSBytes() (uint64, bool) }

// ReleaseSizeSource exposes the optional ReleaseSizes capability.
type ReleaseSizeSource interface{ ReleaseSizes() map[string]int64 }

// RescueIndexer exposes the optional SearchRescue capability.
type RescueIndexer interface {
	SearchRescue(context.Context, SearchRequest) ([]Release, error)
}

// SectionCandidateSource exposes the optional SectionCandidatesFor capability.
type SectionCandidateSource interface {
	SectionCandidatesFor(context.Context, *User, MediaType, HubContext, int) ([]Hub, error)
}

// SegmentCacheLimit exposes the optional UsageLimit capability: the most the
// segment cache may hold right now, the budget or the free-space floor's cap
// when lower. -1 means unbounded and 0 means media bytes are not retained.
type SegmentCacheLimit interface{ UsageLimit() int64 }

// SegmentCacheRoom estimates room below the cache's eviction point and
// within the measured free space. The read takes no lock. Zero means full
// or unknown. Writes still go through the cache's own admission.
type SegmentCacheRoom interface{ AdmissibleRoom() int64 }

// SegmentPresence exposes the optional Has capability.
type SegmentPresence interface{ Has(string, int) bool }

// GetCachedSegment uses a cache's context-aware read when available.
func GetCachedSegment(ctx context.Context, cache SegmentCache, releaseID string, segment int) ([]byte, bool) {
	if ctx.Err() != nil {
		return nil, false
	}
	if reader, ok := cache.(interface {
		GetContext(context.Context, string, int) ([]byte, bool)
	}); ok {
		return reader.GetContext(ctx, releaseID, segment)
	}
	return cache.Get(releaseID, segment)
}

// SegmentPartsWriter exposes the optional PutParts capability: it stores
// head followed by payload as one segment, exactly as Put would store their
// concatenation, without the caller joining them first. An implementation is
// done with both slices when PutParts returns and keeps neither, so the caller
// may reuse or change them afterwards.
type SegmentPartsWriter interface {
	PutParts(releaseID string, segment int, head, payload []byte) error
}

// StreamingIndexer exposes the optional SearchWith capability.
type StreamingIndexer interface {
	SearchWith(context.Context, SearchRequest, func([]Release)) ([]Release, error)
}

// StreamingRescueIndexer exposes the optional SearchRescueWith capability.
type StreamingRescueIndexer interface {
	SearchRescueWith(context.Context, SearchRequest, func([]Release)) ([]Release, error)
}

// IndexerSearchOptions configures fan-out filtering, early return, and wait
// budgets for ControlledSearchIndexer.SearchWithOptions. The zero value matches
// Indexer.Search: query every enabled indexer and wait for all of them.
type IndexerSearchOptions struct {
	// FirstResults returns early once the fastest indexer(s) produce at least
	// one result plus Settle (default 250 ms when SettleSet is false; 0
	// returns immediately), while remaining indexers keep running in the
	// background to populate Ether's search cache.
	FirstResults bool
	// Settle sets the settle window after the first results arrive (under
	// FirstResults) or after MinResults is met (when FirstResults is false and
	// SettleSet is true).
	Settle    time.Duration
	SettleSet bool
	// MinResults sets a minimum deduplicated result count for early return.
	// When combined with FirstResults, returns as soon as either MinResults is
	// reached or the settle window after the first results elapses.
	MinResults int
	// SkipIndexers excludes matching enabled indexers by id or name
	// (case-insensitive, trimmed).
	SkipIndexers []string
	// OnlyIndexers, when non-empty, restricts the search to matching enabled
	// indexers by id or name (case-insensitive, trimmed). SkipIndexers still
	// removes entries from the OnlyIndexers set.
	OnlyIndexers []string
	// WaitTimeout bounds how long the caller waits before returning whatever
	// arrived so far. When shorter than BackgroundTimeout, unfinished indexers
	// are reported as pending while continuing to fill Ether's search cache;
	// when at or above BackgroundTimeout, unfinished indexers hit the ceiling
	// and are reported as timed_out. Zero waits for ctx.
	WaitTimeout time.Duration
	// BackgroundTimeout caps how long detached background indexers may continue
	// running after an early return or WaitTimeout. Zero uses the indexer
	// manager's default ceiling (30 s).
	BackgroundTimeout time.Duration
	// ContinueSearch receives a snapshot function when pending indexers are
	// left running. Snapshots include results from the same fan-out as they
	// arrive. ContinuationContext, when set, bounds that work's lifetime.
	ContinueSearch      func(snapshot func(context.Context) IndexerSearchResult)
	ContinuationContext context.Context
}

// IndexerSearchResult carries merged, deduplicated releases alongside
// per-indexer outcomes (and any still-running pending indexers) for every
// enabled indexer in priority order.
type IndexerSearchResult struct {
	Releases []Release
	Indexers []IndexerSearchStatus
	Pending  []IndexerRef
}

// ControlledSearchIndexer exposes controlled indexer_search fan-out options
// (firstResults, settle, minResults, skip/only filters, wait timeout) and
// per-indexer outcomes. Implemented by *newznab.Manager and forwarded by
// indexer wrapper layers.
type ControlledSearchIndexer interface {
	SearchWithOptions(ctx context.Context, req SearchRequest, opts IndexerSearchOptions) (IndexerSearchResult, error)
}

// LocalFileIndexer searches granted local files separately from remote sources.
// Complete means every eligible local source answered.
type LocalFileIndexer interface {
	LocalFileReleases(context.Context, SearchRequest) (releases []Release, complete bool)
}

// LocalFilePresence reports without running plugin searches or filesystem I/O
// whether a title may have a reachable local or Arr file.
type LocalFilePresence interface {
	MayHaveLocalFile(context.Context, SearchRequest) bool
}

// IndexerDirectory lists the owner's currently enabled indexers (without
// secrets, API keys, URLs, or cookies) for status envelopes and the
// sources.resolve({kind: "indexers"}) listing.
type IndexerDirectory interface {
	EnabledIndexerStatuses(status string) []IndexerSearchStatus
	EnabledIndexers() []IndexerSearchStatus
}

// TrickplayCanceler exposes the optional CancelTrickplay capability.
type TrickplayCanceler interface{ CancelTrickplay(string) }

// UserPolicySource exposes the optional UserPolicy capability.
type UserPolicySource interface{ UserPolicy(*User) *User }

// ViewerInvalidator exposes the optional Invalidate capability.
type ViewerInvalidator interface{ Invalidate(userID int64) }

// SourceDeliveryObserver receives uncached source throughput and stall evidence.
// It is neither client bandwidth nor a claim about an entire provider network.
type SourceDeliveryObserver interface {
	ObserveSourceDelivery(Release, float64)
	ObserveSourceStall(Release, float64)
}

// PlaybackSourceSpeedObserver tracks delivery evidence for a release during
// a real play, scoped to the selected title so episode rates stay separate.
type PlaybackSourceSpeedObserver interface {
	ObserveSlowPlaybackSource(RatingKey, Release)
	ObserveRecoveredPlaybackSource(RatingKey, Release)
}

// ConcurrentRangeReaderAt keeps active demuxer range requests independent.
// A container reader can overlap header, cue and media ranges while a prior
// HTTP response unwinds. Request cancellation still retires its urgent work;
// unrelated seeks must only cancel speculative read-ahead.
type ConcurrentRangeReaderAt interface {
	ReadAtConcurrentContext(context.Context, []byte, int64) (int, error)
}

// ProvisionalReaderAt serves the first read of a response early. It may
// return fewer bytes than asked, and with them a confirm function: those
// bytes were not checked yet, so confirm must succeed before any later byte
// of the same response is written and before the response ends. If it
// fails, the response must be ended, never patched. On success it returns
// the checked bytes that follow them up to the end of the article they came
// from; the response serves those before reading on, so it never continues
// from another copy. A nil confirm means the bytes were already checked.
type ProvisionalReaderAt interface {
	ReadAtProvisional(ctx context.Context, p []byte, off int64) (n int, confirm func(context.Context) (rest []byte, err error), err error)
}

// AnalysisReaderAt is an explicitly admitted background analysis read. It keeps
// prefetch priority while allowing provider-account pacing and viewer yielding.
type AnalysisReaderAt interface {
	ReadAtAnalysisContext(context.Context, []byte, int64) (int, error)
}

// AnalysisSourceStats reports only analysis provider requests, bytes and errors.
type AnalysisSourceStats interface{ AnalysisStats() (int64, int64, int64) }
