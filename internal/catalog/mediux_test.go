package catalog

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestMediUXProviderMappingUsesStoredAiredCoordinates(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	catalog, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	show, season, episode := core.ShowKey(101), core.SeasonKey(101, 0), core.EpisodeKey(101, 0, 4)
	for _, row := range []struct {
		key     core.RatingKey
		typ     core.MediaType
		tmdb    int
		tvdb    int
		episode int
		adult   int
	}{
		{show, core.TypeShow, 101, 501, 0, 0},
		{season, core.TypeSeason, 102, 0, 0, 0},
		{episode, core.TypeEpisode, 103, 0, 4, 0},
		{core.EpisodeKey(101, 0, 5), core.TypeEpisode, 104, 0, 5, 1},
		{core.ShowKey(105), core.TypeShow, 105, 501, 0, 0},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,show_key,tmdb_id,tvdb,season,episode,adult)
			VALUES(?,?,?,?,?,0,?,?)`, row.key, string(row.typ), show, row.tmdb, row.tvdb, row.episode, row.adult); err != nil {
			t.Fatal(err)
		}
	}

	tmdb, err := catalog.ArtworkProviderKeys(ctx, "tmdb", core.TypeShow, []int64{101, 102})
	if err != nil || !slices.Equal(tmdb[101], []core.RatingKey{show}) || len(tmdb[102]) != 0 {
		t.Fatalf("TMDB matches = %v, error %v", tmdb, err)
	}
	tvdb, err := catalog.ArtworkProviderKeys(ctx, "tvdb", core.TypeShow, []int64{501})
	if err != nil || !slices.Equal(tvdb[501], []core.RatingKey{show, core.ShowKey(105)}) {
		t.Fatalf("TVDB ambiguity lost: %v, error %v", tvdb, err)
	}
	specials, card, excluded := ArtworkAiredCoordinate{show, 0, 0}, ArtworkAiredCoordinate{show, 0, 4}, ArtworkAiredCoordinate{show, 0, 5}
	matches, err := catalog.ArtworkAiredKeys(ctx, []ArtworkAiredCoordinate{specials, card, excluded})
	if err != nil || !slices.Equal(matches[specials], []ArtworkAiredMatch{{season, 102}}) ||
		!slices.Equal(matches[card], []ArtworkAiredMatch{{episode, 103}}) || len(matches[excluded]) != 0 {
		t.Fatalf("S00 matches = %v, error %v", matches, err)
	}
}
