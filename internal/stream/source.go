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

const (
	// tailProbeMinSize limits tail-probe read-ahead suppression and opening
	// window boost to large media files (leaving small seek fixtures intact).
	tailProbeMinSize = 32 << 20
	// tailProbeWindow is the distance from EOF where container indexes
	// (Matroska Cues, MP4 moov, trailing tags) live.
	tailProbeWindow = 4 << 20
	// tailProbeMaxRead bounds the read size treated as a tail metadata probe.
	tailProbeMaxRead = 2 << 20
	// openingReadAheadCap bounds the cold-start offset-0 window boost before
	// playback bitrate is known.
	openingReadAheadCap = 16 << 20
)

// cursor follows one sequential reader.
type cursor struct {
	requestBegin   int64 // foreground start
	next           int64 // end of foreground demand, including bytes still being read
	window         int64 // current read-ahead window
	windowCap      int64 // budget for the latest demand read
	frontier       int64 // scheduler frontier, including its current claim
	scheduled      int64 // confirmed frontier after the scheduler returns
	used           time.Time
	verifying      bool // one archive-layout verification per cursor
	blocked        bool // failed verification waits for a new foreground read
	backoffBlocked bool // paused during provider backoff; resumes once active read succeeds

	// Playback read-ahead (playahead.go).
	consumed  int64  // sequential bytes requested by this reader
	playNext  int64  // playback read-ahead covered up to here
	playLogID uint64 // assigned only by the play-ahead loop with debug enabled

	// tally is the playback session whose reads last moved this cursor; its
	// read-ahead fetches are counted for that session (session_tally.go).
	tally atomic.Pointer[sessionTally]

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

	recovery             repairObserver
	bulk                 *bulkReader
	e                    *Engine
	rel                  *release
	plan                 *plan
	releaseID            string
	fo                   fetchOpts
	reportResolvedLayout func()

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

	playRate        atomic.Int64       // playback bytes per second; 0 = unknown
	lastRead        atomic.Int64       // UnixNano of the last demand read
	playPaused      atomic.Bool        // true while viewer playback is paused
	playWaiting     atomic.Bool        // loop waits for new work, outside provider backoff
	playPauseCancel context.CancelFunc // cancels in-flight play-ahead batch/run on pause; protected by mu
	playWake        chan struct{}      // coalesced wakeups of the playback read-ahead loop
	playRunning     bool               // protected by mu

	playLog  *playLog                      // owned by the play-ahead loop
	playLead atomic.Pointer[readAheadLead] // position and length from one playback report

	meter      deliveryMeter  // network delivery for this source (delivery.go)
	sessions   sessionTallies // per playback session: bytes served and fetched (session_tally.go)
	throughput playbackThroughput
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
	if core.IsAwaitedProbe(s.ctx) {
		// Behind bytes that are playing now, ahead of all background work.
		return s.readAtPriority(ctx, p, off, core.PriorityReadahead)
	}
	return s.ReadAtPrefetchContext(ctx, p, off)
}

// ReadAdmissionIndexAtContext uses idle connection capacity for exact index
// reads of the candidate that admission may wait on.
func (s *probeSource) ReadAdmissionIndexAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	return s.readAtPriority(ctx, p, off, core.PriorityReadahead)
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

func (a *archiveVolumesSource) SetPlaybackPaused(paused bool) {
	for _, v := range a.vols {
		v.SetPlaybackPaused(paused)
	}
}

func (a *archiveVolumesSource) ReleasePausedBuffers() {
	for _, v := range a.vols {
		v.ReleasePausedBuffers()
	}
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
	if core.IsEncoderWarm(ctx) || core.IsSubtitleWindowRead(ctx) {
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
	ahead = ahead && !core.EncoderWarmPending(parent) && !core.IsPlaybackProbe(parent) && core.UsenetReadAheadAllowed(parent) && !s.isTailProbe(off, int64(len(want)), size)
	var cur *cursor
	var afterJump bool
	tally := s.sessions.of(core.PlaybackReadFrom(parent).PlayID)
	if ahead {
		cur, afterJump = s.readAheadPast(off, int64(len(want)), aheadPast, tally)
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
	fo.tally, fo.reader = tally, tally
	if cur != nil && prio == core.PriorityLive && core.UsenetPlaybackDemandFrom(parent).Report != nil {
		s.observeThroughputRead(parent, cur, afterJump)
		fo.throughputCursor = cur
	}
	fo.prefixFailure = failure
	fo.afterJump = afterJump
	fo.views = views
	if cur != nil && !afterJump && prio == core.PriorityLive {
		fo.windowRead = windowRead{source: s, cursor: cur, ctx: ctx, offset: off}
	}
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
	if s.reportResolvedLayout != nil && !s.plan.hasRARGap() {
		s.reportResolvedLayout()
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
		s.growDeliveryWindow(cur, int64(len(want)))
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
	v.fo.windowRead = windowRead{}
	for attempt := 0; ; attempt++ {
		lay := p.layout()
		if lay == nil {
			return 0, fmt.Errorf("stream: %s has no layout: %w", p.name, ErrCorrupt)
		}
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
			stop := func() {}
			if !p.uniformRAR {
				stop = speculate(ctx, e, rel, p, pcs, prio, fo)
			}
			err := p.ensure(ctx, v, unverified)
			next := p.layout()
			if err != nil || next == nil || next.version != lay.version {
				stop()
				if err != nil {
					return 0, err
				}
				continue
			}
			defer stop()
		}
		if p.layout() != lay {
			continue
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
	fo.windowRead = windowRead{}
	var wg sync.WaitGroup
	for _, pc := range pcs {
		pf := p.vols[pc.vol]
		for _, i := range pf.slotsFor(pc.off, pc.n) {
			wg.Go(func() { _, _ = e.segment(ctx, rel, pf, i, prio, fo) })
		}
	}
	return func() { cancel(); wg.Wait() }
}

// playbackTargetBytes caps five seconds of playback without rounding down the
// cap or overflowing when the bitrate is large.
func playbackTargetBytes(rate, limit int64) int64 {
	if rate > limit/5 {
		return limit
	}
	return 5 * rate
}

// Size the near window for three waves of articles or four seconds of
// measured delivery, with the existing five-second playback target as a
// floor when a bitrate is available.
func (s *source) deliveryWindow(partSize, cap int64, slots int) int64 {
	articles := 3 * int64(slots)
	articleBytes := cap
	if partSize <= cap/articles {
		articleBytes = partSize * articles
	}
	// Per-fetch delivery includes pool wait, so this estimates usable
	// throughput at the current speculative concurrency.
	measured := int64(min(float64(cap), 4*s.meter.perFetchBps()*float64(slots)))
	playback := playbackTargetBytes(s.playRate.Load(), cap)
	return max(articleBytes, measured, playback)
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

// readAheadShare divides the speculative half of the hot buffer among active
// cursors. It is evaluated independently of the desired window so a peer
// joining can shrink scheduling without discarding the cursor's delivery
// target. The other half remains available for foreground reads and work
// already in flight.
func (s *source) readAheadShare(now time.Time) (cutoff time.Time, limit int64) {
	cutoff = now.Add(-activeStreamWindow)
	limit = s.e.hot.budget() / 2
	// There is no peer share to scan on the common single-cursor path.
	if s.e.active.Load() == 1 {
		s.mu.Lock()
		single := len(s.cursors) <= 1
		s.mu.Unlock()
		if single {
			return cutoff, limit
		}
	}
	cutoffNanos := cutoff.UnixNano()
	var readers int64
	s.e.sources.Range(func(k, _ any) bool {
		src := k.(*source)
		if src.lastRead.Load() <= cutoffNanos {
			return true
		}
		src.mu.Lock()
		if !src.closed {
			for _, c := range src.cursors {
				if c.used.After(cutoff) {
					readers++
				}
			}
		}
		src.mu.Unlock()
		return true
	})
	return cutoff, limit / max(1, readers)
}

// isTailProbe reports whether a small read near the end of a large media file
// looks like a container index probe (e.g. Matroska Cues or MP4 moov) rather
// than sequential playback covered by an existing cursor. Skipping speculative
// read-ahead for these probes avoids creating a competing tail cursor,
// evicting the offset-0 cursor, or burning connections prefetching to EOF.
func (s *source) isTailProbe(off, n, size int64) bool {
	if size < tailProbeMinSize || off < size-tailProbeWindow || n > tailProbeMaxRead {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, cur := range s.cursors {
		if off >= cur.next-backSlack && off <= cur.next+cur.window {
			return false
		}
	}
	return true
}

// readAhead updates the reader cursors and schedules background fetches
// ahead of a sequential reader.
func (s *source) readAhead(off, n int64) { s.readAheadPast(off, n, 0, nil) }

// readAheadPast is readAhead with read-ahead starting no earlier than past
// (0: off+n). Bytes up to past are skipped, not consumed.
func (s *source) readAheadPast(off, n, past int64, tally *sessionTally) (*cursor, bool) {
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
			initial = max(initial, s.deliveryWindow(partSize, windowCap, targetLimit))
		} else if off == 0 && s.plan.size >= tailProbeMinSize {
			// Fill every read-ahead worker twice over on the opening read of a
			// large media file even before playback bitrate is reported, capped
			// to avoid speculative excess on low-bitrate opens.
			initial = max(initial, min(2*int64(targetLimit)*partSize, openingReadAheadCap))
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
				c.window = max(c.window, s.deliveryWindow(partSize, windowCap, targetLimit))
			}
		}
		c.next = max(c.next, end)
	}
	if past > 0 {
		c.frontier = max(c.frontier, min(past, s.plan.size))
	}
	c.requestBegin = off
	c.window = min(c.window, windowCap)
	c.windowCap = windowCap
	c.used = now
	c.blocked = false // a new demand read permits retrying a failed layout check
	c.backoffBlocked = false
	// A read behind the cursor may wake the planner but still belongs to
	// a different viewer, so it cannot claim the cursor's future bytes.
	if end == c.next {
		c.tally.Store(tally)
	}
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

// growDeliveryWindow uses the latest delivery sample to refill the cursor
// immediately after a foreground read, including reads without a bitrate.
func (s *source) growDeliveryWindow(c *cursor, n int64) {
	if c == nil {
		return
	}
	partSize, windowCap := s.windowBudget(n)
	wantWindow := s.deliveryWindow(partSize, windowCap, s.raQueueLimit())
	grew := false
	s.mu.Lock()
	wantWindow = min(wantWindow, c.windowCap)
	// Keep the bounded opening window until bitrate or subsequent sequential
	// reads arrive. A fast header fetch alone must not expand it into the
	// tail-probe region before the demuxer has checked the container index.
	opening := c.requestBegin == 0 && s.plan.size >= tailProbeMinSize &&
		c.consumed < playMinConsumed && s.playRate.Load() == 0
	if !s.closed && !opening && slices.Contains(s.cursors, c) && wantWindow > c.window {
		c.window = wantWindow
		grew = true
	}
	s.mu.Unlock()
	if grew {
		s.kickReadAhead()
	}
}

// growAllPlayingWindows widens existing cursors once SetPlaybackRate learns
// (or raises) the media bitrate, so opening read-ahead scales immediately
// without waiting for the next foreground ReadAt.
func (s *source) growAllPlayingWindows() {
	if s.e == nil || s.rel == nil || s.plan == nil {
		return
	}
	rate := s.playRate.Load()
	if rate <= 0 {
		return
	}
	s.mu.Lock()
	hasCursors := !s.closed && len(s.cursors) > 0
	s.mu.Unlock()
	if !hasCursors {
		return
	}
	partSize, windowCap := s.windowBudget(0)
	// Keep the opening bitrate update's two-wave floor. Foreground reads
	// then use deliveryWindow with their measured article throughput.
	wantWindow := min(windowCap, max(playbackTargetBytes(rate, windowCap), 2*int64(s.raQueueLimit())*partSize))
	grew := false
	s.mu.Lock()
	if !s.closed {
		for _, cur := range s.cursors {
			if wantWindow := min(wantWindow, cur.windowCap); wantWindow > cur.window {
				cur.window = wantWindow
				grew = true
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
	if s.playPaused.Load() {
		return
	}
	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil || s.playPaused.Load() {
		s.mu.Unlock()
		return
	}
	if s.raPumping {
		s.raPending = true
		s.mu.Unlock()
		return
	}
	// A cursor already scheduled through its full desired window (or EOF)
	// cannot add work even if its share grows.
	for _, c := range s.cursors {
		if max(c.frontier, c.next) < min(c.next+c.window, s.plan.size) {
			s.raPending = true
			s.raPumping = true
			s.raWG.Add(1)
			s.mu.Unlock()
			go s.pumpReadAhead()
			return
		}
	}
	s.mu.Unlock()
}

func (s *source) pumpReadAhead() {
	defer s.raWG.Done()
	for {
		s.mu.Lock()
		if s.closed || s.ctx.Err() != nil || !s.raPending || s.playPaused.Load() {
			s.raPending = false
			s.raPumping = false
			s.mu.Unlock()
			return
		}
		s.raPending = false
		var snapshot [maxCursors]*cursor
		cursors := snapshot[:copy(snapshot[:], s.cursors)]
		// After a seek the new demand cursor gets the next available slot.
		// An old cursor may still serve another active reader, so leave its
		// in-flight reads alone and service it when the new window is filled.
		slices.SortStableFunc(cursors, func(a, b *cursor) int { return b.used.Compare(a.used) })
		s.mu.Unlock()
		cutoff, share := s.readAheadShare(time.Now())
		for _, c := range cursors {
			s.mu.Lock()
			present := false
			for _, current := range s.cursors {
				if current == c {
					present = true
					break
				}
			}
			if !present || s.closed || !c.used.After(cutoff) || c.blocked || c.backoffBlocked || c.verifying {
				s.mu.Unlock()
				continue
			}
			from := max(c.frontier, c.next)
			to := min(c.next+min(c.window, share), s.plan.size)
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
			c.scheduled = min(c.frontier, scheduled)
			s.mu.Unlock()
		}
	}
}

// readAheadFull checks that the current read has scheduled its whole near
// window. The pump's provisional frontier does not count.
func (s *source) readAheadFull(c *cursor, off int64) bool {
	cutoff, share := s.readAheadShare(time.Now())
	s.mu.Lock()
	defer s.mu.Unlock()
	end := min(c.next+min(c.window, share), s.plan.size)
	return !s.closed && c.used.After(cutoff) && c.requestBegin == off && end > c.next &&
		!c.blocked && !c.backoffBlocked && !c.verifying &&
		min(c.frontier, c.scheduled) >= end && slices.Contains(s.cursors, c)
}

// cursorWindow rejects work from evicted seek cursors and rechecks a window
// shrunk by a simultaneous foreground read. Already running jobs keep their
// original lifetime, but their completion cannot revive an obsolete cursor.
func (s *source) cursorWindow(c *cursor) (int64, int64, bool) {
	if c == nil {
		return 0, s.plan.size, true
	}
	if s.playPaused.Load() {
		return 0, 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.playPaused.Load() || c.blocked || c.backoffBlocked {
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
		verified := s.plan.isVerified(pc.vol)
		if s.plan.layout() != lay || (!verified && s.plan.hasRARGap()) {
			return from + pc.bufOff
		}
		if !verified {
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
				fo.throughputCursor = c
				if c != nil {
					fo.tally = c.tally.Load()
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
	tally    *sessionTally  // when set, the playback session the fetches are for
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
	yield := core.PlaybackReserveYield(ctx)
	if yield != nil && yield() {
		return context.Canceled
	}
	ctx = core.WithUsenetCacheFill(core.WithInterruptiblePrefetch(ctx))
	if offset < 0 {
		offset = 0
	}
	if offset >= p.size || length <= 0 {
		return nil
	}
	end := p.beforeRARGap(offset, offset+min(length, p.size-offset))
	if end <= offset {
		return nil
	}
	length = end - offset
	fo := fetchOpts{cacheID: releaseID, noHot: e.cache != nil && releaseID != "", meter: o.meter, tally: o.tally, drain: o.drain}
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
	// Articles another listing of the same posting holds on disk are
	// already covered: readers of this listing find them there. Only a
	// managed preload, which pins and verifies its own copy, stores them
	// again.
	ownCopy := ctx.Value(durablePrefetchKey{}) == true
	covered := func(pf *postedFile, i int) bool {
		return fo.noHot && hc != nil && !ownCopy && e.coveredByOtherListing(pf, i, releaseID)
	}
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
			if covered(pf, i) {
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
		// A reader can appear while waiting for a slot, before playback
		// reports its next position. Only the old reserve yields.
		if yield != nil && yield() {
			wg.Wait()
			return context.Canceled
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
			if rctx.Err() == nil && fo.noHot && hc != nil && !hc.Has(releaseID, global) && !covered(j.pf, j.i) &&
				e.beginCacheWrite(rel, releaseID) {
				defer e.endCacheWrite(rel, releaseID)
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
