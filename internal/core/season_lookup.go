package core

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
)

// SeasonLookup is one console season search ("Pin a release for every
// episode"). A source that can answer a whole season in one lookup (a source
// plugin's ether.contributes.source.season) is asked once inside it: its pack
// lookup and every episode row share that answer instead of each asking the
// source. Searches without one (Play, background work) ask per episode.
type SeasonLookup struct {
	id      uint64
	mu      sync.Mutex
	answers map[string]*seasonAnswer
	derived map[string]bool
	turns   map[string]chan struct{}
}

type seasonAnswer struct {
	done      chan struct{}
	value     any
	err       error
	abandoned bool // the caller that fetched it left before it was answered
}

type seasonLookupKey struct{}

var seasonLookupIDs atomic.Uint64

// WithSeasonLookup returns ctx carrying a new season lookup.
func WithSeasonLookup(ctx context.Context) context.Context {
	return context.WithValue(ctx, seasonLookupKey{}, &SeasonLookup{id: seasonLookupIDs.Add(1)})
}

// SeasonLookupFrom returns ctx's season lookup, or nil.
func SeasonLookupFrom(ctx context.Context) *SeasonLookup {
	l, _ := ctx.Value(seasonLookupKey{}).(*SeasonLookup)
	return l
}

// ID tells this season lookup from any other running at the same time.
func (l *SeasonLookup) ID() string {
	return strconv.FormatUint(l.id, 10)
}

// Answer returns key's answer, running fetch for the first caller only;
// later callers wait for it. A failed or timed-out fetch is the answer for
// everyone. Only when the first caller itself went away before the answer
// came is it fetched again, by the next caller still waiting.
func (l *SeasonLookup) Answer(ctx context.Context, key string, fetch func() (any, error)) (any, error) {
	for ctx.Err() == nil {
		l.mu.Lock()
		a := l.answers[key]
		if a == nil {
			a = &seasonAnswer{done: make(chan struct{})}
			if l.answers == nil {
				l.answers = map[string]*seasonAnswer{}
			}
			l.answers[key] = a
			l.mu.Unlock()
			a.value, a.err = fetch()
			l.mu.Lock()
			if a.err != nil && ctx.Err() != nil {
				a.abandoned = true
				delete(l.answers, key)
			}
			l.mu.Unlock()
			close(a.done)
			return a.value, a.err
		}
		l.mu.Unlock()
		select {
		case <-a.done:
			if a.abandoned {
				continue
			}
			return a.value, a.err
		case <-ctx.Done():
		}
	}
	return nil, ctx.Err()
}

// Turn waits until no other request of source inside this lookup runs and
// returns the function that ends this one's turn. A source's requests in one
// lookup run one after another, so each meets the source's pause check only
// after the one before it settled.
func (l *SeasonLookup) Turn(ctx context.Context, source string) (func(), error) {
	l.mu.Lock()
	if l.turns == nil {
		l.turns = map[string]chan struct{}{}
	}
	turn := l.turns[source]
	if turn == nil {
		turn = make(chan struct{}, 1)
		l.turns[source] = turn
	}
	l.mu.Unlock()
	select {
	case turn <- struct{}{}:
		if err := ctx.Err(); err != nil {
			// The turn and the caller's end were both ready.
			<-turn
			return nil, err
		}
		return func() { <-turn }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// NoteDerived records a release placed on an episode from a season answer
// rather than from that episode's own lookup.
func (l *SeasonLookup) NoteDerived(guid string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.derived == nil {
		l.derived = map[string]bool{}
	}
	l.derived[guid] = true
}

// Derived reports a release NoteDerived recorded. A nil lookup has none.
func (l *SeasonLookup) Derived(guid string) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.derived[guid]
}
