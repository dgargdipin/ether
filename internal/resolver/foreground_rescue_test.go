package resolver

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/core"
)

type deadlineRescueIndexer struct {
	fakeIndexer
	partial []core.Release
	stopped error
}

func (i *deadlineRescueIndexer) SearchRescue(ctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
	// One query has answered before another is canceled.
	<-ctx.Done()
	i.stopped = ctx.Err()
	return i.partial, i.stopped
}

func TestForegroundRescueRetainsCompletedResults(t *testing.T) {
	for _, haveResult := range []bool{true, false} {
		name := "no completed candidate"
		if haveResult {
			name = "completed candidate"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				idx := &deadlineRescueIndexer{}
				if haveResult {
					idx.partial = continuationReleases(1)
				}
				cfg := testCfg()
				cfg.Resolver.OptimisticStart = false
				s := New(idx, fakeHealth{}, nil, cfg, Options{})
				defer s.Close()
				ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
				res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
				if haveResult {
					if err != nil || res == nil || res.Release.ID != idx.partial[0].ID || !res.HealthVerified {
						t.Fatalf("completed candidate was lost: %v, %v", res, err)
					}
				} else if res != nil || !errors.Is(err, core.ErrNotAvailable) {
					t.Fatalf("empty rescue returned %v, %v", res, err)
				}
				if !errors.Is(idx.stopped, context.DeadlineExceeded) {
					t.Fatalf("rescue stopped with %v, want deadline", idx.stopped)
				}
				tr := s.Traces()[0]
				if tr.RescueTrigger != "no-ranked-candidates" || tr.RescueDuration != playStartDeadline || tr.SearchDuration >= tr.RescueDuration {
					t.Fatalf("unexpected rescue timing and trigger: %s, rescue %s, search %s", tr.RescueTrigger, tr.RescueDuration, tr.SearchDuration)
				}
				if _, ok := s.searchCache[searchCacheKey(searchRequestFor(matrixTitle()))+"|rescue"]; ok {
					t.Fatal("incomplete rescue was cached as a complete answer")
				}
			})
		})
	}
}

func TestForegroundPlayReusesVerifiedOptimisticPick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		idx := &deadlineRescueIndexer{fakeIndexer: fakeIndexer{releases: continuationReleases(1)}}
		cfg := testCfg()
		cfg.Resolver.OptimisticStart = true
		s := New(idx, fakeHealth{}, nil, cfg, Options{})
		defer s.Close()
		ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
		req := core.ResolveRequest{Title: matrixTitle(), User: &core.User{ID: 1}, Client: webCaps()}
		req.Client.ClientID = "screen"
		decision, err := s.Resolve(ctx, req)
		if err != nil || decision == nil || decision.HealthVerified {
			t.Fatalf("expected optimistic decision, got %v, %v", decision, err)
		}
		synctest.Wait()
		for _, prepared := range []bool{false, true} {
			var res *core.Resolution
			if prepared {
				res, err = s.RecheckPreparedAuto(ctx, req, decision)
			} else {
				res, err = s.Resolve(ctx, req)
			}
			if err != nil || res == nil || res.Release.ID != decision.Release.ID || !res.HealthVerified {
				t.Fatalf("verified handoff failed (prepared=%t): %v, %v", prepared, res, err)
			}
			tr := s.Traces()[0]
			if tr.RescueTrigger != "" || tr.SearchDuration != 0 || idx.stopped != nil {
				t.Fatalf("verified handoff ran discovery: %+v", tr.Discovery)
			}
		}
		req.Exclude = []string{decision.Release.ID}
		if res, err := s.RecheckPreparedAuto(ctx, req, decision); res != nil || !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("excluded winner returned %v, %v", res, err)
		}
	})
}
