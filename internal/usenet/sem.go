package usenet

import (
	"container/list"
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const numPriorities = 3

func clampPriority(p core.Priority) core.Priority {
	if p < core.PriorityLive {
		return core.PriorityLive
	}
	if p > core.PriorityPrefetch {
		return core.PriorityPrefetch
	}
	return p
}

// prioSem is a counting semaphore with three strict priority classes.
// Freed slots go to the oldest waiter of the most urgent class. Prefetch
// holders are additionally capped at prefetchMax, and a prefetch request is
// never granted while a live or readahead request is waiting, so background
// work yields to viewers as soon as a slot frees up.
type prioSem struct {
	mu             sync.Mutex
	size           int
	prefetchMax    int
	inUse          int
	prefetching    int
	nonLive        int
	reserveLive    bool                     // connection pools reserve one slot against all speculative work
	waiters        [numPriorities]list.List // of *semWaiter
	closed         bool
	speedTests     map[*context.CancelFunc]struct{}
	prefetchBodies map[*context.CancelCauseFunc]struct{}
	onSaturated    func(active, maxConns, waiting int)
	onPlaybackWait func(core.PlaybackRead, time.Duration, int, int, int)
	onRelease      func()
}

type semWaiter struct {
	burstUntil time.Time
	prio       core.Priority
	ready      chan struct{} // closed when granted (or the semaphore closed)
	ok         bool          // granted (false + ready closed = semaphore closed)
}

func newPrioSem(size, prefetchMax int) *prioSem {
	if size < 1 {
		size = 1
	}
	if prefetchMax < 1 {
		prefetchMax = 1
	}
	if prefetchMax > size {
		prefetchMax = size
	}
	return &prioSem{size: size, prefetchMax: prefetchMax}
}

// grantableLocked reports whether a request of prio may take a slot now,
// ignoring queue order.
func (s *prioSem) grantableLocked(prio core.Priority) bool {
	return s.grantableBurstLocked(prio, time.Time{})
}

func (s *prioSem) grantableBurstLocked(prio core.Priority, until time.Time) bool {
	if s.inUse >= s.size {
		return false
	}
	if s.reserveLive && s.size >= 2 && prio != core.PriorityLive && s.nonLive >= s.size-1 {
		// Borrow the idle reserved slot only during an explicit short burst,
		// with no live owner or live waiter. Existing transfers are not aborted.
		if prio != core.PriorityReadahead || !time.Now().Before(until) || s.inUse != s.nonLive || s.waiters[core.PriorityLive].Len() != 0 {
			return false
		}
	}
	if prio == core.PriorityPrefetch && s.prefetching >= s.prefetchMax {
		return false
	}
	return true
}

// mustQueueLocked reports whether a new request of prio has to wait behind
// already-queued requests of the same or more urgent priority.
func (s *prioSem) mustQueueLocked(prio core.Priority) bool {
	for p := core.PriorityLive; p <= prio; p++ {
		if s.waiters[p].Len() > 0 {
			return true
		}
	}
	return false
}

// available reports how many more requests of prio (bursting until until)
// could take a slot right now without waiting.
func (s *prioSem) available(prio core.Priority, until time.Time) int {
	prio = clampPriority(prio)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.mustQueueLocked(prio) {
		return 0
	}
	n := 0
	for s.grantableBurstLocked(prio, until) {
		s.takeLocked(prio)
		n++
	}
	for range n {
		s.untakeLocked(prio)
	}
	return n
}

func (s *prioSem) untakeLocked(prio core.Priority) {
	s.inUse--
	if prio != core.PriorityLive {
		s.nonLive--
	}
	if prio == core.PriorityPrefetch {
		s.prefetching--
	}
}

func (s *prioSem) takeLocked(prio core.Priority) {
	s.inUse++
	if prio != core.PriorityLive {
		s.nonLive++
	}
	if prio == core.PriorityPrefetch {
		s.prefetching++
	}
}

// prefetchSlots is how many of size slots prefetch may hold.
func prefetchSlots(size int, fraction float64) int {
	return max(1, int(float64(size)*fraction))
}

// setSize changes the capacity (holders above a reduced size keep their
// slots until they release them). It reports whether the size changed.
func (s *prioSem) setSize(size int, prefetchFraction float64) bool {
	size = max(size, 1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.size == size {
		return false
	}
	s.size = size
	s.prefetchMax = min(prefetchSlots(size, prefetchFraction), size)
	s.dispatchLocked()
	return true
}

// setPrefetchFraction recomputes the prefetch cap for the current size.
// Prefetch holders above a reduced cap keep their slots until they release
// them. It reports whether the cap changed.
func (s *prioSem) setPrefetchFraction(fraction float64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := min(prefetchSlots(s.size, fraction), s.size)
	if s.prefetchMax == n {
		return false
	}
	s.prefetchMax = n
	s.dispatchLocked()
	return true
}

// TryAcquire takes a slot without waiting.
func (s *prioSem) TryAcquire(prio core.Priority) bool {
	prio = clampPriority(prio)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.mustQueueLocked(prio) || !s.grantableLocked(prio) {
		return false
	}
	s.takeLocked(prio)
	return true
}

// tryAcquireSpare takes a live slot for opportunistic work only when nobody
// waits and another slot stays free for the next viewer (a one-connection
// pool qualifies only when entirely idle), so that work never makes a
// viewer queue. A reader already blocked at the head of a full window may
// use the last free slot, but still yields to queued live work.
func (s *prioSem) tryAcquireSpare(blocksWindow bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.mustQueueLocked(core.PriorityLive) || !s.grantableLocked(core.PriorityLive) {
		return false
	}
	if !blocksWindow && s.size > 1 && s.size-s.inUse < 2 {
		return false
	}
	s.takeLocked(core.PriorityLive)
	return true
}

// trySpeedTest borrows only unclaimed capacity. If a live read queues, the
// measurement yields its sockets instead of holding the viewer for ten seconds.
func (s *prioSem) trySpeedTest(cancel *context.CancelFunc, reserve int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.mustQueueLocked(core.PriorityPrefetch) || s.inUse >= s.size-reserve {
		return false
	}
	if s.speedTests == nil {
		s.speedTests = make(map[*context.CancelFunc]struct{})
	}
	s.speedTests[cancel] = struct{}{}
	s.takeLocked(core.PriorityLive)
	return true
}

func (s *prioSem) doneSpeedTest(cancel *context.CancelFunc) {
	s.mu.Lock()
	delete(s.speedTests, cancel)
	s.mu.Unlock()
}

func (s *prioSem) addPrefetchBody(cancel *context.CancelCauseFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiters[core.PriorityLive].Len() > 0 && !s.grantableLocked(core.PriorityLive) {
		(*cancel)(errPrefetchYield)
		return
	}
	if s.prefetchBodies == nil {
		s.prefetchBodies = make(map[*context.CancelCauseFunc]struct{})
	}
	s.prefetchBodies[cancel] = struct{}{}
}

func (s *prioSem) donePrefetchBody(cancel *context.CancelCauseFunc) {
	s.mu.Lock()
	delete(s.prefetchBodies, cancel)
	s.mu.Unlock()
}

// startBackgroundCommand orders the start against live waiters. An admitted
// STAT batch keeps its slot until the whole batch has finished.
func (s *prioSem) startBackgroundCommand(cancel *context.CancelCauseFunc, statBatch bool) bool {
	if cancel == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiters[core.PriorityLive].Len() != 0 {
		return false
	}
	if statBatch {
		delete(s.prefetchBodies, cancel)
	}
	return true
}

// Acquire waits for a slot. It returns ctx.Err() if ctx ends first (no slot
// is held in that case) and ErrPoolClosed if the semaphore is closed.
func (s *prioSem) Acquire(ctx context.Context, prio core.Priority) error {
	prio = clampPriority(prio)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrPoolClosed
	}
	if !s.mustQueueLocked(prio) && s.grantableBurstLocked(prio, burstUntil(ctx)) {
		s.takeLocked(prio)
		s.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	w := &semWaiter{prio: prio, burstUntil: burstUntil(ctx), ready: make(chan struct{})}
	elem := s.waiters[prio].PushBack(w)
	if prio == core.PriorityLive {
		var yielding bool
		for stop := range s.speedTests {
			delete(s.speedTests, stop)
			(*stop)()
			yielding = true
			break
		}
		if !yielding && !s.grantableLocked(prio) {
			for stop := range s.prefetchBodies {
				delete(s.prefetchBodies, stop)
				(*stop)(errPrefetchYield)
				break
			}
		}
	}
	var onSat func(active, maxConns, waiting int)
	var active, maxConns, waiting int
	if s.onSaturated != nil && s.inUse >= s.size {
		onSat = s.onSaturated
		active, maxConns = s.inUse, s.size
		waiting = s.waiters[0].Len() + s.waiters[1].Len() + s.waiters[2].Len()
	}
	s.mu.Unlock()
	if onSat != nil {
		onSat(active, maxConns, waiting)
	}
	if read := core.PlaybackReadFrom(ctx); prio == core.PriorityLive && read.PlayID != "" && onSat != nil && s.onPlaybackWait != nil {
		started := time.Now()
		defer func() {
			if waited := time.Since(started); waited >= 5*time.Second {
				s.onPlaybackWait(read, waited, active, maxConns, waiting)
			}
		}()
	}

	select {
	case <-w.ready:
		if !w.ok {
			return ErrPoolClosed
		}
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		select {
		case <-w.ready:
			// Granted (or closed) concurrently with cancellation.
			ok := w.ok
			s.mu.Unlock()
			if ok {
				s.Release(prio)
			}
		default:
			s.waiters[prio].Remove(elem)
			// Removing a waiter can unblock others (e.g. a prefetch request
			// that was queued behind this one).
			s.dispatchLocked()
			s.mu.Unlock()
		}
		return ctx.Err()
	}
}

// Release returns a slot taken at prio.
func (s *prioSem) Release(prio core.Priority) {
	prio = clampPriority(prio)
	s.mu.Lock()
	s.untakeLocked(prio)
	if s.inUse < 0 || s.prefetching < 0 || s.nonLive < 0 {
		s.mu.Unlock()
		panic("usenet: semaphore released more than acquired")
	}
	s.dispatchLocked()
	s.mu.Unlock()
	if s.onRelease != nil {
		s.onRelease()
	}
}

// dispatchLocked hands free slots to waiters, most urgent class first.
// Prefetch waiters are only served when no live or readahead request waits.
func (s *prioSem) dispatchLocked() {
	if s.closed {
		return
	}
	for p := core.PriorityLive; p <= core.PriorityPrefetch; p++ {
		q := &s.waiters[p]
		for q.Len() > 0 {
			if !s.grantableBurstLocked(p, q.Front().Value.(*semWaiter).burstUntil) {
				break
			}
			w := q.Remove(q.Front()).(*semWaiter)
			s.takeLocked(p)
			w.ok = true
			close(w.ready)
		}
		if q.Len() > 0 {
			// Higher-priority work is still waiting: nothing below it may
			// jump the queue.
			return
		}
	}
}

// Close fails every current and future waiter with ErrPoolClosed. Holders
// may still Release.
func (s *prioSem) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	for stop := range s.speedTests {
		(*stop)()
	}
	for p := range s.waiters {
		q := &s.waiters[p]
		for q.Len() > 0 {
			w := q.Remove(q.Front()).(*semWaiter)
			close(w.ready)
		}
	}
}

// semStats is a snapshot for statistics.
type semStats struct {
	InUse, Prefetching, Size int
	PrefetchMax              int // max concurrent PriorityPrefetch slots
	Live                     int // slots held at PriorityLive
	Waiting                  [numPriorities]int
}

func (s *prioSem) stats() semStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := semStats{InUse: s.inUse, Prefetching: s.prefetching, Size: s.size, PrefetchMax: s.prefetchMax, Live: s.inUse - s.nonLive}
	for p := range s.waiters {
		st.Waiting[p] = s.waiters[p].Len()
	}
	return st
}
