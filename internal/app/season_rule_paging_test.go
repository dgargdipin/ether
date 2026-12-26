package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
)

func TestSeasonRuleListingPagesAcrossFrontends(t *testing.T) {
	t.Setenv("ETHER_SHOW_SPECIALS", "")
	ctx := context.Background()
	a := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) {
		c.Frontends = map[string]config.Frontend{
			"plex":     {Enabled: true, Settings: map[string]any{"discovery": false}},
			"jellyfin": {Enabled: true, Settings: map[string]any{"discovery": false}},
			"emby":     {Enabled: true, Settings: map[string]any{"discovery": false}},
			"vela":     {Enabled: true},
		}
	})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	released := time.Date(2018, 1, 1, 0, 0, 0, 0, time.UTC)
	put := func(title core.Title) {
		t.Helper()
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	episodes, seasons := map[core.RatingKey]bool{}, map[core.RatingKey]bool{}
	for series, episodeCounts := range [][]int{{1, 13, 510, 15}, {1, 13, 15}} {
		id := int64(2000 + series)
		show := core.ShowKey(id)
		put(core.Title{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: id}, Title: fmt.Sprintf("Series %d", series), Released: released})
		for season, count := range episodeCounts {
			visible := series != 0 || season < 2
			seasonKey := core.SeasonKey(id, season)
			seasonName := fmt.Sprintf("Season %d", season)
			put(core.Title{Key: seasonKey, Type: core.TypeSeason, Title: seasonName, Season: season, ShowKey: show, ChildCount: count, Released: released})
			if visible {
				seasons[seasonKey] = true
			}
			for episode := 1; episode <= count; episode++ {
				key := core.EpisodeKey(id, season, episode)
				put(core.Title{Key: key, Type: core.TypeEpisode, Title: fmt.Sprintf("%d-%d-%04d", series, season, episode), SeasonTitle: seasonName, ShowKey: show, Season: season, Episode: episode, Released: released})
				if visible {
					episodes[key] = true
				}
			}
		}
	}
	member := core.LibraryExclusion{Name: "Include first series", MediaType: "show", Action: "show", Match: "all",
		Rules: []core.CollectionRule{{Field: "title", Op: "is", Value: json.RawMessage(fmt.Sprintf("%q", core.ShowKey(2000).String()))}}}
	hide := core.LibraryExclusion{Name: "Hide later seasons", MediaType: core.RuleMediaSeason, Action: "hide", Match: "all",
		Rules: []core.CollectionRule{{Field: core.RuleFieldSeasonNumber, Op: "gte", Value: json.RawMessage(`2`)}}}
	if _, err := a.libraries.Create(ctx, "First Series", core.TypeShow, []core.LibraryExclusion{member, hide}, "hide", core.Presentations{}); err != nil {
		t.Fatal(err)
	}

	const limit = 8
	checkPages := func(t *testing.T, size int, want map[core.RatingKey]bool, fetch func(offset int) (int, []core.RatingKey)) {
		t.Helper()
		seen := make(map[core.RatingKey]bool, len(want))
		for offset := 0; offset < len(want)+size; offset += size {
			total, keys := fetch(offset)
			if total != len(want) || len(keys) != max(0, min(size, len(want)-offset)) {
				t.Fatalf("offset %d: total = %d, keys = %v, want total %d", offset, total, keys, len(want))
			}
			for _, key := range keys {
				if !want[key] || seen[key] {
					t.Fatalf("offset %d: unexpected or repeated key %v", offset, key)
				}
				seen[key] = true
			}
		}
		if len(seen) != len(want) {
			t.Fatalf("served %d unique keys, want %d", len(seen), len(want))
		}
	}
	requestJSON := func(t *testing.T, handler http.Handler, path, authHeader, auth string, out any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept", "application/json")
		req.Header.Set(authHeader, auth)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatalf("%s: %v (%s)", path, err, w.Body)
		}
	}
	t.Run("Plex", func(t *testing.T) {
		inst, mounted := a.frontends.registry.Instance("plex")
		if !mounted {
			var err error
			inst, err = a.frontends.registry.Mount(ctx, "plex")
			if err != nil {
				t.Fatal(err)
			}
			defer a.frontends.registry.Unmount(ctx, "plex")
		}
		for _, tc := range []struct {
			itemType, limit int
			want            map[core.RatingKey]bool
		}{{3, 2, seasons}, {4, limit, episodes}} {
			checkPages(t, tc.limit, tc.want, func(offset int) (int, []core.RatingKey) {
				var got struct {
					MediaContainer struct {
						TotalSize int
						Metadata  []struct{ RatingKey string }
					}
				}
				path := fmt.Sprintf("/library/sections/2/all?type=%d&sort=ratingKey&X-Plex-Container-Start=%d&X-Plex-Container-Size=%d", tc.itemType, offset, tc.limit)
				requestJSON(t, inst.Handler(), path, "X-Plex-Token", "test-owner", &got)
				var keys []core.RatingKey
				for _, item := range got.MediaContainer.Metadata {
					key, err := core.ParseRatingKey(item.RatingKey)
					if err != nil {
						t.Fatal(err)
					}
					keys = append(keys, key)
				}
				return got.MediaContainer.TotalSize, keys
			})
		}
	})
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	viewID, err := ids.GUID(ids.View, int64(core.LibraryShows))
	if err != nil {
		t.Fatal(err)
	}
	for _, protocol := range []core.Protocol{"jellyfin", "emby"} {
		t.Run(string(protocol), func(t *testing.T) {
			inst, err := a.frontends.registry.Mount(ctx, protocol)
			if err != nil {
				t.Fatal(err)
			}
			defer a.frontends.registry.Unmount(ctx, protocol)
			token, err := grants.Issue(ctx, owner.ID, nil, string(protocol), core.Device{ID: "season-paging"})
			if err != nil {
				t.Fatal(err)
			}
			auth := `MediaBrowser Client="TV", DeviceId="season-paging", Token="` + token + `"`
			checkPages(t, limit, episodes, func(offset int) (int, []core.RatingKey) {
				var got struct {
					TotalRecordCount int
					Items            []struct{ ID string }
				}
				path := fmt.Sprintf("/Items?ParentId=%s&Recursive=true&IncludeItemTypes=Episode&SortBy=SortName&StartIndex=%d&Limit=%d", viewID, offset, limit)
				requestJSON(t, inst.Handler(), path, "Authorization", auth, &got)
				var keys []core.RatingKey
				for _, item := range got.Items {
					key, err := ids.ParseRatingKeyGUID(item.ID)
					if err != nil {
						t.Fatal(err)
					}
					keys = append(keys, key)
				}
				return got.TotalRecordCount, keys
			})
		})
	}
	t.Run("Vela experience", func(t *testing.T) {
		// Vela's public Items route offers catalogue roots. Exercise the
		// underlying library pager with an explicit recursive episode query.
		exp, err := a.newSurfaceExperience("vela")
		if err != nil {
			t.Fatal(err)
		}
		checkPages(t, limit, episodes, func(offset int) (int, []core.RatingKey) {
			page, err := exp.LibraryItems(ctx, owner, core.Device{}, "2", frontend.ItemQuery{
				Types: []core.MediaType{core.TypeEpisode}, Recursive: true, Sort: core.SortKey, Offset: offset, Limit: limit,
			})
			if err != nil || !page.TotalExact {
				t.Fatalf("offset %d: exact = %v, err = %v", offset, page.TotalExact, err)
			}
			var keys []core.RatingKey
			for _, item := range page.Items {
				keys = append(keys, item.Key)
			}
			return page.Total, keys
		})
	})
}
