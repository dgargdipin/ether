package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// maxCursors is how many independent sequential readers a source tracks
// (a player reading the video while a prober reads the index, ...).
const maxCursors = 4

// backSlack tolerates small backwards steps of a sequential reader.
const backSlack = 1 << 20

// cursor follows one sequential reader.
type cursor struct {
	requestBegin   int64 // foreground start; next includes bytes still being read
	next           int64 // offset after the last byte read
	window         int64 // current read-ahead window
	frontier       int64 // read-ahead scheduled up to here
	used           time.Time
	verifying      bool // one archive-layout verification per cursor
	blocked        bool // failed verification waits for a new foreground read
	backoffBlocked bool // paused during provider backoff; resumes once active read succeeds

	// Playback read-ahead (playahead.go).
	consumed int64 // sequential bytes this reader has read
	playNext int64 // playback read-ahead covered up to here

	// Of consumed, bytes whose reads completed, each counted once; spans are
	// those reads, sorted and disjoint.
	delivered   int64
	raisedAfter int64 // completed-byte threshold following the last forward jump
	spans       []byteSpan
}

// source implements core.MediaSource.
type source struct {
	healthyOnce             sync.Once
	liveStart, missingStart uint64

	recovery  repairObserver
	bulk      *bulkReader
	e         *Engine
	rel       *release
	plan      *plan
	releaseID string
	fo        fetchOpts

	// prefixFailed is set once early bytes of this source failed their
	// confirmation: its reads then take the ordinary path only.
	prefixFailed atomic.Bool

	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	cursors []*cursor
	closed  bool

	damage damageRecovery

	raSem     chan struct{}
	raWG      sync.WaitGroup
	raPumping bool // protected by mu; one source-local scheduling pump
	raPending bool // coalesced foreground/completion wakeup

	// retentionBase is each plan volume's retention-routing totals when the
	// source opened (core.ProviderMissHint.RetentionRouting), so Close can
	// log what this stream's requests saved.
	retentionBase [][2]int64

	playRate    atomic.Int64  // playback bytes per second; 0 = unknown
	lastRead    atomic.Int64  // UnixNano of the last demand read
	playWake    chan struct{} // coalesced wakeups of the playback read-ahead loop
	playRunning bool          // protected by mu

	meter deliveryMeter // network delivery for this source (delivery.go)
}

// probeSource confines even plain ReaderAt calls (for example, archive
// inspection) to the probe's lifetime and the no-read-ahead lane.
type probeSource struct {
	*source
	ctx context.Context
}

func (s *probeSource) ReadAt(p []byte, off int64) (int, error) {
	return s.ReadAtContext(s.ctx, p, off)
}

func (s *probeSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	return s.ReadAtPrefetchContext(ctx, p, off)
}

// ReadViewsAtContext keeps a probe on its own lane: it copies, never lends.
func (s *probeSource) ReadViewsAtContext(ctx context.Context, p []byte, off int64) (int, [][]byte, error) {
	n, err := s.ReadAtContext(ctx, p, off)
	return n, nil, err
}

func newSource(e *Engine, rel *release, p *plan, releaseID string) *source {

	ctx, cancel := context.WithCancel(e.ctx)
	e.active.Add(1)
	s := &source{
		e: e, rel: rel, plan: p, releaseID: releaseID,
		bulk:   &bulkReader{e: e, r: rel, prio: core.PriorityReadahead, fo: fetchOpts{cacheID: releaseID}},
		fo:     fetchOpts{cacheID: releaseID},
		ctx:    ctx,
		cancel: cancel,
		raSem:  make(chan struct{}, maxAdaptiveParallel),

		playWake: make(chan struct{}, 1),
	}
	s.fo.repairProgress = s.reportRepair
	if p != nil {
		s.retentionBase = make([][2]int64, len(p.vols))
		for i, pf := range p.vols {
			if pf != nil {
				s.retentionBase[i][0], s.retentionBase[i][1] = pf.misses.RetentionRouting()
			}
		}
	}
	s.meter.owner = s
	s.fo.meter = &s.meter
	s.bulk.fo = s.fo
	e.sources.Store(s, struct{}{})
	return s
}

func (s *source) Size() int64                { return s.plan.size }
func (s *source) Name() string               { return s.plan.name }
func (*source) UsesUsenetReadCallback() bool { return true }

func (s *source) Origin() string                  { return "Usenet" }
func (s *source) ReleaseID() string               { return s.releaseID }
func (s *source) AuthoredDuration() time.Duration { return s.plan.authoredDuration }
func (s *source) ResolvedArchiveMember() bool     { return s.plan.resolvedMember }

// archiveVolumesSource wraps one or more raw archive volume *source streams
// (e.g. a compressed or solid RAR/7z/ZIP set for a non-video release) so
// callers implementing ArchiveVolumeSource can extract the target member
// through the shared archive reader stack without a second archive stack.
type archiveVolumesSource struct {
	vols      []*source
	format    string
	member    string
	name      string
	releaseID string
	closeOnce sync.Once
}

func (a *archiveVolumesSource) Size() int64 {
	if len(a.vols) == 0 {
		return 0
	}
	return a.vols[0].Size()
}

func (*archiveVolumesSource) UsesUsenetReadCallback() bool { return true }

func (a *archiveVolumesSource) Origin() string    { return "Usenet" }
func (a *archiveVolumesSource) Name() string      { return a.name }
func (a *archiveVolumesSource) ReleaseID() string { return a.releaseID }

func (a *archiveVolumesSource) ReadAt(p []byte, off int64) (int, error) {
	if len(a.vols) == 0 {
		return 0, io.EOF
	}
	return a.vols[0].ReadAt(p, off)
}

func (a *archiveVolumesSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if len(a.vols) == 0 {
		return 0, io.EOF
	}
	return a.vols[0].ReadAtContext(ctx, p, off)
}

func (a *archiveVolumesSource) ArchiveVolumes() ([]core.MediaSource, string, string) {
	out := make([]core.MediaSource, len(a.vols))
	for i, v := range a.vols {
		out[i] = v
	}
	return out, a.format, a.member
}

func (a *archiveVolumesSource) Close() error {
	var first error
	a.closeOnce.Do(func() {
		for _, v := range a.vols {
			if err := v.Close(); err != nil && first == nil {
				first = err
			}
		}
	})
	return first
}

// Close stops read-ahead and releases the index. Safe to call twice.
func (s *source) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	s.raWG.Wait()
	if debuggate.Enabled(context.Background(), s.e.log) {
		s.e.log.Debug("stream: source closed",
			"release_ref", logredact.Fingerprint(s.fo.cacheID),
			"size", s.plan.size,
			"buffered_ahead", s.BufferedAhead(),
			"hot_hits", s.e.hotHits.Load(),
			"cache_hits", s.e.cacheHits.Load(),
			"fetches", s.e.fetches.Load(),
			"coalesced", s.e.coalesced.Load(),
		)
	}
	s.logRetentionRouting()
	s.e.sources.Delete(s)
	s.e.active.Add(-1)
	s.e.release(s.rel)
	return nil
}

// ReadAt implements io.ReaderAt. It is safe for concurrent use. A segment
// missing on every provider surfaces as an error wrapping
// core.ErrArticleMissing.
func (s *source) ReadAt(p []byte, off int64) (int, error) {
	return s.readAt(s.ctx, p, off, true)
}

// ReadAtContext lets HTTP readers cancel an in-flight segment read.
func (s *source) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if core.IsWarmExtras(ctx) {
		return s.ReadAtPrefetchContext(ctx, p, off)
	}
	return s.readAt(ctx, p, off, true)
}

// BufferedAhead reports contiguous bytes completed ahead of the most recent
// reader, bounded by playback read-ahead coverage.
func (s *source) BufferedAhead() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var c *cursor
	for _, cur := range s.cursors {
		if cur.playNext <= cur.next {
			continue
		}
		if c == nil || cur.used.After(c.used) {
			c = cur
		}
	}
	if c == nil {
		return 0
	}
	return max(0, min(c.playNext, s.plan.size)-c.next)
}

// ReadAtPrefetchContext reads without speculative read-ahead and yields to
// live playback by assigning missing articles interruptible background priority.
func (s *source) ReadAtPrefetchContext(ctx context.Context, p []byte, off int64) (int, error) {
	if core.IsSubtitleWindowRead(ctx) {
		// These bytes are needed by a waiting viewer. Allow the exact range
		// to use idle connections while retaining the live lane's reserve.
		return s.readAtPriority(ctx, p, off, core.PriorityReadahead)
	}
	return s.readAtPriority(core.WithInterruptiblePrefetch(ctx), p, off, core.PriorityPrefetch)
}

// ReadMetadataAtContext avoids speculative read-ahead for bounded index reads.
func (s *source) ReadMetadataAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if core.IsWarmExtras(ctx) {
		return s.ReadAtPrefetchContext(ctx, p, off)
	}
	return s.readAt(ctx, p, off, false)
}

func (s *source) readAt(parent context.Context, p []byte, off int64, ahead bool) (int, error) {
	return s.readAtWithPriority(parent, p, off, ahead, 0, core.PriorityLive, nil)
}

func (s *source) readAtPriority(parent context.Context, p []byte, off int64, prio core.Priority) (int, error) {
	return s.readAtWithPriority(parent, p, off, false, 0, prio, nil)
}

// With ahead, read-ahead follows the read, starting no earlier than
// aheadPast (0: right after it).
func (s *source) readAtWithPriority(parent context.Context, p []byte, off int64, ahead bool, aheadPast int64, prio core.Priority, failure *prefixFailure) (int, error) {
	return s.readAtOpts(parent, p, off, ahead, aheadPast, prio, failure, nil)
}

// readAtOpts is readAtWithPriority; with views, the read lends segment bytes
// there instead of copying them into p (see ReadViewsAtContext).
func (s *source) readAtOpts(parent context.Context, p []byte, off int64, ahead bool, aheadPast int64, prio core.Priority, failure *prefixFailure, views *viewSink) (int, error) {
	if s.ctx.Err() != nil {
		return 0, ErrClosed
	}
	if err := parent.Err(); err != nil {
		return 0, err
	}
	if s.fo.noRepair {
		parent = context.WithValue(parent, healthWorkKey{}, true)
	}
	if off < 0 {
		return 0, fmt.Errorf("stream: negative offset %d", off)
	}
	size := s.plan.size
	if off >= size {
		return 0, io.EOF
	}
	want := p
	if rem := size - off; int64(len(want)) > rem {
		want = want[:rem]
	}
	ahead = ahead && !core.IsPlaybackProbe(parent) && core.UsenetReadAheadAllowed(parent)
	var cur *cursor
	var afterJump bool
	if ahead {
		cur, afterJump = s.readAheadPast(off, int64(len(want)), aheadPast)
	}

	baseCtx := core.WithStreamKey(parent, s)
	if prio == core.PriorityLive && !core.IsBackgroundCheck(parent) && parent.Value(healthWorkKey{}) != true && s.e.opts.BackoffHold > 0 {
		baseCtx = withBackoffHold(baseCtx, time.Now().Add(s.e.opts.BackoffHold))
	}
	ctx, cancel := context.WithTimeout(baseCtx, s.e.opts.ReadTimeout)
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	defer cancel()
	fo := s.fo
	fo.prefixFailure = failure
	fo.afterJump = afterJump
	fo.views = views
	n, err := s.read(ctx, want, off, prio, fo)
	if err != nil {
		if errors.Is(err, context.Canceled) && s.ctx.Err() != nil {
			err = ErrClosed
		} else if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("stream: read %d bytes at %d of %s timed out: %w", len(want), off, s.plan.name, err)
		} else if IsRejection(err) {
			err = fmt.Errorf("%w: %w", core.ErrReleaseRejected, err)
		}
		return n, err
	}
	if cb := s.e.opts.OnHealthy; cb != nil && prio == core.PriorityLive && n > 0 && s.rel.liveArticles.Load() > s.liveStart && !core.IsBackgroundCheck(parent) {
		s.healthyOnce.Do(func() {
			e := s.e
			r := s.rel
			e.mu.Lock()
			defer e.mu.Unlock()
			if !e.closed {
				e.wg.Go(func() {
					r.feedbackMu.Lock()
					defer r.feedbackMu.Unlock()
					if r.missingEpoch.Load() == s.missingStart {
						cb(r.feedbackID)
					}
				})
			}
		})
	}
	if ahead && n > 0 {
		s.noteDelivered(cur, off, int64(n))
		s.clearBackoffBlocked(off, int64(n))
		if s.playRate.Load() > 0 {
			// The first foreground read teaches perFetchBps; widen the cursor
			// window and schedule additional adaptive concurrency immediately.
			s.growPlayingWindow(off, int64(n))
		}
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// read fills p (within the video) at off.
func (s *source) read(ctx context.Context, p []byte, off int64, prio core.Priority, fo fetchOpts) (int, error) {
	if fo.views != nil && len(s.plan.spans) > 0 {
		fo.views.spoil() // remux rewrites the bytes in p
		fo.views = nil
	}
	read := s.readWithDamageRecovery
	if core.DownloadRange(ctx) {
		// Shared sources can have playback damage concealment installed.
		// A download must deliver the original bytes, including after a seek.
		read = s.readRawWithOpts
	}
	n, err := read(ctx, p, off, prio, fo)
	if len(s.plan.spans) > 0 && n > 0 {
		// A multi-clip Blu-ray feature gets one continuous timeline.
		raw := func(dst []byte, from int64) (int, error) { return read(ctx, dst, from, prio, fo) }
		if rerr := remux(s.plan.spans, p[:n], off, raw); rerr != nil {
			return 0, rerr // p holds timestamps only partly rewritten
		}
	}
	return n, err
}

// readPlan reads video bytes through the plan's layout, verifying volumes
// before serving from them.
func readPlan(ctx context.Context, e *Engine, rel *release, p *plan, buf []byte, off int64, prio core.Priority, fo fetchOpts) (int, error) {
	if fo.views != nil && (len(p.sub) > 0 || p.encrypted != nil) {
		fo.views.spoil() // these assemble the bytes in buf
		fo.views = nil
	}
	if len(p.sub) > 0 {
		return readSub(ctx, e, rel, p, buf, off, prio, fo)
	}
	if p.encrypted != nil {
		return readEncryptedPlan(ctx, e, rel, p, buf, off, prio, fo)
	}
	v := verifier{e: e, prio: prio, fo: fo}
	v.fo.views = nil // volume checks read headers into their own buffers
	for attempt := 0; ; attempt++ {
		lay := p.layout()
		pcs := lay.pieces(off, int64(len(buf)))
		var unverified []int
		for _, pc := range pcs {
			if !p.isVerified(pc.vol) {
				unverified = append(unverified, pc.vol)
			}
		}
		if len(unverified) > 0 {
			if attempt > 3 {
				return 0, fmt.Errorf("stream: %s layout keeps changing: %w", p.name, ErrCorrupt)
			}
			// Fetch the wanted segments speculatively while the volume
			// headers are checked; they are usually right. The read below
			// joins the same flights, so these waiters are canceled and
			// joined before returning, and never enter repair themselves.
			stop := speculate(ctx, e, rel, p, pcs, prio, fo)
			err := p.ensure(ctx, v, unverified)
			if err != nil || p.layout().version != lay.version {
				stop()
				if err != nil {
					return 0, err
				}
				continue
			}
			defer stop()
		}
		var n int
		for _, pc := range pcs {
			m, err := e.readFile(ctx, rel, p.vols[pc.vol], buf[pc.bufOff:pc.bufOff+pc.n], pc.off, prio, fo)
			n += m
			if err != nil {
				if p.invalidateLayout != nil {
					p.invalidateLayout()
				}
				if err == io.EOF {
					err = fmt.Errorf("stream: volume %d of %s ended early: %w", pc.vol+1, p.name, ErrCorrupt)
				}
				return n, err
			}
		}
		return n, nil
	}
}

// speculate starts one fetch per slot of pcs and returns a function that
// cancels and joins them.
func speculate(ctx context.Context, e *Engine, rel *release, p *plan, pcs []piece, prio core.Priority, fo fetchOpts) func() {
	ctx, cancel := context.WithCancel(ctx)
	fo.noRepair = true
	fo.views = nil
	var wg sync.WaitGroup
	for _, pc := range pcs {
		pf := p.vols[pc.vol]
		for _, i := range pf.slotsFor(pc.off, pc.n) {
			wg.Go(func() { _, _ = e.segment(ctx, rel, pf, i, prio, fo) })
		}
	}
	return func() { cancel(); wg.Wait() }
}

// Keep enough decoded bytes ahead to cover ordinary article retries. The
// hot buffer and configured read-ahead limit still cap the window in bytes.
const nearPlaybackSeconds = 5

func (s *source) playbackWindow(rate, partSize int64, slots int) int64 {
	return max(min(rate, s.e.opts.ReadAheadMax/nearPlaybackSeconds)*nearPlaybackSeconds, 2*int64(slots)*partSize)
}

func (s *source) windowBudget(n int64) (partSize, windowCap int64) {
	opts := s.e.opts
	partSize = s.rel.partSize.Load()
	if partSize <= 0 {
		partSize = 716800
	}
	windowCap = min(opts.ReadAheadMax, opts.HotBufferBytes/2,
		max(int64(0), opts.HotBufferBytes-n-2*partSize))
	return partSize, windowCap
}

// readAhead updates the reader cursors and schedules background fetches
// ahead of a sequential reader.
func (s *source) readAhead(off, n int64) { s.readAheadPast(off, n, 0) }

// readAheadPast is readAhead with read-ahead starting no earlier than past
// (0: off+n). Bytes up to past are skipped, not consumed.
func (s *source) readAheadPast(off, n, past int64) (*cursor, bool) {
	now := time.Now()
	end := off + n
	opts := s.e.opts
	// A speculative window must coexist with the foreground request in the
	// decoded cache. Reserve half the cache for demand reads, and account for
	// whole articles straddling the read/window boundaries. Otherwise a small
	// cache can evict prefetched bytes before the player ever consumes them.
	partSize, windowCap := s.windowBudget(n)
	rate := s.playRate.Load()
	s.lastRead.Store(now.UnixNano())
	targetLimit := s.raQueueLimit()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, false
	}
	var c *cursor
	for _, cur := range s.cursors {
		if off >= cur.next-backSlack && off <= cur.next+cur.window {
			c = cur
			break
		}
	}
	if c == nil {
		initial := opts.ReadAheadMin
		if s.e.repairOptions().Enabled {
			initial = max(initial, 32<<20)
		}
		if rate > 0 {
			initial = max(initial, s.playbackWindow(rate, partSize, targetLimit))
		}
		c = &cursor{next: end, window: min(initial, windowCap), frontier: end, consumed: n}
		if len(s.cursors) < maxCursors {
			s.cursors = append(s.cursors, c)
		} else {
			oldest := 0
			for i, cur := range s.cursors {
				if cur.used.Before(s.cursors[oldest].used) {
					oldest = i
				}
			}
			s.cursors[oldest] = c
		}
	} else {
		if off > c.next {
			// A short jump can still match the same cursor's window.
			// Let queued tails drain while sequential delivery resumes.
			c.raisedAfter = c.delivered + playMinConsumed
		}
		if off >= c.next-backSlack && end > c.next {
			// Sequential progress: grow the window with the bytes consumed.
			c.window = min(windowCap, c.window+2*(end-c.next))
			c.consumed += end - c.next
			if rate > 0 || c.consumed >= playMinConsumed {
				// A playing reader's window must hold every fetch the
				// adaptive concurrency allows, twice over.
				c.window = max(c.window, min(windowCap, s.playbackWindow(rate, partSize, targetLimit)))
			}
		}
		c.next = max(c.next, end)
	}
	if past > 0 {
		c.frontier = max(c.frontier, min(past, s.plan.size))
	}
	c.requestBegin = off
	c.window = min(c.window, windowCap)
	c.used = now
	c.blocked = false // a new demand read permits retrying a failed layout check
	c.backoffBlocked = false
	afterJump := c.raisedAfter > c.delivered
	s.mu.Unlock()
	s.kickReadAhead()
	s.kickPlayAhead()
	return c, afterJump
}

// byteSpan is the byte range [from, to).
type byteSpan struct{ from, to int64 }

// cursorSpans bounds the completed ranges a cursor remembers. Past it the two
// lowest merge: the bytes between them are taken as counted and never
// credited later, so the bound can only undercount a reader.
const cursorSpans = 8

// noteDelivered credits a completed foreground read to the cursor it began
// on, counting each byte once whatever order reads complete in: a reread, or
// a read overlapping an earlier one, adds just its new bytes.
func (s *source) noteDelivered(c *cursor, off, n int64) {
	if c == nil || n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var added int64
	c.spans, added = addSpan(c.spans, byteSpan{off, off + n})
	c.delivered = min(c.consumed, c.delivered+added)
}

// addSpan merges r into spans (sorted, disjoint, at most cursorSpans) and
// reports how many of r's bytes were not in them.
func addSpan(spans []byteSpan, r byteSpan) ([]byteSpan, int64) {
	added := r.to - r.from
	i := 0
	for i < len(spans) && spans[i].to < r.from {
		i++
	}
	j := i
	for ; j < len(spans) && spans[j].from <= r.to; j++ {
		added -= max(0, min(r.to, spans[j].to)-max(r.from, spans[j].from))
		r.from, r.to = min(r.from, spans[j].from), max(r.to, spans[j].to)
	}
	spans = slices.Replace(spans, i, j, r)
	if len(spans) > cursorSpans {
		spans[1].from = spans[0].from
		spans = slices.Delete(spans, 0, 1)
	}
	return spans, added
}

func (s *source) clearBackoffBlocked(off, n int64) {
	end := off + n
	cleared := false
	s.mu.Lock()
	if !s.closed {
		for _, cur := range s.cursors {
			if cur.backoffBlocked && (cur.requestBegin == off || (end >= cur.next-backSlack && end <= cur.next+cur.window)) {
				cur.backoffBlocked = false
				cleared = true
			}
		}
	}
	s.mu.Unlock()
	if cleared {
		s.kickReadAhead()
	}
}

// growPlayingWindow expands an active cursor's window once completed fetches
// raise raLimit, so adaptive read-ahead fans out without waiting for the next
// foreground ReadAt.
func (s *source) growPlayingWindow(off, n int64) {
	partSize, windowCap := s.windowBudget(n)
	wantWindow := min(windowCap, s.playbackWindow(s.playRate.Load(), partSize, s.raQueueLimit()))
	end := off + n
	grew := false
	s.mu.Lock()
	if !s.closed {
		for _, cur := range s.cursors {
			if cur.requestBegin == off || (end >= cur.next-backSlack && end <= cur.next+cur.window) {
				if wantWindow > cur.window {
					cur.window = wantWindow
					grew = true
				}
				break
			}
		}
	}
	s.mu.Unlock()
	if grew {
		s.kickReadAhead()
	}
}

// kickReadAhead coalesces wakeups into one source-local scheduler. Workers add
// its reference before dropping their own, so Close/Wait cannot miss a refill.
func (s *source) kickReadAhead() {
	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.raPending = true
	if s.raPumping {
		s.mu.Unlock()
		return
	}
	s.raPumping = true
	s.raWG.Add(1)
	s.mu.Unlock()
	go s.pumpReadAhead()
}

func (s *source) pumpReadAhead() {
	defer s.raWG.Done()
	for {
		s.mu.Lock()
		if s.closed || s.ctx.Err() != nil || !s.raPending {
			s.raPumping = false
			s.mu.Unlock()
			return
		}
		s.raPending = false
		cursors := slices.Clone(s.cursors)
		// After a seek the new demand cursor gets the next available slot.
		// An old cursor may still serve another active reader, so leave its
		// in-flight reads alone and service it when the new window is filled.
		slices.SortStableFunc(cursors, func(a, b *cursor) int { return b.used.Compare(a.used) })
		s.mu.Unlock()
		for _, c := range cursors {
			s.mu.Lock()
			present := false
			for _, current := range s.cursors {
				if current == c {
					present = true
					break
				}
			}
			if !present || s.closed || c.blocked || c.backoffBlocked || c.verifying {
				s.mu.Unlock()
				continue
			}
			from := max(c.frontier, c.next)
			to := min(c.next+c.window, s.plan.size)
			if from >= to {
				s.mu.Unlock()
				continue
			}
			c.frontier = to // this pump alone claims frontiers; completions only wake it
			s.mu.Unlock()
			scheduled := s.scheduleCursor(from, to, c)
			s.mu.Lock()
			if c.frontier == to && scheduled < to {
				c.frontier = scheduled
			}
			s.mu.Unlock()
		}
	}
}

// cursorWindow rejects work from evicted seek cursors and rechecks a window
// shrunk by a simultaneous foreground read. Already running jobs keep their
// original lifetime, but their completion cannot revive an obsolete cursor.
func (s *source) cursorWindow(c *cursor) (int64, int64, bool) {
	if c == nil {
		return 0, s.plan.size, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || c.blocked || c.backoffBlocked {
		return 0, 0, false
	}
	for _, current := range s.cursors {
		if current == c {
			return c.next, min(c.next+c.window, s.plan.size), true
		}
	}
	return 0, 0, false
}

// repairNeeded includes the current demand read, not only the speculative
// window: advancing next before reading must not cancel the repair being joined.
func (s *source) repairNeeded(c *cursor, begin, end int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if c == nil {
		return true
	}
	for _, current := range s.cursors {
		if current == c {
			return !c.blocked && !c.backoffBlocked && end > c.requestBegin && begin < min(c.next+c.window, s.plan.size)
		}
	}
	return false
}

func (s *source) scheduleCursor(from, to int64, c *cursor) int64 {
	lay := s.plan.layout()
	for _, pc := range lay.pieces(from, to-from) {
		pf := s.plan.vols[pc.vol]
		if _, limit, valid := s.cursorWindow(c); !valid || from+pc.bufOff >= limit {
			return from + pc.bufOff
		}
		if !s.plan.isVerified(pc.vol) {
			// A failed verification must not become a self-sustaining retry
			// loop. Non-backoff failures wait for a new foreground demand
			// read; provider backoff pauses read-ahead without poisoning the
			// active read and resumes as soon as demand succeeds.
			vol := pc.vol
			volOff := from + pc.bufOff
			if c != nil {
				s.mu.Lock()
				c.verifying = true
				s.mu.Unlock()
			}
			started := s.startRA(func() bool {
				err := s.plan.ensure(s.ctx, verifier{e: s.e, prio: core.PriorityReadahead, fo: s.fo}, []int{vol})
				if c != nil {
					s.mu.Lock()
					c.verifying = false
					if err != nil {
						if s.e.isProviderBackoff(err) {
							c.backoffBlocked = true
							c.frontier = min(c.frontier, volOff)
						} else {
							c.blocked = true
						}
					}
					s.mu.Unlock()
				}
				return err == nil
			})
			if !started && c != nil {
				s.mu.Lock()
				c.verifying = false
				s.mu.Unlock()
			}
			return volOff
		}
		for _, i := range pf.slotsFor(pc.off, pc.n) {
			begin, end, _ := pf.rangeOf(i)
			inner := from + pc.bufOff + max(0, begin-pc.off)
			innerEnd := from + pc.bufOff + min(pc.n, end-pc.off)
			floor, limit, valid := s.cursorWindow(c)
			if !valid || inner >= limit {
				return inner
			}
			if innerEnd <= floor {
				continue
			}
			key := segKey{s.rel.digest, pf.cacheSlot(i)}
			if s.e.hot.has(key) {
				continue
			}
			started := s.startRA(func() bool {
				fo := s.fo
				if s.e.repairOptions().Enabled {
					fo = s.bulk.options()
					fo.noRepair = false
				}
				fo.repairValid = func() bool {
					return s.repairNeeded(c, inner, innerEnd)
				}
				fo.onMissing = func() bool {
					return s.reportReadAheadGap(s.ctx, c, inner, innerEnd)
				}
				_, err := s.e.segment(s.ctx, s.rel, pf, i, core.PriorityReadahead, fo)
				if err != nil {
					if c != nil && s.e.isProviderBackoff(err) {
						s.mu.Lock()
						c.backoffBlocked = true
						c.frontier = min(c.frontier, inner)
						s.mu.Unlock()
					} else if s.ctx.Err() == nil && !isMissing(err) {
						if debuggate.Enabled(s.ctx, s.e.log) {
							s.e.log.Debug("read-ahead fetch failed", "part", i+1, "outcome", logredact.ErrorKind(err))
						}
					}
				}
				return err == nil
			})
			if !started {
				b, _, _ := pf.rangeOf(i)
				inner := from + pc.bufOff + max(0, b-pc.off)
				return inner
			}
		}
	}
	return to
}

// startRA runs fn as a read-ahead worker when a slot is free and the
// source is still open. The closed check and raWG.Add happen under s.mu, the
// lock Close sets closed under before raWG.Wait, so no worker starts once
// Close is waiting for them (Add must not race Wait, and a worker must not
// outlive the release reference Close drops).
func (s *source) startRA(fn func() bool) bool {
	// Only the scheduling pump starts workers, so the length check is exact
	// enough: workers only ever leave.
	if len(s.raSem) >= s.raQueueLimit() {
		return false
	}
	select {
	case s.raSem <- struct{}{}:
	default:
		return false
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		<-s.raSem
		return false
	}
	s.raWG.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.raWG.Done()
		progress := fn()
		<-s.raSem
		if progress {
			s.kickReadAhead()
		}
	}()
	return true
}

// prefetchRange warms a byte range of the video into the segment cache.
func (e *Engine) prefetchRange(ctx context.Context, rel *release, p *plan, releaseID string, offset, length int64) error {
	return e.prefetchRangeN(ctx, rel, p, releaseID, offset, length, rangeOpts{parallel: e.prefetchParallel()})
}

// rangeOpts are how prefetchRangeN fetches a range.
type rangeOpts struct {
	parallel int            // concurrent fetches
	meter    *deliveryMeter // when set, accounts the fetches to a playing source
	// drain: a fetch canceled while it runs is waited out, its cache write
	// included, before prefetchRangeN returns, so canceled work stays inside
	// the caller's own limit (the playback read-ahead's slots).
	drain bool
	// failFast: the first failure other than a missing article cancels the
	// rest of the range and is returned at once, instead of after the other
	// articles finish (a stalled one could hold it indefinitely). The caller
	// retries the range after backing off.
	failFast bool
	missing  func(begin, end int64) bool // affected media range in playback read-ahead
}

// prefetchRangeN is prefetchRange as o says.
func (e *Engine) prefetchRangeN(ctx context.Context, rel *release, p *plan, releaseID string, offset, length int64, o rangeOpts) error {
	ctx = core.WithInterruptiblePrefetch(ctx)
	if offset < 0 {
		offset = 0
	}
	if offset >= p.size || length <= 0 {
		return nil
	}
	if length > p.size-offset {
		length = p.size - offset
	}
	fo := fetchOpts{cacheID: releaseID, noHot: e.cache != nil && releaseID != "", meter: o.meter, drain: o.drain}
	if err := p.ensure(ctx, verifier{e: e, prio: core.PriorityPrefetch, fo: fo}, volsOf(p.fetchPieces(offset, length))); err != nil {
		return err
	}
	type job struct {
		pf *postedFile
		i  int
		pc piece
	}
	var jobs []job
	hc, _ := e.cache.(hasCache)
	pieces, base := p.fetchPiecesAt(offset, length)
	for _, pc := range pieces {
		if err := ctx.Err(); err != nil {
			return err
		}
		pf := p.vols[pc.vol]
		for _, i := range pf.slotsFor(pc.off, pc.n) {
			if fo.noHot && hc != nil && hc.Has(releaseID, pf.cacheSlot(i)) {
				continue
			}
			if e.hot.has(segKey{rel.digest, pf.cacheSlot(i)}) && !fo.noHot {
				continue
			}
			jobs = append(jobs, job{pf, i, pc})
		}
	}
	rctx, stop := ctx, context.CancelFunc(func() {})
	if o.failFast {
		rctx, stop = context.WithCancel(ctx)
	}
	defer stop()
	sem := make(chan struct{}, max(o.parallel, 1))
	var wg sync.WaitGroup
	var mu sync.Mutex
	var first, failed error
	for _, j := range jobs {
		select {
		case sem <- struct{}{}:
		case <-rctx.Done():
		}
		if rctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			defer func() { <-sem }()
			fo := fo
			if o.missing != nil {
				fo.onMissing = func() bool {
					begin, end, _ := j.pf.rangeOf(j.i)
					begin, end = max(begin, j.pc.off), min(end, j.pc.off+j.pc.n)
					if begin >= end {
						return false
					}
					begin, end = base+j.pc.bufOff+begin-j.pc.off, base+j.pc.bufOff+end-j.pc.off
					if p.encrypted != nil {
						// Missing ciphertext affects its block and the next block.
						encOff := p.encrypted.Encryption.Offset
						begin -= (begin + encOff) % 16
						end += (16-(end+encOff)%16)%16 + 16
					}
					return o.missing(max(offset, begin), min(offset+length, end))
				}
			}
			seg, err := e.segment(rctx, rel, j.pf, j.i, core.PriorityPrefetch, fo)
			if err != nil {
				mu.Lock()
				switch {
				case o.failFast && !isMissing(err):
					// The articles canceled by stop report only that.
					if failed == nil && rctx.Err() == nil {
						failed = err
						stop()
					}
				case first == nil:
					first = err
				}
				mu.Unlock()
				return
			}
			// A segment served from the hot buffer or a flight another
			// reader started may not be on disk yet; prefetch exists to put
			// it there, so finish that before reporting success.
			global := j.pf.cacheSlot(j.i)
			if rctx.Err() == nil && fo.noHot && hc != nil && !hc.Has(releaseID, global) {
				if perr := e.putSegment(releaseID, global, seg); perr != nil {
					if debuggate.Enabled(rctx, e.log) {
						e.log.Debug("prefetch cache put failed", "release_ref", logredact.Fingerprint(releaseID), "segment", global, "outcome", logredact.ErrorKind(perr))
					}
				}
			}
			core.AddPrefetchBytes(rctx, len(seg.data))
		}(j)
	}
	wg.Wait()
	if failed != nil {
		return failed
	}
	if first != nil {
		return first
	}
	return ctx.Err()
}

func volsOf(pcs []piece) []int {
	var out []int
	seen := map[int]bool{}
	for _, pc := range pcs {
		if !seen[pc.vol] {
			seen[pc.vol] = true
			out = append(out, pc.vol)
		}
	}
	return out
}

// logRetentionRouting writes one line when this stream's article requests
// were routed by post age (usenet retention.go): how many requests asked a
// provider past its learned retention last, and how many 430 round trips
// that saved. Volumes shared with another open source of the same release
// count that source's requests too.
func (s *source) logRetentionRouting() {
	if s.plan == nil {
		return
	}
	var routed, avoided int64
	for i, pf := range s.plan.vols {
		if pf == nil || i >= len(s.retentionBase) {
			continue
		}
		r, a := pf.misses.RetentionRouting()
		routed += r - s.retentionBase[i][0]
		avoided += a - s.retentionBase[i][1]
	}
	if routed <= 0 {
		return
	}
	s.e.log.Info("stream: retention routing applied",
		"release_ref", logredact.Fingerprint(s.fo.cacheID),
		"routed_requests", routed, "avoided_430s", avoided)
}
