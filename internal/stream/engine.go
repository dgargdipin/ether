// Package stream is Ether's stream engine: it turns an NZB into a seekable
// core.MediaSource without writing the full file anywhere.
//
// Open parses the NZB, picks the main video (a plain post, or the file
// inside a store-mode RAR/7z set or a plain split), and builds a
// byte-offset index from the yEnc part headers so any byte range maps to
// exact articles. ReadAt fetches those articles in parallel through the
// core.ArticleFetcher, reads ahead of sequential readers, coalesces
// concurrent requests for the same article, keeps a bounded in-memory hot
// buffer and spills decoded segments to the core.SegmentCache.
//
// Open touches as few articles as possible: the first article of the video
// (plain posts), or the first article of the first, second and last
// volumes of an archive set, assuming the uniform volume layout that
// archivers produce. That assumption is checked against the archive's own
// totals at Open and verified per volume, lazily, before any byte of that
// volume is served; a mismatch rebuilds the layout from every volume's
// headers.
package stream

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	disccache "github.com/braedonsaunders/ether/internal/disc/cache"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/ramcache"
	"github.com/braedonsaunders/ether/internal/vault"
)

// DefaultBackoffHold bounds how long an active client byte-range read waits
// for a Usenet provider to leave backoff before failing.
const DefaultBackoffHold = 45 * time.Second

// Options tune the engine. Zero values take the defaults noted.
type Options struct {
	MemoryCache *ramcache.Cache
	// WantLayout skips background discovery for releases that cannot save layouts.
	WantLayout func(releaseID string) bool
	OnLayout   func(releaseID string, l vault.Layout)
	OnMissing  func(releaseID string)
	OnHealthy  func(releaseID string)
	// DiscLayoutCacheDir persists expensive full RAR member listings used by
	// disc navigation. Empty disables it.
	DiscLayoutCacheDir string
	// FileHomesDir keeps, across restarts, which cached releases hold each
	// posted file, so another indexer's listing of a posting reads what was
	// cached before the restart (file_homes_store.go). Empty keeps it in
	// memory only.
	FileHomesDir string
	Repair       config.Repair
	// HotBufferBytes bounds decoded segments kept in memory across all
	// sources (default 256 MiB).
	HotBufferBytes int64
	// ReadAheadMin is the initial read-ahead window of a sequential reader
	// (default 4 MiB). It grows with delivery up to ReadAheadMax
	// (default 128 MiB), subject to the decoded cache budget.
	ReadAheadMin int64
	ReadAheadMax int64
	// ReadAheadParallel caps concurrent read-ahead fetches per source
	// (default 8).
	ReadAheadParallel int
	// ReadParallel caps concurrent fetches serving one ReadAt (default 16).
	ReadParallel int
	// PrefetchParallel caps concurrent fetches of one Prefetch call
	// (default 4).
	PrefetchParallel int
	// HealthSamples is how many articles Check STATs (default 12, from
	// config Resolver.HealthSamples).
	HealthSamples int
	// HealthParallel caps concurrent BODY probes and fallback STAT workers of one Check (default 16).
	HealthParallel int
	// OpenParallel caps concurrent header fetches while opening (default 16).
	OpenParallel int
	// ReadTimeout bounds one ReadAt (default 90 s); ReadAt has no context.
	ReadTimeout time.Duration
	// BackoffHold bounds how long an active live ReadAt holds when every
	// provider able to serve an article is backing off (default 45 s,
	// capped at 45 s; negative disables holding).
	BackoffHold time.Duration
	// MaxReleases is how many parsed release indexes are kept for reuse
	// (default 32). Releases with open sources are never dropped.
	MaxReleases int
	// Retries is how often a failed article fetch (other than missing or
	// cancelled) is retried (default 2).
	Retries int
	// MaxProbes bounds articles fetched to identify obfuscated files
	// (default 64).
	MaxProbes int
	// PlaybackReadAhead is how much media time a playing source keeps
	// downloaded into the disk segment cache ahead of its reader (0 = off;
	// see playahead.go). It needs the cache and a SetPlaybackDuration hint.
	PlaybackReadAhead time.Duration
	// ArticlePrefix lets ReadAtProvisional serve the decoded prefix of the
	// head article of a live read before its CRC is checked (prefix.go;
	// config Usenet.ServeArticlePrefix). Off by default.
	ArticlePrefix bool
}

// Fetch parallelism defaults (Options.ReadAheadParallel, ReadParallel,
// PrefetchParallel); config.Usenet documents them for owners.
const (
	defaultReadAheadParallel = config.DefaultUsenetReadAheadParallel
	defaultReadParallel      = config.DefaultUsenetReadParallel
	defaultPrefetchParallel  = config.DefaultUsenetPrefetchParallel
)

// OptionsFromConfig derives options from the owner settings.
func OptionsFromConfig(cfg config.Config) Options {
	readAhead, read, prefetch := cfg.Usenet.StreamParallelism()
	return Options{
		HealthSamples: cfg.Resolver.HealthSamples, Repair: cfg.Usenet.Repair, PlaybackReadAhead: cfg.EffectiveCache().PlaybackReadAhead(),
		ReadAheadParallel: readAhead, ReadParallel: read, PrefetchParallel: prefetch,
		ArticlePrefix: cfg.Usenet.ServeArticlePrefix,
	}
}

func (o Options) withDefaults() Options {
	def := func(v *int64, d int64) {
		if *v <= 0 {
			*v = d
		}
	}
	defi := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&o.HotBufferBytes, 256<<20)
	def(&o.ReadAheadMin, 4<<20)
	def(&o.ReadAheadMax, 128<<20)
	if o.ReadAheadMax < o.ReadAheadMin {
		o.ReadAheadMax = o.ReadAheadMin
	}
	defi(&o.ReadAheadParallel, defaultReadAheadParallel)
	defi(&o.ReadParallel, defaultReadParallel)
	defi(&o.PrefetchParallel, defaultPrefetchParallel)
	defi(&o.HealthSamples, 12)
	defi(&o.HealthParallel, 16)
	defi(&o.OpenParallel, 16)
	defi(&o.MaxReleases, 32)
	defi(&o.MaxProbes, 64)
	if o.Retries < 0 {
		o.Retries = 0
	} else if o.Retries == 0 {
		o.Retries = 2
	}
	if o.ReadTimeout <= 0 {
		o.ReadTimeout = 90 * time.Second
	}
	if o.BackoffHold == 0 {
		o.BackoffHold = DefaultBackoffHold
	} else if o.BackoffHold > DefaultBackoffHold {
		o.BackoffHold = DefaultBackoffHold
	}
	return o
}

// Stats are engine counters for diagnostics.
type Stats struct {
	RepairLastReason   string
	RepairAttempts     int64
	RepairSuccesses    int64
	RepairFailures     int64
	RepairInputBytes   int64
	RepairSummaryBytes int64
	Fetches            int64 // articles fetched from Usenet
	FetchedBytes       int64 // decoded bytes fetched from Usenet
	HotHits            int64 // segments served from memory
	CacheHits          int64 // segments served from the disk cache
	Missing            int64 // articles missing on every provider
	Coalesced          int64 // requests that joined an in-flight fetch
	SharedHits         int64 // segments read from another listing's cached copy of the same posting
	SharedJoins        int64 // requests that joined another listing's in-flight fetch of the same article
	HotBytes           int64 // bytes currently in the hot buffer
	OpenReleases       int   // release indexes held
	ActiveSources      int64

	// PAR2 (see par2.go): index files parsed, unusable (fetched but not
	// parseable) and skipped as oversize; obfuscated files named from PAR2;
	// head probes of obfuscated files avoided thanks to it; first volumes
	// verified against it and found not matching.
	Par2Loaded      int64
	Par2Failed      int64
	Par2Skipped     int64
	Par2Named       int64
	Par2ProbesSaved int64
	Par2Verified    int64
	Par2Mismatches  int64
}

// releaseCachedFunc returns the cache's ReleaseCached (segcache has it), or
// nil when the cache cannot tell.
func releaseCachedFunc(cache core.SegmentCache) func(string) (bool, bool) {
	if c, ok := cache.(interface {
		ReleaseCached(string) (bool, bool)
	}); ok {
		return c.ReleaseCached
	}
	return nil
}

// hasCache is optionally implemented by a SegmentCache (segcache does) to
// test presence without reading the segment.
type hasCache interface {
	Has(releaseID string, segment int) bool
}

// Engine implements core.Engine and core.HealthChecker.
type Engine struct {
	repairRate         repairRate
	repairNotice       atomic.Uint64
	repairConfig       atomic.Pointer[config.Repair]
	repairLast         atomic.Pointer[string]
	repairGate         chan struct{}
	repairPersist      chan struct{}
	repairWarm         chan struct{}
	repairMemory       atomic.Int64
	repairAttempts     atomic.Int64
	repairSuccesses    atomic.Int64
	repairFailures     atomic.Int64
	repairInputBytes   atomic.Int64
	repairSummaryBytes atomic.Int64

	fetcher    core.ArticleFetcher
	statTrust  *engineStatTrust
	cache      core.SegmentCache
	opts       Options
	log        *slog.Logger
	hot        *hotBuffer
	homes      *fileHomes    // cache namespaces holding each posted file (shared_homes.go)
	hedgeDelay time.Duration // bounded live wait on an existing speculative flight

	// testHook, set only by tests, runs at the points named by hookPoint.
	testHook func(hookPoint, core.Priority)

	ctx    context.Context // cancelled by Close; parent of every fetch
	cancel context.CancelFunc

	mu          sync.Mutex
	healthMu    sync.RWMutex
	healthTrace HealthTrace
	releases    map[string]*list.Element // digest -> *release
	relLRU      *list.List
	flights     map[flightKey]*flight
	// articleFlights indexes flights by article across listings
	// (article_flights.go).
	articleFlights map[articleRef][]articleFlight
	persisting     map[persistKey]*persisting
	cacheWriters   map[string]int
	persistBytes   int64         // decoded bytes charged to active disk writes, guarded by mu
	persistRoom    chan struct{} // closed when a writer releases its charge, guarded by mu
	clearingDisk   map[string]chan struct{}
	wg             sync.WaitGroup // fetch and persistence work
	memoryDone     chan struct{}  // lifetime of the cache trim loop
	closed         bool

	fetches, fetchedBytes, hotHits, cacheHits, missing, coalesced, active atomic.Int64
	// sharedHits counts cacheHits read from another listing of the same file.
	sharedHits atomic.Int64
	// sharedJoins counts fetches served by another listing's flight.
	sharedJoins atomic.Int64

	playAhead   atomic.Int64 // time.Duration of playback read-ahead; 0 = off
	prefixOn    atomic.Bool  // Options.ArticlePrefix, changeable while running
	playSources sync.Map     // *source -> struct{}: sources running a playback read-ahead loop
	sources     sync.Map     // *source -> struct{}: open sources (fair share of connections)

	// Live fetch parallelism (Options.ReadAheadParallel, ReadParallel,
	// PrefetchParallel); UpdateParallelism changes them.
	readAheadPar, readPar, prefetchPar atomic.Int64
	// playMaxSpans bounds a rolling play-ahead window (playahead.go); tests
	// lower it.
	playMaxSpans int

	par2Loaded, par2Failed, par2Skipped, par2Named, par2Saved, par2Verified, par2Mismatches atomic.Int64

	archiveListMu      sync.Mutex
	archiveList        map[string]*archiveListCacheEntry
	archiveListFlights map[string]*archiveListFlight
	discLayouts        *disccache.Store
	archiveScanMu      sync.Mutex
	archiveScan        map[string]*archiveScanEntry
}

// HealthTrace describes the most recent release validation phases.
type HealthTrace struct {
	Warm    time.Duration `json:"warm"`
	Parse   time.Duration `json:"parse"`
	Plan    time.Duration `json:"plan"`
	Par2    time.Duration `json:"par2,omitempty"`
	STAT    time.Duration `json:"stat"`
	Samples int           `json:"samples"`
	// BODY probe results: the mid-file segments verified with a real
	// BODY (yEnc header) read, since STAT 223 does not prove a BODY
	// would not be taken down (451).
	Body       time.Duration `json:"body"`
	BodyProbes int           `json:"bodyProbes"`
	BodyOK     int           `json:"bodyOk"`
	// FailFast is set when the check bailed out on the first confirmed
	// missing article instead of waiting for every sample; FailReason
	// says which probe decided it.
	FailFast   bool   `json:"failFast"`
	FailReason string `json:"failReason,omitempty"`
	// How the STAT sample ran (usenet StatStream): its wall time, the most
	// connections a pass used, the deepest pipeline, straggler ids re-sent
	// on an idle connection (and how many of those the re-send answered
	// first), the longest a straggler had waited on its provider, and how
	// many providers were asked last as past their learned retention.
	StatWall         time.Duration `json:"statWall,omitempty"`
	StatConns        int           `json:"statConns,omitempty"`
	StatDepth        int           `json:"statDepth,omitempty"`
	StatResent       int           `json:"statResent,omitempty"`
	StatResentWon    int           `json:"statResentWon,omitempty"`
	StatResentWait   time.Duration `json:"statResentWait,omitempty"`
	RetentionDemoted int           `json:"retentionDemoted,omitempty"`
	// A staged check (usenet.stagedHealth) answers after its first stage
	// and checks the rest of the same sample in the background: Stage1 and
	// Stage1Samples cover what Play waited for, Stage2Samples what was
	// left for the background. Quick
	// marks a re-check of a release whose trust expired after a full pass.
	Stage1        time.Duration `json:"stage1,omitempty"`
	Stage1Samples int           `json:"stage1Samples,omitempty"`
	Stage2Samples int           `json:"stage2Samples,omitempty"`
	Background    bool          `json:"background,omitempty"`
	Quick         bool          `json:"quick,omitempty"`
}

// HealthTimings returns timing for the most recent Check call.
func (e *Engine) HealthTimings() HealthTrace {
	e.healthMu.RLock()
	defer e.healthMu.RUnlock()
	return e.healthTrace
}

var (
	_ core.Engine        = (*Engine)(nil)
	_ core.HealthChecker = (*Engine)(nil)
)

// New returns an engine. cache may be nil (memory only). logger may be nil.
func New(fetcher core.ArticleFetcher, cache core.SegmentCache, opts Options, logger *slog.Logger) *Engine {
	if logger == nil {
		logger = slog.Default()
	}
	opts = opts.withDefaults()
	ctx, cancel := context.WithCancel(context.Background())
	e := &Engine{
		repairGate:    make(chan struct{}, 1),
		repairPersist: make(chan struct{}, 1),
		repairWarm:    make(chan struct{}, 2),
		fetcher:       fetcher,
		statTrust:     newEngineStatTrust(time.Now),
		cache:         cache,
		opts:          opts,
		log:           logger.With("component", "stream"),
		hot:           newHotBuffer(opts.HotBufferBytes),
		homes:         newFileHomes(opts.FileHomesDir, releaseCachedFunc(cache), logger.With("component", "stream")),
		hedgeDelay:    liveHedgeDelay,
		ctx:           ctx,
		cancel:        cancel,
		releases:      map[string]*list.Element{},
		relLRU:        list.New(),
		flights:       map[flightKey]*flight{},
		persisting:    map[persistKey]*persisting{},
		cacheWriters:  map[string]int{},
		persistRoom:   make(chan struct{}),
		clearingDisk:  map[string]chan struct{}{},
		discLayouts:   disccache.New(opts.DiscLayoutCacheDir, 256<<20),
	}
	e.hot.extended = opts.MemoryCache
	e.playAhead.Store(int64(max(opts.PlaybackReadAhead, 0)))
	e.UpdateArticlePrefix(opts.ArticlePrefix)
	e.playMaxSpans = playMaxSpans
	e.UpdateParallelism(opts.ReadAheadParallel, opts.ReadParallel, opts.PrefetchParallel)
	e.memoryDone = make(chan struct{})
	go e.trimHotBuffer()
	return e
}

// Trim even when playback pauses and there are no new cache insertions.
func (e *Engine) trimHotBuffer() {
	defer close(e.memoryDone)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
			e.hot.trim()
			e.dropUnreadSegments(time.Now().Add(-hotIdle))
			e.dropUnusedReleases(time.Now().Add(-releaseIdle))
		}
	}
}

// UpdateParallelism changes, live, how many article fetches each source
// runs at once: readAhead is the floor of its near read-ahead (adaptive
// read-ahead may go higher, up to maxAdaptiveParallel), read serves one
// ReadAt, prefetch fills the disk play-ahead and Prefetch calls. Zero or
// negative keeps the default (8, 16 and 4). Values are not capped here, as
// Options never were: the owner's settings are bounded by
// config.Usenet.StreamParallelism, and tools such as usenetbench pass
// their own. Running fetch loops pick the new values up on their next batch.
func (e *Engine) UpdateParallelism(readAhead, read, prefetch int) {
	pick := func(v, def int) int64 {
		if v <= 0 {
			v = def
		}
		return int64(v)
	}
	e.readAheadPar.Store(pick(readAhead, defaultReadAheadParallel))
	e.readPar.Store(pick(read, defaultReadParallel))
	e.prefetchPar.Store(pick(prefetch, defaultPrefetchParallel))
}

func (e *Engine) readAheadParallel() int { return int(e.readAheadPar.Load()) }
func (e *Engine) readParallel() int      { return int(e.readPar.Load()) }
func (e *Engine) prefetchParallel() int  { return int(e.prefetchPar.Load()) }

// rollingPlayAhead reports whether the disk play-ahead fills through a
// rolling window: only once the owner has raised the read-ahead or prefetch
// parallelism. At the defaults, or below them, it keeps fetching in batches.
func (e *Engine) rollingPlayAhead() bool {
	return e.readAheadParallel() > defaultReadAheadParallel || e.prefetchParallel() > defaultPrefetchParallel
}

// dropUnreadSegments gives back the buffered segments of releases no source
// has open. A source opened meanwhile waits for e.mu and refills from disk.
func (e *Engine) dropUnreadSegments(before time.Time) {
	if e.hot.usage() == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	open := make(map[string]bool)
	for digest, el := range e.releases {
		if el.Value.(*release).refs > 0 {
			open[digest] = true
		}
	}
	e.hot.evictUnread(before, open)
}

// releaseIdle is how long a parsed release stays after its last source
// closed. One with a hundred thousand articles holds tens of megabytes. A
// later open parses the NZB again and takes the stored layout.
const releaseIdle = 15 * time.Minute

func (e *Engine) dropUnusedReleases(before time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dropReleasesLocked(before)
}

// Close cancels every in-flight fetch, makes open sources fail and waits
// for background work (fetches, cache writes) to stop.
func (e *Engine) Close() error {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
	e.cancel()
	e.wg.Wait()
	e.homes.close()
	if e.memoryDone != nil {
		<-e.memoryDone
	}
	e.hot.evict(nil, nil)
	return nil
}

// Stats returns a snapshot of the counters.
func (e *Engine) Stats() Stats {
	e.mu.Lock()
	n := len(e.releases)
	e.mu.Unlock()
	var reason string
	if p := e.repairLast.Load(); p != nil {
		reason = *p
	}
	return Stats{
		RepairLastReason:   reason,
		RepairAttempts:     e.repairAttempts.Load(),
		RepairSuccesses:    e.repairSuccesses.Load(),
		RepairFailures:     e.repairFailures.Load(),
		RepairInputBytes:   e.repairInputBytes.Load(),
		RepairSummaryBytes: e.repairSummaryBytes.Load(),
		Fetches:            e.fetches.Load(),
		FetchedBytes:       e.fetchedBytes.Load(),
		HotHits:            e.hotHits.Load(),
		CacheHits:          e.cacheHits.Load(),
		Missing:            e.missing.Load(),
		Coalesced:          e.coalesced.Load(),
		SharedHits:         e.sharedHits.Load(),
		SharedJoins:        e.sharedJoins.Load(),
		HotBytes:           e.hot.usage(),
		OpenReleases:       n,
		ActiveSources:      e.active.Load(),

		Par2Loaded:      e.par2Loaded.Load(),
		Par2Failed:      e.par2Failed.Load(),
		Par2Skipped:     e.par2Skipped.Load(),
		Par2Named:       e.par2Named.Load(),
		Par2ProbesSaved: e.par2Saved.Load(),
		Par2Verified:    e.par2Verified.Load(),
		Par2Mismatches:  e.par2Mismatches.Load(),
	}
}

// Open builds the byte-offset index for the main video file of an NZB.
func (e *Engine) Open(ctx context.Context, releaseID string, nzbData []byte) (core.MediaSource, error) {
	if err := e.ctx.Err(); err != nil {
		return nil, ErrClosed
	}
	rel, err := e.acquire(nzbData, releaseID)
	if err != nil {
		return nil, err
	}
	return e.openRelease(ctx, releaseID, releaseID, rel)
}

type probeOpenKey struct{}

// OpenForProbe opens the selected stream on the background lane, or ahead of
// it for a waiting viewer (core.WithAwaitedProbe), without playback warm-up,
// repair or layout publication. The caller meters BODY
// reads via the background budget and closes the source after probing.
func (e *Engine) OpenForProbe(ctx context.Context, releaseID string, data []byte) (core.MediaSource, error) {
	if err := e.ctx.Err(); err != nil {
		return nil, ErrClosed
	}
	rel, err := e.acquire(data, releaseID)
	if err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, healthWorkKey{}, true)
	// Play's early warm reads the opening articles here, before Open does.
	planCtx := core.WithStartupArticle(context.WithValue(ctx, probeOpenKey{}, true))
	priority := core.PriorityPrefetch
	if core.IsAwaitedProbe(ctx) {
		priority = core.PriorityLive
	}
	p, err := rel.ensurePlan(planCtx, priority, releaseID)
	if err != nil {
		e.release(rel)
		return nil, err
	}
	if p.kind == kindArchiveRaw {
		e.release(rel)
		return nil, core.ErrNotAvailable
	}
	src := newSource(e, rel, p, releaseID)
	src.fo.noRepair = true
	src.bulk.fo.noRepair = true
	return &probeSource{source: src, ctx: ctx}, nil
}

func (e *Engine) openRelease(ctx context.Context, releaseID, feedbackID string, rel *release) (core.MediaSource, error) {
	openStart := debuggate.Start(ctx, e.log)
	liveStart, missingStart := rel.liveArticles.Load(), rel.missingEpoch.Load()
	// The plan probe is the cold-start head of line: its reads are one stream.
	priority := core.PriorityLive
	planCtx := core.WithStreamKey(ctx, rel)
	if core.DiscPrewarm(ctx) {
		priority = core.PriorityPrefetch
	} else {
		planCtx = core.WithStartupArticle(planCtx)
	}
	p, err := rel.ensurePlan(planCtx, priority, releaseID)
	if err != nil {
		e.release(rel)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if IsRejection(err) {
			err = fmt.Errorf("%w: %w", core.ErrReleaseRejected, err)
		}
		return nil, err
	}
	// A health check that found the content not matching its PAR2 index
	// rejects the release here too (never waiting for PAR2 at Open).
	if done, err := p.par2Verdict(); done && err != nil {
		e.release(rel)
		return nil, err
	}
	if e.repairOptions().Enabled && !core.DiscPrewarm(ctx) && rel.par2IndexFile() != nil {
		e.warmRepair(rel, releaseID)
	}
	if p.kind == kindArchiveRaw {
		if !openStart.IsZero() {
			e.log.Debug("stream: release opened",
				"release_ref", logredact.Fingerprint(releaseID),
				"kind", p.kind,
				"size", p.size,
				"restored", p.restored,
				"duration", time.Since(openStart),
			)
		}
		return e.openArchiveVolumesSource(rel, p, releaseID, liveStart, missingStart), nil
	}
	src := newSource(e, rel, p, releaseID)
	if p.hasRARGap() {
		src.reportResolvedLayout = sync.OnceFunc(func() { e.reportOpenedLayout(p, releaseID, feedbackID) })
	} else {
		e.reportOpenedLayout(p, releaseID, feedbackID)
	}
	src.liveStart, src.missingStart = liveStart, missingStart
	if !openStart.IsZero() {
		e.log.Debug("stream: release opened",
			"release_ref", logredact.Fingerprint(releaseID),
			"kind", p.kind,
			"size", p.size,
			"restored", p.restored,
			"duration", time.Since(openStart),
		)
	}
	return src, nil
}

func (e *Engine) reportOpenedLayout(p *plan, releaseID, feedbackID string) {
	rel := p.rel
	if cb := e.opts.OnLayout; cb != nil && rel.doc.MetaValue(nzb.MetaRuntimeExcluded) == "" && !p.restored && !p.rawNonVideo && p.kind != kindArchiveRaw && (e.opts.WantLayout == nil || e.opts.WantLayout(feedbackID)) {
		p.report.Do(func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.closed {
				return
			}
			rel.refs++
			e.wg.Go(func() {
				defer e.release(rel)
				if l := p.vaultLayout(e.ctx, releaseID); l != nil && e.ctx.Err() == nil {
					cb(feedbackID, *l)
				}
			})
		})
	}
}

// openArchiveVolumesSource builds an archiveVolumesSource backed by either one
// concatenated stream (for byte-split RAR archives) or one source per archive
// volume, holding exact ref-counts on rel so closing the returned source
// balances every reference.
func (e *Engine) openArchiveVolumesSource(rel *release, p *plan, releaseID string, liveStart, missingStart uint64) core.MediaSource {
	if p.archiveConcat || len(p.vols) <= 1 {
		src := newSource(e, rel, p, releaseID)
		src.liveStart, src.missingStart = liveStart, missingStart
		name := p.name
		if len(p.vols) > 0 {
			name = p.vols[0].Name()
		}
		return &archiveVolumesSource{
			vols:      []*source{src},
			format:    p.archiveFormat,
			member:    p.member,
			name:      name,
			releaseID: releaseID,
		}
	}
	e.mu.Lock()
	rel.refs += len(p.vols) - 1
	e.mu.Unlock()
	vols := make([]*source, len(p.vols))
	for i, pf := range p.vols {
		sz := p.info[i].size
		vp := newPlan(rel, kindPlain, pf.Name(), sz, []*postedFile{pf}, []volInfo{{size: sz, dataSize: sz}}, []bool{true})
		vp.rawNonVideo = true
		_ = vp.init()
		s := newSource(e, rel, vp, releaseID)
		s.liveStart, s.missingStart = liveStart, missingStart
		vols[i] = s
	}
	return &archiveVolumesSource{
		vols:      vols,
		format:    p.archiveFormat,
		member:    p.member,
		name:      p.vols[0].Name(),
		releaseID: releaseID,
	}
}

// Prefetch warms [offset, offset+length) of the main video into the
// segment cache at background priority.
func (e *Engine) Prefetch(ctx context.Context, releaseID string, nzbData []byte, offset, length int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx = core.WithUsenetCacheFill(core.WithInterruptiblePrefetch(ctx))
	if err := e.ctx.Err(); err != nil {
		return ErrClosed
	}
	rel, err := e.acquire(nzbData, releaseID)
	if err != nil {
		return err
	}
	defer e.release(rel)
	p, err := rel.ensurePlan(ctx, core.PriorityPrefetch, releaseID)
	if err != nil {
		return err
	}
	return e.prefetchRange(ctx, rel, p, releaseID, offset, length)
}

// acquire returns the release state for an NZB (parsing it once) and takes
// a reference that release must drop.
func (e *Engine) acquire(nzbData []byte, aliases ...string) (*release, error) {
	sum := sha256.Sum256(nzbData)
	digest := hex.EncodeToString(sum[:12])
	if rel := e.cachedRelease(digest, aliases...); rel != nil {
		return rel, nil
	}

	doc, err := nzb.ParseMedia(nzbData)
	if err != nil {
		return nil, err
	}
	return e.retainRelease(newRelease(e, digest, doc), aliases...), nil
}

func (e *Engine) cachedRelease(digest string, aliases ...string) *release {
	e.lockForCacheOpen(aliases)
	defer e.mu.Unlock()
	el := e.releases[digest]
	if el == nil {
		return nil
	}
	r := el.Value.(*release)
	r.refs++
	e.linkReleaseLocked(r, aliases)
	e.relLRU.MoveToFront(el)
	return r
}

func (e *Engine) retainRelease(rel *release, aliases ...string) *release {
	digest := rel.digest

	e.lockForCacheOpen(aliases)
	defer e.mu.Unlock()
	if el, ok := e.releases[digest]; ok { // lost a race; use the winner
		other := el.Value.(*release)
		other.refs++
		e.linkReleaseLocked(other, aliases)
		e.relLRU.MoveToFront(el)
		return other
	}
	rel.refs = 1
	e.linkReleaseLocked(rel, aliases)
	e.releases[digest] = e.relLRU.PushFront(rel)
	e.trimReleasesLocked()
	return rel
}

func (e *Engine) release(rel *release) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rel.unrefLocked()
	e.trimReleasesLocked()
}

// unrefLocked drops one reference. Callers hold e.mu.
func (rel *release) unrefLocked() {
	if rel.refs--; rel.refs <= 0 {
		rel.unused = time.Now()
	}
}

func (e *Engine) trimReleasesLocked() { e.dropReleasesLocked(time.Time{}) }

// dropReleasesLocked drops parsed releases no source has open: the least
// recently used past MaxReleases, and any unused since before.
func (e *Engine) dropReleasesLocked(before time.Time) {
	for el := e.relLRU.Back(); el != nil; {
		prev := el.Prev()
		rel := el.Value.(*release)
		drop := e.relLRU.Len() > e.opts.MaxReleases || rel.unused.Before(before)
		if drop && rel.refs <= 0 && rel.repairMu.TryLock() {
			rel.trimmed = true
			e.relLRU.Remove(el)
			delete(e.releases, rel.digest)
			if rel.repair != nil {
				e.repairMemory.Add(-rel.repair.reserved)
				rel.repair = nil
			}
			rel.repairMu.Unlock()
			// Drop synchronously (hot.mu never waits on e.mu): a deferred
			// drop could run after the same NZB was acquired again and
			// evict the new release state's segments.
			e.hot.dropRelease(rel.digest)
		}
		el = prev
	}
}

// errorsJoinMissing builds an error that is both ErrIncomplete and
// core.ErrArticleMissing.
func incompleteError(format string, args ...any) error {
	return fmt.Errorf("%w: %s: %w", ErrIncomplete, fmt.Sprintf(format, args...), core.ErrArticleMissing)
}

func isMissing(err error) bool { return errors.Is(err, core.ErrArticleMissing) }
