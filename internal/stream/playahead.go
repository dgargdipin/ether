package stream

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// Playback read-ahead keeps minutes of the title being played downloaded into
// the disk segment cache ahead of its reader, so a provider that stalls for
// tens of seconds does not stall the viewer. The in-memory read-ahead
// (source.go) covers seconds; this covers Engine.playAhead of media time,
// sized from the media demand playback reports after probing.
//
// It runs one loop per playing source at core.PriorityPrefetch, the lane the
// connection pool caps at a share of each provider's connections and never
// grants while a viewer's or read-ahead request waits, so it uses spare
// capacity without delaying demand reads, first bytes or seeks. Fetched
// segments go to disk only (never the hot buffer). It is driven by demand
// reads: a reader that stops reading (pause, session end) stops it within one
// batch or chunk, and Close cancels it. Ordinary depth across sources is at
// most a quarter of the cache's limit (budget or free-space floor) ahead.
//
// For direct play, playback keeps a lead up to date (SetReadAheadLead): the
// bytes from the playhead to the read-ahead target, sized with the title's
// time map. Only the part beyond ordinary depth is bounded by this source's
// share of the room the cache estimates (core.SegmentCacheRoom), split evenly
// between playing sources holding a lead. A shorter lead leaves the ordinary
// depth unchanged.
//
// With the default streaming parallelism (usenet.readAheadParallel and
// prefetchParallel left untouched) it fetches in batches (playAheadBatch):
// up to playBatch at a time, PrefetchParallel articles at once, and the next
// batch starts once the whole batch has finished. A seek cancels the batch.
//
// When the owner raises the parallelism it fetches through a rolling window
// (playAheadRun): up to the play-ahead parallelism of small chunks
// (playChunk) are in flight at once, each fetched article by article, and a
// freed slot takes the next chunk straight away. One slow article only holds
// its own chunk, so the other slots keep the provider connections busy
// instead of idling until a whole batch has finished. Coverage (playNext)
// advances over the completed chunks in offset order. The window reaches at
// most playMaxSpans chunks past the oldest one still in flight. A seek
// cancels the chunks still in flight for the old position.
//
// Canceled work stays inside the fill's limit: a canceled article fetch
// ends at once, but a cache write already under way is finished before its
// slot is free again (rangeOpts.drain), so quick seeks cannot pile up writes
// holding their payloads.

const (
	// playMinConsumed is how much a reader must have read sequentially
	// before it counts as playback rather than a probe or an index read
	// (capped at playMinMedia of media for low bitrates).
	playMinConsumed = 16 << 20
	playMinMedia    = 15 * time.Second
	// playIdle stops read-ahead for a reader that has not read for this
	// long (a long pause or an abandoned seek position).
	playIdle = 3 * time.Minute
	// playBatch is the most one batch fetches before the target is
	// re-planned (default parallelism).
	playBatch = 64 << 20
	// playChunk is one rolling-window unit: a few articles fetched in order
	// by one slot.
	playChunk = 4 << 20
	// playMaxSpans bounds a rolling window: while its oldest chunk is still
	// in flight it dispatches at most this many chunks (256 MiB) from it, so
	// a stalled article bounds both the bookkeeping and how much is fetched
	// that coverage cannot yet count.
	playMaxSpans = 64
	// playReplan bounds how long a run waits for a slot before it looks at
	// the reader's position again.
	playReplan = time.Second
	// playLowWater (or an eighth of a smaller depth) avoids starting a run
	// for every article the reader consumes.
	playLowWater = 8 << 20
	// playCacheShare: all playing sources together hold at most
	// 1/playCacheShare of the cache limit ahead of their readers.
	playCacheShare = 4
	playMaxBytes   = 512 << 20
	// playBackoff pauses a loop after a fetch error other than a missing
	// article, so a broken provider is not hammered.
	playBackoff = 10 * time.Second
)

type readAheadLead struct {
	position, n int64
}

// SetReadAheadLead implements core.ReadAheadLeadSetter. A seek can put
// another reader at the playhead even when the lead is the same length.
func (s *source) SetReadAheadLead(position, n int64) bool {
	if s.e.cache == nil {
		return false
	}
	if n <= 0 {
		s.playLead.Store(nil)
		return false
	}
	old := s.playLead.Swap(&readAheadLead{position, n})
	if old == nil || n > old.n || position != old.position {
		s.kickPlayAhead()
	}
	return true
}

// UpdatePlaybackReadAhead changes the media time playing sources keep
// downloaded ahead (0 = off). Running loops pick it up on their next plan.
func (e *Engine) UpdatePlaybackReadAhead(d time.Duration) {
	e.playAhead.Store(int64(max(d, 0)))
}

func (e *Engine) playbackReadAhead() time.Duration { return time.Duration(e.playAhead.Load()) }

// SetPlaybackDuration implements core.PlaybackDurationSetter: the source's
// average bitrate (size over running time) turns minutes into bytes.
func (s *source) SetPlaybackDuration(d time.Duration) {
	if d <= 0 || s.plan.size <= 0 {
		return
	}
	s.SetPlaybackRate(max(int64(float64(s.plan.size)/d.Seconds()), 1))
}

func (s *source) SetPlaybackRate(bytesPerSecond int64) {
	for current := s.playRate.Load(); bytesPerSecond > current; current = s.playRate.Load() {
		if s.playRate.CompareAndSwap(current, bytesPerSecond) {
			s.growAllPlayingWindows()
			s.kickPlayAhead()
			return
		}
	}
}

// SetPlaybackPaused suspends speculative near and far Usenet read-ahead while
// the viewer is paused, and resumes filling when playback resumes.
func (s *source) SetPlaybackPaused(paused bool) {
	if paused {
		s.playPaused.Store(true)
		s.mu.Lock()
		cancel := s.playPauseCancel
		s.playPauseCancel = nil
		s.raPending = false
		for _, c := range s.cursors {
			c.frontier = min(c.frontier, max(c.scheduled, c.next))
		}
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return
	}
	if !s.playPaused.Swap(false) {
		return
	}
	now := time.Now()
	s.lastRead.Store(now.UnixNano())
	s.mu.Lock()
	for _, c := range s.cursors {
		c.used = now
	}
	s.mu.Unlock()
	s.kickReadAhead()
	s.kickPlayAhead()
}

// ReleasePausedBuffers stops read-ahead and drops unread in-memory article
// buffers once an idle paused session transitions to away.
func (s *source) ReleasePausedBuffers() {
	s.SetPlaybackPaused(true)
	s.mu.Lock()
	s.cursors = nil
	s.mu.Unlock()
	if s.e == nil || s.rel == nil {
		return
	}
	s.e.mu.Lock()
	sole := s.rel.refs <= 1
	s.e.mu.Unlock()
	if sole {
		s.e.hot.dropRelease(s.rel.digest)
	}
}

func (s *source) beginPlayAheadContext() (context.Context, context.CancelFunc, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil || s.playPaused.Load() {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.playPauseCancel = cancel
	return ctx, func() {
		cancel()
		s.mu.Lock()
		s.playPauseCancel = nil
		s.mu.Unlock()
	}, true
}

// kickPlayAhead wakes (starting once) the playback read-ahead loop.
func (s *source) kickPlayAhead() {
	if s.playPaused.Load() || s.playRate.Load() <= 0 || s.e.cache == nil || s.e.playbackReadAhead() <= 0 {
		return
	}
	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	if !s.playRunning {
		s.playRunning = true
		s.raWG.Add(1) // under mu with closed unset: Close has not started waiting
		go s.playAheadLoop()
	}
	s.mu.Unlock()
	s.signalPlayAhead()
}

func (s *source) signalPlayAhead() {
	select {
	case s.playWake <- struct{}{}:
	default:
	}
}

func (s *source) playAheadLoop() {
	defer s.raWG.Done()
	s.e.playSources.Store(s, struct{}{})
	defer s.e.playSources.Delete(s)
	for {
		s.playWaiting.Store(true)
		select {
		case <-s.ctx.Done():
			s.playWaiting.Store(false)
			return
		case <-s.playWake:
		}
		s.playWaiting.Store(false)
		for {
			var again bool
			var err error
			if s.e.rollingPlayAhead() {
				again, err = s.playAheadRun()
			} else {
				again, err = s.playAheadBatch()
			}
			if s.ctx.Err() != nil {
				return
			}
			if err != nil {
				if debuggate.Enabled(s.ctx, s.e.log) {
					s.e.log.Debug("playback read-ahead failed", "outcome", logredact.ErrorKind(err))
				}
				t := time.NewTimer(playBackoff)
				select {
				case <-s.ctx.Done():
					t.Stop()
					return
				case <-t.C:
				}
				continue
			}
			if !again {
				break
			}
		}
	}
}

// playAheadBatch fetches the next batch of the target, at most playBatch,
// with PrefetchParallel articles at once, and reports whether to plan the
// next one. Missing articles are left to the reader's repair path, while
// transient/backoff errors keep the batch eligible for retry once providers
// recover instead of falsely inflating BufferedAhead.
//
// Like a rolling run, the batch is canceled when another reader becomes the
// target (a seek: again reports that a new batch should start at once) or
// there is no target any more, so a stalled article of the old position
// does not keep the new one from being filled.
func (s *source) playAheadBatch() (again bool, err error) {
	c, from, to, ok := s.playPlan()
	if !ok {
		return false, nil
	}
	to = min(to, from+playBatch)
	parallel := max(1, min(s.e.prefetchParallel(), s.raLimit()/2))
	batchCtx, cancel, ok := s.beginPlayAheadContext()
	if !ok {
		return false, nil
	}
	defer cancel()
	moved := make(chan bool, 1) // the target moved: whether to start again
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		t := time.NewTicker(playReplan)
		defer t.Stop()
		for {
			select {
			case <-batchCtx.Done():
				return
			case <-t.C:
				if cur := s.playWindow().c; cur != c {
					moved <- cur != nil
					cancel()
					return
				}
			}
		}
	}()
	s.logPlayFill(from)
	err = s.e.prefetchRangeN(batchCtx, s.rel, s.plan, s.fo.cacheID, from, to-from, s.playAheadFetchOpts(batchCtx, c, parallel))
	cancel()
	<-watched
	if s.ctx.Err() != nil {
		return false, s.ctx.Err()
	}
	select {
	case again := <-moved:
		return again, nil
	default:
	}
	if s.playPaused.Load() {
		return false, nil
	}
	if err != nil && !isMissing(err) {
		return false, err
	}
	s.mu.Lock()
	c.playNext = max(c.playNext, to)
	s.mu.Unlock()
	return true, nil
}

// playSpan is one dispatched chunk of a run, or a gap the reader already
// passed (done from the start).
type playSpan struct {
	from, to int64
	done     bool
	// passed: the reader read past the chunk while it was in flight. It no
	// longer holds coverage back, its fetch is canceled and its outcome
	// ignored.
	passed bool
	cancel context.CancelFunc
}

// playAheadRun fills the target ahead of one reader through a rolling window
// of chunk fetches, following the target as the reader moves, and returns
// once the target is covered and nothing is in flight.
//
// A run ends early, canceling its chunks still in flight (what they already
// downloaded stays on disk), when:
//   - another reader becomes the most recent (a seek): again reports that a
//     new run should start at once. The chunks only fetch ahead of a
//     position nobody reads any more, and would hold provider connections
//     and delay the run for the new position. A canceled chunk only
//     detaches this run's wait: a viewer's read never joins a background
//     flight, so it is not affected;
//   - there is no target any more (the reader paused past playIdle, the
//     buffer was turned off);
//   - a chunk fails with an error other than a missing article: err reports
//     it, the loop backs off, and coverage stops before that chunk so it is
//     retried once providers recover.
func (s *source) playAheadRun() (again bool, err error) {
	c, from, _, ok := s.playPlan()
	if !ok {
		return false, nil
	}
	runCtx, cancelRun, ok := s.beginPlayAheadContext()
	if !ok {
		return false, nil
	}
	var (
		mu       sync.Mutex
		spans    []*playSpan
		inflight int
		failed   error
		wg       sync.WaitGroup
	)
	defer func() {
		cancelRun()
		wg.Wait()
	}()
	freed := make(chan struct{}, 1)
	// advance moves coverage over the completed chunks at the front; mu held.
	advance := func() {
		n := 0
		for n < len(spans) && spans[n].done {
			n++
		}
		if n == 0 {
			return
		}
		upTo := spans[n-1].to
		spans = spans[n:]
		s.mu.Lock()
		c.playNext = max(c.playNext, upTo)
		s.mu.Unlock()
	}
	// A run starts at least this much past the coverage (playPlan); later
	// chunks are no smaller, except at the end of the file, so a reader
	// moving on does not dispatch a one-article chunk every re-plan.
	minChunk := max(1, min(int64(playChunk), int64(playLowWater), s.playAheadBytes()/8))
	next := from
	for {
		cur, pfrom, pto, yielding := s.playTarget()
		if cur == nil {
			return false, s.ctx.Err()
		}
		if cur != c {
			return true, nil
		}
		s.mu.Lock()
		reader := c.next
		s.mu.Unlock()
		mu.Lock()
		if failed != nil {
			mu.Unlock()
			if s.playPaused.Load() {
				return false, nil
			}
			return false, failed
		}
		busy, pending := inflight, len(spans)
		// Chunks the reader itself has read past no longer count.
		for _, sp := range spans {
			if !sp.done && sp.to <= reader {
				sp.done, sp.passed = true, true
				sp.cancel()
			}
		}
		if pfrom > next {
			// The reader's in-memory window already covers this. Consecutive
			// gaps share one record, so a reader moving on while the oldest
			// chunk stalls does not grow the bookkeeping. (Only a gap: a
			// chunk's bounds stay fixed for its fetch.)
			if n := len(spans); n > 0 && spans[n-1].cancel == nil && spans[n-1].to == next {
				spans[n-1].to = pfrom
			} else {
				spans = append(spans, &playSpan{from: next, to: pfrom, done: true})
			}
			next = pfrom
		}
		advance()
		mu.Unlock()
		to := pto
		if next >= to || (to-next < minChunk && to < s.plan.size) {
			if busy == 0 {
				return yielding, nil
			}
		} else if busy < max(1, min(s.e.prefetchParallel(), s.raLimit()/2)) && pending < s.e.playMaxSpans {
			s.logPlayFill(next)
			chunkCtx, cancel := context.WithCancel(runCtx)
			sp := &playSpan{from: next, to: min(next+playChunk, to), cancel: cancel}
			next = sp.to
			mu.Lock()
			spans = append(spans, sp)
			inflight++
			mu.Unlock()
			wg.Add(1)
			opts := s.playAheadFetchOpts(chunkCtx, c, 1)
			go func() {
				defer wg.Done()
				defer cancel()
				// failFast: a failure ends the chunk (and the run) at once,
				// even with a stalled article after it in the chunk.
				ferr := s.e.prefetchRangeN(chunkCtx, s.rel, s.plan, s.fo.cacheID, sp.from, sp.to-sp.from, opts)
				mu.Lock()
				inflight--
				switch {
				case sp.passed || runCtx.Err() != nil:
					// Read past, or the run is over: the outcome does not count.
				case ferr == nil || isMissing(ferr):
					// Missing articles are left to the reader's repair path.
					sp.done = true
					advance()
				case failed == nil:
					// Transient/backoff errors keep the chunk eligible for
					// retry instead of falsely inflating BufferedAhead.
					failed = ferr
				}
				mu.Unlock()
				select {
				case freed <- struct{}{}:
				default:
				}
			}()
			continue
		}
		t := time.NewTimer(playReplan)
		select {
		case <-s.ctx.Done():
		case <-freed:
		case <-t.C:
		}
		t.Stop()
		if s.ctx.Err() != nil {
			return false, s.ctx.Err()
		}
	}
}

func (s *source) playAheadFetchOpts(ctx context.Context, c *cursor, parallel int) rangeOpts {
	var tally *sessionTally
	if c != nil {
		tally = c.tally.Load()
	}
	return rangeOpts{
		parallel: parallel, meter: &s.meter, tally: tally, drain: true, failFast: true,
		missing: func(begin, end int64) bool { return s.reportReadAheadGap(ctx, c, begin, end) },
	}
}

// playAheadBytes is the byte depth for one source: the configured media time
// at the source's bitrate, within its share of the cache limit.
func (s *source) playAheadBytes() int64 {
	d, rate := s.e.playbackReadAhead(), s.playRate.Load()
	if d <= 0 || rate <= 0 || s.e.cache == nil {
		return 0
	}
	want := int64(min(d.Seconds()*float64(rate), playMaxBytes))
	var limit int64
	switch cache := s.e.cache.(type) {
	case interface{ PlaybackUsageLimit() int64 }:
		limit = cache.PlaybackUsageLimit()
	case core.SegmentCacheLimit:
		limit = cache.UsageLimit()
	default:
		return want
	}
	if limit >= 0 {
		want = min(want, limit/(playCacheShare*max(1, s.e.activePlayers())))
	}
	return want
}

// activePlayers counts the sources sharing the read-ahead allowance: those
// with a demand read within playIdle. A paused viewer's source keeps its loop
// (and its session) but stops shrinking the depth of viewers still playing,
// and counts again as soon as it reads.
func (e *Engine) activePlayers() int64 {
	cutoff := time.Now().Add(-playIdle).UnixNano()
	var n int64
	e.playSources.Range(func(k, _ any) bool {
		if k.(*source).lastRead.Load() > cutoff {
			n++
		}
		return true
	})
	return n
}

// playPlan picks the reader to read ahead of (the most recently active one
// that is playing) and the range [from, to) a new run starts on. It waits
// until the target has moved a low-water mark past the coverage, so a reader
// does not start a run for every article it consumes.
func (s *source) playPlan() (c *cursor, from, to int64, ok bool) {
	for {
		c, from, to, yielding := s.playTarget()
		if c != nil && s.playReady(from, to, s.playAheadBytes()) {
			s.logLeadShortfall(to)
			return c, from, to, true
		}
		if !yielding {
			return nil, 0, 0, false
		}
		// A peer can catch up without another demand read waking this loop.
		select {
		case <-s.ctx.Done():
			return nil, 0, 0, false
		case <-s.playWake:
		case <-time.After(playReplan):
		}
	}
}

func (s *source) playReady(from, to, depth int64) bool {
	return from < to && (to == s.plan.size || to-from >= min(playLowWater, depth/8))
}

// Only the source's own loop records transitions. Peer scans and the
// batch watcher take snapshots without changing the log.
var playLogSeq atomic.Uint64

type playLog struct {
	source, reader                uint64
	offset, consumed, minConsumed int64
	lead                          *readAheadLead
	started                       readAheadLead
	share                         int64
	reason                        string
}

func (s *source) logPlayTarget(w playWindow, room, share int64, reason string) {
	if !debuggate.Enabled(s.ctx, s.e.log) {
		s.playLog = nil
		return
	}
	if s.playLog == nil {
		s.playLog = &playLog{source: playLogSeq.Add(1)}
	}
	d := s.playLog
	d.offset, d.consumed, d.minConsumed, d.lead = w.offset, w.consumed, w.minConsumed, w.lead
	var reader uint64
	if w.c != nil {
		if w.c.playLogID == 0 {
			w.c.playLogID = playLogSeq.Add(1)
		}
		reader = w.c.playLogID
	}
	if reader != d.reader {
		s.e.log.Debug("playback read-ahead reader changed", "source", d.source,
			"oldReader", d.reader, "reader", reader, "offset", w.offset)
	}
	if reader != d.reader || w.lead == nil {
		d.started = readAheadLead{}
	}
	d.reader = reader
	if reason == "inactive" && d.reason == "" {
		return
	}
	if share != d.share || reason != d.reason {
		d.share, d.reason = share, reason
		s.e.log.Debug("playback read-ahead extension changed", "source", d.source,
			"shareBytes", share, "roomBytes", room, "heldBytes", w.held, "reason", reason)
	}
}

// A plan may already be covered. Log only the first dispatch for a
// distinct report or a change of reader, including in a rolling run.
func (s *source) logPlayFill(from int64) {
	d := s.playLog
	if d == nil || d.lead == nil || d.started == *d.lead {
		return
	}
	d.started = *d.lead
	s.e.log.Debug("playback read-ahead fill started", "source", d.source, "reader", d.reader,
		"offset", d.offset, "consumedBytes", d.consumed, "minBytes", d.minConsumed,
		"position", d.lead.position, "leadBytes", d.lead.n, "from", from)
}

// logLeadShortfall logs, once per run or batch, a lead the plan stops short
// of: by the room, a peer filling its depth or a gap in a RAR set.
func (s *source) logLeadShortfall(to int64) {
	d := s.playLog
	if d == nil || d.lead == nil {
		return
	}
	next := d.offset
	if end := next + min(d.lead.n, s.plan.size-next); end > to {
		s.e.log.Debug("playback read-ahead short of the lead", "source", d.source,
			"wantedBytes", end-next, "plannedBytes", max(0, to-next), "shortBytes", end-to)
	}
}

// playWindow snapshots one eligible reader under its own source lock.
// The ordinary end and the lead both follow the reader, even on a seek.
type playWindow struct {
	c                                *cursor
	from, ordinary, end, held, depth int64
	offset, consumed, minConsumed    int64
	owner                            *sessionTally
	lead                             *readAheadLead
}

// DrivingReadAhead uses the planner's selected reader, but the reporting
// viewer's lead. Another viewer can be reading much farther into the file.
// A match wakes the loop so either the report or the reserve worker can
// resume filling after the cache limit recovers on an unchanged lead.
func (s *source) DrivingReadAhead(playID string, position, n int64) bool {
	w := s.playWindow()
	ownReader := playID != "" && w.owner != nil && w.owner.playID == playID
	driving := w.c != nil && w.lead != nil && position >= 0 && n > 0 &&
		w.offset >= position && w.offset-position-w.minConsumed <= n &&
		(ownReader || w.offset == position || s.cachedReadAheadBridge(position, w.offset))
	if driving {
		s.signalPlayAhead()
	}
	return driving
}

// A later viewer's cursor can cover the reporting viewer only if every byte
// up to its selected offset is already cached. Use verified, indexed segments so
// handover never has to read the cache or resolve an archive layout.
func (s *source) cachedReadAheadBridge(from, to int64) bool {
	cache, ok := s.e.cache.(interface{ HasIndexedSegment(string, int) bool })
	if !ok || s.releaseID == "" || s.plan.encrypted != nil || s.plan.beforeRARGap(from, to) < to {
		return false
	}
	layout := s.plan.layout()
	if layout == nil {
		return false
	}
	var covered int64
	for _, pc := range layout.pieces(from, to-from) {
		if !s.plan.isVerified(pc.vol) {
			return false
		}
		file := s.plan.vols[pc.vol]
		next := pc.off
		for _, slot := range file.slotsFor(pc.off, pc.n) {
			begin, end, exact := file.rangeOf(slot)
			if !exact || begin > next || end <= next || !cache.HasIndexedSegment(s.releaseID, file.cacheSlot(slot)) {
				return false
			}
			next = end
			if next >= pc.off+pc.n {
				break
			}
		}
		if next < pc.off+pc.n {
			return false
		}
		covered += pc.n
	}
	return covered == to-from
}

func (s *source) playMinBytes() int64 {
	return min(int64(playMinConsumed), max(int64(playMinMedia.Seconds()*float64(s.playRate.Load())), 1))
}

func (s *source) playReaderLocked(now time.Time, lead *readAheadLead, minConsumed int64) *cursor {
	var c, nearest *cursor
	for _, cur := range s.cursors {
		if now.Sub(cur.used) >= playIdle {
			continue
		}
		if cur.consumed >= minConsumed && (c == nil || cur.used.After(c.used)) {
			c = cur
		}
		// The player's buffer can put the reader ahead of the report.
		// Allow the same distance that would qualify a sequential reader.
		if lead != nil && lead.position >= 0 && cur.next >= lead.position &&
			cur.next-lead.position <= minConsumed && (nearest == nil || cur.next < nearest.next) {
			nearest = cur
		}
	}
	if nearest != nil && (c == nil || nearest.used.After(c.used)) {
		c = nearest
	}
	return c
}

func (s *source) playWindow() playWindow {
	if s.playPaused.Load() {
		return playWindow{}
	}
	depth := s.playAheadBytes()
	if depth <= 0 {
		return playWindow{}
	}
	minConsumed := s.playMinBytes()
	now := time.Now()
	cutoff, share := s.readAheadShare(now)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return playWindow{}
	}
	lead := s.playLead.Load()
	c := s.playReaderLocked(now, lead, minConsumed)
	if c == nil {
		return playWindow{}
	}
	// The in-memory window right after the reader is the near read-ahead's.
	from := max(c.playNext, c.next)
	if c.used.After(cutoff) {
		from = max(from, c.next+min(c.window, share))
	}
	ordinary := c.next + min(depth, s.plan.size-c.next)
	end := ordinary
	if lead != nil && lead.n > depth {
		end = c.next + min(lead.n, s.plan.size-c.next)
	}
	if gap := s.plan.beforeRARGap(c.next, end); gap < end {
		end = gap
		from = min(from, end)
	}
	return playWindow{c: c, depth: depth, from: from, ordinary: min(ordinary, end), end: end,
		held: max(0, c.playNext-ordinary), offset: c.next, consumed: c.consumed, minConsumed: minConsumed,
		owner: c.tally.Load(), lead: lead}
}

// playTarget caps total coverage beyond ordinary depth. A batch finishes
// before the next starts. The rolling run dispatches only from its frontier
// up to this same end, even while older chunks hold back playNext.
func (s *source) playTarget() (c *cursor, from, to int64, yielding bool) {
	w := s.playWindow()
	r, ok := s.e.cache.(core.SegmentCacheRoom)
	if !ok || w.end <= w.ordinary {
		s.logPlayTarget(w, 0, 0, "inactive")
		return w.c, w.from, w.ordinary, false
	}
	room := r.AdmissibleRoom()
	if room <= 0 {
		s.logPlayTarget(w, 0, 0, "no_room")
		return w.c, w.from, w.ordinary, false
	}
	share, short := s.extensionShare(room, w.held)
	to = w.ordinary + min(w.end-w.ordinary, share)
	if short {
		s.logPlayTarget(w, room, share, "peer_depth")
		return w.c, w.from, w.ordinary, s.playReady(w.from, to, w.depth)
	}
	s.logPlayTarget(w, room, share, "available")
	return w.c, w.from, to, false
}

// Split the room plus coverage already held. A source above its new
// share keeps those bytes, leaving only the remainder for late arrivals.
func (s *source) extensionShare(room, held int64) (int64, bool) {
	short := false
	pool := room + held
	claims := []int64{held}
	cutoff := time.Now().Add(-playIdle).UnixNano()
	s.e.playSources.Range(func(k, _ any) bool {
		peer := k.(*source)
		if peer != s && peer.lastRead.Load() > cutoff {
			w := peer.playWindow()
			// Ordinary work takes priority, even without a lead. Use the same
			// near window, gap and low-water rules as the peer's own loop.
			if peer.playReady(w.from, w.ordinary, w.depth) {
				short = true
				if peer.playWaiting.Load() {
					// Its near-window credit can expire without another read.
					peer.signalPlayAhead()
				}
			}
			if w.c != nil && peer.playLead.Load() != nil {
				pool += w.held
				claims = append(claims, w.held)
			}
		}
		return true
	})
	slices.Sort(claims)
	for n := len(claims); n > 1; n-- {
		share := pool / int64(n)
		if claims[n-1] <= share {
			return share, short
		}
		pool -= claims[n-1]
	}
	return pool, short
}
