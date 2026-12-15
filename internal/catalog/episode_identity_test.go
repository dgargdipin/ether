package catalog

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/reqmemo"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestEpisodeIdentityIncludesGenresAndAnimeKeywords(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	animeShow := core.ShowKey(37854)
	liveShow := core.ShowKey(111110)
	if err := c.UpsertTitle(ctx, core.Title{
		Key:      animeShow,
		Type:     core.TypeShow,
		Title:    "One Piece",
		Year:     1999,
		Language: "ja",
		Genres:   []string{"Action & Adventure", "Animation"},
		Keywords: []string{"anime", "pirate"},
		IDs:      core.IDs{TMDB: 37854},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertTitle(ctx, core.Title{
		Key:      liveShow,
		Type:     core.TypeShow,
		Title:    "One Piece",
		Year:     2023,
		Language: "en",
		Genres:   []string{"Action & Adventure", "Sci-Fi & Fantasy"},
		Keywords: []string{"live action", "pirate"},
		IDs:      core.IDs{TMDB: 111110},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertTitle(ctx, core.Title{
		Key:     core.EpisodeKey(111110, 1, 1),
		Type:    core.TypeEpisode,
		ShowKey: liveShow,
		Season:  1,
		Episode: 1,
		Title:   "Romance Dawn",
	}, true); err != nil {
		t.Fatal(err)
	}

	sibling := core.EpisodeKey(37854, 2, 4)
	if err := c.UpsertTitle(ctx, core.Title{
		Key: sibling, Type: core.TypeEpisode, ShowKey: animeShow, Season: 2, Episode: 4,
		Title: "The Long Journey", OriginalTitle: "La Longue Route",
	}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_alt_titles(key, title) VALUES (?, ?)`, sibling, "The Long Road"); err != nil {
		t.Fatal(err)
	}

	ctx, stats := store.WithQueryStats(WithEpisodeTitleReads(ctx))
	got, err := c.EpisodeIdentity(ctx, animeShow, core.EpisodeOrder{}, 1, 1, []string{"One Piece"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Genres, "Animation") || !slices.Equal(got.Keywords, []string{"anime"}) {
		t.Fatalf("show genres=%v keywords=%v, want Animation and [anime]", got.Genres, got.Keywords)
	}
	titles := got.StoredTitles[sibling]
	if len(got.StoredTitles) != 1 || len(titles) != 3 ||
		!slices.Contains(titles, "The Long Journey") || !slices.Contains(titles, "La Longue Route") || !slices.Contains(titles, "The Long Road") {
		t.Fatalf("stored titles = %v, want only the requested show's episode and its aliases", got.StoredTitles)
	}
	// Admission and menu ranking may ask with different aliases and episode
	// coordinates. The whole-show titles are shared across both lookups.
	if _, err := c.EpisodeIdentity(WithEpisodeTitleReads(ctx), animeShow, core.EpisodeOrder{}, 2, 4, []string{"ONE PIECE"}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range stats.Statements() {
		if strings.Contains(stmt.SQL, "WITH episodes AS") && stmt.Count > 1 {
			t.Fatalf("repeated stored episode title read: %d", stmt.Count)
		}
	}

	others := got.OtherShows["One Piece"]
	if len(others) != 1 {
		t.Fatalf("OtherShows = %+v, want 1 namesake", got.OtherShows)
	}
	if others[0].Year != 2023 || others[0].EpisodeTitle != "Romance Dawn" || others[0].Language != "en" {
		t.Fatalf("namesake = %+v", others[0])
	}
	if !slices.Equal(others[0].Genres, []string{"Action & Adventure", "Sci-Fi & Fantasy"}) || len(others[0].Keywords) != 0 {
		t.Fatalf("namesake genres=%v keywords=%v", others[0].Genres, others[0].Keywords)
	}
}

func BenchmarkEpisodeIdentityPlayback(b *testing.B) {
	db, err := store.OpenMemory(b.Context())
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		b.Fatal(err)
	}
	show := core.ShowKey(1)
	for i, name := range []string{"Tomb Raider King", "Tomb Raider", "King of Tombs", "Tomb-Raider King"} {
		if err := c.UpsertTitle(b.Context(), core.Title{Key: core.ShowKey(int64(i + 1)), Type: core.TypeShow, Title: name}, true); err != nil {
			b.Fatal(err)
		}
	}
	for _, scenario := range []struct {
		name            string
		unrelatedTitles int
	}{{"small", 0}, {"10k-unrelated", 10_000}} {
		if scenario.unrelatedTitles > 0 {
			if _, err := db.ExecContext(b.Context(), `WITH RECURSIVE ids(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM ids WHERE n<?)
				INSERT INTO catalog_titles(key,type,title) SELECT n+100,'show','Unrelated '||n FROM ids`, scenario.unrelatedTitles); err != nil {
				b.Fatal(err)
			}
		}
		b.Run(scenario.name, func(b *testing.B) {
			benchmarkEpisodeIdentityReads(b, c, show)
		})
	}
}

func benchmarkEpisodeIdentityReads(b *testing.B, c *Catalog, show core.RatingKey) {
	var queries int64
	b.ResetTimer()
	for b.Loop() {
		ctx, stats := store.WithQueryStats(reqmemo.With(b.Context()))
		for range 11 {
			if _, err := c.EpisodeIdentity(ctx, show, core.EpisodeOrder{}, 1, 12, []string{"Tomb Raider King", "Tomb Raider", "King of Tombs"}); err != nil {
				b.Fatal(err)
			}
		}
		queries += stats.Queries()
	}
	b.ReportMetric(float64(queries)/float64(b.N), "queries/op")
}
