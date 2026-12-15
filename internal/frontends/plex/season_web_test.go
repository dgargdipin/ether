package plex

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/plexguid"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestBadMonkeySeasonPages(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	c, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	const id = 130853
	show := core.ShowKey(id)
	add := func(title core.Title) {
		t.Helper()
		if err := c.UpsertTitle(ctx, title, title.Type == core.TypeShow); err != nil {
			t.Fatal(err)
		}
	}
	first := time.Date(2024, 8, 13, 0, 0, 0, 0, time.UTC)
	add(core.Title{Key: show, IDs: core.IDs{TMDB: id, TVDB: 408436}, Type: core.TypeShow, Title: "Bad Monkey", Status: "Returning Series", Released: first})
	for n, premiere := range []time.Time{first, now.AddDate(0, 0, -7)} {
		season := n + 1
		add(core.Title{Key: core.SeasonKey(id, season), ShowKey: show, IDs: core.IDs{TMDB: []int64{205296, 537457}[n]},
			Type: core.TypeSeason, Season: season, Title: fmt.Sprintf("Season %d", season), Released: premiere,
			ChildCount: 10, PosterPath: fmt.Sprintf("/season-%d.jpg", season)})
		for ep := 1; ep <= 10; ep++ {
			add(core.Title{Key: core.EpisodeKey(id, season, ep), ShowKey: show, Type: core.TypeEpisode,
				Season: season, Episode: ep, Title: fmt.Sprintf("Episode %d", ep), StillPath: "/still.jpg",
				Released: premiere.AddDate(0, 0, 7*(ep-1))})
		}
	}
	f := newFixture(func(d *testServerDeps) {
		d.Catalog = c
		d.Deps.Host.Now = func() time.Time { return now }
	})
	t.Cleanup(func() { f.srv.Close() })
	jf, err := (mediabrowser.Jellyfin{MachineID: "bad-monkey"}).Mount(ctx, frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: 1, IsOwner: true}, nil
		}},
		Experience: frontendtest.Experience{
			ItemFunc: func(ctx context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
				row, err := c.Get(ctx, req.Key)
				if err != nil {
					return frontend.ItemDetail{}, err
				}
				return frontend.ItemDetail{Title: *row}, nil
			},
			ChildrenFunc: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, key frontend.RatingKey, _ frontend.ItemQuery) (core.Page, error) {
				rows, err := c.Children(ctx, key)
				return core.Page{Items: rows, Total: len(rows)}, err
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jf.Close(context.Background()) })

	for _, local := range []bool{false, true} {
		if local {
			for ep := 1; ep <= 2; ep++ {
				if _, err := db.ExecContext(ctx, `INSERT INTO arr_downloaded_files(source_id,arr_id,key,season,episode,tvdb) VALUES('sonarr-test',1,?,2,?,0)`, show, ep); err != nil {
					t.Fatal(err)
				}
			}
		}
		t.Run(fmt.Sprintf("local=%t", local), func(t *testing.T) {
			get := func(t *testing.T, path string, paging ...string) model.MediaContainer {
				t.Helper()
				headers := []string{"Accept", "application/json", "X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome"}
				r := f.get(t, "/library/metadata/"+path, append(headers, paging...)...)
				var data struct{ MediaContainer model.MediaContainer }
				if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &data) != nil {
					t.Fatalf("%s: HTTP %d %s", path, r.Code, r.Body)
				}
				return data.MediaContainer
			}
			checkSeason := func(row model.Metadata, season int) {
				t.Helper()
				key := core.SeasonKey(id, season).String()
				count := []int{10, 2}[season-1]
				if row.Type != "season" || row.RatingKey != key || row.Key != "/library/metadata/"+key+"/children" ||
					row.Index == nil || *row.Index != season || row.Title != fmt.Sprintf("Season %d", season) ||
					row.LeafCount == nil || *row.LeafCount != count || row.ParentRatingKey != show.String() || row.Thumb == "" {
					t.Fatalf("season %d: %+v", season, row)
				}
			}
			showPath := show.String() + "/children?excludeAllLeaves=1&includeGuids=1"
			seasons := get(t, showPath).Metadata
			if len(seasons) != 2 || seasons[0].GUID == "" || seasons[0].GUID == seasons[1].GUID {
				t.Fatalf("season identities: %+v", seasons)
			}
			for i, row := range seasons {
				checkSeason(row, i+1)
				page := get(t, showPath, "X-Plex-Container-Start", fmt.Sprint(i), "X-Plex-Container-Size", "1")
				if len(page.Metadata) != 1 || page.Offset == nil || *page.Offset != i || page.TotalSize == nil || *page.TotalSize != 2 {
					t.Fatalf("paged seasons: %+v", page)
				}
				checkSeason(page.Metadata[0], i+1)
			}
			inline := get(t, show.String()+"?includeChildren=1").Metadata
			if len(inline) != 1 || inline[0].Children == nil || len(inline[0].Children.Metadata) != 2 {
				t.Fatalf("inline show seasons: %+v", inline)
			}
			for i, row := range inline[0].Children.Metadata {
				checkSeason(row, i+1)
			}
			s2 := core.SeasonKey(id, 2).String()
			eps := get(t, s2+"/children?excludeAllLeaves=1&includeGuids=1").Metadata
			if len(eps) != 2 {
				t.Fatalf("season 2 episodes: %+v", eps)
			}
			checkEpisodes := func(t *testing.T, items []model.Metadata) {
				t.Helper()
				if len(items) != len(eps) {
					t.Fatalf("season 2 episode count: %d, want %d", len(items), len(eps))
				}
				for i, ep := range items {
					if ep.Type != "episode" || ep.Title != fmt.Sprintf("Episode %d", i+1) || ep.Index == nil || *ep.Index != i+1 ||
						ep.ParentIndex == nil || *ep.ParentIndex != 2 || ep.ParentRatingKey != s2 || ep.Thumb == "" || ep.RatingKey != core.EpisodeKey(id, 2, i+1).String() {
						t.Fatalf("episode %d: %+v", i+1, ep)
					}
				}
			}
			checkEpisodes(t, eps)
			t.Run("filtered paging", func(t *testing.T) {
				f.srv.setFilterAvailable(func(_ context.Context, items []frontend.Title) []frontend.Title {
					var visible []frontend.Title
					for _, item := range items {
						if item.Key != core.SeasonKey(id, 1) && item.Key != core.EpisodeKey(id, 2, 1) {
							visible = append(visible, item)
						}
					}
					return visible
				})
				defer f.srv.setFilterAvailable(nil)
				for path, key := range map[string]string{showPath: s2, s2 + "/children": core.EpisodeKey(id, 2, 2).String()} {
					page := get(t, path, "X-Plex-Container-Start", "0", "X-Plex-Container-Size", "1")
					if len(page.Metadata) != 1 || page.Metadata[0].RatingKey != key || page.TotalSize == nil || *page.TotalSize != 1 {
						t.Errorf("%s: size=%d, want first visible key %s and total 1", path, len(page.Metadata), key)
					}
				}
			})
			t.Run("Discover", func(t *testing.T) {
				const (
					showGUID    = "plex://show/aaaaaaaaaaaaaaaaaaaaaaaa"
					s1GUID      = "plex://season/bbbbbbbbbbbbbbbbbbbbbbbb"
					s2GUID      = "plex://season/cccccccccccccccccccccccc"
					episodeGUID = "plex://episode/dddddddddddddddddddddddd"
				)
				pg := plexguid.New(db, plexguid.Options{})
				defer pg.Close()
				f.srv.setPlexGUID(pg)
				defer f.srv.setPlexGUID(nil)
				put := func(key core.RatingKey, guid string) {
					t.Helper()
					for _, table := range []string{"plexguid_mappings", "plexguid_verified", "plexguid_identity"} {
						if _, err := db.ExecContext(ctx, "DELETE FROM "+table+" WHERE rating_key=?", key); err != nil {
							t.Fatal(err)
						}
					}
					if err := storeVerifiedGUID(db, key, guid, id, "Bad Monkey", 2024); err != nil {
						t.Fatal(err)
					}
				}
				s1Key, s2Key := core.SeasonKey(id, 1), core.SeasonKey(id, 2)
				ep1Key, ep2Key := core.EpisodeKey(id, 2, 1), core.EpisodeKey(id, 2, 2)
				put(show, showGUID)
				put(s1Key, s1GUID)
				put(s2Key, s2GUID)
				put(ep1Key, episodeGUID)
				put(ep2Key, "plex://episode/eeeeeeeeeeeeeeeeeeeeeeee")
				byGUID := func(guid string) []model.Metadata {
					t.Helper()
					r := f.get(t, "/library/sections/2/all?guid="+url.QueryEscape(guid), jsonAccept...)
					var data struct{ MediaContainer model.MediaContainer }
					if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &data) != nil {
						t.Fatalf("GUID lookup %s: HTTP %d %s", guid, r.Code, r.Body)
					}
					return data.MediaContainer.Metadata
				}
				for guid, key := range map[string]core.RatingKey{s1GUID: s1Key, s2GUID: s2Key, episodeGUID: ep1Key} {
					if rows := byGUID(guid); len(rows) != 1 || rows[0].RatingKey != key.String() {
						t.Errorf("%s did not resolve to %s within TV Shows", guid, key)
					}
				}
				inline := get(t, showGUID+"?includeChildren=1").Metadata
				if len(inline) != 1 || inline[0].Children == nil || len(inline[0].Children.Metadata) != 2 {
					t.Fatalf("Discover show omitted seasons: %+v", inline)
				}
				for i, row := range inline[0].Children.Metadata {
					checkSeason(row, i+1)
				}
				t.Run("GUID children", func(t *testing.T) {
					checkEpisodes(t, get(t, s2GUID+"/children").Metadata)
					checkEpisodes(t, get(t, url.PathEscape(s2GUID)+"/children").Metadata)
				})
				// A stale mapping from an earlier provider snapshot can claim
				// the same GUID as a newer row. Keep each playable local key
				// and its own presentation independently addressable.
				put(s1Key, s2GUID)
				put(ep2Key, episodeGUID)
				rows := get(t, showPath).Metadata
				if len(rows) != 2 {
					t.Fatalf("expected two seasons, got %d", len(rows))
				}
				if rows[0].GUID == rows[1].GUID {
					t.Errorf("distinct season keys %s and %s both advertised %s", rows[0].RatingKey, rows[1].RatingKey, rows[0].GUID)
				}
				for i, row := range rows {
					checkSeason(row, i+1)
				}
				for i := range rows {
					page := get(t, showPath, "X-Plex-Container-Start", fmt.Sprint(i), "X-Plex-Container-Size", "1")
					if len(page.Metadata) != 1 || page.Metadata[0].GUID != rows[i].GUID {
						t.Fatal("GUID changed between the full and paged season responses")
					}
				}
				leaves := get(t, s2+"/children").Metadata
				checkEpisodes(t, leaves)
				if leaves[0].GUID == leaves[1].GUID {
					t.Fatal("ambiguous native GUID advertised on separate episodes")
				}
			})

			req := httptest.NewRequest("GET", "/Shows/"+ids.RatingKeyGUID(show)+"/Seasons", nil)
			req.Header.Set("Authorization", `MediaBrowser Client="Web", DeviceId="test", Token="grant"`)
			w := httptest.NewRecorder()
			jf.Handler().ServeHTTP(w, req)
			var body struct {
				Items []struct {
					ID          string
					IndexNumber int
				}
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Items) != 2 {
				t.Fatalf("Jellyfin seasons: HTTP %d %s", w.Code, w.Body)
			}
			for i, season := range body.Items {
				if season.IndexNumber != i+1 || season.ID != ids.RatingKeyGUID(core.SeasonKey(id, i+1)) {
					t.Fatalf("Jellyfin season %d: %+v", i+1, season)
				}
			}
		})
	}
}
