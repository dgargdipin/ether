package catalog

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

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

func TestEpisodeIdentityPageMatchesSingleReads(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	upsert := func(title core.Title) {
		t.Helper()
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const nativeAlias = "FRØKEN"
	const releaseAlias = "The Other Door"
	namesake := core.ShowKey(3899)
	upsert(core.Title{Key: namesake, Type: core.TypeShow, Title: "Other Show", OriginalTitle: "Frøken",
		Language: "da", Year: 2015, Genres: []string{"Drama"}, Keywords: []string{"animation", "ignored"},
		Released: time.Now().AddDate(10, 0, 0)})
	exec(`INSERT INTO catalog_release_names(name,key) VALUES('other door',?)`, namesake)
	for episode, title := range []string{"Different Pilot", "Another Ending"} {
		upsert(core.Title{Key: core.EpisodeKey(3899, 1, episode+1), Type: core.TypeEpisode, ShowKey: namesake,
			Season: 1, Episode: episode + 1, Title: title})
	}

	var requests []EpisodeIdentityRequest
	for i := range 12 {
		id := int64(3800 + i)
		show := core.ShowKey(id)
		name := fmt.Sprintf("Page Series %d", i)
		upsert(core.Title{Key: show, Type: core.TypeShow, Title: name, Genres: []string{"Comedy", "Animation"},
			Keywords: []string{"ignored", "Anime"}})
		upsert(core.Title{Key: core.SeasonKey(id, 1), Type: core.TypeSeason, ShowKey: show, Season: 1, Title: "Base Season"})
		order := core.EpisodeOrder{}
		if i%2 != 0 {
			order = core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
			exec(`INSERT INTO catalog_order_seasons(show_key,provider,order_kind,season,season_key,title,summary,poster,air_date,episode_count,fetched_at)
				VALUES(?,'tvdb','aired',1,?,'Ordered Season','','','',2,0)`, show, core.SeasonKey(id, 1))
		}
		for episode, title := range []string{"Page Pilot", "Page Finale"} {
			key := core.EpisodeKey(id, 1, episode+1)
			upsert(core.Title{Key: key, Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: episode + 1,
				Title: title, OriginalTitle: "Original " + title, EnglishTitle: "English " + title})
			exec(`INSERT INTO catalog_alt_titles(key,title) VALUES(?,?)`, key, "Alternate "+title)
			requests = append(requests, EpisodeIdentityRequest{Show: show, Order: order, Season: 1, Episode: episode + 1,
				Names: []string{name, nativeAlias, releaseAlias}})
		}
	}

	read := func(ctx context.Context, req EpisodeIdentityRequest) core.EpisodeIdentity {
		t.Helper()
		facts, err := c.EpisodeIdentity(ctx, req.Show, req.Order, req.Season, req.Episode, req.Names)
		if err != nil {
			t.Fatal(err)
		}
		return facts
	}
	for _, size := range []int{9, len(requests)} {
		readCtx, stats := store.WithQueryStats(ctx)
		page := c.WithEpisodeIdentityPage(readCtx, requests[:size])
		for i, req := range requests[:size] {
			got, want := read(page, req), read(ctx, req)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("page size %d item %d: got %+v, want %+v", size, i, got, want)
			}
			season := "Base Season"
			if req.Order.Source != "" {
				season = "Ordered Season"
			}
			if got.Seasons[1] != season || len(got.Episodes) != 1 || got.Episodes[req.Episode] != "" ||
				len(got.StoredTitles) != 2 || !slices.Equal(got.Keywords, []string{"Anime"}) {
				t.Fatalf("item %d lost season, sibling, stored subtitle or tag facts: %+v", i, got)
			}
			for _, name := range []string{nativeAlias, releaseAlias} {
				others := got.OtherShows[name]
				episode := []string{"Different Pilot", "Another Ending"}[req.Episode-1]
				if len(others) != 1 || others[0].EpisodeTitle != episode ||
					others[0].Language != "da" || !others[0].Upcoming ||
					!slices.Equal(others[0].Keywords, []string{"animation"}) {
					t.Fatalf("item %d alias %q lost its namesake: %+v", i, name, others)
				}
			}
		}
		if got := stats.Queries(); got != 6 {
			t.Fatalf("page size %d used %d statements, want six identity families", size, got)
		}
	}

	// A differently spelled alias discovered during ranking keeps the exact
	// name in OtherShows and reuses the page's season and subtitle facts.
	readCtx, stats := store.WithQueryStats(ctx)
	page := c.WithEpisodeIdentityPage(readCtx, requests)
	missing := requests[0]
	missing.Names = []string{"Frøken", releaseAlias}
	if got, want := read(page, missing), read(ctx, missing); !reflect.DeepEqual(got, want) {
		t.Fatalf("late alias lookup differs: got %+v, want %+v", got, want)
	}
	if got := stats.Queries(); got != 9 {
		t.Fatalf("page plus late alias used %d statements, want six page reads and three alias reads", got)
	}

	// Exclude the target before applying the per-arm cap and keep every
	// remaining namesake under the exact requested spelling.
	crowded := requests[0]
	crowded.Names = []string{"Crowded Name"}
	exec(`INSERT INTO catalog_release_names(name,key) VALUES('crowded name',?)`, crowded.Show)
	for i := range 17 {
		key := core.ShowKey(int64(3920 + i))
		upsert(core.Title{Key: key, Type: core.TypeShow, Title: fmt.Sprintf("Distinct Name %d", i), Year: 2000 + i})
		exec(`INSERT INTO catalog_release_names(name,key) VALUES('crowded name',?)`, key)
	}
	crowdedPage := c.WithEpisodeIdentityPage(ctx, []EpisodeIdentityRequest{crowded, requests[1]})
	gotCrowded := read(crowdedPage, crowded)
	if others := gotCrowded.OtherShows["Crowded Name"]; len(others) != 16 ||
		slices.ContainsFunc(others, func(other core.EpisodeNamesake) bool { return other.Year == 0 }) {
		t.Fatalf("namesake cap or self exclusion changed: %+v", others)
	}
	if want := read(ctx, crowded); !reflect.DeepEqual(gotCrowded, want) {
		t.Fatalf("capped namesakes differ: got %+v, want %+v", gotCrowded, want)
	}

	// A catalogue write stales the page even when the caller still holds it.
	upsert(core.Title{Key: namesake, Type: core.TypeShow, Title: "Other Show", OriginalTitle: "Frøken", Language: "sv"})
	got := read(page, requests[0])
	if others := got.OtherShows[nativeAlias]; len(others) != 1 || others[0].Language != "sv" {
		t.Fatalf("catalogue update did not replace the page facts: %+v", others)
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
