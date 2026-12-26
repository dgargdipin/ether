package resolver

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The anime map places only aired-order episodes, so SeaDex can never answer
// for an episode in DVD or absolute order. For Keep that is not a gap: the
// title ranks without SeaDex, as playback does, and no fetch is made. Aired
// order is still looked up, and a cold map is a gap that closes.
func TestKeepSeaDexEpisodeOrder(t *testing.T) {
	for _, kind := range []string{core.OrderAired, core.OrderDVD, core.OrderAbsolute} {
		t.Run(kind, func(t *testing.T) {
			clock := &fakeClock{t: time.Unix(1800000000, 0)}
			calls := 0
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"totalPages":1,"items":[{"alID":1,"trs":[]}]}`))}, nil
			})}
			m := testAnimeMap(t, nil)
			s := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{Now: clock.now, AnimeIDs: m, SeaDexClient: client})
			defer s.Close()
			req := searchRequestFor(testAnimeEpisode())
			if id, _, ok, err := m.Lookup(t.Context(), req, animemap.AniList); err != nil || !ok || id != 1 {
				t.Fatal("map", id, ok, err)
			}
			req.EpisodeOrder = core.EpisodeOrder{Source: core.MetadataTVDB, Kind: kind}
			gaps := 0
			for range 4 {
				ctx, cov := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
				s.seaDexForRank(ctx, req, false)
				if err := s.flushSeaDex(ctx); err != nil {
					t.Fatal(err)
				}
				if cov.MissingEvidence() {
					gaps++
				}
				clock.t = clock.t.Add(2 * time.Hour)
			}
			if kind == core.OrderAired {
				if gaps == 0 || gaps == 4 {
					t.Fatalf("aired: %d gaps in 4 passes, want a gap that closes", gaps)
				}
				return
			}
			if gaps != 0 || calls != 0 {
				t.Fatalf("%s: %d gaps, %d fetches", kind, gaps, calls)
			}
		})
	}
}
