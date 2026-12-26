package catalog

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestAiredEpisodeTalliesCountsAndJudges(t *testing.T) {
	ctx := t.Context()
	asOf := metadataDate("2026-01-04")
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, nil, WithNow(func() time.Time { return asOf }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	show := core.ShowKey(70)
	keys := []core.RatingKey{core.EpisodeKey(70, 0, 1)}
	for number := 1; number <= 7; number++ {
		keys = append(keys, core.EpisodeKey(70, 1, number))
	}
	titles := []core.Title{{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: 70}, Title: "Series"}}
	for i, date := range []string{"2026-01-01", "2026-01-01", "2026-01-01", "2026-01-02", "2026-01-03", "2026-01-05", "2026-01-01", ""} {
		season, episode := 1, i
		if i == 0 {
			season, episode = 0, 1
		}
		titles = append(titles, core.Title{
			Key: keys[i], Type: core.TypeEpisode, ShowKey: show, ShowIDs: core.IDs{TMDB: 70},
			Season: season, Episode: episode, Title: "Episode", Released: metadataDate(date), Adult: i == 6,
		})
	}
	if err := c.UpsertDetailedTitles(ctx, titles); err != nil {
		t.Fatal(err)
	}
	const user = 4
	if _, err := c.db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count) VALUES
 (?, ?, 1), (?, ?, 1), (?, ?, 0), (?, ?, 1)`, user, keys[0], user, keys[1], user, keys[3], user+1, keys[2]); err != nil {
		t.Fatal(err)
	}
	check := func(shows []core.RatingKey, settled time.Time, named, wantJudge []core.RatingKey, wantSeasons map[int]core.EpisodeTally) {
		t.Helper()
		tallies, err := c.AiredEpisodeTallies(ctx, user, shows, settled, named)
		if err != nil {
			t.Fatal(err)
		}
		got := tallies[show]
		slices.Sort(got.Judge)
		if len(tallies) != len(uniqueRatingKeys(shows)) || got.Total != 5 || !slices.Equal(got.Judge, wantJudge) || !maps.Equal(got.Seasons, wantSeasons) {
			t.Fatalf("episode tally = %+v, want total 5, judge %v, seasons %+v", got, wantJudge, wantSeasons)
		}
	}
	check([]core.RatingKey{show, show}, time.Time{}, nil, nil, map[int]core.EpisodeTally{0: {Aired: 1, Played: 1}, 1: {Aired: 4, Played: 1}})
	shows := []core.RatingKey{show}
	for id := int64(100); id < 150; id++ {
		shows = append(shows, core.ShowKey(id))
	}
	check(shows, metadataDate("2026-01-02"), []core.RatingKey{keys[1], keys[1], keys[5], keys[6], show},
		[]core.RatingKey{keys[1], keys[4]}, map[int]core.EpisodeTally{0: {Aired: 1, Played: 1}, 1: {Aired: 2}})
}

func TestAiredEpisodeTallySQLiteCoversCanonicalEpisodes(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("SQLite covering index plan")
	}
	ctx := t.Context()
	shows := []core.RatingKey{core.ShowKey(70), core.ShowKey(71)}
	for _, named := range [][]core.RatingKey{nil, {core.EpisodeKey(70, 1, 1)}} {
		now := metadataDate("2026-01-04").Unix()
		query, args, err := c.airedEpisodeTallyQuery(ctx, shows, nil, 4, now, now, named)
		if err != nil {
			t.Fatal(err)
		}
		plan := explainPlanLines(t, ctx, c, query, args...)
		seek := "SEARCH e USING COVERING INDEX " + titleChildrenIndex + " (show_key=?)"
		if strings.Count(plan, seek) != 1 {
			t.Fatalf("expected one covering seek for canonical episodes, got %s", plan)
		}
	}
	c.titleIndexesMissing.Store(&map[string]bool{titleChildrenIndex: true})
	now := metadataDate("2026-01-04").Unix()
	query, args, err := c.airedEpisodeTallyQuery(ctx, shows, nil, 4, now, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(query, "INDEXED BY") {
		t.Fatal("tally must run before the children index is ready")
	}
	explainPlanLines(t, ctx, c, query, args...)
}
