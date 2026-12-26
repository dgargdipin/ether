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

func relationService(t *testing.T, body *string, calls *int) (*Service, *fakeClock, core.SearchRequest) {
	clock := &fakeClock{t: time.Unix(1800000000, 0)}
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		*calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(*body))}, nil
	})}
	m := testAnimeMap(t, nil)
	s := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{Now: clock.now, AnimeIDs: m, SeaDexClient: client})
	t.Cleanup(func() { s.Close() })
	req := searchRequestFor(testAnimeEpisode())
	if id, _, ok, err := m.Lookup(t.Context(), req, animemap.AniList); err != nil || !ok || id != 1 {
		t.Fatal("map", id, ok, err)
	}
	return s, clock, req
}

func rankAndFlush(t *testing.T, s *Service, req core.SearchRequest) (*seaDexEntry, bool) {
	ctx, cov := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
	e := s.seaDexForRank(ctx, req, false)
	if err := s.flushSeaDex(ctx); err != nil {
		t.Fatal(err)
	}
	return e, cov.MissingEvidence()
}

// An expansion must contain every referenced record exactly once.
func TestKeepRelationIDs(t *testing.T) {
	const hashB = "0123456789abcdef0123456789abcdef01234567"
	for _, tc := range []struct{ name, body string }{
		{"missing relation", `{"items":[{"alID":1,"expand":{"trs":[{"id":"recB"}]}}]}`},
		{"missing id", `{"items":[{"alID":1,"trs":["recB"],"expand":{"trs":[{}]}}]}`},
		{"duplicate relation", `{"items":[{"alID":1,"trs":["recB","recB"],"expand":{"trs":[{"id":"recB"},{"id":"recA"}]}}]}`},
		{"mismatch", `{"totalPages":1,"items":[{"alID":1,"trs":["recA"],"expand":{"trs":[{"id":"recB","infoHash":"` + hashB + `","releaseGroup":"GrpB","isBest":true}]}}]}`},
		{"duplicate", `{"totalPages":1,"items":[{"alID":1,"trs":["recA","recB"],"expand":{"trs":[{"id":"recB","infoHash":"` + hashB + `","isBest":true},{"id":"recB","infoHash":"` + hashB + `","isBest":true}]}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			body := tc.body
			s, clock, req := relationService(t, &body, &calls)
			rankAndFlush(t, s, req)
			if e, gap := rankAndFlush(t, s, req); e != nil || !gap {
				t.Fatal("inconsistent relation accepted", e, gap)
			}
			body = `{"items":[{"alID":1,"trs":["recA","recB"],"expand":{"trs":[{"id":"recB","infoHash":"` + hashB + `","isBest":true},{"id":"recA"}]}}]}`
			clock.add(seaDexFailureBackoff)
			rankAndFlush(t, s, req)
			before := calls
			e, gap := rankAndFlush(t, s, req)
			if gap || e == nil || !e.confirmed || calls != before {
				t.Fatal("did not retain complete relation")
			}
			if _, ok := e.bestHashes[hashB]; !ok {
				t.Fatal("wrong best hash")
			}
		})
	}
}
