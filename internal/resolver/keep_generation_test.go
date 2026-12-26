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

// changingMap is the real animemap with one hook: after the Keep job's Lookup has
// returned (inside the window before saveSeaDexKey reads the generation) it
// runs what concurrent goroutines could do: a Play refresh that publishes a
// new snapshot, then another Keep lookup that marks it checked.
type changingMap struct {
	*animemap.Service
	inject atomic.Pointer[func()]
}

func (m *changingMap) LookupWithGeneration(ctx context.Context, req core.SearchRequest, db string) (int64, int, uint64, bool, error) {
	id, ep, gen, ok, err := m.Service.LookupWithGeneration(ctx, req, db)
	if core.KeepWork(ctx) {
		if f := m.inject.Swap(nil); f != nil {
			(*f)()
		}
	}
	return id, ep, gen, ok, err
}

func (m *changingMap) Lookup(ctx context.Context, req core.SearchRequest, db string) (int64, int, bool, error) {
	id, ep, _, ok, err := m.LookupWithGeneration(ctx, req, db)
	return id, ep, ok, err
}

func TestKeepMappingGeneration(t *testing.T) {
	const v1 = `[{"type":"TV","anilist_id":1,"anidb_id":23,"themoviedb_id":{"tv":30991},"season":{"tmdb":1}},{"type":"MOVIE","anilist_id":5,"themoviedb_id":{"movie":[112233]}}]`
	// v2: the source removed (corrected) the 30991 -> AniList 1 mapping.
	const v2 = `[{"type":"MOVIE","anilist_id":5,"themoviedb_id":{"movie":[112233]}}]`
	var body atomic.Value
	body.Store(v1)
	clock := &fakeClock{t: time.Unix(1800000000, 0)}
	mapClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body.Load().(string)))}, nil
	})}
	m := &changingMap{Service: animemap.New(animemap.Options{URL: "https://map.invalid/f", Client: mapClient, Now: clock.now, TTL: 24 * time.Hour})}
	sdClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"totalPages":1,"items":[{"alID":1,"trs":[]}]}`))}, nil
	})}
	db := store.OpenTest(t)
	s := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{Now: clock.now, AnimeIDs: m, SeaDexClient: sdClient})
	t.Cleanup(func() { s.Close() })
	req := searchRequestFor(testAnimeEpisode())
	movie := core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{TMDB: 112233}}
	play := core.WithExplicitPlay(t.Context())

	// Gen 1 published by Play only (not Keep-checked), so Keep's job must look up.
	if _, _, ok, err := m.Lookup(play, req, animemap.AniList); !ok || err != nil {
		t.Fatal("setup", ok, err)
	}
	clock.add(24*time.Hour - time.Second)

	inject := func() {
		body.Store(v2)
		clock.add(2 * time.Second) // Play's feed is due; its refresh lands now.
		if _, _, _, err := m.Service.Lookup(play, movie, animemap.AniList); err != nil {
			t.Error("play refresh", err)
		}
		other, _ := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
		if _, _, ok, err := m.Service.Lookup(other, movie, animemap.AniList); !ok || err != nil {
			t.Error("second keep lookup", ok, err)
		}
	}
	m.inject.Store(&inject)
	s.runSeaDexJob(true, seaDexJob{reqKey: seaDexLookupKey(req), sreq: req})

	// Play sees the refreshed map miss in memory and after restart.
	for _, restart := range []bool{false, true} {
		reader := s
		if restart {
			reader = New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{Now: clock.now, AnimeIDs: m, SeaDexClient: sdClient})
			defer reader.Close()
		}
		if id, known := reader.cachedSeaDexAniListID(play, seaDexLookupKey(req), req, clock.now()); known || id != 0 {
			t.Errorf("restart=%v: Play got obsolete ID %d, known %v", restart, id, known)
		}
	}
	keep, cov := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
	_, _, curOK, curErr := m.Service.Lookup(keep, req, animemap.AniList)
	id, known := s.cachedSeaDexAniListID(keep, seaDexLookupKey(req), req, clock.now())
	if curOK || curErr != nil || cov.Incomplete() || m.KeepGeneration() == 0 || known && id != 0 {
		t.Fatalf("current lookup %v, %v, cached id %d known %v", curOK, curErr, id, known)
	}
	s.runSeaDexJob(true, seaDexJob{reqKey: seaDexLookupKey(req), sreq: req})
	if id, known := s.cachedSeaDexAniListID(keep, seaDexLookupKey(req), req, clock.now()); !known || id != 0 {
		t.Fatal("current miss was not confirmed", id, known)
	}
}

// checkPauseMap runs inject inside the generation read that follows a Keep
// lookup, which is the moment saveSeaDexKey has checked the map but not yet
// written the key.
type checkPauseMap struct {
	*animemap.Service
	armed  atomic.Bool
	inject atomic.Pointer[func()]
}

func (m *checkPauseMap) LookupWithGeneration(ctx context.Context, req core.SearchRequest, db string) (int64, int, uint64, bool, error) {
	id, ep, gen, ok, err := m.Service.LookupWithGeneration(ctx, req, db)
	m.armed.Store(core.KeepWork(ctx))
	return id, ep, gen, ok, err
}

func (m *checkPauseMap) Lookup(ctx context.Context, req core.SearchRequest, db string) (int64, int, bool, error) {
	id, ep, _, ok, err := m.LookupWithGeneration(ctx, req, db)
	return id, ep, ok, err
}

func (m *checkPauseMap) KeepGeneration() uint64 {
	g := m.Service.KeepGeneration()
	if m.armed.Swap(false) {
		if f := m.inject.Swap(nil); f != nil {
			(*f)()
		}
	}
	return g
}

func TestKeepKeyWriteAfterPlayRefreshMiss(t *testing.T) {
	const v1 = `[{"type":"TV","anilist_id":1,"anidb_id":23,"themoviedb_id":{"tv":30991},"season":{"tmdb":1}}]`
	// v2: the source removed (corrected) the 30991 -> AniList 1 mapping.
	const v2 = `[{"type":"MOVIE","anilist_id":5,"themoviedb_id":{"movie":[112233]}}]`
	var body atomic.Value
	body.Store(v1)
	clock := &fakeClock{t: time.Unix(1800000000, 0)}
	mapClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body.Load().(string)))}, nil
	})}
	m := &checkPauseMap{Service: animemap.New(animemap.Options{URL: "https://map.invalid/f", Client: mapClient, Now: clock.now, TTL: 24 * time.Hour})}
	sdClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"totalPages":1,"items":[{"alID":1,"trs":[]}]}`))}, nil
	})}
	db := store.OpenTest(t)
	s := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{Now: clock.now, AnimeIDs: m, SeaDexClient: sdClient})
	t.Cleanup(func() { s.Close() })
	req := searchRequestFor(testAnimeEpisode())
	key := seaDexLookupKey(req)
	play := core.WithExplicitPlay(t.Context())

	// Keep has checked the current map, so the job starts with a nonzero generation.
	keep, cov := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
	if id, _, ok, err := m.Service.Lookup(keep, req, animemap.AniList); id != 1 || !ok || err != nil || cov.Incomplete() || m.Service.KeepGeneration() == 0 {
		t.Fatal("setup", id, ok, err, cov.Incomplete())
	}
	m.armed.Store(false)
	clock.add(24*time.Hour - time.Second)

	// Keep passed the check; Play's feed refresh drops the mapping and Play
	// saves the miss before Keep writes.
	inject := func() {
		body.Store(v2)
		clock.add(2 * time.Second)
		s.runSeaDexJob(false, seaDexJob{reqKey: key, sreq: req})
		if id, known := s.cachedSeaDexAniListID(play, key, req, clock.now()); !known || id != 0 {
			t.Error("Play did not save the refreshed miss", id, known)
		}
	}
	m.inject.Store(&inject)
	s.runSeaDexJob(true, seaDexJob{reqKey: key, sreq: req})
	if m.inject.Load() != nil {
		t.Fatal("Keep never reached the key write")
	}

	for _, restart := range []bool{false, true} {
		reader := s
		if restart {
			reader = New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{Now: clock.now, AnimeIDs: m, SeaDexClient: sdClient})
			defer reader.Close()
		}
		if id, known := reader.cachedSeaDexAniListID(play, key, req, clock.now()); !known || id != 0 {
			t.Errorf("restart=%v: Play got ID %d, known %v; want the refreshed miss", restart, id, known)
		}
	}
}

// The lock orders the in-memory writes; the database write follows the
// unlock, so a Play save stamped at or after Keep's time must win there too.
func TestKeepKeyWriteYieldsToLaterPlaySave(t *testing.T) {
	const v = `[{"type":"MOVIE","anilist_id":5,"themoviedb_id":{"movie":[112233]}}]`
	clock := &fakeClock{t: time.Unix(1800000000, 0)}
	mapClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(v))}, nil
	})}
	m := animemap.New(animemap.Options{URL: "https://map.invalid/f", Client: mapClient, Now: clock.now, TTL: 24 * time.Hour})
	keep, cov := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
	movie := core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{TMDB: 112233}}
	if _, _, ok, err := m.Lookup(keep, movie, animemap.AniList); !ok || err != nil || cov.Incomplete() || m.KeepGeneration() == 0 {
		t.Fatal("setup", ok, err, cov.Incomplete())
	}
	req := searchRequestFor(testAnimeEpisode())
	key := seaDexLookupKey(req)
	play := core.WithExplicitPlay(t.Context())
	for _, tc := range []struct {
		name string
		keep time.Duration // Keep's stamp relative to Play's
	}{{"same second", 0}, {"earlier", -time.Second}} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			s := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{Now: clock.now, AnimeIDs: m})
			defer s.Close()
			job := seaDexJob{reqKey: key, sreq: req}
			s.saveSeaDexKey(play, job, 0, clock.now())
			job.generation = m.KeepGeneration()
			s.saveSeaDexKey(keep, job, 1, clock.now().Add(tc.keep))

			reader := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{Now: clock.now, AnimeIDs: m})
			defer reader.Close()
			if id, known := reader.cachedSeaDexAniListID(play, key, req, clock.now()); !known || id != 0 {
				t.Errorf("after restart Play got ID %d, known %v; want its own miss", id, known)
			}
		})
	}
}

// The first Keep job after a cold start, a Play load or expiry checks the
// map inside its own lookup. It must save the key from that same snapshot,
// misses included, so the next pass does not ask again.
func TestKeepFirstMappingSave(t *testing.T) {
	const feed = `[{"type":"TV","anilist_id":1,"anidb_id":23,"themoviedb_id":{"tv":30991},"season":{"tmdb":1}}]`
	mapped := searchRequestFor(testAnimeEpisode())
	other := testAnimeEpisode()
	other.Key, other.ShowKey, other.ShowIDs = core.EpisodeKey(40001, 1, 1), core.ShowKey(40001), core.IDs{TMDB: 40001}
	unmapped := searchRequestFor(other)
	for _, state := range []string{"cold", "Play loaded", "expired"} {
		for _, tc := range []struct {
			name string
			req  core.SearchRequest
			want int64
		}{{"mapped", mapped, 1}, {"unmapped", unmapped, 0}} {
			t.Run(state+"/"+tc.name, func(t *testing.T) {
				clock := &fakeClock{t: time.Unix(1800000000, 0)}
				m := animemap.New(animemap.Options{URL: "https://map.invalid/f", Now: clock.now, TTL: 24 * time.Hour, Client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(feed))}, nil
				})}})
				sdClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"totalPages":1,"items":[{"alID":1,"trs":[]}]}`))}, nil
				})}
				s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{Now: clock.now, AnimeIDs: m, SeaDexClient: sdClient})
				defer s.Close()
				switch state {
				case "Play loaded":
					if _, _, _, err := m.Lookup(core.WithExplicitPlay(t.Context()), mapped, animemap.AniList); err != nil {
						t.Fatal(err)
					}
				case "expired":
					if _, _, ok, err := m.Lookup(core.WithKeptBackground(t.Context()), mapped, animemap.AniList); !ok || err != nil || m.KeepGeneration() == 0 {
						t.Fatal("setup", ok, err)
					}
					clock.add(24 * time.Hour)
				}
				key := seaDexLookupKey(tc.req)
				s.runSeaDexJob(true, seaDexJob{reqKey: key, sreq: tc.req})
				s.mu.RLock()
				kc, ok := s.seaDexKeys[key]
				s.mu.RUnlock()
				if !ok || !kc.confirmed || kc.alID != tc.want || kc.generation == 0 || kc.generation != m.KeepGeneration() {
					t.Fatalf("key not saved: present %v %+v, map generation %d", ok, kc, m.KeepGeneration())
				}
				keep, cov := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
				if id, known := s.cachedSeaDexAniListID(keep, key, tc.req, clock.now()); !known || id != tc.want || cov.MissingEvidence() {
					t.Fatal("next pass", id, known, cov.MissingEvidence())
				}
			})
		}
	}
}
