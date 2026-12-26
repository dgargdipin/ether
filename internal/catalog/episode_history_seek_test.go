package catalog

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSQLiteEpisodeHistorySeekUsesRowIDs(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("SQLite query plan")
	}
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	released := now.Add(-time.Hour)
	const viewer = 7
	key := func(n int) core.RatingKey { return core.EpisodeKey(1, 1, n) }
	for _, id := range []int64{1, 2} {
		show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: "Series", Released: released}
		if err := c.UpsertTitle(ctx, show, true); err != nil {
			t.Fatal(err)
		}
		for n, viewed := range []int64{30, 30, 20, 10, 0} {
			k := core.EpisodeKey(id, 1, n+1)
			episode := core.Title{Key: k, Type: core.TypeEpisode, ShowKey: show.Key, Season: 1, Episode: n + 1, Title: "Episode", Released: released}
			if err := c.UpsertTitle(ctx, episode, false); err != nil {
				t.Fatal(err)
			}
			if viewed > 0 {
				if _, err := c.db.ExecContext(ctx, "INSERT INTO state_watch(user_id,rating_key,view_count,last_viewed_at,updated_at) VALUES(?,?,1,?,?)", viewer, k, viewed, viewed); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	for _, tc := range []struct {
		name, index, predicate string
		desc                   bool
		start                  int
		boundary               int64
		want                   []core.RatingKey
	}{
		{"desc", "state_watch_last_viewed", "w.last_viewed_at<?", true, 1, 30, []core.RatingKey{key(2), key(3), key(4), key(5)}},
		{"asc", "state_watch_last_viewed_asc", "w.last_viewed_at>?", false, 1, 10, []core.RatingKey{key(3), key(1), key(2), key(5)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter := core.Filter{Type: core.TypeEpisode, ExcludeKeys: []core.RatingKey{core.ShowKey(2)}}
			q := core.BrowseQuery{Filter: filter, Sort: core.SortTitle, Desc: tc.desc, SortLastViewed: true, SortViewerID: viewer, Limit: tc.start}
			first, err := c.BrowseStoredEpisodes(ctx, q)
			if err != nil || len(first.Items) != tc.start {
				t.Fatalf("seed page: %+v, %v", first, err)
			}
			q.Offset, q.Limit = tc.start, len(tc.want)
			request, stats := store.WithQueryStats(ctx)
			page, err := c.BrowseStoredEpisodes(request, q)
			if err != nil || len(page.Items) != len(tc.want) || page.Total != 5 {
				t.Fatalf("continuation: %+v, %v", page, err)
			}
			for i, item := range page.Items {
				if item.Key != tc.want[i] {
					t.Fatalf("item %d = %s, want %s", i, item.Key, tc.want[i])
				}
			}

			_, joinedArgs, err := c.storedEpisodesWhere(ctx, c.viewerPaging(ctx, filter))
			if err != nil {
				t.Fatal(err)
			}
			seekFound := false
			for _, stmt := range stats.Statements() {
				if !strings.HasPrefix(stmt.SQL, "SELECT e.key, w.last_viewed_at FROM state_watch") || !strings.Contains(stmt.SQL, tc.predicate) {
					continue
				}
				args := append(append([]any{viewer, first.Items[0].Key}, joinedArgs...), tc.boundary, len(tc.want))
				plan := explainPlanLines(t, ctx, c, stmt.SQL, args...)
				for _, want := range []string{tc.index + " (user_id=? AND last_viewed_at", "SEARCH e USING INTEGER PRIMARY KEY", "SEARCH t USING INTEGER PRIMARY KEY"} {
					if !strings.Contains(plan, want) {
						t.Fatalf("missing %q in plan: %s", want, plan)
					}
				}
				if strings.Contains(plan, "TEMP B-TREE") {
					t.Fatalf("history range should use index order: %s", plan)
				}
				seekFound = true
				break
			}
			if !seekFound {
				t.Fatal("continuation did not seek past the watch timestamp")
			}

			// Offset four has no cached boundary and starts exactly after the
			// last watched episode. The COUNT determines the unplayed offset.
			q.Offset, q.Limit = 4, 1
			request, stats = store.WithQueryStats(ctx)
			page, err = c.BrowseStoredEpisodes(request, q)
			if err != nil || len(page.Items) != 1 || page.Items[0].Key != key(5) || page.Total != 5 {
				t.Fatalf("cold jump to unplayed: %+v, %v", page, err)
			}
			for _, stmt := range stats.Statements() {
				if !strings.HasPrefix(stmt.SQL, "SELECT COUNT(*) FROM state_watch w") {
					continue
				}
				plan := explainPlanLines(t, ctx, c, stmt.SQL, append([]any{viewer}, joinedArgs...)...)
				for _, want := range []string{"SEARCH w USING COVERING INDEX state_watch_last_viewed", "SEARCH e USING INTEGER PRIMARY KEY", "SEARCH t USING INTEGER PRIMARY KEY"} {
					if !strings.Contains(plan, want) {
						t.Fatalf("watch count is missing %q in plan: %s", want, plan)
					}
				}
				return
			}
			t.Fatal("cold jump did not count the watched run")
		})
	}
}

func TestEpisodeHistorySeekAfterAnchorRewatch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		desc        bool
		first, next []int
	}{
		{"descending", true, []int{1, 2}, []int{3, 4, 5, 6}},
		{"ascending", false, []int{4, 3}, []int{2, 1, 5, 6}},
		{"unplayed anchor", true, []int{1, 2, 3, 4, 5}, []int{6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newChunkTestCatalog(t)
			ctx := t.Context()
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			c.SetNow(func() time.Time { return now })
			show := core.Title{Key: core.ShowKey(1), Type: core.TypeShow, Title: "Series", Released: now.Add(-time.Hour)}
			if err := c.UpsertTitle(ctx, show, true); err != nil {
				t.Fatal(err)
			}
			const viewer = 7
			for i, viewed := range []int64{40, 30, 20, 10, 0, 0} {
				episode := core.Title{Key: core.EpisodeKey(1, 1, i+1), Type: core.TypeEpisode, ShowKey: show.Key,
					Season: 1, Episode: i + 1, Title: "Episode", Released: show.Released}
				if err := c.UpsertTitle(ctx, episode, false); err != nil {
					t.Fatal(err)
				}
				if viewed > 0 {
					if _, err := c.db.ExecContext(ctx, "INSERT INTO state_watch(user_id,rating_key,view_count,last_viewed_at,updated_at) VALUES(?,?,1,?,?)", viewer, episode.Key, viewed, viewed); err != nil {
						t.Fatal(err)
					}
				}
			}
			read := func(q core.BrowseQuery, want []int) core.Page {
				t.Helper()
				page, err := c.BrowseStoredEpisodes(ctx, q)
				if err != nil {
					t.Fatal(err)
				}
				var got []int
				for _, item := range page.Items {
					got = append(got, item.Episode)
				}
				if !slices.Equal(got, want) {
					t.Fatalf("episodes at offset %d = %v, want %v", q.Offset, got, want)
				}
				return page
			}
			q := core.BrowseQuery{Filter: core.Filter{Type: core.TypeEpisode}, Sort: core.SortTitle,
				SortLastViewed: true, SortViewerID: viewer, Desc: tc.desc, Limit: len(tc.first)}
			first := read(q, tc.first)
			anchor := first.Items[len(first.Items)-1].Key
			if _, err := c.db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count,last_viewed_at,updated_at)
				VALUES(?,?,1,50,50) ON CONFLICT(user_id,rating_key) DO UPDATE
				SET view_count=2,last_viewed_at=50,updated_at=50`, viewer, anchor); err != nil {
				t.Fatal(err)
			}
			q.Offset, q.Limit = len(tc.first), len(tc.next)
			read(q, tc.next)
		})
	}
}
