package catalog

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHydrateAbsoluteEpisodes(t *testing.T) {
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	aired := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	show := core.Title{Key: core.ShowKey(100), Type: core.TypeShow, Title: "Anime", LeafCount: 177, Released: aired}
	gapped := core.Title{Key: core.ShowKey(200), Type: core.TypeShow, Title: "Gapped", Released: aired}
	season := func(sh core.Title, n, count int) core.Title {
		return core.Title{Key: core.SeasonKey(sh.Key.TMDB(), n), Type: core.TypeSeason, ShowKey: sh.Key, Season: n, ChildCount: count, Title: "Season", Released: aired}
	}
	titles := []core.Title{show, gapped,
		// Specials (season 0) never count towards absolute numbers.
		season(show, 0, 30), season(show, 1, 61), season(show, 2, 77), season(show, 3, 39),
		// Season 2 of the gapped show has no known size.
		season(gapped, 1, 12), season(gapped, 2, 0), season(gapped, 3, 12),
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	ep := func(sh core.Title, s, e int) core.Title {
		return core.Title{Key: core.EpisodeKey(sh.Key.TMDB(), s, e), Type: core.TypeEpisode, ShowKey: sh.Key, Season: s, Episode: e}
	}
	items := []core.Title{ep(show, 1, 7), ep(show, 3, 5), ep(show, 0, 2), ep(gapped, 3, 1), ep(gapped, 1, 3), ep(show, 3, 5)}
	if err := c.hydrateSlice(ctx, items); err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{7, 61 + 77 + 5, 0, 0, 3, 61 + 77 + 5} {
		wantCount := 0
		if items[i].ShowKey == show.Key {
			wantCount = show.LeafCount
		}
		if got := items[i].ShowEpisodeCount; got != wantCount {
			t.Errorf("item %d: show episode count %d, want %d", i, got, wantCount)
		}
		if got := items[i].AbsoluteEpisode; got != want {
			t.Errorf("item %d S%dE%d: absolute %d, want %d", i, items[i].Season, items[i].Episode, got, want)
		}
	}
}

// TestHydrateAbsoluteEpisodesInArcSeasons covers anime TMDB splits into
// story-arc seasons that keep absolute episode numbers ("One Piece"): the
// in-season number is already counted from the series start, so it must not
// have the prior seasons' total added again. A normally numbered season of
// the same show must still number additively.
func TestHydrateAbsoluteEpisodesInArcSeasons(t *testing.T) {
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	aired := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	show := core.Title{Key: core.ShowKey(37854), Type: core.TypeShow, Title: "One Piece", Released: aired}
	season := func(n, count int) core.Title {
		return core.Title{Key: core.SeasonKey(37854, n), Type: core.TypeSeason, ShowKey: show.Key, Season: n, ChildCount: count, Title: "Season", Released: aired}
	}
	titles := []core.Title{show,
		season(1, 61), season(2, 16),
		// Season 3 holds absolute episodes 78-82 (count 5): 78 > 5, so the
		// number is absolute and must stay 78, not 61+16+78 = 155.
		season(3, 5),
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	ep := func(s, e int) core.Title {
		return core.Title{Key: core.EpisodeKey(37854, s, e), Type: core.TypeEpisode, ShowKey: show.Key, Season: s, Episode: e}
	}
	items := []core.Title{ep(3, 78), ep(3, 82), ep(1, 5), ep(2, 3)}
	if err := c.hydrateSlice(ctx, items); err != nil {
		t.Fatal(err)
	}
	// Arc season 3 numbers are already absolute; season 1/2 stay additive.
	for i, want := range []int{78, 82, 5, 61 + 3} {
		if got := items[i].AbsoluteEpisode; got != want {
			t.Errorf("item %d S%dE%d: absolute %d, want %d", i, items[i].Season, items[i].Episode, got, want)
		}
	}
}

func TestHydrateSeasonParentsDoesNotReadSiblingSeasons(t *testing.T) {
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	show := core.Title{Key: core.ShowKey(100), Type: core.TypeShow, Title: "Parent", ContentRating: "PG", Keywords: []string{"inherited"}, AlternativeTitles: []string{"Alias"}, Released: time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)}
	titles := []core.Title{show}
	for n := 1; n <= 3; n++ {
		titles = append(titles, core.Title{Key: core.SeasonKey(100, n), Type: core.TypeSeason, ShowKey: show.Key, Season: n, ChildCount: 10, Released: show.Released})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	items := []core.Title{titles[1], titles[2]}
	if err := c.hydrateShows(ctx, items); err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.ShowTitle != "Parent" || item.ContentRating != "PG" || !slices.Equal(item.Keywords, []string{"inherited"}) || !slices.Equal(item.ShowAlternativeTitles, []string{"Alias"}) {
			t.Fatalf("lost inherited policy or display facts: %+v", item)
		}
	}

	other := core.ShowKey(200)
	if err := c.upsertMany(context.Background(), []core.Title{
		{Key: other, Type: core.TypeShow, Title: "Numbered", ContentRating: "TV-14", Released: show.Released},
		{Key: core.SeasonKey(200, 1), Type: core.TypeSeason, ShowKey: other, Season: 1, ChildCount: 7, Released: show.Released},
		{Key: core.SeasonKey(200, 2), Type: core.TypeSeason, ShowKey: other, Season: 2, ChildCount: 9, Released: show.Released},
	}, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	mixed := []core.Title{titles[1], {Key: core.EpisodeKey(200, 2, 3), Type: core.TypeEpisode, ShowKey: other, Season: 2, Episode: 3}}
	if err := c.hydrateShows(context.Background(), mixed); err != nil {
		t.Fatal(err)
	}
	if mixed[0].ContentRating != "PG" || mixed[0].ShowTitle != "Parent" || !slices.Equal(mixed[0].Keywords, []string{"inherited"}) || !slices.Equal(mixed[0].ShowAlternativeTitles, []string{"Alias"}) || mixed[1].AbsoluteEpisode != 10 || mixed[1].ContentRating != "TV-14" || mixed[1].ShowTitle != "Numbered" {
		t.Fatalf("mixed page lost policy, presentation or numbering: %+v", mixed)
	}
}

type shippudenTVDBSource struct{ layoutSource }

func (shippudenTVDBSource) Lookup(_ context.Context, ref core.ProviderRef) (*core.Title, error) {
	switch ref.ID {
	case "79824":
		// TVDB /series/{id}/extended carries no ChildCount or LeafCount.
		return &core.Title{
			Type:          core.TypeShow,
			IDs:           core.IDs{TMDB: 31910, TVDB: 79824, IMDB: "tt0988824"},
			Title:         "Naruto Shippūden",
			OriginalTitle: "ナルト 疾風伝",
			Language:      "ja",
			Genres:        []string{"Animation"},
			Released:      metadataDate("2007-02-15"),
			Status:        "Ended",
		}, nil
	case "99999":
		return &core.Title{
			Type:          core.TypeShow,
			IDs:           core.IDs{TVDB: 99999},
			Title:         "Pure TVDB Anime",
			OriginalTitle: "純TVDBアニメ",
			Language:      "ja",
			Genres:        []string{"Animation"},
			Released:      metadataDate("2007-02-15"),
			Status:        "Ended",
		}, nil
	}
	return nil, core.ErrNotFound
}

func (shippudenTVDBSource) FindByExternalID(_ context.Context, ids core.IDs, typ core.MediaType) ([]core.MetadataHit, error) {
	if typ == core.TypeShow && ids.TVDB == 79824 {
		return []core.MetadataHit{{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: "79824", Type: core.TypeShow}}}, nil
	}
	return nil, nil
}

func (shippudenTVDBSource) Seasons(_ context.Context, ref core.ProviderRef, _ core.EpisodeOrder) ([]core.SeasonSummary, error) {
	if ref.ID == "99999" {
		return []core.SeasonSummary{
			{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: "9001", Type: core.TypeSeason}, Season: 1, Title: "Season 1", AirDate: "2007-02-15", EpisodeCount: -1},
			{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: "9005", Type: core.TypeSeason}, Season: 5, Title: "Season 5", AirDate: "2009-12-17", EpisodeCount: -1},
		}, nil
	}
	// TVDB has 22 seasons (two more than TMDB's 20), and TVDB season summaries
	// report EpisodeCount = -1 until individual season episodes are fetched.
	out := make([]core.SeasonSummary, 22)
	for i := range out {
		out[i] = core.SeasonSummary{
			Ref:          core.ProviderRef{Source: core.MetadataTVDB, ID: fmt.Sprint(8000 + i + 1), Type: core.TypeSeason},
			Season:       i + 1,
			Title:        fmt.Sprintf("Season %d", i+1),
			AirDate:      "2007-02-15",
			EpisodeCount: -1,
		}
	}
	return out, nil
}

func (shippudenTVDBSource) Episodes(_ context.Context, ref core.ProviderRef, _ core.EpisodeOrder, season int) ([]core.EpisodeDetail, error) {
	if ref.ID == "99999" {
		if season == 1 {
			return []core.EpisodeDetail{{
				Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: "9101", Type: core.TypeEpisode},
				IDs: core.IDs{TVDB: 9101}, Season: 1, Episode: 1, Absolute: 1,
				Title: "Homecoming", AirDate: "2007-02-15", RuntimeMinutes: 24,
			}}, nil
		}
		if season == 5 {
			return []core.EpisodeDetail{
				{
					Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: "9503", Type: core.TypeEpisode},
					IDs: core.IDs{TVDB: 9503}, Season: 5, Episode: 3, Absolute: 91,
					Title: "Orochimaru's Inheritance", AirDate: "2010-01-07", RuntimeMinutes: 24,
				},
				{
					Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: "9524", Type: core.TypeEpisode},
					IDs: core.IDs{TVDB: 9524}, Season: 5, Episode: 24, Absolute: 112,
					Title: "A Place to Return To", AirDate: "2010-06-03", RuntimeMinutes: 24,
				},
			}, nil
		}
		return nil, nil
	}
	if season != 5 {
		return nil, nil
	}
	return []core.EpisodeDetail{{
		Ref:            core.ProviderRef{Source: core.MetadataTVDB, ID: "79824091", Type: core.TypeEpisode},
		IDs:            core.IDs{TVDB: 79824091},
		Season:         5,
		Episode:        3,
		Absolute:       91,
		Title:          "Orochimaru's Inheritance",
		AirDate:        "2010-01-07",
		RuntimeMinutes: 24,
	}}, nil
}

func TestTVDBRefreshAndOrderProjectionPreserveShowEpisodeCount(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.MetadataSources().Register(shippudenTVDBSource{})
	official := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	c.SetMetadataSourceDefault(func(context.Context, *core.Title) (core.MetadataSourceID, error) {
		return core.MetadataTVDB, nil
	})
	c.SetEpisodeOrderDefault(func(context.Context, *core.Title) (EffectiveEpisodeOrder, error) {
		return EffectiveEpisodeOrder{LibraryDefault: official, LibraryID: 1}, nil
	})

	showKey := core.ShowKey(31910)
	// Seed mirrored TMDB show (LeafCount: 500 across 20 seasons of 25 episodes).
	titles := []core.Title{{
		Key:           showKey,
		Type:          core.TypeShow,
		IDs:           core.IDs{TMDB: 31910, TVDB: 79824, IMDB: "tt0988824"},
		Title:         "Naruto Shippūden",
		OriginalTitle: "ナルト 疾風伝",
		Language:      "ja",
		Genres:        []string{"Animation"},
		Keywords:      []string{"anime"},
		ChildCount:    20,
		LeafCount:     500,
		Released:      metadataDate("2007-02-15"),
	}}
	for n := 1; n <= 20; n++ {
		titles = append(titles, core.Title{
			Key:        core.SeasonKey(31910, n),
			Type:       core.TypeSeason,
			IDs:        core.IDs{TMDB: int64(3191000 + n)},
			ShowKey:    showKey,
			Season:     n,
			Title:      fmt.Sprintf("Season %d", n),
			ChildCount: 25,
			LeafCount:  25,
			Released:   metadataDate("2007-02-15"),
		})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}

	// Refreshing show details from TVDB (which returns ChildCount=0, LeafCount=0)
	// must NOT overwrite catalog_titles.leaf_count=500 to 0.
	if _, err := c.Get(ctx, showKey); err != nil {
		t.Fatal(err)
	}
	var storedLeaf int
	if err := db.QueryRowContext(ctx, `SELECT leaf_count FROM catalog_titles WHERE key=?`, showKey).Scan(&storedLeaf); err != nil {
		t.Fatal(err)
	}
	if storedLeaf != 500 {
		t.Fatalf("catalog_titles.leaf_count after TVDB refresh = %d, want 500", storedLeaf)
	}

	seasons, err := c.Children(ctx, showKey)
	if err != nil {
		t.Fatal(err)
	}
	var season5Key core.RatingKey
	for _, s := range seasons {
		if s.Season == 5 {
			season5Key = s.Key
		}
	}
	if season5Key == 0 {
		t.Fatalf("TVDB season 5 missing from %+v", seasons)
	}
	episodes, err := c.Children(ctx, season5Key)
	if err != nil || len(episodes) != 1 {
		t.Fatalf("season 5 episodes = %+v, err=%v", episodes, err)
	}
	epKey := episodes[0].Key
	got, err := c.Get(ctx, epKey)
	if err != nil {
		t.Fatal(err)
	}
	if got.Season != 5 || got.Episode != 3 || got.AbsoluteEpisode != 91 || got.ShowEpisodeCount != 500 {
		t.Fatalf("Get(S05E03) = S%02dE%02d abs=%d total=%d, want S05E03 abs=91 total=500",
			got.Season, got.Episode, got.AbsoluteEpisode, got.ShowEpisodeCount)
	}

	// Simulate an existing pre-fix database where an earlier TVDB refresh had
	// already wiped catalog_titles.leaf_count to 0 while TVDB stub seasons 21..22
	// (child_count=0) are also present in catalog_titles.
	if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET leaf_count=0, child_count=0 WHERE key=?`, showKey); err != nil {
		t.Fatal(err)
	}
	c.writeGen.Add(1)
	recovered, err := c.RefreshStoredTitle(ctx, epKey)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.ShowEpisodeCount != 500 || recovered.AbsoluteEpisode != 91 {
		t.Fatalf("recovered S05E03 after pre-wiped leaf_count = abs=%d total=%d, want abs=91 total=500",
			recovered.AbsoluteEpisode, recovered.ShowEpisodeCount)
	}

	// Pure TVDB-only show (allocated key, no TMDB seasons):
	// - When only Season 1 (abs 1) is materialized and Season 5 is unfetched, total stays 0 (unknown).
	// - Once Season 5 (abs 91..112) is materialized, maxAbs=112 proves 3-digit series width.
	tvdbShow, err := c.MaterializeSourceTitle(ctx, core.ProviderRef{Source: core.MetadataTVDB, ID: "99999", Type: core.TypeShow})
	if err != nil {
		t.Fatal(err)
	}
	tvdbSeasons, err := c.Children(ctx, tvdbShow.Key)
	if err != nil || len(tvdbSeasons) != 2 {
		t.Fatalf("pure TVDB seasons = %+v, err=%v", tvdbSeasons, err)
	}
	s1Eps, err := c.Children(ctx, tvdbSeasons[0].Key)
	if err != nil || len(s1Eps) != 1 {
		t.Fatalf("pure TVDB S1 episodes = %+v, err=%v", s1Eps, err)
	}
	if s1Eps[0].ShowEpisodeCount != 0 {
		t.Fatalf("partially materialized pure TVDB S1 ShowEpisodeCount = %d, want 0 (unknown)", s1Eps[0].ShowEpisodeCount)
	}
	s5Eps, err := c.Children(ctx, tvdbSeasons[1].Key)
	if err != nil || len(s5Eps) != 2 {
		t.Fatalf("pure TVDB S5 episodes = %+v, err=%v", s5Eps, err)
	}
	s5Ep3, err := c.Get(ctx, s5Eps[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if s5Ep3.AbsoluteEpisode != 91 || s5Ep3.ShowEpisodeCount < 100 {
		t.Fatalf("pure TVDB S05E03 = abs=%d total=%d, want abs=91 total>=100", s5Ep3.AbsoluteEpisode, s5Ep3.ShowEpisodeCount)
	}
}
