package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
)

const (
	// DefaultSearchSettle is the default settle window after the first results
	// arrive when SearchOptions.FirstResults is true and SettleSet is false.
	DefaultSearchSettle = 250 * time.Millisecond

	// maxDetachedSearchFills bounds how many in-flight per-indexer cache-fill
	// searches may remain detached after early return or WaitTimeout across a
	// Manager at once.
	maxDetachedSearchFills = 64

	// Keep a single playback search from using up the detached fan-out.
	maxContinuingSearchParallel = 12

	// maxIndexerTimingSamples caps the per-indexer sliding window used to
	// report recent median/last latency on sources.resolve({kind: "indexers"}).
	maxIndexerTimingSamples = 20
)

// SearchOptions aliases core.IndexerSearchOptions for Manager.SearchWithOptions.
type SearchOptions = core.IndexerSearchOptions

// SearchResult aliases core.IndexerSearchResult for Manager.SearchWithOptions.
type SearchResult = core.IndexerSearchResult

type indexerTimingHistory struct {
	samples   []int64
	lastMS    int64
	hasSample bool
	lastError string
}

type searchFlights struct {
	mu     sync.Mutex
	active map[string]*searchFlight
	// followAdmitted lets Play share a background request for the same
	// exact query (run): one the indexer admitted (its hit is reserved and
	// the request is on the wire), or one that just completed whole. Set
	// for one client's own requests only: a background title search across
	// the fleet asks fewer queries than Play does.
	followAdmitted bool
	// recent holds whole answers of background requests completed within
	// recentAnswerWindow, by flight key.
	recent map[string]recentAnswer
	// log records how a Play query was answered, when set.
	log func(msg string, attrs ...any)
}

type searchAdmittedKey struct{}

// noteSearchAdmitted tells the flight running ctx's request that the
// indexer admitted it.
func noteSearchAdmitted(ctx context.Context) {
	if f, ok := ctx.Value(searchAdmittedKey{}).(*searchFlight); ok && f != nil {
		f.admitted.Store(true)
	}
}

type searchFlight struct {
	done    chan struct{}
	results []core.Release
	err     error
	// incomplete records that the leader's request missed part of its
	// answer (core.NoteSearchIncomplete), gapUntil that it missed only
	// gaps (core.NoteSearchGap) and until when, and private the private
	// copies it saw (core.PrivateHashes); all set before done closes.
	incomplete bool
	gapUntil   time.Time
	private    []string
	// keep is the leader's coverage when Keep's own refusals were all it
	// missed (core.SearchCoverage.KeepRefusalsOnly); set before done closes.
	keep *core.SearchCoverage
	// partial records that the leader's source reported its answer partial
	// (core.NoteSourcePartial); set before done closes.
	partial bool
	// admitted records that the leader's request was admitted by the
	// indexer (noteSearchAdmitted).
	admitted atomic.Bool
	// Totals across the HTTP attempts made by this flight, including retries.
	budgetTime, headerTime, settlementTime atomic.Int64
}

type searchSlot struct {
	client         *Client
	id             string
	name           string
	configuredName string
	skipReason     string
	skipped        bool
	started        time.Time
	finished       bool
	duration       time.Duration
	results        []core.Release
	err            error
	partial        bool // the source said its answer is partial
}

// EnabledIndexerStatuses returns one status entry per currently enabled indexer
// in priority order, all tagged with status and 0 ms.
func (m *Manager) EnabledIndexerStatuses(status string) []core.IndexerSearchStatus {
	if m == nil {
		return nil
	}
	clients := m.Clients()
	out := make([]core.IndexerSearchStatus, 0, len(clients))
	for _, cl := range clients {
		if !cl.Config().Enabled {
			continue
		}
		out = append(out, core.IndexerSearchStatus{
			IndexerID:      cl.indexerID(),
			Indexer:        cl.Name(),
			ConfiguredName: cl.Config().Name,
			Status:         status,
			MS:             0,
		})
	}
	return out
}

func indexerKind(cfg config.Indexer) string {
	switch {
	case cfg.IsBuiltin():
		return "builtin"
	case cfg.IsStremio():
		return "stremio"
	case cfg.IsZilean():
		return "zilean"
	case cfg.IsAddon():
		return "addon"
	case cfg.IsTorrent():
		return "torznab"
	default:
		return "newznab"
	}
}

// EnabledIndexers lists the owner's currently enabled indexers in priority
// order with kind, recent median/last latency (from Manager's timing history),
// and sanitized lastError. It never returns API keys, URLs, secrets, or cookies.
func (m *Manager) EnabledIndexers() []core.IndexerSearchStatus {
	if m == nil {
		return []core.IndexerSearchStatus{}
	}
	clients := m.Clients()
	m.searchTimingMu.RLock()
	out := make([]core.IndexerSearchStatus, 0, len(clients))
	for _, cl := range clients {
		cfg := cl.Config()
		if !cfg.Enabled {
			continue
		}
		id := cl.indexerID()
		entry := core.IndexerSearchStatus{
			IndexerID:      id,
			Indexer:        cl.Name(),
			ConfiguredName: cfg.Name,
			Kind:           indexerKind(cfg),
			TorrentSource:  cfg.IsTorrent(),
		}
		if h := m.timingHistory[id]; h != nil && h.hasSample {
			med := medianInt64(h.samples)
			last := h.lastMS
			entry.MedianMS = &med
			entry.LastMS = &last
			entry.LastError = h.lastError
		}
		out = append(out, entry)
	}
	m.searchTimingMu.RUnlock()
	return out
}

func medianInt64(samples []int64) int64 {
	if len(samples) == 0 {
		return 0
	}
	cp := make([]int64, len(samples))
	copy(cp, samples)
	slices.Sort(cp)
	n := len(cp)
	if n%2 == 1 {
		return cp[n/2]
	}
	return (cp[n/2-1] + cp[n/2]) / 2
}

func (m *Manager) recordIndexerTiming(id string, dur time.Duration, err error) {
	if m == nil || id == "" {
		return
	}
	if omitIndexerTiming(err) {
		return
	}
	ms := max(int64(0), dur.Milliseconds())
	errCode := ""
	if err != nil {
		errCode = classifyIndexerError(err)
	}
	m.searchTimingMu.Lock()
	m.recordIndexerTimingLocked(id, ms, errCode)
	m.searchTimingMu.Unlock()
}

// Cancellation and skips do not supply latency samples or new errors.
func omitIndexerTiming(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, core.ErrForegroundOnly) || errors.Is(err, ErrIndexerPaused) || errors.Is(err, ErrCategoryUnsupported)
}

// indexerHealthLocked returns or creates the health entry while searchTimingMu is held.
func (m *Manager) indexerHealthLocked(id string) *indexerTimingHistory {
	if m.timingHistory == nil {
		m.timingHistory = map[string]*indexerTimingHistory{}
	}
	h := m.timingHistory[id]
	if h == nil {
		h = &indexerTimingHistory{}
		m.timingHistory[id] = h
	}
	return h
}

func (m *Manager) recordIndexerTimingLocked(id string, ms int64, errCode string) {
	h := m.indexerHealthLocked(id)
	h.samples = append(h.samples, ms)
	if len(h.samples) > maxIndexerTimingSamples {
		h.samples = append(h.samples[:0], h.samples[len(h.samples)-maxIndexerTimingSamples:]...)
	}
	h.lastMS = ms
	h.hasSample = true
	h.lastError = errCode
}

// ErrBackgroundSourcePluginSearch reports a source plugin skipped by the background search policy.
var ErrBackgroundSourcePluginSearch = fmt.Errorf("%s: %w", core.IndexerSkipReasonBackgroundPlugin, core.ErrForegroundOnly)

func buildIndexerStatus(ctx context.Context, id, name, configuredName string, res []core.Release, err error, dur time.Duration) core.IndexerSearchStatus {
	st := core.IndexerSearchStatus{
		IndexerID:      id,
		Indexer:        name,
		ConfiguredName: configuredName,
		MS:             max(int64(0), dur.Milliseconds()),
	}
	if err != nil {
		switch {
		case errors.Is(err, core.ErrForegroundOnly):
			st.Status = core.IndexerStatusSkipped
			st.Reason = core.IndexerSkipReasonCacheOnly
			if errors.Is(err, ErrBackgroundSourcePluginSearch) {
				st.Reason = core.IndexerSkipReasonBackgroundPlugin
			}
			st.MS = 0
		case errors.Is(err, ErrIndexerPaused):
			st.Status = core.IndexerStatusSkipped
			st.Reason = core.IndexerSkipReasonPaused
			st.MS = 0
		case errors.Is(err, ErrCategoryUnsupported):
			// A backend that does not answer the category was never asked.
			st.Status = core.IndexerStatusSkipped
			st.Error = classifyIndexerError(err)
			st.Reason = core.IndexerSkipReasonCategory
			st.MS = 0
		case errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)):
			st.Status = core.IndexerStatusTimedOut
		default:
			st.Status = core.IndexerStatusError
			st.Error = classifyIndexerError(err)
		}
		return st
	}
	st.Status = core.IndexerStatusAnswered
	st.Results = len(res)
	st.NonTorrentOnly = len(res) > 0 && !slices.ContainsFunc(res, func(rel core.Release) bool {
		return rel.Protocol != core.ProtocolHTTP && rel.Protocol != core.ProtocolUsenet
	})
	return st
}

func normalizeIndexerFilter(list []string) map[string]bool {
	var set map[string]bool
	for _, raw := range list {
		k := strings.ToLower(strings.TrimSpace(raw))
		if k == "" {
			continue
		}
		if set == nil {
			set = map[string]bool{}
		}
		set[k] = true
	}
	return set
}

func matchesIndexerFilter(set map[string]bool, id, name string) bool {
	if len(set) == 0 {
		return false
	}
	if set[strings.ToLower(strings.TrimSpace(id))] {
		return true
	}
	if n := strings.ToLower(strings.TrimSpace(name)); n != "" && set[n] {
		return true
	}
	return false
}

// SearchWithOptions queries enabled indexers in parallel subject to opts,
// returning merged priority-ordered releases and per-indexer status for every
// enabled indexer.
func (m *Manager) SearchWithOptions(ctx context.Context, req core.SearchRequest, opts SearchOptions) (SearchResult, error) {
	allClients := m.Clients()
	skipSet := normalizeIndexerFilter(opts.SkipIndexers)
	onlySet := normalizeIndexerFilter(opts.OnlyIndexers)

	slots := make([]searchSlot, 0, len(allClients))
	skipIDs := map[string]bool{}
	active := 0
	for _, cl := range allClients {
		cfg := cl.Config()
		if !cfg.Enabled {
			continue
		}
		id := cl.indexerID()
		name := cl.Name()
		reason := indexerRequestSkipReason(ctx, req, cfg, id)
		if reason == "" && (matchesIndexerFilter(skipSet, id, name) ||
			(len(onlySet) > 0 && !matchesIndexerFilter(onlySet, id, name))) {
			reason = core.IndexerSkipReasonFiltered
		}
		skipped := reason != ""
		if skipped {
			skipIDs[id] = true
		} else {
			active++
		}
		slots = append(slots, searchSlot{
			client:         cl,
			id:             id,
			name:           name,
			configuredName: cfg.Name,
			skipReason:     reason,
			skipped:        skipped,
		})
	}

	if len(skipIDs) > 0 {
		ctx = core.WithIndexerSkip(ctx, skipIDs)
	}
	m.logSearchAdmission(ctx)

	if active == 0 {
		_, statuses, _, _ := snapshotSearchSlots(slots, time.Time{}, core.IndexerStatusTimedOut)
		return SearchResult{Indexers: statuses}, nil
	}

	earlyReturn := opts.FirstResults || opts.MinResults > 0
	hasWaitTimeout := opts.WaitTimeout > 0
	detachOnCutoff := earlyReturn || hasWaitTimeout

	var settle time.Duration
	switch {
	case opts.SettleSet:
		settle = max(0, opts.Settle)
	case opts.FirstResults:
		settle = DefaultSearchSettle
	default:
		settle = 0
	}

	bgLimit := opts.BackgroundTimeout
	if bgLimit <= 0 {
		bgLimit = defaultHTTPTimeout
		for _, s := range slots {
			if !s.skipped && s.client != nil {
				bgLimit = max(bgLimit, s.client.requestTimeout())
			}
		}
	}

	runCtx := ctx
	var bgCancel context.CancelFunc
	var bgID int
	if detachOnCutoff {
		m.bgMu.Lock()
		if m.bgClosed {
			m.bgMu.Unlock()
			return SearchResult{}, context.Canceled
		}
		parent := context.WithoutCancel(ctx)
		if opts.ContinuationContext != nil {
			// Preserve search-specific values on ctx while taking the
			// lifetime from the enclosing resolve, not the guest slice.
			var cancel context.CancelFunc
			parent, cancel = context.WithCancel(parent)
			stop := context.AfterFunc(opts.ContinuationContext, cancel)
			var timeoutCancel context.CancelFunc
			runCtx, timeoutCancel = context.WithTimeoutCause(parent, bgLimit, errSearchCeiling)
			bgCancel = func() {
				stop()
				cancel()
				timeoutCancel()
			}
		} else {
			runCtx, bgCancel = context.WithTimeoutCause(parent, bgLimit, errSearchCeiling)
		}
		if m.bgCancels == nil {
			m.bgCancels = map[int]context.CancelFunc{}
		}
		m.bgNextID++
		bgID = m.bgNextID
		m.bgCancels[bgID] = bgCancel
		m.bgWG.Add(1)
		m.bgMu.Unlock()
	}

	finishBG := func() {
		if !detachOnCutoff {
			return
		}
		m.bgMu.Lock()
		delete(m.bgCancels, bgID)
		m.bgMu.Unlock()
		bgCancel()
		m.bgWG.Done()
	}

	parallel := m.par
	if parallel <= 0 {
		parallel = max(1, active)
	}
	if opts.ContinueSearch != nil {
		parallel = min(parallel, maxContinuingSearchParallel)
	}
	sem := make(chan struct{}, parallel)

	var stateMu sync.Mutex
	seenKeys := make(map[string]struct{})
	doneCount := 0
	notify := make(chan struct{}, 1)
	signal := func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	}

	searchStart := time.Now()
	var wg sync.WaitGroup
	for i := range slots {
		if slots[i].skipped {
			continue
		}
		wg.Add(1)
		go func(idx int, cl *Client) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-runCtx.Done():
				stateMu.Lock()
				slots[idx].err = runCtx.Err()
				slots[idx].duration = time.Since(searchStart)
				slots[idx].finished = true
				doneCount++
				stateMu.Unlock()
				signal()
				return
			}
			started := time.Now()
			stateMu.Lock()
			slots[idx].started = started
			stateMu.Unlock()

			sctx, partial := core.WithSourcePartial(runCtx)
			res, err := m.searchClientCoalesced(sctx, cl, req)
			dur := time.Since(started)

			stateMu.Lock()
			slots[idx].results = res
			slots[idx].err = err
			slots[idx].partial = partial.Load()
			slots[idx].duration = dur
			slots[idx].finished = true
			if err == nil {
				for _, r := range res {
					seenKeys[mergeDedupeKey(r)] = struct{}{}
				}
			}
			doneCount++
			stateMu.Unlock()
			signal()
		}(i, slots[i].client)
	}

	// When WaitTimeout reaches/exceeds bgLimit, wait on runCtx.Done() rather
	// than a competing waitTimer so runCtx expires naturally with
	// DeadlineExceeded (recording the ceiling timeout in each client's breaker)
	// instead of racing bgCancel() into context.Canceled.
	waitOnRunCtx := hasWaitTimeout && opts.WaitTimeout >= bgLimit
	var waitTimer *time.Timer
	var waitCh <-chan time.Time
	var ceilingCh <-chan struct{}
	if waitOnRunCtx {
		ceilingCh = runCtx.Done()
	} else if hasWaitTimeout {
		waitTimer = time.NewTimer(opts.WaitTimeout)
		defer waitTimer.Stop()
		waitCh = waitTimer.C
	}

	var settleTimer *time.Timer
	var settleCh <-chan time.Time
	defer func() {
		if settleTimer != nil {
			settleTimer.Stop()
		}
	}()
	settleStarted := false

	earlyCut := false
	timedOutWait := false
	parentDone := false

waitLoop:
	for {
		stateMu.Lock()
		allDone := doneCount == active
		uniqueCount := len(seenKeys)
		stateMu.Unlock()

		if allDone {
			if waitOnRunCtx && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				timedOutWait = true
			}
			break
		}

		if opts.MinResults > 0 && uniqueCount >= opts.MinResults {
			if !opts.FirstResults && opts.SettleSet && settle > 0 {
				if !settleStarted {
					settleStarted = true
					settleTimer = time.NewTimer(settle)
					settleCh = settleTimer.C
				}
			} else {
				earlyCut = true
				break
			}
		}

		if opts.FirstResults && uniqueCount > 0 {
			if settle <= 0 {
				earlyCut = true
				break
			}
			if !settleStarted {
				settleStarted = true
				settleTimer = time.NewTimer(settle)
				settleCh = settleTimer.C
			}
		}

		select {
		case <-notify:
		case <-settleCh:
			earlyCut = true
			break waitLoop
		case <-waitCh:
			timedOutWait = true
			break waitLoop
		case <-ceilingCh:
			timedOutWait = true
			break waitLoop
		case <-ctx.Done():
			parentDone = true
			break waitLoop
		}
	}

	if parentDone {
		parentTimedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
		var merged []core.Release
		var statuses []core.IndexerSearchStatus
		if parentTimedOut {
			// Snapshot unfinished indexers as timed_out before bgCancel turns
			// their error into context.Canceled.
			stateMu.Lock()
			merged, statuses, _, _ = snapshotSearchSlots(slots, searchStart, core.IndexerStatusTimedOut)
			stateMu.Unlock()
		}
		if bgCancel != nil {
			bgCancel()
		}
		wg.Wait()
		finishBG()
		m.recordSlotsAfterWait(ctx, req, slots, parentTimedOut)
		if !parentTimedOut {
			merged, statuses, _, _ = snapshotSearchSlots(slots, searchStart, core.IndexerStatusTimedOut)
		}
		if len(merged) == 0 {
			return SearchResult{Indexers: statuses}, ctx.Err()
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return SearchResult{Indexers: statuses}, ctx.Err()
		}
		return SearchResult{Releases: merged, Indexers: statuses}, nil
	}

	stateMu.Lock()
	remaining := active - doneCount
	if remaining == 0 {
		merged, statuses, _, searchErr := snapshotSearchSlots(slots, searchStart, core.IndexerStatusTimedOut)
		stateMu.Unlock()
		wg.Wait()
		finishBG()
		m.recordSlotsAfterWait(ctx, req, slots, false)
		if len(merged) == 0 && searchErr != nil && !earlyCut && !timedOutWait {
			return SearchResult{Indexers: statuses}, searchErr
		}
		return SearchResult{Releases: merged, Indexers: statuses}, nil
	}
	stateMu.Unlock()

	// Early return (firstResults / minResults) or a WaitTimeout shorter than
	// the background ceiling leaves slow indexers running in the background
	// (within our detached cap) so their results populate Ether's search cache.
	// Those indexers are reported as pending (and listed in top-level pending).
	// When WaitTimeout reaches/exceeds the background ceiling (or the detached
	// cap is full), unfinished indexers are cancelled and reported as timed_out.
	hitCeiling := timedOutWait && opts.WaitTimeout >= bgLimit
	canDetach := detachOnCutoff && !hitCeiling
	reserved := 0
	if canDetach {
		m.bgMu.Lock()
		if !m.bgClosed && m.detachedCount+remaining <= maxDetachedSearchFills {
			m.detachedCount += remaining
			reserved = remaining
		}
		m.bgMu.Unlock()
	}

	if reserved > 0 {
		snapshot := func(context.Context) SearchResult {
			stateMu.Lock()
			defer stateMu.Unlock()
			merged, statuses, pending, _ := snapshotSearchSlots(slots, searchStart, core.IndexerStatusPending)
			return SearchResult{Releases: merged, Indexers: statuses, Pending: pending}
		}
		result := snapshot(ctx)
		if opts.ContinueSearch != nil && len(result.Pending) > 0 {
			opts.ContinueSearch(snapshot)
		}
		if m.log != nil {
			if debuggate.Enabled(ctx, m.log) {
				m.log.Debug("newznab manager search", append([]any{"active", active, "skipped", len(skipIDs), "results", len(result.Releases), "pending", len(result.Pending), "duration_ms", time.Since(searchStart).Milliseconds(), "early_return", earlyReturn}, safeRequestLogAttrs(req)...)...)
			}
		}
		go func(rem int) {
			defer func() {
				m.bgMu.Lock()
				m.detachedCount -= rem
				m.bgMu.Unlock()
				finishBG()
			}()
			wg.Wait()
			m.recordSlotsAfterWait(runCtx, req, slots, false)
		}(reserved)
		return result, nil
	}

	// Snapshot unfinished indexers as timed_out before cancelling them so they
	// are not reclassified as error:"canceled".
	stateMu.Lock()
	merged, statuses, _, _ := snapshotSearchSlots(slots, searchStart, core.IndexerStatusTimedOut)
	stateMu.Unlock()
	if bgCancel != nil {
		bgCancel()
	}
	wg.Wait()
	finishBG()
	m.recordSlotsAfterWait(ctx, req, slots, hitCeiling)
	if m.log != nil {
		if debuggate.Enabled(ctx, m.log) {
			m.log.Debug("newznab manager search", append([]any{"active", active, "skipped", len(skipIDs), "results", len(merged), "duration_ms", time.Since(searchStart).Milliseconds(), "early_return", earlyReturn, "ceiling_hit", hitCeiling}, safeRequestLogAttrs(req)...)...)
		}
	}
	return SearchResult{Releases: merged, Indexers: statuses}, nil
}

func (m *Manager) searchClientCoalesced(ctx context.Context, cl *Client, req core.SearchRequest) ([]core.Release, error) {
	return m.searchClientCoalescedWith(ctx, cl, req, nil)
}

func (m *Manager) searchClientCoalescedWith(ctx context.Context, cl *Client, req core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	if core.CachedIndexerSearch(ctx) {
		return cl.SearchWith(ctx, req, arrived)
	}
	key := cl.indexerID() + "|" + cacheKey(cl, req)
	if req.Fresh {
		key += "|fresh"
	}
	if cl.answersSeason(ctx) {
		// Answered from this drawer's season lookup: Play and other drawers
		// must not join it, wait for it or take its rows.
		key += "|season:" + core.SeasonLookupFrom(ctx).ID()
	}
	return m.flights.run(ctx, key, arrived, func(ctx context.Context) ([]core.Release, error) {
		return cl.SearchWith(ctx, req, arrived)
	})
}

// Background may share a running Play request. Play starts independently of
// work that may be paced or denied by a background allowance. A follower
// gets the leader's releases and its coverage: it counts as incomplete only
// when the leader's request missed part of its answer. Its gather is marked
// as missing part of the search either way, so the shared answer is asked
// about only by the search that made the request. The private copies the
// leader's request saw are noted for the follower too.
//
// With followAdmitted (one client's own requests), a viewer's Play also
// shares background work, in this order: a background request for the
// same query that completed within recentAnswerWindow is reused at once; a
// background request the indexer already admitted is followed. Either is
// taken only when its answer was whole and came from a request, never from
// a cache; otherwise Play sends its own request, so Play never starts later
// than it would alone. OwnSourceRequests turns both off.
func (g *searchFlights) run(ctx context.Context, key string, arrived func([]core.Release), run func(context.Context) ([]core.Release, error)) ([]core.Release, error) {
	fg := key + "|fg"
	if keepFlight(ctx) {
		fg += "|keep"
	}
	key = fg
	background := backgroundFlight(ctx)
	if background {
		key += "|bg"
	}
	play := g.followAdmitted && !background &&
		(core.IndexerPurpose(ctx) == core.IndexerPurposePlayback || core.ExplicitPlay(ctx))
	share := play && !core.OwnSourceRequests(ctx)
	followedBG := false
	for ctx.Err() == nil {
		g.mu.Lock()
		f := g.active[fg]
		if f == nil {
			f = g.active[key]
		}
		if f == nil && share {
			if recent, ok := g.recentLocked(fg + "|bg"); ok {
				g.mu.Unlock()
				core.NotePrivateHashes(ctx, recent.private)
				core.NoteSourceReused(ctx)
				g.note("reused fresh result", "age_ms", time.Since(recent.at).Milliseconds())
				out := slices.Clone(recent.results)
				if arrived != nil && len(out) > 0 {
					arrived(out)
				}
				return out, nil
			}
			if bg := g.active[fg+"|bg"]; bg != nil && !followedBG && bg.admitted.Load() {
				g.mu.Unlock()
				followedBG = true
				waited := time.Now()
				if out, ok := bg.follow(ctx, arrived); ok {
					g.note("joined in-flight request", "waited_ms", time.Since(waited).Milliseconds())
					return out, nil
				}
				continue
			}
		}
		if f != nil {
			g.mu.Unlock()
			waited := time.Now()
			select {
			case <-f.done:
				if errors.Is(f.err, context.Canceled) || errors.Is(f.err, context.DeadlineExceeded) {
					continue
				}
				f.noteCoverage(ctx)
				if f.partial {
					core.NoteSourcePartial(ctx)
				}
				core.NotePrivateHashes(ctx, f.private)
				core.SearchGatherFrom(ctx).MarkIncomplete()
				out := slices.Clone(f.results)
				if f.err == nil && arrived != nil && len(out) > 0 {
					arrived(out)
				}
				if play && f.err == nil {
					core.NoteSourceJoined(ctx)
					g.note("joined in-flight request", "waited_ms", time.Since(waited).Milliseconds())
				}
				return out, f.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		f = &searchFlight{done: make(chan struct{})}
		if g.active == nil {
			g.active = map[string]*searchFlight{}
		}
		g.active[key] = f
		g.mu.Unlock()
		started := time.Now()
		return func() (res []core.Release, err error) {
			rctx, coverage := core.WithSearchCoverage(ctx)
			if g.followAdmitted {
				rctx = context.WithValue(rctx, searchAdmittedKey{}, f)
			}
			rctx, private := core.WithPrivateHashes(rctx)
			rctx, partial := core.WithSourcePartial(rctx)
			defer func() {
				f.results, f.err, f.private = slices.Clone(res), err, private.Hashes()
				if coverage.KeepRefusalsOnly() {
					f.keep = coverage
				} else if until, gapOnly := coverage.GapOnly(); gapOnly {
					f.gapUntil = until
				} else {
					f.incomplete = coverage.Incomplete()
				}
				f.noteCoverage(ctx)
				if f.partial = partial.Load(); f.partial {
					core.NoteSourcePartial(ctx)
				}
				if play && f.admitted.Load() {
					core.NoteSourceOwn(ctx)
					elapsed := time.Since(started)
					attrs := []any{"duration_ms", elapsed.Milliseconds(), "success", err == nil}
					if budget := time.Duration(f.budgetTime.Load()); elapsed >= time.Second && budget > 0 {
						attrs = append(attrs, "budget_ms", budget.Milliseconds(),
							"http_headers_ms", time.Duration(f.headerTime.Load()).Milliseconds(),
							"settlement_ms", time.Duration(f.settlementTime.Load()).Milliseconds())
					}
					g.note("own request", attrs...)
				}
				g.mu.Lock()
				delete(g.active, key)
				if background && g.followAdmitted && f.whole() {
					g.rememberLocked(key, f)
				}
				close(f.done)
				g.mu.Unlock()
			}()
			return run(rctx)
		}()
	}
	return nil, ctx.Err()
}

// recentAnswerWindow is how long a background request's whole answer can
// stand in for Play's own request for the same query: about the life of a
// detail page's search, so Play gets what that search just fetched.
const recentAnswerWindow = 60 * time.Second

// maxRecentAnswers bounds the remembered answers per client.
const maxRecentAnswers = 256

type recentAnswer struct {
	results []core.Release
	private []string
	at      time.Time
}

// whole reports that a completed flight made a request and got its whole
// answer: no error, nothing missing or partial. Set fields are read after
// done closes, or by the flight itself before it does.
func (f *searchFlight) whole() bool {
	return f.admitted.Load() && f.err == nil && !f.incomplete && f.gapUntil.IsZero() && f.keep == nil && !f.partial
}

func (g *searchFlights) rememberLocked(key string, f *searchFlight) {
	now := time.Now()
	for k, r := range g.recent {
		if now.Sub(r.at) >= recentAnswerWindow {
			delete(g.recent, k)
		}
	}
	if len(g.recent) >= maxRecentAnswers {
		return
	}
	if g.recent == nil {
		g.recent = map[string]recentAnswer{}
	}
	g.recent[key] = recentAnswer{results: f.results, private: f.private, at: now}
}

func (g *searchFlights) recentLocked(key string) (recentAnswer, bool) {
	r, ok := g.recent[key]
	if !ok {
		return recentAnswer{}, false
	}
	if time.Since(r.at) >= recentAnswerWindow {
		delete(g.recent, key)
		return recentAnswer{}, false
	}
	return r, true
}

func (g *searchFlights) note(msg string, attrs ...any) {
	if g.log != nil {
		g.log(msg, attrs...)
	}
}

// follow waits for an admitted background request on Play's behalf. ok is
// false when it failed or missed part of its answer: Play then sends its
// own request, as it would have without the background one.
func (f *searchFlight) follow(ctx context.Context, arrived func([]core.Release)) (_ []core.Release, ok bool) {
	select {
	case <-f.done:
	case <-ctx.Done():
		return nil, false
	}
	if !f.whole() {
		return nil, false
	}
	core.NotePrivateHashes(ctx, f.private)
	core.NoteSourceJoined(ctx)
	out := slices.Clone(f.results)
	if arrived != nil && len(out) > 0 {
		arrived(out)
	}
	return out, true
}

// noteCoverage notes on ctx what the flight's request missed.
func (f *searchFlight) noteCoverage(ctx context.Context) {
	if f.keep != nil {
		core.NoteKeepRefusals(ctx, f.keep)
	} else if f.incomplete {
		core.NoteSearchIncomplete(ctx)
	} else if !f.gapUntil.IsZero() {
		core.NoteSearchGap(ctx, f.gapUntil)
	}
}

func snapshotSearchSlots(slots []searchSlot, searchStart time.Time, unfinishedStatus string) ([]core.Release, []core.IndexerSearchStatus, []core.IndexerRef, error) {
	now := time.Now()
	seen := map[string]int{}
	var merged []core.Release
	var failures fleetSearchFailures
	hasError := false
	var pending []core.IndexerRef
	statuses := make([]core.IndexerSearchStatus, len(slots))

	for i, s := range slots {
		if s.client != nil && !s.client.Config().Enabled {
			s.skipped = true
			s.skipReason = core.IndexerSkipReasonDisabled
		}
		st := core.IndexerSearchStatus{
			IndexerID:      s.id,
			Indexer:        s.name,
			ConfiguredName: s.configuredName,
		}
		if !s.skipped && s.finished {
			failures.add(s.err, s.name)
		}
		switch {
		case s.skipped:
			st.Status = core.IndexerStatusSkipped
			st.Reason = s.skipReason
			st.MS = 0
		case !s.finished:
			st.Status = unfinishedStatus
			ref := s.started
			if ref.IsZero() {
				ref = searchStart
			}
			st.MS = max(int64(0), now.Sub(ref).Milliseconds())
			if unfinishedStatus == core.IndexerStatusPending {
				pending = append(pending, core.IndexerRef{
					IndexerID: s.id,
					Indexer:   s.name,
				})
			}
		case errors.Is(s.err, core.ErrForegroundOnly), errors.Is(s.err, ErrIndexerPaused), errors.Is(s.err, ErrCategoryUnsupported):
			st = buildIndexerStatus(context.Background(), s.id, s.name, s.configuredName, s.results, s.err, s.duration)
		case s.err != nil:
			hasError = true
			st.MS = max(int64(0), s.duration.Milliseconds())
			if errors.Is(s.err, context.DeadlineExceeded) {
				st.Status = core.IndexerStatusTimedOut
			} else {
				st.Status = core.IndexerStatusError
				st.Error = classifyIndexerError(s.err)
			}
		default:
			st.Status = core.IndexerStatusAnswered
			st.Results = len(s.results)
			st.SourcePartial = s.partial
			st.MS = max(int64(0), s.duration.Milliseconds())
			for _, r := range s.results {
				key := mergeDedupeKey(r)
				if idx, ok := seen[key]; ok {
					foldDuplicate(&merged[idx], r)
					continue
				}
				seen[key] = len(merged)
				merged = append(merged, r)
			}
		}
		statuses[i] = st
	}
	if hasError && len(merged) == 0 {
		return nil, statuses, pending, failures.err()
	}
	return merged, statuses, pending, nil
}

func (m *Manager) recordSlotsAfterWait(ctx context.Context, req core.SearchRequest, slots []searchSlot, deadlineHit bool) {
	timings := make([]SearchTiming, 0, len(slots))
	purpose := usagePurpose(ctx)
	day := time.Now().UTC().Format("2006-01-02")
	for _, s := range slots {
		if s.skipped {
			continue
		}
		e := ""
		if s.err != nil {
			noteSearchMiss(ctx, s.err)
			e = s.err.Error()
		}
		timings = append(timings, SearchTiming{Indexer: s.name, Duration: s.duration, Err: e})
		shareKey := s.name + "|" + purpose
		if s.err != nil {
			if !errors.Is(s.err, errSpeculativeShare) || m.shouldLogSpeculativeShare(shareKey, day) {
				m.logSearchFailure(ctx, s.client, req, s.err)
			}
		} else {
			m.clearSpeculativeShareLog(shareKey)
		}
	}
	m.searchTimingMu.Lock()
	m.searchTimings = timings
	for _, s := range slots {
		if s.skipped {
			continue
		}
		err := s.err
		if deadlineHit && errors.Is(err, context.Canceled) {
			err = context.DeadlineExceeded
		}
		if omitIndexerTiming(err) {
			continue
		}
		errCode := ""
		if err != nil {
			errCode = classifyIndexerError(err)
		}
		m.recordIndexerTimingLocked(s.id, max(int64(0), s.duration.Milliseconds()), errCode)
	}
	m.searchTimingMu.Unlock()
}

// classifyIndexerError maps an indexer error to a short, credential-free code
// safe to surface to plugins.
func classifyIndexerError(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, core.ErrBudgetExhausted):
		return "budget_exhausted"
	case errors.Is(err, core.ErrIndexerHostBusy):
		return "host_busy"
	case errors.Is(err, ErrIndexerPaused):
		return "paused"
	case errors.Is(err, ErrMissingDefinition):
		return "missing_definition"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, ErrCategoryUnsupported):
		return "category_unsupported"
	}
	if errors.Is(err, core.ErrSourceAuth) {
		return "auth_failed"
	}
	var ae *APIError
	if errors.As(err, &ae) {
		switch {
		case ae.Budget:
			return "budget_exhausted"
		case ae.Code == http.StatusTooManyRequests:
			return "rate_limited"
		case ae.Code >= 500 && ae.Code < 600:
			return "upstream_error"
		case ae.Code > 0:
			return fmt.Sprintf("api_error_%d", ae.Code)
		default:
			return "api_error"
		}
	}
	return "search_failed"
}
