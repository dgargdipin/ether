package newznab

import (
	"context"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// waitingCtx reports, through waiting, the first time a search flight
// selects on it, that is when it waits for the leader.
type waitingCtx struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *waitingCtx) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

// A search that joins another's indexer request gets the leader's
// releases and its coverage: it stays complete when the leader's request
// was, and counts as incomplete when the leader's request missed part of
// its answer, which the leader keeps too. Its gather is marked as missing
// part of the search either way: only the leader asks about the shared
// answer. A waiter whose leader was cancelled runs the request itself and
// keeps its own coverage and gather.
func TestSearchFlightFollowerSharesCoverage(t *testing.T) {
	for _, tc := range []struct {
		name      string
		leaderErr error
		gap       bool
	}{{"complete", nil, false}, {"gap", nil, true}, {"cancelled", context.Canceled, false}} {
		var g searchFlights
		started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		leaderCtx, leader := core.WithSearchCoverage(t.Context())
		leaderCtx, leaderGather, _ := core.WithSearchGather(leaderCtx)
		go func() {
			defer close(done)
			_, _ = g.run(leaderCtx, "k", nil, func(ctx context.Context) ([]core.Release, error) {
				close(started)
				<-release
				if tc.gap {
					core.NoteSearchIncomplete(ctx)
				}
				return []core.Release{{ID: "leader"}}, tc.leaderErr
			})
		}()
		<-started
		wc := &waitingCtx{Context: t.Context(), waiting: make(chan struct{})}
		followerCtx, follower := core.WithSearchCoverage(wc)
		followerCtx, followerGather, _ := core.WithSearchGather(followerCtx)
		got := make(chan []core.Release, 1)
		go func() {
			out, _ := g.run(followerCtx, "k", nil, func(context.Context) ([]core.Release, error) {
				return []core.Release{{ID: "own"}}, nil
			})
			got <- out
		}()
		<-wc.waiting
		close(release)
		<-done
		out := <-got
		if leader.Incomplete() != tc.gap || leaderGather.Incomplete() {
			t.Fatalf("%s: leader incomplete %v, gather incomplete %v; want %v, false", tc.name, leader.Incomplete(), leaderGather.Incomplete(), tc.gap)
		}
		switch {
		case tc.leaderErr == nil && (len(out) != 1 || out[0].ID != "leader" || follower.Incomplete() != tc.gap || !followerGather.Incomplete()):
			t.Fatalf("%s: follower got %v, incomplete %v, gather incomplete %v; want the shared releases, incomplete %v, gather incomplete", tc.name, out, follower.Incomplete(), followerGather.Incomplete(), tc.gap)
		case tc.leaderErr != nil && (len(out) != 1 || out[0].ID != "own" || follower.Incomplete() || followerGather.Incomplete()):
			t.Fatalf("%s: after a cancelled leader the waiter got %v, incomplete %v, gather incomplete %v; want its own releases, both complete", tc.name, out, follower.Incomplete(), followerGather.Incomplete())
		}
	}
}
