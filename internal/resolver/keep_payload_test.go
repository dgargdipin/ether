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

// Play stores an answer Keep's own decoder would reject; Keep must recheck it.
func TestKeepRechecksPlayPayload(t *testing.T) {
	for _, body := range []string{
		`{"items":[{"alID":1}]}`,
		`{"totalPages":2,"items":[{"alID":1,"expand":{"trs":[]}}]}`,
	} {
		t.Run(body, func(t *testing.T) {
			clock := &fakeClock{t: time.Unix(1800000000, 0)}
			reply := body
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
			})}
			m := testAnimeMap(t, nil)
			s := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{Now: clock.now, AnimeIDs: m, SeaDexClient: client})
			defer s.Close()
			req := searchRequestFor(testAnimeEpisode())
			if id, _, ok, err := m.Lookup(core.WithKeptBackground(t.Context()), req, animemap.AniList); err != nil || !ok || id != 1 {
				t.Fatal("map", id, ok, err)
			}
			// Control: Keep's own fetch of this body is a gap.
			if _, err := s.fetchSeaDex(core.WithKeptBackground(t.Context()), 1); err == nil {
				t.Fatal("Keep accepted body itself")
			}
			s.runSeaDexJob(false, seaDexJob{alID: 1}) // Play
			ctx, cov := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
			entry := s.seaDexForRank(ctx, req, false)
			if err := s.flushSeaDex(ctx); err != nil {
				t.Fatal(err)
			}
			if entry != nil || !cov.MissingEvidence() {
				t.Fatal("Keep trusted an unconfirmed payload", entry, cov.MissingEvidence())
			}
			clock.add(time.Hour)
			reply = `{"items":[{"alID":1,"expand":{"trs":[]}}]}`
			ctx, cov = core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
			if got := s.seaDexForRank(ctx, req, false); got != nil || !cov.MissingEvidence() {
				t.Fatal("expected recheck")
			}
			if err := s.flushSeaDex(ctx); err != nil {
				t.Fatal(err)
			}
			ctx, cov = core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
			if got := s.seaDexForRank(ctx, req, false); got == nil || !got.empty() || cov.MissingEvidence() {
				t.Fatal("no confirmed result")
			}
		})
	}
}

func TestKeepMappingOrder(t *testing.T) {
	m := testAnimeMap(t, nil)
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{AnimeIDs: m})
	defer s.Close()
	aired := searchRequestFor(testAnimeEpisode())
	dvd := aired
	dvd.EpisodeOrder = core.EpisodeOrder{Source: core.MetadataTVDB, Kind: "dvd"}
	ctx := core.WithKeptBackground(t.Context())
	s.runSeaDexJob(true, seaDexJob{reqKey: seaDexLookupKey(dvd), sreq: dvd})
	if _, known := s.cachedSeaDexAniListID(ctx, seaDexLookupKey(aired), aired, s.now()); known {
		t.Error("DVD lookup without a map answered the aired question")
	}
}

func TestKeepNamesAfterRestart(t *testing.T) {
	m := testAnimeMap(t, nil)
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{AnimeIDs: m, SeaDexClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"items":[]}`))}, nil
	})}})
	defer s.Close()
	title := testAnimeEpisode()
	req := searchRequestFor(title)
	s.runSeaDexJob(false, seaDexJob{alID: 1, reqKey: seaDexLookupKey(req)})
	for _, cold := range []bool{true, false} {
		ctx, cov := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
		if result := s.SearchEvidenceCandidate(ctx, title, nil); result != -1 {
			t.Fatal(result)
		}
		if err := s.flushSeaDex(ctx); err != nil {
			t.Fatal(err)
		}
		_, gen := m.EntriesMemory(req)
		if cov.MissingEvidence() != cold || gen == 0 {
			t.Fatalf("cold %v gap %v generation %d", cold, cov.MissingEvidence(), gen)
		}
	}
}

func TestKeepExplicitEmptyRelation(t *testing.T) {
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{SeaDexClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"items":[{"alID":1,"trs":[]}]}`))}, nil
	})}})
	defer s.Close()
	if _, err := s.fetchSeaDex(core.WithKeptBackground(t.Context()), 1); err != nil {
		t.Fatal(err)
	}
}

func TestKeepSiblingPayload(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"items":[{"alID":2,"trs":["one"],"expand":{"trs":[{"id":"one","infoHash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]}}]}`))}, nil
	})}
	clock := &fakeClock{t: time.Unix(1800000000, 0)}
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{Now: clock.now, SeaDexClient: client})
	defer s.Close()
	s.runSeaDexJob(false, seaDexJob{alID: 2})
	// Keep yields to a Play entry fetched in the same instant. A coarse wall
	// clock (Windows) can return that instant again, so step past it.
	clock.add(time.Second)
	for _, gap := range []bool{true, false} {
		ctx, cov := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
		check := s.animeHashMatcher([]animemap.Entry{{IDs: map[string]int64{animemap.AniList: 2}}}, nil)
		target, foreign := check(ctx, strings.Repeat("a", 40))
		if err := s.flushSeaDex(ctx); err != nil {
			t.Fatal(err)
		}
		if cov.MissingEvidence() != gap || target || foreign == gap {
			t.Fatalf("gap=%t target=%t foreign=%t", cov.MissingEvidence(), target, foreign)
		}
	}
}

func TestKeepSeaDexPeers(t *testing.T) {
	db := store.OpenTest(t)
	clock := &fakeClock{t: time.Unix(1800000000, 0)}
	req := searchRequestFor(testAnimeEpisode())
	body := `{"items":[{"alID":1,"trs":[]}]}`
	calls := 0
	newNode := func() *Service {
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		m := testAnimeMap(t, nil)
		if id, _, ok, err := m.Lookup(core.WithKeptBackground(t.Context()), req, animemap.AniList); err != nil || !ok || id != 1 {
			t.Fatal(id, ok, err)
		}
		s := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{Now: clock.now, AnimeIDs: m, SeaDexClient: client})
		t.Cleanup(func() { s.Close() })
		return s
	}
	a, b := newNode(), newNode()
	rank := func(s *Service, wantGap bool) {
		t.Helper()
		ctx, cov := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
		entry := s.seaDexForRank(ctx, req, false)
		if err := s.flushSeaDex(ctx); err != nil {
			t.Fatal(err)
		}
		if (entry == nil) != wantGap || cov.MissingEvidence() != wantGap {
			t.Errorf("entry %v gap %v want gap %v", entry, cov.MissingEvidence(), wantGap)
		}
	}
	rank(a, true)
	rank(a, false)
	b.applyRemote(t.Context(), []string{"seadex:1"}, false)
	clock.add(time.Minute)
	rank(b, true)
	rank(b, false)
	before := calls
	for _, s := range []*Service{a, b, a, b} {
		clock.add(time.Minute)
		s.applyRemote(t.Context(), []string{"seadex:1"}, false)
		rank(s, false)
	}
	if calls != before {
		t.Errorf("unchanged peer data caused %d refetches", calls-before)
	}
	// A different answer from Play invalidates the original confirmation.
	clock.add(time.Minute)
	payload := seaDexPayload{BestHashes: []string{"0123456789abcdef0123456789abcdef01234567"}}
	updated := buildSeaDexEntry(1, payload, clock.now(), clock.now().Add(b.seaDexTTL))
	if _, ok := b.storeSeaDex(t.Context(), updated, payload, time.Time{}); !ok {
		t.Fatal("write failed")
	}
	a.applyRemote(t.Context(), []string{"seadex:1"}, false)
	if play := a.cachedSeaDexEntry(t.Context(), 1, clock.now()); play == nil || play.empty() {
		t.Fatal("Play did not see changed payload")
	}
	clock.add(time.Minute)
	rank(a, true)
	rank(a, false)
}

// A Keep write that loses to a Play write from the same second adopts the
// stored row only when it is newer than memory. Memory already holding that
// answer stays as it is, with no detail re-rank; a newer peer row is adopted.
func TestKeepSeaDexSameSecond(t *testing.T) {
	for _, tc := range []struct {
		name      string
		peer      string // payload a peer stores during Keep's fetch
		peerAt    time.Duration
		dropMem   bool
		playLate  bool // Play publishes in memory after Keep started, before the peer row
		wantPeer  bool // memory holds the peer's row afterwards
		wantClear bool // detail variants were invalidated
	}{
		{name: "Play earlier in the second"},
		{name: "memory empty", dropMem: true, wantClear: true},
		{name: "newer peer row", peer: `{"bestGroups":["peer"]}`, peerAt: 2 * time.Second, wantPeer: true, wantClear: true},
		{name: "newer peer row after a later local Play", peer: `{"bestGroups":["peer"]}`, peerAt: 2 * time.Second, playLate: true, wantPeer: true, wantClear: true},
		// Whole seconds cannot order these. Memory stays; the peer's own
		// notification evicts it.
		{name: "peer in the same second", peer: `{"bestGroups":["peer"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Unix(1800000000, 100*int64(time.Millisecond))
			clock := &fakeClock{t: start}
			db := store.OpenTest(t)
			var inject func()
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				if f := inject; f != nil {
					inject = nil
					f()
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"totalPages":1,"items":[{"alID":1,"trs":[]}]}`))}, nil
			})}
			s := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{Now: clock.now, AnimeIDs: testAnimeMap(t, nil), SeaDexClient: client})
			defer s.Close()
			if !tc.playLate {
				s.runSeaDexJob(false, seaDexJob{alID: 1}) // Play
			}
			s.mu.Lock()
			play := s.seaDexMem[1]
			if tc.dropMem {
				delete(s.seaDexMem, 1)
			}
			s.mu.Unlock()
			if play == nil && !tc.playLate {
				t.Fatal("Play stored nothing")
			}
			clock.add(200 * time.Millisecond)
			var variant [32]byte
			s.bgMu.Lock()
			if s.detailVariants == nil {
				s.detailVariants = map[[32]byte]*detailVariantSnapshot{}
			}
			s.detailVariants[variant] = &detailVariantSnapshot{}
			s.bgMu.Unlock()
			if tc.peer != "" {
				inject = func() {
					if tc.playLate {
						// Keep started; a local Play fetch publishes before the peer writes.
						s.runSeaDexJob(false, seaDexJob{alID: 1})
					}
					at := start.Add(tc.peerAt)
					if _, err := db.ExecContext(t.Context(), "UPDATE resolver_seadex SET payload=?, fetched_at=?, expires_at=? WHERE anilist_id=?", tc.peer, at.Unix(), at.Add(time.Hour).Unix(), 1); err != nil {
						t.Error(err)
					}
					clock.add(tc.peerAt)
				}
			}
			s.runSeaDexJob(true, seaDexJob{alID: 1}) // Keep
			s.mu.RLock()
			got := s.seaDexMem[1]
			s.mu.RUnlock()
			s.bgMu.Lock()
			_, kept := s.detailVariants[variant]
			s.bgMu.Unlock()
			switch {
			case got == nil:
				t.Fatal("memory empty")
			case tc.wantPeer:
				if _, ok := got.bestGroups["peer"]; !ok {
					t.Fatal("peer row not adopted")
				}
			case tc.dropMem:
				if got.confirmed || !got.fetchedAt.Equal(time.Unix(start.Unix(), 0)) {
					t.Fatal("stored row not adopted", got.fetchedAt, got.confirmed)
				}
			default:
				if got != play {
					t.Fatal("Keep replaced Play's entry with the stored copy", got.fetchedAt, play.fetchedAt)
				}
			}
			if kept == tc.wantClear {
				t.Fatalf("detail variants invalidated %v, want %v", !kept, tc.wantClear)
			}
		})
	}
}
