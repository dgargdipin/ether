package frontend

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"sync"
)

// People and refreshes have places of their own, so neither waits for the other.
const (
	homePeoplePlaces  = 3
	homeRefreshPlaces = 2
)

// homeRefreshLimit is one on a server with two processors or fewer.
func homeRefreshLimit() int {
	if runtime.GOMAXPROCS(0) <= 2 {
		return 1
	}
	return homeRefreshPlaces
}

// HomeTurn is one Home build's place in line. A build is a refresh of something
// already on screen until somebody waits for it. Then it is that person's,
// also when it is already queued or under way.
type HomeTurn struct {
	// All fields are guarded by homeTurns.mu.
	waiting int // people, and builds with people, who wait for it
	place   homePlace
	queued  *homeWaiter
	waitFor []*HomeTurn // builds this one waits for
}

type homePlace uint8

const (
	noHomePlace homePlace = iota
	personHomePlace
	refreshHomePlace
)

type homeWaiter struct {
	turn  *HomeTurn
	ready chan struct{}
}

type homeQueue struct {
	mu                   sync.Mutex
	building, refreshing int
	people, refreshes    []*homeWaiter
}

// Jellyfin and Emby build their Home screens from this one line.
var homeTurns homeQueue

// Awaited records that somebody waits for this build. Call left with the
// context they waited in when the wait ends early: they are gone once they
// closed the connection. Somebody whose answer ran into a time limit still sits
// in front of a screen without it, so the build keeps its place.
func (t *HomeTurn) Awaited() (left func(context.Context)) {
	homeTurns.wait(t, 1)
	var once sync.Once
	return func(ctx context.Context) {
		if errors.Is(ctx.Err(), context.Canceled) {
			once.Do(func() { homeTurns.wait(t, -1) })
		}
	}
}

func (q *homeQueue) wait(t *HomeTurn, people int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.waitLocked(t, people)
	q.admitLocked()
}

func (q *homeQueue) waitLocked(t *HomeTurn, people int) {
	before := t.waiting > 0
	t.waiting += people
	after := t.waiting > 0
	if before == after {
		return
	}
	if after && t.place == refreshHomePlace {
		// It is a person's build now, even as one more than their places. It
		// stays one to its end.
		t.place = personHomePlace
		q.refreshing--
		q.building++
	}
	if w := t.queued; w != nil {
		from, to := &q.refreshes, &q.people
		if !after {
			from, to = to, from
		}
		*from = slices.DeleteFunc(*from, func(other *homeWaiter) bool { return other == w })
		*to = append(*to, w)
	}
	change := 1
	if !after {
		change = -1
	}
	for _, other := range t.waitFor {
		q.waitLocked(other, change)
	}
}

// waitsFor makes another build as urgent as this one, now and later.
func (t *HomeTurn) waitsFor(other *HomeTurn) {
	homeTurns.mu.Lock()
	defer homeTurns.mu.Unlock()
	t.waitFor = append(t.waitFor, other)
	if t.waiting > 0 {
		homeTurns.waitLocked(other, 1)
		homeTurns.admitLocked()
	}
}

func (q *homeQueue) admitLocked() {
	for len(q.people) > 0 && q.building < homePeoplePlaces {
		q.building++
		q.people = admitFirst(q.people, personHomePlace)
	}
	for len(q.refreshes) > 0 && q.refreshing < homeRefreshLimit() {
		q.refreshing++
		q.refreshes = admitFirst(q.refreshes, refreshHomePlace)
	}
}

func admitFirst(line []*homeWaiter, place homePlace) []*homeWaiter {
	w := line[0]
	w.turn.place, w.turn.queued = place, nil
	close(w.ready)
	return line[1:]
}

func (q *homeQueue) enter(ctx context.Context, t *HomeTurn) bool {
	w := &homeWaiter{turn: t, ready: make(chan struct{})}
	q.mu.Lock()
	t.queued = w
	if t.waiting > 0 {
		q.people = append(q.people, w)
	} else {
		q.refreshes = append(q.refreshes, w)
	}
	q.admitLocked()
	q.mu.Unlock()
	select {
	case <-w.ready:
		if ctx.Err() == nil {
			return true
		}
	case <-ctx.Done():
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if t.queued == nil { // admitted meanwhile
		q.leaveLocked(t)
		return false
	}
	t.queued = nil
	drop := func(other *homeWaiter) bool { return other == w }
	q.people, q.refreshes = slices.DeleteFunc(q.people, drop), slices.DeleteFunc(q.refreshes, drop)
	return false
}

// leave gives the build's place back. It reports false when the build has none,
// because it handed it over already.
func (q *homeQueue) leave(t *HomeTurn) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.leaveLocked(t)
}

func (q *homeQueue) leaveLocked(t *HomeTurn) bool {
	switch t.place {
	case personHomePlace:
		q.building--
	case refreshHomePlace:
		q.refreshing--
	default:
		return false
	}
	t.place = noHomePlace
	q.admitLocked()
	return true
}
