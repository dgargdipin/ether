package stream

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// In-flight fetches are keyed by release state and slot, so two viewers of
// different listings of one posting (shared_homes.go) asking for the same
// article at the same moment would each fetch it. Every flight for a listed
// article is also indexed by the article's identity: its file's article list
// and its part. A reader with no flight or buffered copy of its own joins
// another listing's flight instead of starting one, and takes its article
// only if it passes the same identity check as a cache hit.

// articleRef identifies an article by its posted file's identity and part.
type articleRef struct {
	file fileIdentity
	part int
}

// articleFlight is a flight in Engine.articleFlights with its own key.
type articleFlight struct {
	fl  *flight
	key flightKey
}

func (pf *postedFile) articleRef(i int) (articleRef, bool) {
	if i < 0 || i >= pf.file.SegmentCount() || pf.msgID(i) == "" {
		return articleRef{}, false
	}
	id, ok := pf.identity()
	return articleRef{file: id, part: i}, ok
}

// indexArticleFlightLocked records a new flight under its article. e.mu must
// be held.
func (e *Engine) indexArticleFlightLocked(fl *flight, key flightKey, pf *postedFile, i int) {
	ref, ok := pf.articleRef(i)
	if !ok {
		return
	}
	if e.articleFlights == nil {
		e.articleFlights = map[articleRef][]articleFlight{}
	}
	fl.article, fl.indexed = ref, true
	e.articleFlights[ref] = append(e.articleFlights[ref], articleFlight{fl, key})
}

// forgetArticleFlightLocked removes fl from the article index. e.mu must be
// held.
func (e *Engine) forgetArticleFlightLocked(fl *flight) {
	if !fl.indexed {
		return
	}
	fl.indexed = false
	list := e.articleFlights[fl.article]
	for n, af := range list {
		if af.fl == fl {
			list = append(list[:n:n], list[n+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(e.articleFlights, fl.article)
	} else {
		e.articleFlights[fl.article] = list
	}
}

// joinListingFlight waits for another listing's flight for slot i of pf
// when this listing has neither its own flight nor a buffered copy. handled
// reports that the caller should return seg and err; otherwise the caller
// fetches as usual. A live reader waits on another listing's read-ahead or
// prefetch flight only as long as it would on its own (Engine.hedgeDelay).
func (e *Engine) joinListingFlight(ctx context.Context, rel *release, pf *postedFile, i int, prio core.Priority, fo fetchOpts) (seg *segData, handled bool, err error) {
	ref, ok := pf.articleRef(i)
	if !ok {
		return nil, false, nil
	}
	prio = min(max(prio, core.PriorityLive), core.PriorityPrefetch)
	key := segKey{rel.digest, pf.cacheSlot(i)}
	e.mu.Lock()
	if e.closed || len(e.articleFlights[ref]) == 0 || e.hot.has(key) {
		e.mu.Unlock()
		return nil, false, nil
	}
	for p := core.PriorityLive; p <= core.PriorityPrefetch; p++ {
		if e.flights[flightKey{key, p}] != nil {
			e.mu.Unlock()
			return nil, false, nil // this listing's own work comes first
		}
	}
	var fl *flight
	lane := core.PriorityPrefetch + 1
	for _, af := range e.articleFlights[ref] {
		c := af.fl
		if af.key.rel == rel.digest || c.waiters <= 0 || c.backoffErr != nil || (c.decodedClosed && (c.err != nil || c.seg == nil)) {
			continue
		}
		if af.key.priority > prio && prio != core.PriorityLive {
			continue
		}
		if af.key.priority < lane {
			fl, lane = c, af.key.priority
		}
	}
	if fl == nil {
		e.mu.Unlock()
		return nil, false, nil
	}
	live := prio == core.PriorityLive && lane == core.PriorityLive
	fl.waiters++
	if live {
		fl.liveWaiters++
	}
	// The joiner sees the shared flight's bytes arrive exactly as a joiner
	// of its own listing's flight does, so a startup stall watchdog does not
	// mistake a slow shared article for a dead release.
	stopWatching := fl.transfer.Watch(ctx)
	e.mu.Unlock()
	defer stopWatching()
	defer func() {
		e.mu.Lock()
		if live {
			fl.liveWaiters--
			if fl.liveWaiters == 0 && fl.liveCancel != nil {
				fl.liveCancel()
			}
		}
		fl.waiters--
		last := fl.waiters == 0
		if last {
			fl.cancel(nil)
		}
		e.mu.Unlock()
		// A health call owns its canceled work through termination, as in
		// segmentOnce.
		if last && ctx.Err() != nil && ctx.Value(healthWorkKey{}) == true {
			<-fl.done
		}
	}()
	var bound <-chan time.Time
	if lane > prio {
		t := time.NewTimer(e.hedgeDelay)
		defer t.Stop()
		bound = t.C
	}
	for waiting := true; waiting; {
		e.mu.Lock()
		held, changed := fl.backoffErr != nil, fl.stateCh
		e.mu.Unlock()
		if held {
			// Provider backoff is handled on this reader's own terms.
			return nil, false, nil
		}
		select {
		case <-fl.decoded:
			waiting = false
		case <-changed:
		case <-bound:
			select {
			case <-fl.decoded:
				waiting = false
			default:
				return nil, false, nil
			}
		case <-ctx.Done():
			return nil, true, ctx.Err()
		case <-e.ctx.Done():
			return nil, true, ErrClosed
		}
	}
	// decoded is closed after the result is set, under e.mu.
	e.mu.Lock()
	seg, err = fl.seg, fl.err
	e.mu.Unlock()
	if fo.noHot && err == nil {
		// A cache fill waits for the other listing's copy to reach the
		// disk, so it can see the article is covered rather than store it
		// again.
		select {
		case <-fl.stored:
		case <-ctx.Done():
			return nil, true, ctx.Err()
		case <-e.ctx.Done():
			return nil, true, ErrClosed
		}
	}
	if err != nil || !pf.sharesSlot(i, seg) {
		return nil, false, nil
	}
	if !fo.noHot {
		e.putHot(rel, key, seg)
	}
	e.learnHot(rel, pf, i, seg)
	e.coalesced.Add(1)
	e.sharedJoins.Add(1)
	return seg, true, nil
}
