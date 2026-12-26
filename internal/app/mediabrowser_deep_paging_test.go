package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
)

func TestMediaBrowserDeepEpisodePaging(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	kidID, err := local.CreateViewer(ctx, "kid", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	kid, err := a.users.ActiveUser(ctx, kidID)
	if err != nil {
		t.Fatal(err)
	}
	kid.MaxContentRating = "PG"
	if err := a.users.UpdateUser(ctx, *kid); err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}

	const seriesCount, seasonCount, episodeCount = 465, 4, 6
	const perSeries = seasonCount * episodeCount
	const titleSplit = 417 * perSeries // The page at 10000 crosses this boundary.
	seedDeepEpisodePaging(t, a, seriesCount, seasonCount, episodeCount, titleSplit/perSeries)
	keys := make([]core.RatingKey, 0, seriesCount*perSeries)
	for series := int64(1); series <= seriesCount; series++ {
		for season := 1; season <= seasonCount; season++ {
			for episode := 1; episode <= episodeCount; episode++ {
				keys = append(keys, core.EpisodeKey(series, season, episode))
			}
		}
	}

	reversedKeys := slices.Clone(keys)
	slices.Reverse(reversedKeys)
	descTitleKeys := append(slices.Clone(keys[titleSplit:]), keys[perSeries:titleSplit]...)
	tvView, _ := ids.GUID(ids.View, 2)
	for _, protocol := range []core.Protocol{"jellyfin", "emby"} {
		t.Run(string(protocol), func(t *testing.T) {
			inst, err := a.frontends.registry.Mount(ctx, protocol)
			if err != nil {
				t.Fatal(err)
			}
			defer a.frontends.registry.Unmount(ctx, protocol)
			handler := inst.Handler()

			t.Run("plain root page", func(t *testing.T) {
				token, err := grants.Issue(ctx, owner.ID, nil, string(protocol), core.Device{ID: "plain-episode-page"})
				if err != nil {
					t.Fatal(err)
				}
				uid, _ := ids.GUID(ids.User, owner.ID)
				for _, tc := range []struct {
					path  string
					total int
				}{
					{"/Users/" + uid + "/Items?IncludeItemTypes=Episode&Limit=1", core.ItemTotalMatchLimit},
					{"/Users/" + uid + "/Items?IncludeItemTypes=Episode&Recursive=true&Limit=1&Fields=Overview&EnableImages=false", core.ItemTotalMatchLimit},
					{"/Items?IncludeItemTypes=Movie,Episode&Limit=1", core.ItemTotalMatchLimit},
					{"/Items?IncludeItemTypes=Episode&Limit=1&EnableTotalRecordCount=false", 0},
				} {
					r := httptest.NewRequest(http.MethodGet, tc.path, nil)
					r.RemoteAddr = "192.0.2.20:1234"
					r.Header.Set("Authorization", `MediaBrowser Client="TV", DeviceId="plain-episode-page", Token="`+token+`"`)
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, r)
					var page struct {
						Items            []struct{ ID string }
						TotalRecordCount int
					}
					if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil ||
						len(page.Items) != 1 || page.Items[0].ID != ids.RatingKeyGUID(keys[0]) ||
						page.TotalRecordCount != tc.total {
						t.Fatalf("%s: HTTP %d, page %+v, want one episode and total %d", tc.path, w.Code, page, tc.total)
					}
				}
			})

			for _, tc := range []struct {
				name, types, sort string
				viewer            int64
				want              []core.RatingKey
			}{
				{"unrestricted", "Episode", "", owner.ID, keys},
				{"restricted", "Episode", "", kidID, keys[perSeries:]},
				{"mixed TV view", "Movie,Episode", "", owner.ID, keys},
				{"title", "Episode", "&SortBy=SortName", owner.ID, keys},
				{"series then title desc", "Episode", "&SortBy=SeriesSortName,SortName&SortOrder=Descending", kidID, descTitleKeys},
				{"added desc", "Episode", "&SortBy=DateCreated&SortOrder=Descending", owner.ID, keys},
				{"release asc", "Episode", "&SortBy=PremiereDate", owner.ID, reversedKeys},
				{"release desc", "Episode", "&SortBy=PremiereDate&SortOrder=Descending", owner.ID, keys},
				{"rating", "Episode", "&SortBy=CommunityRating", owner.ID, keys},
				{"runtime desc", "Episode", "&SortBy=Runtime&SortOrder=Descending", owner.ID, keys},
				{"popularity desc", "Episode", "&SortBy=Popularity&SortOrder=Descending", owner.ID, keys},
				{"index desc", "Episode", "&SortBy=IndexNumber&SortOrder=Descending", owner.ID, reversedKeys},
				{"history", "Episode", "&SortBy=DatePlayed", owner.ID, keys},
			} {
				t.Run(tc.name, func(t *testing.T) {
					token, err := grants.Issue(ctx, tc.viewer, nil, string(protocol), core.Device{ID: "deep-paging"})
					if err != nil {
						t.Fatal(err)
					}
					uid, _ := ids.GUID(ids.User, tc.viewer)
					path := fmt.Sprintf("/Users/%s/Items?ParentId=%s&IncludeItemTypes=%s&Recursive=true", uid, tvView, tc.types)
					assertDeepEpisodePages(t, handler, path+tc.sort, token, protocol, tc.want)
				})
			}
		})
	}
}

// Seed the catalogue once for all protocol, viewer, and sort subtests.
// Use set-based inserts in one transaction. The schema triggers maintain the
// episode and rating counts without the production metadata upsert work.
func seedDeepEpisodePaging(t *testing.T, a *App, series, seasons, episodes, split int) {
	t.Helper()
	ctx := t.Context()
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	stamp := time.Now().Unix()
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	const sequence = `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?) `
	seed := []struct {
		sql  string
		args []any
	}{
		{sequence + `
INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,year,released_ts,last_air_ts,
 content_rating,enforcement_rating,content_rating_rank,child_count,leaf_count,browsable,detail,detail_at,added_at,fetched_at)
SELECT ?+i,'show',i,'Fixture series','fixture series',2020,?,?,
 CASE WHEN i=1 THEN 'TV-MA' ELSE 'TV-G' END, CASE WHEN i=1 THEN 'TV-MA' ELSE 'TV-G' END,
 CASE WHEN i=1 THEN ? ELSE ? END,?,?,1,1,?,?,? FROM n`,
			[]any{series, core.ShowKey(0), released, released,
				int(contentrating.EnforceLevelOf("TV-MA")), int(contentrating.EnforceLevelOf("TV-G")),
				seasons, seasons * episodes, stamp, stamp, stamp}},
		{sequence + `
INSERT INTO catalog_titles(key,type,show_key,show_tmdb,show_title,title,sort_title,season,year,released_ts,
 child_count,browsable,detail,detail_at,added_at,fetched_at)
SELECT ?+t.tmdb_id*10000+n.i,'season',t.key,t.tmdb_id,t.title,'Fixture season','fixture season',n.i,2020,t.released_ts,
 ?,1,1,?,?,? FROM catalog_titles t CROSS JOIN n WHERE t.type='show'`,
			[]any{seasons, core.SeasonKey(0, 0), episodes, stamp, stamp, stamp}},
		{sequence + `
INSERT INTO catalog_titles(key,type,show_key,show_tmdb,show_title,season_title,title,sort_title,season,episode,
 year,released_ts,content_rating,enforcement_rating,content_rating_rank,browsable,detail,detail_at,added_at,fetched_at)
SELECT ?+s.show_tmdb*10000000+s.season*10000+n.i,'episode',s.show_key,s.show_tmdb,s.show_title,s.title,
 CASE WHEN s.show_tmdb<=? THEN 'Fixture episode A' ELSE 'Fixture episode B' END,
 CASE WHEN s.show_tmdb<=? THEN 'fixture episode a' ELSE 'fixture episode b' END,
 s.season,n.i,2020,s.released_ts,t.content_rating,t.enforcement_rating,t.content_rating_rank,1,1,?,?,?
FROM catalog_titles s JOIN catalog_titles t ON t.key=s.show_key CROSS JOIN n WHERE s.type='season'`,
			[]any{episodes, core.EpisodeKey(0, 0, 0), split, split, stamp, stamp, stamp}},
	}
	for _, step := range seed {
		if _, err := tx.ExecContext(ctx, step.sql, step.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func assertDeepEpisodePages(t *testing.T, handler http.Handler, path, token string, protocol core.Protocol, want []core.RatingKey) {
	t.Helper()
	const limit = 10
	// Start each run with a cold jump, then check adjacent pages on either
	// side of the old clamp and all the way through the partial final page.
	tail := (len(want) - 1) / limit * limit
	offsets := []int{0, 10000 - limit, 10000, 10000 + limit, tail - limit, tail, tail + limit}
	seen := make(map[core.RatingKey]bool)
	for _, offset := range offsets {
		r := httptest.NewRequest(http.MethodGet, fmt.Sprintf("%s&Limit=%d&StartIndex=%d", path, limit, offset), nil)
		r.RemoteAddr = "192.0.2.20:1234"
		r.Header.Set("Authorization", `MediaBrowser Client="TV", DeviceId="deep-paging", Token="`+token+`"`)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("offset %d: HTTP %d: %s", offset, w.Code, w.Body)
		}
		var page struct {
			Items            []struct{ ID string }
			TotalRecordCount int
			StartIndex       int
		}
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatalf("offset %d: %v", offset, err)
		}
		total := page.TotalRecordCount
		windowEnd := min(len(want), offset+limit)
		if offset < len(want) && (total < windowEnd || windowEnd < len(want) && total <= windowEnd || total > len(want)) {
			t.Fatalf("offset %d: TotalRecordCount = %d, window ends at %d of %d", offset, total, windowEnd, len(want))
		}
		if protocol == "jellyfin" && page.StartIndex != offset {
			t.Fatalf("offset %d: returned StartIndex %d", offset, page.StartIndex)
		}
		if n := min(limit, max(0, len(want)-offset)); len(page.Items) != n {
			t.Fatalf("offset %d: got %d items, want %d", offset, len(page.Items), n)
		}
		for index, item := range page.Items {
			key, err := ids.ParseRatingKeyGUID(item.ID)
			if err != nil {
				t.Fatalf("offset %d: invalid item ID %q: %v", offset, item.ID, err)
			}
			if seen[key] {
				t.Fatalf("offset %d: repeated episode %s", offset, key)
			}
			if expected := want[offset+index]; key != expected {
				t.Fatalf("offset %d item %d: episode %s, want %s", offset, index, key, expected)
			}
			seen[key] = true
		}
	}
}
