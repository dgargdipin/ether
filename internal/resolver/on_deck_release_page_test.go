package resolver

import (
	"context"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func TestPlexReleasePagesBatchColdMisses(t *testing.T) {
	// A full PlayQueue can contain about 500 distinct catalogue titles.
	const count = 500
	titles := make([]core.Title, count)
	keys := make([]core.RatingKey, count)
	for i := range titles {
		keys[i] = core.MovieKey(int64(5000 + i))
		titles[i] = core.Title{Key: keys[i], Type: core.TypeMovie, Title: fmt.Sprintf("Film %d", i)}
	}
	for _, detailed := range []bool{false, true} {
		name := "hub"
		if detailed {
			name = "queue"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			lib, err := vault.Open(ctx, vault.Options{DB: db, Dir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			s := New(nil, nil, db, testCfg(), Options{Vault: lib})
			defer s.Close()

			readCtx, stats := store.WithQueryStats(ctx)
			want := int64(8)
			var page context.Context
			if detailed {
				page = s.WithOnDeckReleasePage(readCtx, titles)
				want += 8
			} else {
				page = s.WithHubReleaseSetPage(readCtx, keys)
			}
			for i, key := range keys {
				req := core.ResolveRequest{Title: &titles[i], Client: core.ClientCaps{Protocol: "plex"}}
				stamp := s.detailSearchExpiry(page, req)
				if members, _, known := s.releaseSetFor(page, key); known || len(members) != 0 {
					t.Fatalf("unexpected release set for %s", key)
				}
				if !stamp.Equal(s.detailSearchExpiry(page, req)) {
					t.Fatalf("stamp changed while rendering %s", key)
				}
				if detailed {
					for range 2 {
						entries, err := s.versionSourceEntries(page, s.cachedSearchRequest(req.Title))
						if err != nil || len(entries) != 0 {
							t.Fatalf("unexpected vault result for %s: %v, %v", key, entries, err)
						}
					}
				}
			}
			if got := stats.Queries(); got != want {
				t.Fatalf("read %d statements for %d cold titles, want %d", got, count, want)
			}
		})
	}
}

func TestOnDeckReleasePageReusesColdSetsAndVaultMisses(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	lib, err := vault.Open(ctx, vault.Options{DB: db, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s := New(nil, nil, db, testCfg(), Options{Vault: lib})
	defer s.Close()

	titles := []core.Title{
		{Key: core.MovieKey(4100), Type: core.TypeMovie, Title: "Feature"},
		{Key: core.EpisodeKey(4101, 1, 1), Type: core.TypeEpisode, Title: "Pilot", ShowKey: core.ShowKey(4101), ShowTitle: "Series", Season: 1, Episode: 1},
		{Key: core.MovieKey(4102), Type: core.TypeMovie, Title: "Unknown"},
	}
	insertIdentityPageRelease(t, s, titles[0].Key, "newer", 2, 1, core.Release{ID: "newer"})
	insertIdentityPageRelease(t, s, titles[0].Key, "first", 1, 1, core.Release{ID: "first"})
	insertIdentityPageRelease(t, s, titles[1].Key, "episode", 1, 1, core.Release{ID: "episode"})

	readCtx, stats := store.WithQueryStats(ctx)
	page := s.WithOnDeckReleasePage(readCtx, titles)
	// The episode identity pass also asks for this set.
	page = s.withReleaseSetPage(page, []core.RatingKey{titles[1].Key})
	for i, want := range []int{2, 1, 0} {
		title := &titles[i]
		req := core.ResolveRequest{Title: title, Client: core.ClientCaps{Protocol: "plex"}}
		stamp := s.detailSearchExpiry(page, req)
		members, _, known := s.releaseSetFor(page, title.Key)
		if len(members) != want || known != (want != 0) {
			t.Fatalf("%s set = %+v, known=%v", title.Key, members, known)
		}
		if i == 0 && (members[0].rel.ID != "first" || members[1].rel.ID != "newer") {
			t.Fatalf("movie set changed order: %+v", members)
		}
		if current := s.detailSearchExpiry(context.Background(), req); !stamp.Equal(current) {
			t.Fatalf("%s page stamp %v differs from published stamp %v", title.Key, stamp, current)
		}
		for range 2 {
			releases := s.withVaultVersionSources(page, title, nil)
			if len(releases) != 0 {
				t.Fatalf("%s has unexpected vault releases: %+v", title.Key, releases)
			}
		}
	}
	if got := stats.Queries(); got != 2 {
		t.Fatalf("deck read %d statements, want one release-set batch and one vault batch", got)
	}

	req := core.ResolveRequest{Title: &titles[0], Client: core.ClientCaps{Protocol: "plex"}}
	prior := s.detailSearchExpiry(page, req)
	insertIdentityPageRelease(t, s, req.Title.Key, "remote", 3, 1, core.Release{ID: "remote"})
	s.dropReleaseSet(req.Title.Key)
	if next := s.detailSearchExpiry(page, req); prior.Equal(next) {
		t.Fatal("positional stamp missed a release-set invalidation")
	}
	members, _, _ := s.releaseSetFor(page, req.Title.Key)
	if len(members) != 3 || members[2].rel.ID != "remote" {
		t.Fatalf("invalidation did not refresh release-set members: %+v", members)
	}
}
