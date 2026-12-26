package resolver

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// partialIndexer answers, but says another indexer is missing.
type partialIndexer struct {
	*fakeIndexer
	live atomic.Int64
}

func (p *partialIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	if !core.CachedIndexerSearch(ctx) {
		p.live.Add(1)
	}
	core.NoteSearchIncomplete(ctx)
	return p.fakeIndexer.Search(ctx, req)
}

func TestProbeRecheckStartsNoSearch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		probe bool
		want  int64 // live searches the second request causes
	}{
		{"probe recheck", true, 0},
		{"ordinary recheck", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ix := &partialIndexer{fakeIndexer: &fakeIndexer{releases: []core.Release{rel("hd", "The.Signal.1999.1080p.BluRay.x264-AAA", 9000)}}}
				svc := New(ix, fakeHealth{}, nil, testCfg(), Options{})
				defer svc.Close()
				play := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
				req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
				res, err := svc.Resolve(core.WithPlaybackProbe(play), req)
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Second)
				before := ix.live.Load()
				prepared := *res
				prepared.HealthVerified = false
				recheck := svc.RecheckPreparedAuto
				if tc.probe {
					recheck = svc.RecheckPlayProbeAuto
				}
				if res, err = recheck(core.WithExplicitPlay(play), req, &prepared); err != nil || res.Release.ID != "hd" {
					t.Fatalf("res=%+v err=%v", res, err)
				}
				time.Sleep(time.Minute) // a refill runs in the background
				if got := ix.live.Load() - before; got != tc.want {
					t.Fatalf("the recheck caused %d live searches, want %d", got, tc.want)
				}
			})
		})
	}
}
