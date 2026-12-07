package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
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
}

type searchFlight struct {
	done    chan struct{}
	results []core.Release
	err     error
	// incomplete records that the leader's request missed part of its
	// answer (core.NoteSearchIncomplete), and private the private copies it
	// saw (core.PrivateHashes); both set before done closes.
	incomplete bool
	private    []string
}

type searchSlot struct {
	client         *Client
	id             string
	name           string
	configuredName string
	skipped        bool
	started        time.Time
	finished       bool
	duration       time.Duration
	results        []core.Release
	err            error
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
	return errors.Is(err, context.Canceled) || errors.Is(err, ErrIndexerPaused) || errors.Is(err, ErrCategoryUnsupported)
}

func (m *Manager) recordIndexerTimingLocked(id string, ms int64, errCode string) {
	if m.timingHistory == nil {
		m.timingHistory = map[string]*indexerTimingHistory{}
	}
	h := m.timingHistory[id]
	if h == nil {
		h = &indexerTimingHistory{}
		m.timingHistory[id] = h
	}
	h.samples = append(h.samples, ms)
	if len(h.samples) > maxIndexerTimingSamples {
		h.samples = append(h.samples[:0], h.samples[len(h.samples)-maxIndexerTimingSamples:]...)
	}
	h.lastMS = ms
	h.hasSample = true
	h.lastError = errCode
}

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
			st.MS = 0
		case errors.Is(err, ErrIndexerPaused):
			st.Status = core.IndexerStatusSkipped
			st.Reason = core.IndexerSkipReasonPaused
			st.MS = 0
		case errors.Is(err, ErrCategoryUnsupported):
			// A backend that does not answer the category was never asked.
			st.Status = core.IndexerStatusSkipped
			st.Error = classifyIndexerError(err)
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
		skipped := core.IndexerSkipped(ctx, id) ||
			(core.TorrentOnlySearch(ctx) && !cfg.IsTorrent()) ||
			matchesIndexerFilter(skipSet, id, name) ||
			(len(onlySet) > 0 && !matchesIndexerFilter(onlySet, id, name))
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
			skipped:        skipped,
		})
	}

	if len(skipIDs) > 0 {
		ctx = core.WithIndexerSkip(ctx, skipIDs)
	}
	ctx = m.reuseWarmSearch(ctx, req, allClients)

	if active == 0 {
		statuses := make([]core.IndexerSearchStatus, len(slots))
		for i, s := range slots {
			statuses[i] = core.IndexerSearchStatus{
				IndexerID: s.id,
				Indexer:   s.name,
				Status:    core.IndexerStatusSkipped,
				MS:        0,
			}
		}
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

			res, err := m.searchClientCoalesced(runCtx, cl, req)
			dur := time.Since(started)

			stateMu.Lock()
			slots[idx].results = res
			slots[idx].err = err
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
func (g *searchFlights) run(ctx context.Context, key string, arrived func([]core.Release), run func(context.Context) ([]core.Release, error)) ([]core.Release, error) {
	fg := key + "|fg"
	key = fg
	if backgroundSearch(ctx) {
		key += "|bg"
	}
	for ctx.Err() == nil {
		g.mu.Lock()
		f := g.active[fg]
		if f == nil {
			f = g.active[key]
		}
		if f != nil {
			g.mu.Unlock()
			select {
			case <-f.done:
				if errors.Is(f.err, context.Canceled) || errors.Is(f.err, context.DeadlineExceeded) {
					continue
				}
				if f.incomplete {
					core.NoteSearchIncomplete(ctx)
				}
				core.NotePrivateHashes(ctx, f.private)
				core.SearchGatherFrom(ctx).MarkIncomplete()
				out := slices.Clone(f.results)
				if f.err == nil && arrived != nil && len(out) > 0 {
					arrived(out)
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
		return func() (res []core.Release, err error) {
			rctx, coverage := core.WithSearchCoverage(ctx)
			rctx, private := core.WithPrivateHashes(rctx)
			defer func() {
				f.results, f.err, f.incomplete, f.private = slices.Clone(res), err, coverage.Incomplete(), private.Hashes()
				if f.incomplete {
					core.NoteSearchIncomplete(ctx)
				}
				g.mu.Lock()
				delete(g.active, key)
				close(f.done)
				g.mu.Unlock()
			}()
			return run(rctx)
		}()
	}
	return nil, ctx.Err()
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
		st := core.IndexerSearchStatus{
			IndexerID:      s.id,
			Indexer:        s.name,
			ConfiguredName: s.configuredName,
		}
		if !s.skipped && s.finished {
			failures.add(s.err)
		}
		switch {
		case s.skipped:
			st.Status = core.IndexerStatusSkipped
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
		case errors.Is(s.err, core.ErrForegroundOnly):
			st.Status = core.IndexerStatusSkipped
			st.MS = 0
		case s.err != nil && errors.Is(s.err, ErrIndexerPaused):
			st.Status = core.IndexerStatusSkipped
			st.Reason = core.IndexerSkipReasonPaused
			st.MS = 0
		case errors.Is(s.err, ErrCategoryUnsupported):
			st.Status = core.IndexerStatusSkipped
			st.Error = classifyIndexerError(s.err)
			st.MS = 0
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
			core.NoteSearchIncomplete(ctx)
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
	var ae *APIError
	if errors.As(err, &ae) {
		switch {
		case ae.Budget:
			return "budget_exhausted"
		case ae.Code == http.StatusUnauthorized || ae.Code == http.StatusForbidden || ae.Code == 100 || ae.Code == 101 || ae.Code == 102:
			return "auth_failed"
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
