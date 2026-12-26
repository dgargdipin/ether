package stream

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/textclip"
)

type providerBackoffWaiter interface {
	IsProviderBackoff(err error) bool
	WaitProviderBackoff(ctx context.Context, messageID string, cause error) (bool, error)
}

func (e *Engine) isProviderBackoff(err error) bool {
	if err == nil {
		return false
	}
	bw, ok := e.fetcher.(providerBackoffWaiter)
	return ok && bw.IsProviderBackoff(err)
}

type backoffHoldKey struct{}

func withBackoffHold(ctx context.Context, until time.Time) context.Context {
	return context.WithValue(ctx, backoffHoldKey{}, until)
}

func backoffHoldDeadline(ctx context.Context) (time.Time, bool) {
	until, ok := ctx.Value(backoffHoldKey{}).(time.Time)
	return until, ok && !until.IsZero()
}

// flightKey isolates the three scheduling lanes for an article. A viewer must
// never inherit a queued speculative fetch's lower connection-pool priority.
// Completed bytes still share the ordinary hot/disk segment key.
type flightKey struct {
	segKey
	priority core.Priority
}

// flight is one in-progress segment fetch that same-priority requests join.
type flight struct {
	encoderWarm bool
	warmDemand  atomic.Pointer[warmArticleDemand]
	transfer    core.SourceTransfer
	decoded     chan struct{}    // validated bytes ready; independent of cache persistence
	stored      chan struct{}    // completed any cache persistence, for durable prefetch waiters
	cacheID     string           // cache namespace owned by this flight
	allowance   *repairAllowance // download budget owned by this flight
	done        chan struct{}
	seg         *segData
	err         error
	waiters     int
	cancel      context.CancelCauseFunc

	// noHot is fetchOpts.noHot; raised: its read-ahead was granted a slot
	// past the source's connection share (grantRaised); decodedClosed and
	// doneClosed record that decoded and done are closed. All are guarded
	// by Engine.mu.
	noHot, raised             bool
	decodedClosed, doneClosed bool
	// winner is the flight whose article this one was given instead of its
	// own; its run waits for the winner's disk write before closing stored.
	// pending is a live flight's article kept for this read-ahead flight
	// until it is granted a slot past the share (grantRaised), with its
	// flight in pendingFrom. Guarded by Engine.mu.
	winner, pendingFrom *flight
	pending             *segData
	windowHead          func() bool // live assembly is waiting behind a full near window
	prefix              *articlePrefix
	retryPut            sync.Once
	retryPutErr         error
	// putErr is the result of this flight's disk write, set before stored
	// is closed.
	putErr error

	// article is this flight's entry in Engine.articleFlights when indexed.
	// Guarded by Engine.mu.
	article articleRef
	indexed bool

	liveWaiters int
	liveCtx     context.Context
	liveCancel  context.CancelFunc
	holdUntil   time.Time
	backoffErr  error
	stateCh     chan struct{}
}

func (fl *flight) notifyStateLocked() {
	if fl.stateCh != nil {
		close(fl.stateCh)
		fl.stateCh = make(chan struct{})
	}
}

// windowRead is passed by value through cache lookups. Only a new flight
// needs to retain a predicate for the provider and the peer flight.
type windowRead struct {
	source *source
	cursor *cursor
	ctx    context.Context
	offset int64
	head   *atomic.Int64
	direct bool
}

// fetchOpts says where a fetched segment may be stored.
type fetchOpts struct {
	allowance        *repairAllowance // charged only for transfers this work starts
	repairProgress   func(*postedFile, int, core.RepairEvent) core.RepairWindow
	burstUntil       time.Time
	parallel         int                   // independent bulk-reader window concurrency
	repairValid      func() bool           // readahead cursor still needs this work
	onMissing        func() bool           // speculative caller found a gap, before repair
	cacheID          string                // release ID for the disk cache; "" = don't use it
	meter            *deliveryMeter        // the source this fetch delivers for; nil = none
	tally            *sessionTally         // the playback session a provider fetch is for; nil = none
	reader           *sessionTally         // the playback session whose read this is; counts what it obtains
	afterJump        bool                  // let a forward jump bypass the stream wait on a raised flight
	opening          *openingArticle       // bounded descriptor-prefix read of this exact article
	prefix           *articlePrefix        // a live flight this fetch starts publishes its decoded prefix here
	progress         *core.ArticleProgress // non-nil for the opt-in fetch, including CRC-only retry
	prefixFailure    *prefixFailure        // the provisional read already tried the first slot
	throughputCursor *cursor               // playback read or its near read-ahead
	windowRead       windowRead            // foreground read eligible for the full-window hedge
	windowHead       func() bool           // predicate owned by an actual flight
	views            *viewSink             // readFile lends segment bytes here instead of copying (ReadViewsAtContext)

	// Keep the flags together so fetch options retain their ordinary size.
	layoutProbe  bool // optional sibling discovery does not establish playback health
	deferObserve bool // readFile observes assembled segments in file order
	noRepair     bool // dependency reads must never recursively enter repair
	noHot        bool // don't fill the hot buffer (background prefetch)
	hedged       bool // a live read already waited out the hedge delay on a lower lane
	// drain keeps a slot charged through persistence if the waiter started
	// the flight or is its last waiter. Other waiters may still use the data.
	drain bool
}

// segmentRaw returns slot i of pf: from the hot buffer, the disk cache, or
// Usenet, coalescing concurrent requests. The slot's index entry is
// updated from the article's yEnc header.
func (e *Engine) segmentRaw(ctx context.Context, rel *release, pf *postedFile, i int, prio core.Priority, fo fetchOpts) (*segData, error) {
	if core.IsBackgroundCheck(ctx) {
		prio = core.PriorityPrefetch
		fo.burstUntil = time.Time{}
	}
hedge:
	if prio == core.PriorityLive && !fo.hedged {
		independent, waited := false, false
		if seg, handled, err := e.hedgeSpeculative(ctx, rel, pf, i, fo, &independent, &waited); handled {
			return seg, err
		}
		// After waiting out the hedge delay on a slower read-ahead copy, the
		// live read fetches its own (only then, never by racing one).
		fo.hedged = waited
		if independent {
			ctx = core.WithIndependentUsenetLive(ctx)
		}
		if e.testHook != nil {
			e.testHook(hookAfterHedge, prio)
		}
	}
	// Another listing of the same posting may be fetching this article.
	if seg, handled, err := e.joinListingFlight(ctx, rel, pf, i, prio, fo); handled {
		return seg, err
	}
	for {
		seg, abandoned, err := e.segmentOnce(ctx, rel, pf, i, prio, fo)
		if errors.Is(err, errLowerFlight) {
			goto hedge // a read-ahead copy started meanwhile: wait on it
		}
		if !abandoned {
			return seg, err
		}
		// The completed flight was abandoned, or its owner was refused
		// admission. Retry on behalf of this request.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
}

func (e *Engine) segmentOnce(ctx context.Context, rel *release, pf *postedFile, i int, prio core.Priority, fo fetchOpts) (_ *segData, abandoned bool, _ error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	id := pf.msgID(i)
	// The file's identity indexes the flight under e.mu below; hash the
	// article list (once per file) before taking the lock.
	pf.identity()

	key := segKey{rel.digest, pf.cacheSlot(i)}
	if seg, ok := e.hot.get(key); ok {
		e.hotHits.Add(1)
		e.learnHot(rel, pf, i, seg)
		return seg, false, nil
	}

	if id == "" {
		if fo.cacheID != "" && e.cache != nil {
			if seg, ok := e.cachedSegment(ctx, fo.cacheID, key.seg, pf, i); ok {
				e.learnHot(rel, pf, i, seg)
				return seg, false, nil
			}
		}

		e.noteMissing(pf, fo)
		return nil, false, fmt.Errorf("stream: %s part %d not in nzb: %w", pf.Name(), i+1, core.ErrArticleMissing)
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil, false, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		e.mu.Unlock()
		return nil, false, err
	}
	if rel.trimmed || rel.refs <= 0 {
		e.mu.Unlock()
		return nil, false, ErrClosed
	}
	// A flight finishing between the lookup above and taking the lock has
	// already filled the hot buffer (it does so before leaving the map), and
	// its article stays here until written to disk even if the buffer drops
	// it.
	if seg, ok := e.hot.get(key); ok {
		e.mu.Unlock()
		e.hotHits.Add(1)
		e.learnHot(rel, pf, i, seg)
		return seg, false, nil
	}
	if p := e.persisting[persistKey{key, fo.cacheID}]; p != nil && !fo.noHot {
		e.mu.Unlock()
		e.learnHot(rel, pf, i, p.seg)
		return p.seg, false, nil
	}
	// Bound even malformed callers to the three supported priority lanes.
	prio = min(max(prio, core.PriorityLive), core.PriorityPrefetch)
	fkey := flightKey{segKey: key, priority: prio}
	fl, joined := e.flights[fkey]
	// Speculation can safely share more urgent work. Prefer Live, then
	// Readahead; never launch a duplicate lower lane behind an active higher
	// lane. A durable prefetch needs that flight to write its cache namespace.
	for higher := core.PriorityLive; higher < prio; higher++ {
		hkey := flightKey{segKey: key, priority: higher}
		if candidate := e.flights[hkey]; candidate != nil && candidate.waiters > 0 &&
			(!fo.noHot || e.cache == nil || candidate.cacheID == fo.cacheID) {
			if candidate.backoffErr != nil {
				berr := candidate.backoffErr
				e.mu.Unlock()
				return nil, false, fmt.Errorf("stream: %s part %d: %w", pf.Name(), i+1, berr)
			}
			fkey, fl, joined = hkey, candidate, true
			break
		}
	}
	if joined && fl.waiters == 0 {
		// The last waiter canceled this lane. Keep its tombstone until the
		// worker exits: otherwise repeated cancels could spawn unbounded
		// overlapping work for one article while cancellation propagates.
		e.mu.Unlock()
		select {
		case <-fl.done:
			return nil, true, context.Canceled
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	if !joined && prio == core.PriorityLive && !fo.hedged && e.lowerFlightLocked(key, fo) != nil {
		// A read-ahead copy registered after this read's hedge check. The
		// check and the new flight are decided under one lock hold, so a
		// read and its read-ahead never both fetch the article.
		e.mu.Unlock()
		return nil, true, errLowerFlight
	}
	if joined {
		if prio != core.PriorityLive && fl.backoffErr != nil {
			berr := fl.backoffErr
			e.mu.Unlock()
			return nil, false, fmt.Errorf("stream: %s part %d: %w", pf.Name(), i+1, berr)
		}
		fl.waiters++
		if prio == core.PriorityLive {
			fl.liveWaiters++
			if until, ok := backoffHoldDeadline(ctx); ok && until.After(fl.holdUntil) {
				fl.holdUntil = until
				fl.notifyStateLocked()
			}
		}
		e.coalesced.Add(1)
	} else {
		// The owner's stream key lets the fetcher tell this stream's stalls
		// from other viewers' variance.
		parent := core.WithStreamKey(core.InheritBackground(e.ctx, ctx), core.StreamKey(ctx))
		if core.IsUsenetCacheFill(ctx) {
			parent = core.WithUsenetCacheFill(parent)
		}
		// The race for an opening article must survive the shared fetch's
		// own context; a marked reader joining an unmarked flight gets none.
		if core.IsStartupArticle(ctx) {
			parent = core.WithStartupArticle(parent)
		}
		if prio == core.PriorityPrefetch && core.InterruptiblePrefetch(ctx) {
			parent = core.WithInterruptiblePrefetch(parent)
		}
		if prio == core.PriorityLive {
			if core.IndependentUsenetLive(ctx) {
				parent = core.WithIndependentUsenetLive(parent)
			}
			if admit := core.UsenetRead(ctx); admit != nil {
				parent = core.WithUsenetRead(parent, admit)
			}
			if read := core.PlaybackReadFrom(ctx); read.PlayID != "" {
				parent = core.WithPlaybackRead(parent, read)
			}
		}
		if head := openingArticleFor(ctx, id); head != nil {
			fo.opening = head
		}
		fctx, cancel := context.WithCancelCause(parent)
		liveCtx, liveCancel := context.WithCancel(fctx)
		if w := fo.windowRead; prio == core.PriorityLive && w.cursor != nil {
			if w.direct {
				// A synchronous cache hit needs no head marker. For a
				// flight, keep the marker only while its owner waits.
				w.head = new(atomic.Int64)
				w.head.Store(int64(i) + 1)
				defer w.head.Store(0)
			}
			fo.windowHead = func() bool {
				return (w.head == nil || w.head.Load() == int64(i)+1) &&
					w.ctx.Err() == nil && w.source.readAheadFull(w.cursor, w.offset)
			}
			fo.windowRead = windowRead{}
		}
		fl = &flight{
			encoderWarm: prio == core.PriorityReadahead && core.IsEncoderWarm(ctx),
			decoded:     make(chan struct{}),
			stored:      make(chan struct{}),
			done:        make(chan struct{}),
			cacheID:     fo.cacheID,
			allowance:   fo.allowance,
			noHot:       fo.noHot,
			prefix:      fo.prefix,
			windowHead:  fo.windowHead,
			waiters:     1,
			cancel:      cancel,
			liveCtx:     liveCtx,
			liveCancel:  liveCancel,
			stateCh:     make(chan struct{}),
		}
		if prio == core.PriorityLive {
			fl.liveWaiters = 1
			if until, ok := backoffHoldDeadline(ctx); ok {
				fl.holdUntil = until
			}
		}
		e.flights[fkey] = fl
		e.indexArticleFlightLocked(fl, fkey, pf, i)
		rel.refs++ // pin this untrimmed instance through hot and disk publication
		e.wg.Add(1)
		fctx = core.WithSourceProgress(fctx, &core.SourceProgress{Received: fl.transfer.Receive})
		go e.run(fctx, fl, fkey, rel, pf, i, id, prio, fo)
	}
	stopWatching := fl.transfer.Watch(ctx)
	e.mu.Unlock()
	defer stopWatching()

	detach := func() bool {
		e.mu.Lock()
		fl.waiters--
		if prio == core.PriorityLive {
			fl.liveWaiters--
			if fl.liveWaiters == 0 && fl.liveCancel != nil {
				fl.liveCancel()
			}
		}
		last := fl.waiters == 0
		if last {
			// Independent priority lanes remain alive for their own waiters.
			// run removes this canceled lane only after its worker exits.
			fl.cancel(nil)
		}
		e.mu.Unlock()
		if fo.drain && (!joined || last) {
			<-fl.stored
		}
		if last && ctx.Value(archiveListWorkKey{}) == true {
			<-fl.done
		}
		return last
	}

	ready := fl.done
	if fo.noHot {
		ready = fl.stored
	}
	callerHold, hasCallerHold := backoffHoldDeadline(ctx)
	for {
		e.mu.Lock()
		berr := fl.backoffErr
		sch := fl.stateCh
		e.mu.Unlock()

		if berr != nil {
			if prio != core.PriorityLive || !hasCallerHold || !time.Now().Before(callerHold) {
				detach()
				return nil, false, fmt.Errorf("stream: %s part %d: %w", pf.Name(), i+1, berr)
			}
		}

		var holdTimer *time.Timer
		var holdC <-chan time.Time
		if berr != nil && hasCallerHold {
			holdTimer = time.NewTimer(time.Until(callerHold))
			holdC = holdTimer.C
		}
		select {
		case <-ready:
			if holdTimer != nil {
				holdTimer.Stop()
			}
			if fl.err != nil && errors.Is(fl.err, context.Canceled) && ctx.Err() == nil && e.ctx.Err() == nil {
				return nil, true, fl.err
			}
			if joined && (errors.Is(fl.err, core.ErrStreamLimit) ||
				(fl.allowance != fo.allowance && errors.Is(fl.err, errRepairAllowance))) {
				// Admission belongs to the request that owned the miss.
				// Let a different viewer retry with its own admission callback.
				return nil, true, fl.err
			}
			return fl.seg, false, fl.err
		case <-holdC:
			e.mu.Lock()
			berr = fl.backoffErr
			e.mu.Unlock()
			if berr == nil {
				continue
			}
			detach()
			return nil, false, fmt.Errorf("stream: %s part %d: %w", pf.Name(), i+1, berr)
		case <-sch:
			if holdTimer != nil {
				holdTimer.Stop()
			}
		case <-ctx.Done():
			if holdTimer != nil {
				holdTimer.Stop()
			}
			last := detach()
			// A health call owns its canceled work through termination, so it
			// cannot spend bytes after reporting completion. Shared live work
			// and ordinary readers retain independent, prompt cancellation.
			if last && ctx.Value(healthWorkKey{}) == true {
				<-fl.done
			}
			return nil, false, ctx.Err()
		}
	}
}

func (e *Engine) flightHoldState(fl *flight) (time.Time, context.Context) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if fl == nil || fl.liveWaiters <= 0 {
		return time.Time{}, nil
	}
	return fl.holdUntil, fl.liveCtx
}

func (e *Engine) setFlightBackoff(fl *flight, err error) {
	if fl == nil {
		return
	}
	e.mu.Lock()
	if fl.backoffErr != err {
		fl.backoffErr = err
		fl.notifyStateLocked()
	}
	e.mu.Unlock()
}

// liveHedgeDelay bounds the latency a live reader may inherit from an
// already queued speculative read. Healthy reads often finish inside this
// window, saving a duplicate article without sacrificing a reserved live lane.
const liveHedgeDelay = 250 * time.Millisecond

// lowerFlightLocked returns the read-ahead or prefetch flight for key that a
// live read waits on (for up to the hedge delay) instead of fetching the
// article itself, or nil. e.mu must be held.
func (e *Engine) lowerFlightLocked(key segKey, fo fetchOpts) *flight {
	for p := core.PriorityReadahead; p <= core.PriorityPrefetch; p++ {
		if fl := e.flights[flightKey{key, p}]; fl != nil && fl.waiters > 0 {
			if fo.afterJump && fl.raised && !fl.encoderWarm && !fl.decodedClosed {
				// Let the provider race a pipeline tail against the next
				// live socket immediately. The stream's ordinary hedge
				// delay would otherwise hide a free socket for up to 250 ms.
				return nil
			}
			return fl
		}
	}
	return nil
}

// hedgeSpeculative waits, for up to the hedge delay, on a read-ahead or
// prefetch flight already fetching slot i. waited reports that it found one.
func (e *Engine) hedgeSpeculative(ctx context.Context, rel *release, pf *postedFile, i int, fo fetchOpts, independent, waited *bool) (*segData, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	key := segKey{rel.digest, pf.cacheSlot(i)}
	if seg, ok := e.hot.get(key); ok {
		e.hotHits.Add(1)
		e.learnHot(rel, pf, i, seg)
		return seg, true, nil
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil, true, ErrClosed
	}
	// Existing live work and cached data take precedence over speculation.
	if e.hot.has(key) || e.flights[flightKey{key, core.PriorityLive}] != nil {
		e.mu.Unlock()
		return nil, false, nil
	}
	lower := e.lowerFlightLocked(key, fo)
	if lower == nil {
		e.mu.Unlock()
		return nil, false, nil
	}
	*waited = true
	lower.waiters++
	releaseDemand := lower.promoteWarm(ctx)
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		releaseDemand()
		lower.waiters--
		if lower.waiters == 0 {
			lower.cancel(nil)
		}
		e.mu.Unlock()
	}()
	timer := time.NewTimer(e.hedgeDelay)
	defer timer.Stop()
	select {
	case <-lower.decoded:
	case <-timer.C:
		// Prefer decoded bytes if completion and the hedge deadline raced.
		select {
		case <-lower.decoded:
		default:
			*independent = lower.encoderWarm
			return nil, false, nil
		}
	case <-ctx.Done():
		return nil, true, ctx.Err()
	case <-e.ctx.Done():
		return nil, true, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	if lower.err != nil {
		return nil, false, nil
	}
	// The decoded channel publishes an immutable result; persistence never
	// modifies it. noHot applies to the speculative owner, not a live consumer.
	if !fo.noHot {
		e.putHot(rel, key, lower.seg)
	}
	e.learnHot(rel, pf, i, lower.seg)
	e.coalesced.Add(1)
	return lower.seg, true, nil
}

// settlePeersLocked publishes seg, a live or read-ahead flight's validated
// article, to the other of those two lanes if it is in progress for the same
// slot and cache namespace, fills the hot buffer, and one of the two is
// raised or the reader is waiting at the head of a full near window. It
// cancels and removes the other flight and reports settlement. Disk
// prefetch stays independent. e.mu must be held.
func (e *Engine) settlePeersLocked(fl *flight, key flightKey, seg *segData) bool {
	if fl.noHot || key.priority > core.PriorityReadahead {
		return false
	}
	settled := false
	for p := core.PriorityLive; p <= core.PriorityReadahead; p++ {
		pkey := flightKey{key.segKey, p}
		peer := e.flights[pkey]
		if peer == nil || peer == fl || peer.noHot || peer.decodedClosed || peer.cacheID != fl.cacheID {
			continue
		}
		live := fl
		if p == core.PriorityLive {
			live = peer
		}
		windowHead := live.windowHead != nil && live.windowHead()
		if !(fl.raised || peer.raised || windowHead || fl.encoderWarm || peer.encoderWarm) {
			// A read-ahead flight still waiting for a slot may yet be
			// granted one past the share; it then takes this article.
			if p == core.PriorityReadahead {
				peer.pending, peer.pendingFrom = seg, fl
			}
			continue
		}
		if peer.prefix != nil && !peer.prefix.acceptReplacement(seg) {
			continue
		}
		peer.winner = fl
		// Set the cause before waking any waiter that can detach.
		if windowHead {
			// Interrupt the stalled transfer and free its slot promptly.
			peer.cancel(context.Canceled)
		} else {
			peer.cancel(core.ErrArticleSuperseded)
		}
		e.publishLocked(peer, seg, nil)
		e.closeFlightLocked(peer, pkey)
		settled = true
	}
	return settled
}

// raisedGrant is the flight a fetch runs for (context value raisedGrantKey).
type raisedGrant struct {
	fl  *flight
	key flightKey
}

type raisedGrantKey struct{}

// grantRaised marks the flight of a read-ahead fetch just granted a slot past
// the connection share as raised, before its BODY can be sent: from then on
// publication settles it with a live flight for the same article. If the
// article was already published (hot, being written, by a live flight still
// in the map, or on disk), the flight takes that instead and grantRaised
// reports true: nothing is sent.
func (e *Engine) grantRaised(ctx context.Context, pf *postedFile, i int, fo fetchOpts) bool {
	g, _ := ctx.Value(raisedGrantKey{}).(*raisedGrant)
	if g == nil {
		return false
	}
	e.mu.Lock()
	if g.fl.decodedClosed {
		e.mu.Unlock()
		return true
	}
	g.fl.raised = true
	seg, from := g.fl.pending, g.fl.pendingFrom
	ok := seg != nil
	if p := e.persisting[persistKey{g.key.segKey, fo.cacheID}]; !ok && p != nil {
		p.settled = true
		seg, from, ok = p.seg, p.from, true
	}
	if live := e.flights[flightKey{g.key.segKey, core.PriorityLive}]; !ok && live != nil && live.cacheID == fo.cacheID && live.decodedClosed && live.err == nil && live.seg != nil {
		seg, from, ok = live.seg, live, true
	}
	if !ok {
		seg, ok = e.hot.get(g.key.segKey)
	}
	e.mu.Unlock()
	// A write that finished before the lookup above left the article on disk.
	if !ok && fo.cacheID != "" && e.cache != nil {
		seg, ok = e.cachedSegment(ctx, fo.cacheID, g.key.seg, pf, i)
	}
	if !ok {
		return false
	}
	e.mu.Lock()
	if !g.fl.decodedClosed {
		g.fl.winner = from
		g.fl.cancel(core.ErrArticleSuperseded)
		e.publishLocked(g.fl, seg, nil)
		e.closeFlightLocked(g.fl, g.key)
	}
	e.mu.Unlock()
	return true
}

// persisting holds a validated article from its publication until its disk
// write ends: by then its flight has left the map and the hot buffer may
// have dropped it. Guarded by Engine.mu.
type persistKey struct {
	segKey
	cacheID string
}

type persisting struct {
	seg  *segData
	from *flight // the flight that registered it
	n    int     // disk writes in progress for the key
	// settled: its flight was raised or settled another. Any reader of the
	// namespace takes the article while it is written, so a read that the
	// hot buffer no longer serves does not fetch it a second time.
	settled bool
}

// hookPoint names where Engine.testHook runs.
type hookPoint int

const (
	hookAfterHedge    hookPoint = iota // a live read is about to look up its own flight
	hookBeforePublish                  // a fetch has its result
	hookAfterPublish                   // a fetch has published its result
	hookSettledWait                    // a settled flight waits for the winner's disk write
)

// errLowerFlight sends a live read back to wait on a read-ahead or prefetch
// copy of its article that started after its hedge check.
var errLowerFlight = errors.New("stream: a lower lane is fetching the article")

// errFlightAbandoned is published by a fetch that ended without a result.
var errFlightAbandoned = errors.New("stream: segment fetch ended without a result")

// publishLocked is the one place a flight's result is set and decoded
// closed. Only the first call publishes; it reports whether it did. e.mu must
// be held.
func (e *Engine) publishLocked(fl *flight, seg *segData, err error) bool {
	if fl.decodedClosed {
		return false
	}
	fl.backoffErr = nil
	fl.seg, fl.err = seg, err
	fl.decodedClosed = true
	close(fl.decoded)
	return true
}

// closeFlightLocked removes fl, publishing an abandoned flight's error if
// nothing was published, and closes done. e.mu must be held.
func (e *Engine) closeFlightLocked(fl *flight, key flightKey) {
	if e.flights[key] == fl {
		delete(e.flights, key)
	}
	e.forgetArticleFlightLocked(fl)
	e.publishLocked(fl, nil, errFlightAbandoned)
	if !fl.doneClosed {
		fl.doneClosed = true
		close(fl.done)
	}
}

// learnHot records a hot-buffer segment's exact range in pf. Usually the
// fetch that filled the buffer taught this release state already, but hot
// entries in shared RAM are keyed by NZB digest and can survive release
// trim, so a fresh state for the same NZB still needs to learn the ranges.
func (e *Engine) learnHot(rel *release, pf *postedFile, i int, seg *segData) {
	if !pf.slotKnown(i) {
		e.learnSegment(rel, pf, i, seg)
	}
}

func (e *Engine) learnSegment(rel *release, pf *postedFile, i int, seg *segData) {
	if seg.repairedSpan {
		return
	}
	if seg.untrustedMeta {
		pf.markUntrustedMeta()
	}
	pf.learn(i, seg.begin, seg.end(), seg.fileSize, seg.total)
	rel.notePartSize(pf)
}

func (e *Engine) run(ctx context.Context, fl *flight, key flightKey, rel *release, pf *postedFile, i int, id string, prio core.Priority, fo fetchOpts) {
	defer e.wg.Done()
	defer e.release(rel)
	defer close(fl.stored)
	defer func() {
		r := recover()
		e.mu.Lock()
		if r != nil {
			fl.putErr = fmt.Errorf("stream: segment fetch panic: %v", r)
			e.publishLocked(fl, nil, fl.putErr)
		}
		e.closeFlightLocked(fl, key)
		e.mu.Unlock()
		if fl.liveCancel != nil {
			fl.liveCancel()
		}
		fl.cancel(nil)
	}()
	ctx = context.WithValue(ctx, raisedGrantKey{}, &raisedGrant{fl, key})
	seg, fromCache, err := e.loadFlight(ctx, fl, pf, i, id, key.seg, prio, fo)
	if fo.prefix != nil && fo.prefix.finish() && err == nil && !seg.crcChecked {
		// Retry without publishing a prefix. The same provider can return
		// the same unchecked bytes, so the retry still needs a checked CRC
		// before it can update the layout or reach the cache or waiters.
		fo.progress = &core.ArticleProgress{}
		seg, fromCache, err = e.loadFlight(ctx, fl, pf, i, id, key.seg, prio, fo)
		if err == nil && !seg.crcChecked {
			seg = nil
			err = fmt.Errorf("stream: %s part %d: no checked CRC after prefix fetch: %w", pf.Name(), i+1, ErrCorrupt)
		}
	}
	if e.testHook != nil {
		e.testHook(hookBeforePublish, prio)
	}
	// Publish normalized data before any slow disk write. A live hedge may
	// consume/promote these bytes while a noHot owner awaits durable storage.
	// A validated article is published, put in the hot buffer, kept
	// findable until written, and published to a live or read-ahead flight
	// for it beside this one (settlePeersLocked), all under one lock.
	// A flight settled by another drops its own result before updating
	// the layout or either cache.
	// Errors are published to their own flight only.
	write := err == nil && !fromCache && fo.cacheID != "" && e.cache != nil
	var releaseWrite func()
	if write {
		release, reserveErr := e.reserveSegmentWrite(ctx, int64(cap(seg.data)))
		if reserveErr != nil {
			seg, err, write = nil, reserveErr, false
		} else {
			releaseWrite = release
			defer func() {
				if releaseWrite != nil {
					releaseWrite()
				}
			}()
		}
	}
	e.mu.Lock()
	if fl.decodedClosed {
		// Given another flight's article: a durable waiter is told it is
		// stored only once that flight's write has ended, and if that
		// write failed this flight writes the article itself.
		winner, won := fl.winner, fl.seg
		e.mu.Unlock()
		if releaseWrite != nil {
			releaseWrite()
			releaseWrite = nil
		}
		if winner != nil {
			if e.testHook != nil {
				e.testHook(hookSettledWait, prio)
			}
			<-winner.stored
			if winner.putErr != nil && won != nil && fo.cacheID != "" && e.cache != nil {
				winner.retryPut.Do(func() {
					// Peer settlement canceled this flight's context. The
					// retry still belongs to the engine's cache, as before.
					release, err := e.reserveSegmentWrite(e.ctx, int64(cap(won.data)))
					if err == nil {
						defer release()
						err = e.putSegment(fo.cacheID, key.seg, won)
					}
					winner.retryPutErr = err
				})
				fl.putErr = winner.retryPutErr
			}
		}
		return
	}
	if err == nil {
		if !fromCache && prio == core.PriorityLive && rel.feedbackID != "" && !fo.layoutProbe {
			rel.liveArticles.Add(1)
		}
		e.learnSegment(rel, pf, i, seg)
	}
	registered := false
	pkey := persistKey{key.segKey, fo.cacheID}
	if err == nil && !fo.noHot {
		e.hot.put(key.segKey, seg, rel.aliases)
		settled := e.settlePeersLocked(fl, key, seg)
		// Only where lanes were settled does a reader rely on finding the
		// article while it is written; otherwise only a later raised grant
		// takes it, and the lanes stay as before.
		if registered = write; registered {
			p := e.persisting[pkey]
			if p == nil {
				p = &persisting{seg: seg, from: fl}
				e.persisting[pkey] = p
			}
			p.settled = p.settled || fl.raised || settled
			p.n++
		}
	}
	e.publishLocked(fl, seg, err)
	e.mu.Unlock()
	if registered {
		defer func() {
			e.mu.Lock()
			if p := e.persisting[pkey]; p != nil {
				if p.n--; p.n == 0 {
					delete(e.persisting, pkey)
				}
			}
			e.mu.Unlock()
		}()
	}
	if e.testHook != nil {
		e.testHook(hookAfterPublish, prio)
	}
	persist := func() {
		if !write {
			return
		}
		perr := e.putSegment(fo.cacheID, key.seg, seg)
		fl.putErr = perr
		if perr != nil {
			if debuggate.Enabled(ctx, e.log) {
				e.log.Debug("segment cache put failed", "release_ref", logredact.Fingerprint(fo.cacheID), "segment", key.seg, "outcome", logredact.ErrorKind(perr))
			}
		}
	}
	if fo.noHot {
		// Background prefetch exists to fill the disk cache: finish the
		// write before reporting success.
		persist()
	}
	e.mu.Lock()
	e.closeFlightLocked(fl, key)
	e.mu.Unlock()
	if !fo.noHot {
		// Readers are not kept waiting for the disk.
		persist()
	}
}

// load reads a segment from the disk cache or fetches it, with retries for
// transient errors.
func (e *Engine) load(ctx context.Context, pf *postedFile, i int, id string, global int, prio core.Priority, fo fetchOpts) (*segData, bool, error) {
	return e.loadFlight(ctx, nil, pf, i, id, global, prio, fo)
}

func (e *Engine) loadFlight(ctx context.Context, fl *flight, pf *postedFile, i int, id string, global int, prio core.Priority, fo fetchOpts) (*segData, bool, error) {
	if fo.cacheID != "" && e.cache != nil {
		if seg, ok := e.cachedSegment(ctx, fo.cacheID, global, pf, i); ok {
			e.cacheHits.Add(1)
			return seg, true, nil
		}
		// Another indexer's listing of the same posting may hold it.
		if seg, ok := e.sharedFileSegment(ctx, fo.cacheID, pf, i); ok {
			e.cacheHits.Add(1)
			return seg, true, nil
		}
	}
	// A flight settled by another lane while it looked in the cache (its
	// context canceled, so the lookup missed) asks no provider.
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if admit := core.UsenetRead(ctx); admit != nil {
		if err := admit(ctx); err != nil {
			return nil, false, err
		}
	}
	if head := fo.opening; head != nil && head.id == id && fo.progress == nil {
		if seg := e.completedOpeningSegment(pf, i, head); seg != nil {
			e.noteBodyOutcome(id, nil, ctx)
			return seg, false, nil
		}
	}
	var lastErr error
	retries := e.opts.Retries
	// A fetcher that owns per-provider retries must not be retried as a whole:
	// doing so multiplies its budget and replays all provider tiers.
	if _, ok := e.fetcher.(interface{ OwnsArticleRetries() }); ok {
		retries = 0
	}
	for attempt := 0; attempt <= retries; attempt++ {
		if attempt > 0 {
			t := time.NewTimer(time.Duration(attempt) * 150 * time.Millisecond)
			select {
			case <-ctx.Done():
				t.Stop()
				return nil, false, ctx.Err()
			case <-t.C:
			}
		}
		data, part, err := e.bodyPart(ctx, pf, i, id, prio, fo)
		if err == nil {
			seg, err := e.normalize(pf, i, data, part)
			seg.tag(id)
			fo.tally.fetchedSlot(pf, i, seg)
			return seg, false, err
		}
		if prio == core.PriorityLive && fl != nil {
			if bw, ok := e.fetcher.(providerBackoffWaiter); ok && bw.IsProviderBackoff(err) {
				for {
					until, liveCtx := e.flightHoldState(fl)
					if until.IsZero() || liveCtx == nil || !time.Now().Before(until) || liveCtx.Err() != nil {
						e.setFlightBackoff(fl, nil)
						return nil, false, fmt.Errorf("stream: %s part %d: %w", pf.Name(), i+1, err)
					}
					e.setFlightBackoff(fl, err)
					waitCtx, cancelWait := context.WithDeadline(liveCtx, until)
					ready, werr := bw.WaitProviderBackoff(waitCtx, id, err)
					cancelWait()
					if !ready || werr != nil {
						e.setFlightBackoff(fl, nil)
						if ctx.Err() != nil && liveCtx.Err() != nil && time.Now().Before(until) {
							return nil, false, ctx.Err()
						}
						return nil, false, fmt.Errorf("stream: %s part %d: %w", pf.Name(), i+1, err)
					}
					e.setFlightBackoff(fl, nil)
					data, part, err = e.bodyPart(ctx, pf, i, id, prio, fo)
					if err == nil {
						seg, nerr := e.normalize(pf, i, data, part)
						seg.tag(id)
						fo.tally.fetchedSlot(pf, i, seg)
						return seg, false, nerr
					}
					if !bw.IsProviderBackoff(err) {
						break
					}
				}
			}
		}
		if errors.Is(err, core.ErrBudgetExhausted) || errors.Is(err, errRepairAllowance) {
			return nil, false, err
		}
		if errors.Is(err, core.ErrArticleMissing) || errors.Is(err, core.ErrUnmeteredArticleUnavailable) {
			// A repost of the part is tried before PAR2 repair or failover.
			if seg, aerr := e.loadAlternate(ctx, pf, i, prio, fo); seg != nil || aerr != nil {
				return seg, false, aerr
			}
			if errors.Is(err, core.ErrArticleMissing) {
				e.noteMissing(pf, fo)
			}
			return nil, false, fmt.Errorf("stream: %s part %d <%s>: %w", pf.Name(), i+1, id, err)
		}
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		lastErr = err
		if debuggate.Enabled(ctx, e.log) {
			e.log.Debug("article fetch failed", "part", i+1, "attempt", attempt+1, "outcome", logredact.ErrorKind(err))
		}
	}
	return nil, false, fmt.Errorf("stream: %s part %d: %w", pf.Name(), i+1, lastErr)
}

type warmArticleDemand struct {
	admit func(context.Context) error
	read  core.PlaybackRead
}

// promoteWarm runs with the engine lock held. A queued or already
// transmitted BODY keeps its provider slot; the live hedge can take the
// reserve after the ordinary share window. A BODY starting after the join
// uses live admission immediately.
func (f *flight) promoteWarm(ctx context.Context) func() {
	if !f.encoderWarm {
		return func() {}
	}
	f.liveWaiters++
	f.warmDemand.Store(&warmArticleDemand{admit: core.UsenetRead(ctx), read: core.PlaybackReadFrom(ctx)})
	return func() {
		f.liveWaiters--
		if f.liveWaiters == 0 {
			f.warmDemand.Store(nil)
		}
	}
}

// bodyPart fetches and decodes one article, counting what it transferred.
func (e *Engine) bodyPart(ctx context.Context, pf *postedFile, i int, id string, prio core.Priority, fo fetchOpts) ([]byte, core.ArticlePart, error) {
	var data []byte
	var part core.ArticlePart
	var err error
	if grant, _ := ctx.Value(raisedGrantKey{}).(*raisedGrant); grant != nil && grant.fl.encoderWarm {
		if live := grant.fl.warmDemand.Load(); live != nil {
			prio = core.PriorityLive
			ctx = core.WithPlaybackRead(core.WithUsenetRead(ctx, live.admit), live.read)
			if live.admit != nil {
				if err := live.admit(ctx); err != nil {
					return nil, core.ArticlePart{}, err
				}
			}
		}
	}
	release, raised, waitErr := fo.meter.acquireRaised(ctx, prio)
	if waitErr != nil {
		return nil, core.ArticlePart{}, waitErr
	}
	if raised {
		if e.grantRaised(ctx, pf, i, fo) {
			release()
			return nil, core.ArticlePart{}, core.ErrArticleSuperseded
		}
		// Queued past this stream's connections: the fetcher may send it
		// second on a socket where that pays.
		ctx = core.WithReadAheadRaised(ctx)
	}
	defer release()
	if fo.allowance != nil {
		reserved, err := fo.allowance.reserve(ctx, pf.repairArticleEstimate(i))
		if err != nil {
			return nil, core.ArticlePart{}, err
		}
		defer func() { fo.allowance.settle(reserved, len(data)) }()
	}
	if fo.throughputCursor != nil && fo.meter != nil && fo.meter.owner != nil &&
		prio != core.PriorityPrefetch && fo.allowance == nil && !core.IsBackgroundCheck(ctx) {
		ctx = core.WithUsenetThroughputRoute(ctx, fo.meter.owner.throughputRoute(fo.throughputCursor, prio))
	}
	started := fo.meter.begin()
	ctx = core.WithProviderMissHint(ctx, &pf.misses)
	ctx = core.WithArticlePartValidator(ctx, func(data []byte, part core.ArticlePart) error {
		return pf.validateArticleIdentity(i, data, part)
	})
	if prio == core.PriorityLive && fo.windowHead != nil && fo.allowance == nil {
		ctx = core.WithUsenetWindowHead(ctx, fo.windowHead)
	}
	if fo.progress != nil {
		data, part, err = e.fetcher.(core.ProgressiveArticleFetcher).BodyPartProgress(ctx, id, pf.groups, prio, fo.progress)
	} else if burst, ok := e.fetcher.(core.BurstArticleFetcher); ok && time.Now().Before(fo.burstUntil) {
		data, part, err = burst.BodyPartBurst(ctx, id, pf.groups, prio, fo.burstUntil)
	} else {
		data, part, err = e.fetcher.BodyPart(ctx, id, pf.groups, prio)
	}
	if err == nil {
		err = pf.validateArticleIdentity(i, data, part)
	}
	fo.meter.end(started, len(data), err == nil, prio)
	e.noteBodyOutcome(id, err, ctx)
	if err == nil {
		e.repairRate.add(int64(len(data)))
		n := e.fetches.Add(1)
		totalBytes := e.fetchedBytes.Add(int64(len(data)))
		if n%100 == 0 {
			if debuggate.Enabled(ctx, e.log) {
				e.log.Debug("stream: segment cache summary",
					"fetches", n,
					"fetched_bytes", totalBytes,
					"hot_hits", e.hotHits.Load(),
					"cache_hits", e.cacheHits.Load(),
					"coalesced", e.coalesced.Load(),
				)
			}
		}
	}
	return data, part, err
}

// alternateUnavailable leaves the slot undecided but allows repair of its
// confirmed missing primary.
type alternateUnavailable struct{ error }

func (e alternateUnavailable) Unwrap() error { return e.error }

// loadAlternate fetches slot i from its repost message-IDs, in NZB order,
// after the primary article is missing on every provider. A repost is used
// only when its yEnc header places it exactly on the slot (fitsSlot). It
// returns (nil, nil) when no repost served and all reposts could be ruled
// out. A transient provider error leaves the slot's availability unknown.
func (e *Engine) loadAlternate(ctx context.Context, pf *postedFile, i int, prio core.Priority, fo fetchOpts) (*segData, error) {
	var undecided error
	for _, alt := range pf.alternates(i) {
		data, part, err := e.bodyPart(ctx, pf, i, alt, prio, fo)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, core.ErrBudgetExhausted) || errors.Is(err, errRepairAllowance) {
				return nil, err
			}
			if !isMissing(err) && !errors.Is(err, core.ErrArticleCorrupt) && !errors.Is(err, ErrCorrupt) {
				undecided = err
			}
			continue
		}
		seg, err := e.normalize(pf, i, data, part)
		seg.tag(alt)
		fo.tally.fetchedSlot(pf, i, seg)
		if err != nil || !pf.fitsSlot(i, seg) {
			if debuggate.Enabled(ctx, e.log) {
				e.log.Debug("repost article does not match its part", "part", i+1, "outcome", logredact.ErrorKind(err))
			}
			continue
		}
		if debuggate.Enabled(ctx, e.log) {
			e.log.Debug("served part from repost", "part", i+1)
		}
		return seg, nil
	}
	if undecided != nil {
		return nil, alternateUnavailable{undecided}
	}
	return nil, nil
}

// maxArticleBytes bounds plausible decoded article ranges.
// Real Usenet articles are well under a few MiB.
const maxArticleBytes = 32 << 20

// perSegmentWrapper recognizes a complete, single-part yEnc envelope around
// each segment of a multi-segment post. Its name, numbering and size describe
// the envelope rather than the posted file.
func (pf *postedFile) perSegmentWrapper(data []byte, part core.ArticlePart) bool {
	return part.Part == 1 && part.Total == 1 && part.Begin == 1 &&
		part.End == int64(len(data)) && part.FileSize <= part.End && pf.numSlots() > 1
}

// archiveChunkPart recognizes numbering for an entire archive split
// across multiple NZB files. The RAR planner checks the chunks' contiguity,
// even when a missing chunk makes the advertised part count too low.
func (pf *postedFile) archiveChunkPart(i int, part core.ArticlePart) bool {
	listed := pf.file.SegmentCount()
	return part.Total > listed &&
		(part.Part > i+1 || part.Total > listed*2+maxTailGrowth || (i == 0 && part.Begin > 1)) &&
		nzb.Classify(pf.Name()).Kind.IsArchive()
}

func (pf *postedFile) validateArticleIdentity(i int, data []byte, part core.ArticlePart) error {
	want := pf.expectedPart(i)
	listed := pf.file.SegmentCount()
	// NZB subjects can rename valid posts, and yEnc offsets describe the
	// article's placement, which the archive planner may reorder.
	switch {
	case pf.perSegmentWrapper(data, part):
		return nil
	case want.FileSize > 0 && part.FileSize > 0 && want.FileSize != part.FileSize:
	case pf.archiveChunkPart(i, part):
		return nil
	case part.Total > 0 && (part.Total < listed || part.Part > part.Total):
	case part.Part > 0 && part.Part != want.Part:
		// Some obfuscated posts randomize the entire ybegin envelope.
		// Accept only when the preceding parts corroborate its position;
		// normalize discards the envelope's range.
		if part.Total > listed*2+maxTailGrowth && nzb.IsObfuscated(pf.Name()) &&
			pf.learnedPartSize() > 0 {
			begin, _, _ := pf.rangeOf(i)
			if part.Begin == begin+1 && part.End-part.Begin+1 == int64(len(data)) {
				return nil
			}
		}
	case i == 0 && part.Begin > 1:
	case part.Total > listed*2+maxTailGrowth && !nzb.IsObfuscated(pf.Name()):
	default:
		return nil
	}
	return fmt.Errorf("stream: yEnc identity does not match file slot %d: %w: %w", i+1, core.ErrArticleMissing, ErrCorrupt)
}

// normalize places decoded article bytes in the posted file using the yEnc
// header, tolerating headers that are absent or inconsistent.
func (e *Engine) normalize(pf *postedFile, i int, data []byte, part core.ArticlePart) (*segData, error) {
	if part.Begin >= 1 && part.End >= part.Begin && part.End-part.Begin+1 > max(int64(len(data)), maxArticleBytes) {
		return nil, fmt.Errorf("stream: %s part %d implausible yEnc range %d-%d: %w", pf.Name(), i+1, part.Begin, part.End, ErrCorrupt)
	}
	// Some obfuscated uploaders emit each segment of a multi-segment file as a
	// standalone single-part yEnc article (=ybegin size=<segLen>, no =ypart).
	// Treat that per-segment wrapper as unranged so it neither pins slot i>0 at
	// offset 0 nor poisons pf.Size() with one segment's byte count.
	perSegSingle := pf.perSegmentWrapper(data, part)
	seg := &segData{fileSize: part.FileSize, total: part.Total, name: part.Name, crcChecked: part.CRCChecked}
	if !perSegSingle && part.Begin >= 1 && part.End >= part.Begin {
		seg.begin = part.Begin - 1
		want := part.End - part.Begin + 1
		if int64(len(data)) != want {
			return nil, fmt.Errorf("stream: %s part %d decoded length %d differs from yEnc range %d: %w", pf.Name(), i+1, len(data), want, ErrCorrupt)
		}
		if pf.archiveChunkPart(i, part) {
			// This offset is relative to the whole archive. Drop the
			// archive's file metadata before indexing the individual chunk.
			seg.fileSize, seg.total, seg.name = 0, 0, ""
		} else if !pf.validFileMeta(i, seg.begin, part.End, part.FileSize, part.Part, part.Total) {
			seg.fileSize, seg.total, seg.name = 0, 0, ""
			seg.begin, _, _ = pf.rangeOf(i)
			seg.untrustedMeta = true
		} else if part.FileSize == 0 {
			seg.untrustedMeta = true
		} else {
			seg.rangeExact = part.Part == i+1 && (part.Total == 0 || part.Total >= part.Part) && part.FileSize >= part.End
		}
	} else {
		// No multipart range header: trust the index estimate.
		if perSegSingle {
			seg.fileSize, seg.total, seg.name = 0, 0, ""
		}
		seg.begin, _, _ = pf.rangeOf(i)
		if !perSegSingle && !pf.validFileMeta(i, seg.begin, seg.begin+int64(len(data)), seg.fileSize, part.Part, seg.total) {
			seg.fileSize, seg.total, seg.name = 0, 0, ""
		}
		if seg.fileSize == 0 && pf.numSlots() == 1 {
			seg.fileSize = int64(len(data))
		}
	}
	seg.data = data
	return seg, nil
}

// Disk cache encoding: a small header so a cached segment restores its
// position in the posted file without the article.
//
//	"ETS4" | begin u64 | fileSize u64 | total u32 | nameLen u16 | flags u8 | name | data
//	"ETS6" | begin u64 | fileSize u64 | total u32 | nameLen u16 | flags u8 | article u64 | name | data
//
// Multi-article repaired spans use ETS5 so older binaries ignore those entries.
// ETS6 adds the article tag (segData.article) of the message the bytes came
// from; older binaries ignore those entries too.
const (
	segMagic            = "ETS4"
	taggedSegMagic      = "ETS6"
	repairedSegMagic    = "ETS5"
	oldSegMagic         = "ETS2"
	oldRepairedSegMagic = "ETS3"
)

func encodeSegment(s *segData) []byte {
	return append(appendSegmentHeader(make([]byte, 0, segmentHeaderSize(s)+len(s.data)), s), s.data...)
}

func segmentHeaderSize(s *segData) int {
	n := 4 + 8 + 8 + 4 + 2 + 1 + min(len(s.name), 1024)
	if s.tagged() {
		n += 8
	}
	return n
}

// tagged reports whether s is written with its article tag.
func (s *segData) tagged() bool { return s.article != 0 && !s.repairedSpan }

// appendSegmentHeader appends everything that precedes the data.
func appendSegmentHeader(b []byte, s *segData) []byte {
	name := s.name
	if len(name) > 1024 {
		name = textclip.Bytes(name, 1024)
	}
	magic, flags := segMagic, byte(0)
	if s.rangeExact {
		flags = 1
	}
	if s.repairedSpan {
		magic = repairedSegMagic
		flags |= 2
	}
	if s.untrustedMeta {
		flags |= 4
	}
	if s.tagged() {
		magic = taggedSegMagic
	}
	b = append(b, magic...)
	b = binary.LittleEndian.AppendUint64(b, uint64(s.begin))
	b = binary.LittleEndian.AppendUint64(b, uint64(s.fileSize))
	b = binary.LittleEndian.AppendUint32(b, uint32(s.total))
	b = binary.LittleEndian.AppendUint16(b, uint16(len(name)))
	b = append(b, flags)
	if s.tagged() {
		b = binary.LittleEndian.AppendUint64(b, s.article)
	}
	return append(b, name...)
}

// putSegment writes s to the disk cache. A cache that takes the header and
// the data separately is spared a second article-sized buffer and copy.
func (e *Engine) putSegment(cacheID string, slot int, s *segData) error {
	if c, ok := e.cache.(core.SegmentPartsWriter); ok {
		return c.PutParts(cacheID, slot, appendSegmentHeader(make([]byte, 0, segmentHeaderSize(s)), s), s.data)
	}
	return e.cache.Put(cacheID, slot, encodeSegment(s))
}

// spanRefMagic marks a disk-cache record that points at the slot holding a
// repaired span, so a span covering k slots is stored once rather than k
// times. The reference carries the span's offset and length, so a later
// ordinary segment written over the target slot cannot be mistaken for it.
const spanRefMagic = "ETR1"

func encodeSpanRef(target int, s *segData) []byte {
	b := make([]byte, 4+8+8+8)
	copy(b, spanRefMagic)
	binary.LittleEndian.PutUint64(b[4:], uint64(target))
	binary.LittleEndian.PutUint64(b[12:], uint64(s.begin))
	binary.LittleEndian.PutUint64(b[20:], uint64(len(s.data)))
	return b
}

// cachedSegment reads and validates a disk record before it can teach the
// slot's range. A rejected entry is a cache miss and a successful fetch
// replaces it through the normal persistence path.
func (e *Engine) cachedSegment(ctx context.Context, cacheID string, global int, pf *postedFile, i int) (*segData, bool) {
	b, ok := core.GetCachedSegment(ctx, e.cache, cacheID, global)
	if !ok {
		return nil, false
	}
	if len(b) == 28 && string(b[:4]) == spanRefMagic {
		target := int(binary.LittleEndian.Uint64(b[4:]))
		begin := int64(binary.LittleEndian.Uint64(b[12:]))
		n := int(binary.LittleEndian.Uint64(b[20:]))
		// A span reference always points back to its first slot in this file.
		listed := pf.file.SegmentCount()
		if target < pf.segBase || target >= global ||
			(target >= pf.segBase+listed && target < pf.cacheSlot(listed)) {
			return nil, false
		}
		b, ok = core.GetCachedSegment(ctx, e.cache, cacheID, target)
		if !ok {
			return nil, false
		}
		seg, ok := decodeSegment(b)
		if !ok || !seg.repairedSpan || seg.begin != begin || len(seg.data) != n || !pf.acceptCachedSegment(i, seg) {
			return nil, false
		}
		return seg, true
	}
	seg, ok := decodeSegment(b)
	if !ok || !pf.acceptCachedSegment(i, seg) {
		return nil, false
	}
	return seg, true
}

func (pf *postedFile) acceptCachedSegment(i int, seg *segData) bool {
	// The cache stores a total but no independently reported article number.
	if seg.total > 0 && seg.total <= i {
		return false
	}
	if seg.repairedSpan {
		// Verified PAR2 spans can cover several slots. Check containment
		// rather than requiring their range to equal exactly one slot.
		want := pf.expectedPart(i)
		return (want.FileSize == 0 || seg.fileSize == want.FileSize) &&
			(want.Begin == 0 || (seg.begin < want.Begin && seg.end() >= want.End))
	}
	if i == 0 && seg.begin > 0 && seg.fileSize == 0 && seg.total == 0 && nzb.Classify(pf.Name()).Kind.IsArchive() {
		// Normalization retains the archive-relative offset of a chunk
		// but strips the whole archive's size and part count.
		return true
	}
	part := core.ArticlePart{
		Name: seg.name, FileSize: seg.fileSize, Total: seg.total, Begin: seg.begin + 1, End: seg.end(),
	}
	return pf.validateArticleIdentity(i, seg.data, part) == nil
}

func decodeSegment(b []byte) (*segData, bool) {
	if len(b) < 27 {
		return nil, false
	}
	hasUntrustedFlag := false
	head := 27
	switch string(b[:4]) {
	case segMagic, repairedSegMagic:
		hasUntrustedFlag = true
	case taggedSegMagic:
		hasUntrustedFlag = true
		head += 8
	case oldSegMagic, oldRepairedSegMagic:
	default:
		return nil, false
	}
	begin := int64(binary.LittleEndian.Uint64(b[4:]))
	size := int64(binary.LittleEndian.Uint64(b[12:]))
	total := int(binary.LittleEndian.Uint32(b[20:]))
	nl := int(binary.LittleEndian.Uint16(b[24:]))
	if begin < 0 || size < 0 || head+nl > len(b) || begin >= math.MaxInt64-int64(len(b)-(head+nl)) {
		return nil, false
	}
	seg := &segData{begin: begin, fileSize: size, total: total, name: string(b[head : head+nl]), data: b[head+nl:], rangeExact: b[26]&1 != 0, repairedSpan: b[26]&2 != 0, untrustedMeta: hasUntrustedFlag && b[26]&4 != 0}
	if head > 27 {
		if seg.repairedSpan {
			return nil, false
		}
		seg.article = binary.LittleEndian.Uint64(b[27:])
	}
	return seg, true
}

// readFile fills p from posted file pf at off, fetching the covering
// segments in parallel. It returns the bytes copied; n < len(p) only with
// an error (io.EOF at the end of the file).
func (e *Engine) readFile(ctx context.Context, rel *release, pf *postedFile, p []byte, off int64, prio core.Priority, fo fetchOpts) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	// Only this assembly lends views; nothing it calls does.
	views := fo.views
	if views != nil && views.spoiled {
		views = nil
	}
	fo.views = nil
	fo.deferObserve = true
	size := pf.Size()
	if off >= size && pf.SizeKnown() {
		return 0, errEOF
	}
	// Prefetch every covering slot in parallel; assembly below waits on them.
	slots := pf.slotsFor(off, int64(len(p)))
	type res struct {
		seg *segData
		err error
	}
	results := make(map[int]chan res, len(slots))
	window := fo.windowRead
	fo.windowRead = windowRead{}
	// Workers can fetch later articles in parallel. Only the slot assembly
	// is waiting on can qualify for the full-window hedge.
	fetch := func(ctx context.Context, i int) (*segData, error) {
		opts := fo
		opts.windowRead = window
		return e.segment(ctx, rel, pf, i, prio, opts)
	}
	if f := fo.prefixFailure; f != nil && f.pf == pf {
		if index := slices.Index(slots, f.slot); index >= 0 && f.used.CompareAndSwap(false, true) {
			// Resolve the early fetch's error through ordinary repair once.
			// Its slot already has a result, so no worker fetches it again.
			var seg *segData
			err := f.err
			if !fo.noRepair && e.repairOptions().Enabled {
				seg, err = e.repairFailedSegment(ctx, rel, pf, f.slot, prio, fo, err)
			}
			results[f.slot] = make(chan res, 1)
			results[f.slot] <- res{seg, err}
			slots = slices.Delete(slots, index, index+1)
		}
	}

	assemblyCtx := ctx
	if len(slots) > 1 {
		workerCtx, cancel := context.WithCancel(ctx)
		assemblyCtx = workerCtx
		var workers sync.WaitGroup
		// Join the bounded queue on every return, including health cancellation.
		defer func() { cancel(); workers.Wait() }()
		if window.cursor != nil {
			window.head = new(atomic.Int64)
		}
		parallel := e.readParallel()
		if fo.parallel > 0 {
			parallel = fo.parallel
		}
		// Keep goroutine count bounded even for tiny/malformed NZB segments.
		for _, i := range slots {
			results[i] = make(chan res, 1)
		}
		jobs := make(chan int)
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer close(jobs)
			for _, i := range slots {
				select {
				case jobs <- i:
				case <-workerCtx.Done():
					return
				}
			}
		}()
		// Workers capture their channels before assembly starts deleting map
		// entries; the immutable queue avoids concurrent access to results.
		channels := make(map[int]chan res, len(results))
		for i, ch := range results {
			channels[i] = ch
		}
		for range min(parallel, len(slots)) {
			workers.Add(1)
			go func() {
				defer workers.Done()
				for i := range jobs {
					seg, err := fetch(workerCtx, i)
					channels[i] <- res{seg, err}
				}
			}()
		}
	} else {
		window.direct = true
	}
	get := func(i int) (*segData, error) {
		if window.head != nil {
			window.head.Store(int64(i) + 1)
			defer window.head.Store(0)
		}
		if ch, ok := results[i]; ok {
			delete(results, i)
			select {
			case r := <-ch:
				return r.seg, r.err
			case <-assemblyCtx.Done():
				return nil, assemblyCtx.Err()
			}
		}
		return fetch(assemblyCtx, i)
	}

	n := 0
	cur := off
	misses := 0
	for n < len(p) {
		if pf.SizeKnown() && cur >= pf.Size() {
			return n, errEOF
		}
		i := pf.locate(cur)
		seg, err := get(i)
		if err != nil {
			return n, err
		}
		if cur < seg.begin || cur >= seg.end() {
			// The estimate was wrong; the index has been corrected by the
			// fetch, so locate again.
			misses++
			if misses > 8 {
				return n, fmt.Errorf("stream: %s: offset %d not found in part %d [%d,%d): %w", pf.Name(), cur, i+1, seg.begin, seg.end(), ErrCorrupt)
			}
			if i == pf.numSlots()-1 && cur >= seg.end() {
				return n, errEOF
			}
			continue
		}
		if !fo.noRepair && e.repairOptions().Enabled {
			e.observeRepair(rel, pf, seg)
		}
		var c int
		if views != nil && !lendableSegment(seg) {
			views.spoil()
			views = nil
		}
		if views != nil {
			from := cur - seg.begin
			c = int(min(int64(len(p)-n), int64(len(seg.data))-from))
			views.add(seg.data[from : from+int64(c)])
		} else {
			c = copy(p[n:], seg.data[cur-seg.begin:])
		}
		fo.reader.obtained(pf, i, seg, c)
		n += c
		cur += int64(c)
	}
	return n, nil
}

func (e *Engine) noteMissing(pf *postedFile, fo fetchOpts) {
	e.missing.Add(1)
	if cb := e.opts.OnMissing; cb != nil && fo.cacheID != "" && !fo.layoutProbe {
		id := fo.cacheID
		if r := pf.record; r != nil {
			r.missingEpoch.Add(1)
			r.feedbackMu.Lock()
			defer r.feedbackMu.Unlock()
			id = r.feedbackID
		}
		cb(id)
	}
}
