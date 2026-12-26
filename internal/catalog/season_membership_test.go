package catalog

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func TestCanonicalEpisodeMembershipRepairsACompleteMirror(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := metadataDate("2026-01-01")
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	const tmdbID = 501
	show := core.Title{Key: core.ShowKey(tmdbID), Type: core.TypeShow, IDs: core.IDs{TMDB: tmdbID},
		ChildCount: 3, Title: "Renumbered show", Released: metadataDate("2020-01-01")}
	if err := c.UpsertDetailedTitle(ctx, show); err != nil {
		t.Fatal(err)
	}
	for _, season := range []int{1, 2} {
		if err := c.UpsertDetailedTitle(ctx, core.Title{
			Key: core.SeasonKey(tmdbID, season), Type: core.TypeSeason, ShowKey: show.Key, Season: season,
			IDs: core.IDs{TMDB: int64(510 + season)}, ChildCount: 1, Released: show.Released,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, season := range []int{0, 1, 2, 3} {
		if err := c.UpsertDetailedTitle(ctx, core.Title{
			Key: core.EpisodeKey(tmdbID, season, 1), Type: core.TypeEpisode, ShowKey: show.Key, Season: season,
			Episode: 1, IDs: core.IDs{TMDB: int64(530 + season)}, Title: "Episode", Released: show.Released,
		}); err != nil {
			t.Fatal(err)
		}
	}
	orphan := core.EpisodeKey(tmdbID, 3, 1)
	second := core.EpisodeKey(tmdbID, 2, 1)
	if _, err := db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count) VALUES (1,?,1)`, orphan); err != nil {
		t.Fatal(err)
	}

	assert := func(want []int, absent bool) {
		t.Helper()
		seasons, err := c.Children(ctx, show.Key)
		if err != nil {
			t.Fatal(err)
		}
		episodes, err := c.storedShowEpisodes(ctx, show.Key)
		if err != nil {
			t.Fatal(err)
		}
		children, err := c.Grandchildren(ctx, show.Key)
		if err != nil {
			t.Fatal(err)
		}
		for label, titles := range map[string][]core.Title{"season list": seasons, "season episodes": children, "all episodes": episodes} {
			var got []int
			for _, title := range titles {
				got = append(got, title.Season)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("%s has seasons %v, want %v", label, got, want)
			}
		}
		layout, err := c.EpisodeLayout(ctx, show.Key)
		if err != nil {
			t.Fatal(err)
		}
		var coords []int
		for _, ep := range layout.Episodes {
			coords = append(coords, ep.Season)
			if ep.ParentKey != core.SeasonKey(tmdbID, ep.Season) {
				t.Fatalf("wrong parent for %+v", ep)
			}
		}
		if !slices.Equal(coords, want) {
			t.Fatalf("episode layout %v, want %v", coords, want)
		}
		release, err := c.ReleaseEpisodeLayout(ctx, show.Key)
		if err != nil {
			t.Fatal(err)
		}
		if _, found := release.Numbers[core.EpisodeNumber{Season: 3, Episode: 1}]; found == absent {
			t.Fatalf("release numbering membership = %t, want %t", found, !absent)
		}
		next, err := c.NextStoredEpisode(ctx, second)
		if absent && !errors.Is(err, core.ErrNotFound) || !absent && (err != nil || next.Key != orphan) {
			t.Fatalf("successor with complete membership %t: %+v %v", absent, next, err)
		}
	}
	assert([]int{0, 1, 2, 3}, false)
	var available tmdb.TVDetails
	available.ID, available.NumberOfSeasons = tmdbID, 2
	available.Seasons = []tmdb.SeasonSummary{
		{ID: 511, SeasonNumber: 1, EpisodeCount: 1, AirDate: "2020-01-01"},
		{ID: 512, SeasonNumber: 2, EpisodeCount: 1, AirDate: "2020-01-01"},
	}
	refreshed := show
	refreshed.ChildCount = available.NumberOfSeasons
	if err := c.storeShowDetails(ctx, refreshed, &available); err != nil {
		t.Fatal(err)
	}
	assert([]int{0, 1, 2}, true)

	stored, err := c.StoredTitle(ctx, orphan)
	if err != nil || stored.Key != orphan || stored.IDs.TMDB != 533 {
		t.Fatalf("orphan playback identity changed: %+v %v", stored, err)
	}
	var watched int
	if err := db.QueryRowContext(ctx, `SELECT view_count FROM state_watch WHERE user_id=1 AND rating_key=?`, orphan).Scan(&watched); err != nil || watched != 1 {
		t.Fatalf("orphan playback state changed: %d %v", watched, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET attached_source=1 WHERE key=?`, orphan); err != nil {
		t.Fatal(err)
	}
	attached, err := c.storedShowEpisodes(ctx, show.Key)
	if err != nil || !slices.ContainsFunc(attached, func(title core.Title) bool { return title.Key == orphan }) {
		t.Fatalf("locally attached episode lost its listing: %+v %v", attached, err)
	}
}
