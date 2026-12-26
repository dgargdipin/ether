package resolver

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func qualityResponse(body string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
}

func rankAnime(t *testing.T, s *Service, title *core.Title) string {
	t.Helper()
	// Measure ranking before the playback race can promote a faster backup.
	ctx := core.WithExplicitPlay(t.Context())
	req := core.ResolveRequest{Title: title, Client: core.ClientCaps{VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}}
	search := s.searchRequest(ctx, title)
	rows, err := s.indexer.Search(ctx, search)
	if err != nil {
		t.Fatal(err)
	}
	profile, ok := core.FindProfile(s.qualityCfg().Profiles, "1080p")
	if !ok {
		t.Fatal("missing profile")
	}
	ranked, _, err := s.rankCandidates(ctx, req, search, profile, rows, nil, "")
	if err != nil || len(ranked) == 0 {
		t.Fatal("no ranked releases", err)
	}
	if err := s.flushSeaDex(ctx); err != nil {
		t.Fatal(err)
	}
	return ranked[0].rel.ID
}

func TestKeepExpiredAnimeMap(t *testing.T) {
	for _, mode := range []string{"Play alone", "refresh failed", "refreshed", "current miss"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			clock := &fakeClock{t: time.Unix(1800000000, 0)}
			db := store.OpenTest(t)
			const oldMap = `[{"type":"TV","anilist_id":7,"anidb_id":70,"themoviedb_id":{"tv":777},"season":{"tmdb":1}}]`
			const newMap = `[{"type":"TV","anilist_id":1,"anidb_id":23,"themoviedb_id":{"tv":30991},"season":{"tmdb":1}}]`
			const bestGroup = `{"items":[{"alID":1,"trs":["best"],"expand":{"trs":[{"id":"best","releaseGroup":"JySzE","isBest":true}]}}]}`
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/map" {
					return qualityResponse(bestGroup), nil
				}
				if clock.now().Unix() == 1800000000 {
					return qualityResponse(oldMap), nil
				}
				if mode == "refresh failed" && core.KeepWork(r.Context()) {
					return nil, core.ErrSourceUnavailable
				}
				return qualityResponse(newMap), nil
			})}
			mapping := animemap.New(animemap.Options{URL: "https://example.invalid/map", Client: client, Now: clock.now, TTL: 24 * time.Hour})
			title := testAnimeEpisode()
			other := makeAnimeRelease("other", "[Other] Cowboy Bebop - S01E01 [1080p BluRay x264].mkv", strings.Repeat("1", 40), 1800<<20)
			best := makeAnimeRelease("best", "[JySzE] Cowboy Bebop - S01E01 [1080p BluRay x264].mkv", strings.Repeat("2", 40), 1200<<20)
			s := New(&fakeIndexer{releases: []core.Release{other, best}}, fakeHealth{}, db, testCfg(), Options{Now: clock.now, AnimeIDs: mapping, AnimeCour: mapping, SeaDexClient: client, SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }})
			defer s.Close()
			if _, _, ok, err := mapping.Lookup(ctx, searchRequestFor(title), animemap.AniList); err != nil || ok {
				t.Fatal("initial map", ok, err)
			}
			if mode != "current miss" {
				clock.add(25 * time.Hour)
			}
			keep := core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep)
			if mode != "Play alone" {
				if rows, err := s.SearchForKeep(keep, title, "1080p"); len(rows) != 0 || !errors.Is(err, core.ErrSourceUnavailable) {
					t.Fatal(rows, err)
				}
				if err := s.flushSeaDex(keep); err != nil {
					t.Fatal(err)
				}
				// The first lookup checks the current map itself, so a
				// current miss is confirmed on the first pass.
				var absent bool
				if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM resolver_seadex_keys WHERE anilist_id=0)").Scan(&absent); err != nil {
					t.Fatal(err)
				}
				s.mu.RLock()
				zero := false
				for _, k := range s.seaDexKeys {
					zero = zero || k.alID == 0
				}
				s.mu.RUnlock()
				if want := mode == "current miss"; absent != want || zero != want {
					t.Errorf("stored negative in memory=%t database=%t", zero, absent)
				}
				if mode == "current miss" {
					return
				}
				if mode == "refreshed" {
					rows, err := s.SearchForKeep(keep, title, "1080p")
					if err != nil || len(rows) == 0 || rows[0].ID != "best" {
						t.Fatal(idsForKeep(rows), err)
					}
					return
				}
			}
			// A missing Keep answer must leave both ordinary rankings unchanged.
			if first, next := rankAnime(t, s, title), rankAnime(t, s, title); first != "other" || next != "best" {
				t.Fatal(first, next)
			}
		})
	}
}

func TestKeepSeaDexWriteOrder(t *testing.T) {
	for _, mode := range []string{"both", "memory", "database"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			clock := &fakeClock{t: time.Unix(1800000000, 0)}
			db := store.OpenTest(t)
			arrived, release := make(chan struct{}), make(chan struct{})
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				group := "NewGrp"
				if core.KeepWork(r.Context()) {
					group = "JySzE"
					close(arrived)
					<-release
				}
				return qualityResponse(`{"items":[{"alID":1,"trs":["best"],"expand":{"trs":[{"id":"best","releaseGroup":"` + group + `","isBest":true}]}}]}`), nil
			})}
			title := testAnimeEpisode()
			old := makeAnimeRelease("old", "[JySzE] Cowboy Bebop - S01E01 [1080p BluRay x264].mkv", strings.Repeat("1", 40), 1500<<20)
			newer := makeAnimeRelease("new", "[NewGrp] Cowboy Bebop - S01E01 [1080p BluRay x264].mkv", strings.Repeat("2", 40), 1500<<20)
			s := New(&fakeIndexer{releases: []core.Release{old, newer}}, fakeHealth{}, db, testCfg(), Options{Now: clock.now, AnimeIDs: testAnimeMap(t, nil), SeaDexClient: client, SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }})
			defer s.Close()
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			keep := core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep)
			s.enqueueSeaDexJob(true, seaDexJob{dedupKey: "a:1", alID: 1})
			<-arrived
			rankAnime(t, s, title)
			if got := rankAnime(t, s, title); got != "new" {
				t.Fatal("before", got)
			}
			if mode == "database" {
				s.mu.Lock()
				delete(s.seaDexMem, 1)
				s.mu.Unlock()
			}
			if mode == "memory" {
				if _, err := db.ExecContext(ctx, "DELETE FROM resolver_seadex"); err != nil {
					t.Fatal(err)
				}
			}
			clock.add(time.Second)
			resume()
			if err := s.flushSeaDex(keep); err != nil {
				t.Fatal(err)
			}
			s.mu.RLock()
			entry := s.seaDexMem[1]
			s.mu.RUnlock()
			if entry == nil {
				t.Error("missing in memory")
			} else if _, ok := entry.bestGroups["newgrp"]; !ok {
				t.Error("lost newer answer in memory")
			}
			if mode != "memory" {
				var raw string
				if err := db.QueryRowContext(ctx, "SELECT payload FROM resolver_seadex WHERE anilist_id=1").Scan(&raw); err != nil || !strings.Contains(raw, "newgrp") {
					t.Error("lost newer database answer", raw, err)
				}
			}
			if got := rankAnime(t, s, title); got != "new" {
				t.Error("after", got)
			}
		})
	}
}

func TestKeepSeaDexEmptyExpand(t *testing.T) {
	for name, extra := range map[string]string{"absent": "", "empty": `,"expand":{}`, "empty list": `,"expand":{"trs":[]}`} {
		for _, lane := range []string{"Keep", "Play"} {
			t.Run(name+"/"+lane, func(t *testing.T) {
				db := store.OpenTest(t)
				body := `{"page":1,"perPage":50,"totalPages":1,"totalItems":1,"items":[{"alID":1,"id":"x"` + extra + `}]}`
				client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return qualityResponse(body), nil })}
				s := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{AnimeIDs: testAnimeMap(t, nil), SeaDexClient: client})
				defer s.Close()
				s.runSeaDexJob(lane == "Keep", seaDexJob{alID: 1})
				var raw string
				err := db.QueryRowContext(t.Context(), "SELECT payload FROM resolver_seadex WHERE anilist_id=1").Scan(&raw)
				if lane == "Keep" && name != "empty list" {
					if !errors.Is(err, sql.ErrNoRows) || s.seaDexMem[1] != nil {
						t.Fatal("published incomplete ranking", raw, err)
					}
					return
				}
				if err != nil || raw != "{}" || s.seaDexMem[1] == nil {
					t.Fatal(raw, err)
				}
			})
		}
	}
}
