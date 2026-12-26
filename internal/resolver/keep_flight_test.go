package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// gatedIndexer holds every search until the test opens the gate, and
// reports each search as it starts.
type gatedIndexer struct {
	*fakeIndexer
	entered chan core.SearchRequest
	gate    chan struct{}
}

func (g *gatedIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	g.entered <- req
	select {
	case <-g.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return g.fakeIndexer.Search(ctx, req)
}

// A Play of a title a Keep press is resolving does not join the keep's
// flight: the keep yields to anyone playing, so a Play must never wait
// behind it, and a keep must not ride on a Play's priority.
func TestKeepResolveDoesNotShareAPlaysFlight(t *testing.T) {
	for _, mark := range []func(context.Context) context.Context{core.WithKeepAdd, core.WithKeptBackground} {
		idx := &gatedIndexer{fakeIndexer: &fakeIndexer{releases: movieReleases()}, entered: make(chan core.SearchRequest, 4), gate: make(chan struct{})}
		svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
		t.Cleanup(func() { _ = svc.Close() })
		guard, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		keep := mark(core.WithIndexerPurpose(guard, core.IndexerPurposeConsole))
		play := core.WithExplicitPlay(core.WithIndexerPurpose(guard, core.IndexerPurposePlayback))
		req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}

		done := make(chan error, 2)
		go func() { _, err := svc.Resolve(keep, req); done <- err }()
		select {
		case <-idx.entered:
		case <-guard.Done():
			t.Fatal("the keep never searched")
		}
		go func() { _, err := svc.Resolve(play, req); done <- err }()
		select {
		case <-idx.entered:
			// The Play started its own work while the keep's is still held.
		case <-guard.Done():
			t.Fatal("the Play joined the keep's flight instead of starting its own")
		}
		close(idx.gate)
		for range 2 {
			if err := <-done; err != nil {
				t.Fatalf("resolve: %v", err)
			}
		}
	}
}
