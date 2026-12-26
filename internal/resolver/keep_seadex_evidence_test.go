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
	"github.com/braedonsaunders/ether/internal/store"
)

type partialAnimeMap struct {
	available atomic.Bool
	attempts  atomic.Int32
	checked   atomic.Bool
}

// Like the real map, a Keep generation exists only after a Keep lookup
// has checked the map.
func (m *partialAnimeMap) LookupWithGeneration(ctx context.Context, req core.SearchRequest, db string) (int64, int, uint64, bool, error) {
	id, ep, ok, err := m.Lookup(ctx, req, db)
	if err == nil && core.KeepWork(ctx) {
		m.checked.Store(true)
	}
	return id, ep, m.KeepGeneration(), ok, err
}

func (m *partialAnimeMap) KeepGeneration() uint64 {
	if m.checked.Load() {
		return 1
	}
	return 0
}

func (m *partialAnimeMap) Lookup(ctx context.Context, _ core.SearchRequest, _ string) (int64, int, bool, error) {
	if core.KeepWork(ctx) {
		m.attempts.Add(1)
		if !m.available.Load() {
			return 0, 0, false, animemap.ErrUnavailable
		}
	}
	return 0, 0, false, nil
}
func (*partialAnimeMap) LookupCached(core.SearchRequest, string) (int64, int, bool) {
	return 0, 0, false
}

func TestKeepSeaDexUnmappedKey(t *testing.T) {
	for _, first := range []string{"Play", "Keep", "disk"} {
		t.Run(first, func(t *testing.T) {
			clock := &fakeClock{t: time.Unix(1800000000, 0)}
			mapping := &partialAnimeMap{}
			s := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{Now: clock.now, AnimeIDs: mapping})
			defer s.Close()
			req := searchRequestFor(testAnimeEpisode())
			keep := func(gap bool) {
				t.Helper()
				ctx, cov := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
				if got := s.seaDexForRank(ctx, req, false); got != nil {
					t.Fatal(got)
				}
				if err := s.flushSeaDex(ctx); err != nil || cov.MissingEvidence() != gap {
					t.Fatalf("gap=%t want %t err=%v", cov.MissingEvidence(), gap, err)
				}
			}
			if first == "Keep" {
				keep(true)
			}
			play := core.WithExplicitPlay(t.Context())
			if got := s.seaDexForRank(play, req, true); got != nil {
				t.Fatal(got)
			}
			if err := s.flushSeaDex(play); err != nil {
				t.Fatal(err)
			}
			if first == "disk" {
				s.mu.Lock()
				clear(s.seaDexKeys)
				s.mu.Unlock()
			}
			before := mapping.attempts.Load()
			mapping.available.Store(true)
			keep(true)
			if mapping.attempts.Load() == before {
				t.Fatal("Keep did not check the map")
			}
			before = mapping.attempts.Load()
			keep(false)
			if mapping.attempts.Load() != before {
				t.Fatal("repeated a proven miss")
			}
		})
	}
}

func TestKeepSeaDexExpansion(t *testing.T) {
	for _, suffix := range []string{"", `,"expand":{}`, `,"expand":{"trs":null}`, `,"trs":["x"],"expand":{"trs":[]}`} {
		t.Run(suffix, func(t *testing.T) {
			clock := &fakeClock{t: time.Unix(1800000000, 0)}
			var recovered atomic.Bool
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				body := `{"items":[{"alID":1` + suffix + `}]}`
				if recovered.Load() {
					body = `{"items":[{"alID":1,"expand":{"trs":[]}}]}`
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			db := store.OpenTest(t)
			s := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{Now: clock.now, AnimeIDs: testAnimeMap(t, nil), SeaDexClient: client})
			defer s.Close()
			if id, _, ok, err := s.animeIDs.Lookup(core.WithKeptBackground(t.Context()), searchRequestFor(testAnimeEpisode()), animemap.AniList); err != nil || !ok || id != 1 {
				t.Fatal("map", id, ok, err)
			}
			s.runSeaDexJob(true, seaDexJob{alID: 1})
			if entry := s.cachedSeaDexEntry(t.Context(), 1, clock.now()); entry != nil {
				t.Fatal("published incomplete expansion", entry)
			}
			ctx, cov := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
			if entry := s.seaDexForRank(ctx, searchRequestFor(testAnimeEpisode()), false); entry != nil || !cov.MissingEvidence() {
				t.Fatal("missing gap", entry)
			}
			if err := s.flushSeaDex(ctx); err != nil {
				t.Fatal(err)
			}
			recovered.Store(true)
			clock.add(seaDexFailureBackoff)
			s.runSeaDexJob(true, seaDexJob{alID: 1})
			if entry := s.cachedSeaDexEntry(t.Context(), 1, clock.now()); entry == nil || !entry.empty() {
				t.Fatal("lost complete empty answer", entry)
			}
		})
	}
}

func TestSeaDexPageCountCompatibility(t *testing.T) {
	for _, pages := range []string{`"1"`, `1`, `"unknown"`, `2`} {
		t.Run(pages, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				body := `{"totalPages":` + pages + `,"items":[{"alID":1,"expand":{"trs":[{"releaseGroup":"Best","isBest":true}]}}]}`
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{AnimeIDs: testAnimeMap(t, nil), SeaDexClient: client})
			defer s.Close()
			s.runSeaDexJob(false, seaDexJob{alID: 1})
			if entry := s.seaDexMem[1]; entry == nil || entry.empty() || len(s.seaDexFail) != 0 {
				t.Fatal("Play rejected an otherwise usable response", entry)
			}
		})
	}
}
