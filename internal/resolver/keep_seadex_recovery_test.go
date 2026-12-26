package resolver

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestKeepSeaDexRecovery(t *testing.T) {
	for _, lane := range []string{"Keep", "Play"} {
		t.Run(lane, func(t *testing.T) {
			clock := &fakeClock{t: time.Unix(1800000000, 0)}
			var calls atomic.Int32
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				status := 200
				if calls.Add(1) == 1 {
					if !core.KeepWork(r.Context()) {
						t.Error("first request lost Keep context")
					}
					status = 503
				} else if core.KeepWork(r.Context()) != (lane == "Keep") {
					t.Error("wrong recovery queue")
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"items":[{"alID":1,"trs":["one"],"expand":{"trs":[{"id":"one","releaseGroup":"Best","isBest":true}]}}]}`))}, nil
			})}
			s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{Now: clock.now, AnimeIDs: testAnimeMap(t, nil), SeaDexClient: client})
			defer s.Close()
			req := searchRequestFor(testAnimeEpisode())
			keep := core.WithKeptBackground(t.Context())
			if id, _, ok, err := s.animeIDs.Lookup(keep, req, animemap.AniList); err != nil || !ok || id != 1 {
				t.Fatal(id, ok, err)
			}
			pass := func(play bool) *seaDexEntry {
				t.Helper()
				ctx := keep
				if play {
					ctx = core.WithExplicitPlay(t.Context())
				}
				s.enqueueSeaDexJob(!play, seaDexJob{dedupKey: "a:1", alID: 1, reqKey: seaDexLookupKey(req)})
				if err := s.flushSeaDex(ctx); err != nil {
					t.Fatal(err)
				}
				return s.cachedSeaDexEntry(ctx, 1, clock.now())
			}
			if entry := pass(false); entry != nil || calls.Load() == 0 {
				t.Fatal("expected failed refresh", entry)
			}
			before := calls.Load()
			if entry := pass(false); entry != nil || calls.Load() != before {
				t.Fatal("early retry", entry)
			}
			if lane == "Keep" {
				clock.add(seaDexFailureBackoff)
			}
			entry := pass(lane == "Play")
			if entry == nil {
				t.Fatal("missing recovered best group", entry)
			}
			if _, ok := entry.bestGroups["best"]; !ok {
				t.Fatal("unexpected ranking", entry)
			}
			before = calls.Load()
			ctx, cov := core.WithSearchCoverage(keep)
			got := s.seaDexForRank(ctx, req, false)
			if lane == "Play" {
				if got != nil || !cov.MissingEvidence() {
					t.Fatal("unconfirmed playback result reused")
				}
			} else if got != entry || cov.MissingEvidence() {
				t.Fatal("lost recovered rank", got)
			}
			if err := s.flushSeaDex(keep); err != nil || calls.Load() != before {
				t.Fatal("repeated a completed request", err)
			}
		})
	}
}

func TestSeaDexPlaybackGates(t *testing.T) {
	ctx := t.Context()
	detail := core.WithIndexerPurpose(ctx, core.IndexerPurposeDetail)
	for _, tc := range []struct {
		name  string
		ctx   context.Context
		allow bool
	}{
		{"detail", detail, false},
		{"play", core.WithExplicitPlay(detail), true},
		{"version menu", context.WithValue(core.WithExplicitPlay(ctx), versionMenuKey{}, true), false},
		{"feed", core.WithIndexerPurpose(ctx, core.IndexerPurposeFeed), false},
		{"warmup", core.WithIndexerPurpose(ctx, core.IndexerPurposeWarmup), false},
		{"availability", core.WithIndexerPurpose(ctx, core.IndexerPurposeAvailability), false},
	} {
		if got := seaDexFetchAllowed(tc.ctx, core.ResolveRequest{}); got != tc.allow {
			t.Errorf("%s allowed = %v", tc.name, got)
		}
	}
}
