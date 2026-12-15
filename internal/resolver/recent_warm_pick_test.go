package resolver

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type toggleHealth struct{ fail atomic.Bool }

func (h *toggleHealth) Check(context.Context, []byte) (bool, error) {
	return !h.fail.Load(), nil
}

type countingRescueIndexer struct {
	*fakeIndexer
	rescues atomic.Int64
}

func (r *countingRescueIndexer) SearchRescue(context.Context, core.SearchRequest) ([]core.Release, error) {
	r.rescues.Add(1)
	return nil, nil
}

func TestDecisionReusesJustChosenForegroundPlay(t *testing.T) {
	idx := &countingRescueIndexer{fakeIndexer: &fakeIndexer{releases: continuationReleases(1)}}
	health := &toggleHealth{}
	cfg := testCfg()
	cfg.Resolver.OptimisticStart = false
	s := New(idx, health, nil, cfg, Options{})
	defer s.Close()

	req := core.ResolveRequest{Title: matrixTitle(), User: &core.User{ID: 1}, Client: appleTVCaps()}
	req.Client.ClientID = "screen"
	play := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	first, err := s.Resolve(play, req)
	if err != nil || first == nil || !first.HealthVerified {
		t.Fatalf("first play = %+v, %v, want verified source", first, err)
	}

	// Model the decision request arriving after the first play's health cache
	// is no longer sufficient. The exact verified result should still bridge
	// the playQueues -> decision handoff without entering rescue.
	s.mu.Lock()
	clear(s.verified)
	s.mu.Unlock()
	health.fail.Store(true)
	second, err := s.Resolve(play, req)
	if err != nil || second == nil || second.Release.ID != first.Release.ID || !second.HealthVerified {
		t.Fatalf("decision = %+v, %v, want just-chosen %q", second, err, first.Release.ID)
	}
	if got := idx.rescues.Load(); got != 0 {
		t.Fatalf("decision ran %d rescue searches after a verified foreground pick", got)
	}
}

func TestPlayReusesEligibleRecentWarmPick(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Service, *fakeClock, *core.ResolveRequest) error
	}{
		{name: "same viewer and client"},
		{name: "different viewer", change: func(_ *Service, _ *fakeClock, req *core.ResolveRequest) error {
			req.User = &core.User{ID: 2}
			return nil
		}},
		{name: "different client", change: func(_ *Service, _ *fakeClock, req *core.ResolveRequest) error {
			req.Client.ClientID = "other"
			return nil
		}},
		{name: "expired", change: func(_ *Service, clock *fakeClock, _ *core.ResolveRequest) error {
			clock.add(time.Minute)
			return nil
		}},
		{name: "recently failed", change: func(s *Service, _ *fakeClock, _ *core.ResolveRequest) error {
			s.noteFailedHealth("source00")
			return nil
		}},
		{name: "blocked", change: func(s *Service, _ *fakeClock, _ *core.ResolveRequest) error {
			return s.MarkBad(context.Background(), "source00", "bad source")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &fakeClock{t: time.Now()}
			idx := fetchFailIndexer{fakeIndexer: &fakeIndexer{releases: continuationReleases(1)}}
			cfg := testCfg()
			cfg.Resolver.OptimisticStart = false
			s := New(&idx, fakeHealth{}, nil, cfg, Options{Now: clock.now})
			defer s.Close()
			req := core.ResolveRequest{Title: matrixTitle(), User: &core.User{ID: 1}, Client: webCaps()}
			req.Client.ClientID = "screen"
			warm, _ := core.WithSpeculative(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeWarmup))
			res, err := s.Resolve(warm, req)
			if err != nil || res == nil || !res.HealthVerified {
				t.Fatalf("warm-up = %+v, %v, want verified source", res, err)
			}
			idx.fail = map[string]error{"source00": core.ErrSourceUnavailable}
			if tc.change != nil {
				if err := tc.change(s, clock, &req); err != nil {
					t.Fatal(err)
				}
			}
			play := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			res, err = s.Resolve(play, req)
			if tc.change == nil {
				if err != nil || res == nil || res.Release.ID != "source00" || !res.HealthVerified {
					t.Fatalf("play = %+v, %v, want verified warm source", res, err)
				}
				// Successful startup requests refresh the short handoff. Plex may
				// issue more than one decision/start request for the same play.
				res, err = s.Resolve(play, req)
				if err != nil || res == nil || res.Release.ID != "source00" || !res.HealthVerified {
					t.Fatalf("repeated play = %+v, %v, want refreshed verified source", res, err)
				}
				return
			}
			if res != nil || err == nil {
				t.Fatalf("play = %+v, %v, want ineligible request not to reuse the pick", res, err)
			}
		})
	}
}

func TestPlayCarriesWarmTimeoutPastValidationCap(t *testing.T) {
	releases := continuationReleases(maxHealthAttempts + 2)
	failures := make(map[string]error)
	for i := range releases {
		releases[i].Name = fmt.Sprintf("The.Signal.1999.1080p.WEB-DL.H264.AAC-G%02d", i)
		releases[i].Size += int64(i) * 100
		failures[releases[i].ID] = core.ErrArticleMissing
	}
	warmSource := releases[len(releases)-1]
	failures[warmSource.ID] = context.DeadlineExceeded
	idx := &fakeIndexer{releases: []core.Release{warmSource}}
	cfg := testCfg()
	cfg.Resolver.OptimisticStart = false
	cfg.Resolver.HealthRace = 1
	s := New(idx, timeoutHealth(failures), nil, cfg, Options{})
	defer s.Close()
	req := core.ResolveRequest{Title: matrixTitle(), User: &core.User{ID: 1}, Client: webCaps()}
	req.Client.ClientID = "screen"
	warm, _ := core.WithSpeculative(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeWarmup))
	res, err := s.Resolve(warm, req)
	if err != nil || res == nil || res.HealthVerified || res.Release.ID != warmSource.ID {
		t.Fatalf("warm-up = %+v, %v, want timeout-only source", res, err)
	}

	// Discovery changed between the two requests. Keep the last-ranked
	// source in the result set beyond the foreground health budget.
	s.mu.Lock()
	clear(s.searchCache)
	s.mu.Unlock()
	idx.mu.Lock()
	idx.releases = releases
	idx.mu.Unlock()
	play := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	res, err = s.Resolve(play, req)
	if err != nil || res == nil || res.HealthVerified || res.Release.ID != warmSource.ID {
		t.Fatalf("play = %+v, %v, want timeout-only warm source", res, err)
	}
	for _, c := range s.Traces()[0].Candidates {
		if c.ReleaseID == warmSource.ID && c.Attempted {
			t.Fatal("Play validated the warm source within the cap, so the carry was not exercised")
		}
	}
	if s.recentlyVerified(play, warmSource.ID) {
		t.Fatal("timeout-only warm source became verified")
	}
}

func TestPlayWarmPickRespectsCurrentRank(t *testing.T) {
	for _, tc := range []struct {
		name   string
		height int
		score  float64
		warm   bool
	}{
		{"higher quality lead", 2160, 100, false},
		{"higher score lead", 1080, 100, false},
		{"equivalent lead", 1080, 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
			defer s.Close()
			key := warmPickKey{viewer: 1, client: "screen", title: matrixTitle().Key}
			lead := core.Release{ID: "lead", Protocol: core.ProtocolUsenet, Score: tc.score, Info: core.ReleaseInfo{Height: tc.height}}
			warm := core.Release{ID: "warm", Protocol: core.ProtocolUsenet, Score: 10, Info: core.ReleaseInfo{Height: 1080}}
			s.rememberWarmPick(key, &core.Resolution{Release: warm, NZB: []byte("warm NZB"), HealthVerified: true}, false, false)
			ranked := []candidate{
				{rel: lead, keys: rankKeys{height: tc.height}, trace: 0},
				{rel: warm, keys: rankKeys{height: 1080}, trace: 1},
			}
			tr := Trace{Candidates: make([]CandidateTrace, len(ranked))}
			pool := &unverifiedPool{}
			res := s.reuseWarmPick(t.Context(), key, ranked, pool, &tr, "")
			if tc.warm {
				if res == nil || res.Release.ID != warm.ID || !res.HealthVerified {
					t.Fatalf("reuse = %+v, want verified warm pick", res)
				}
				return
			}
			if res != nil {
				t.Fatalf("reuse = %+v, want current lead to get its normal validation", res)
			}
			winner, _, err := s.validateRanked(t.Context(), ranked, &tr)
			if err != nil || winner != 0 {
				t.Fatalf("validation = %d, %v, want current lead", winner, err)
			}
			res = s.lastResort(t.Context(), pool, key.title, ranked, &tr)
			if res == nil || res.Release.ID != warm.ID {
				t.Fatalf("last resort = %+v, want warm pick", res)
			}
		})
	}
}
