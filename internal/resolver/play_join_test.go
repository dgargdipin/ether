package resolver

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/core"
)

// detailSlowIndexer answers a viewer's Play at once and holds a detail
// page's cache lookup until release.
type detailSlowIndexer struct {
	release  chan struct{}
	started  chan struct{}
	searches atomic.Int32
	results  []core.Release
}

func (i *detailSlowIndexer) Name() string { return "detail-slow" }
func (i *detailSlowIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	i.searches.Add(1)
	if core.IndexerPurpose(ctx) == core.IndexerPurposeDetail {
		close(i.started)
		select {
		case <-i.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return append([]core.Release(nil), i.results...), nil
}
func (i *detailSlowIndexer) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	return []byte("nzb:" + r.ID), nil
}

// Play takes its own search lane while a detail refill still reads cached releases.
func TestPlayDoesNotWaitOnDetailCacheRefill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		idx := &detailSlowIndexer{release: make(chan struct{}), started: make(chan struct{}), results: variantReleases()}
		s := New(idx, nil, nil, testCfg(), Options{})
		defer s.Close()
		title := matrixTitle()
		done := s.RefillSearchCache(title)
		<-idx.started
		ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
		got := make(chan int, 1)
		go func() {
			results, _, err := s.searchCached(ctx, searchRequestFor(title), false)
			if err != nil {
				t.Errorf("play search: %v", err)
			}
			got <- len(results)
		}()
		synctest.Wait()
		select {
		case n := <-got:
			if n != len(variantReleases()) {
				t.Fatalf("Play got %d releases", n)
			}
		default:
			t.Fatal("Play waited on the detail search")
		}
		close(idx.release)
		<-done
	})
}
