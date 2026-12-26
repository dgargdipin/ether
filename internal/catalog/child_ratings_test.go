package catalog

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
)

// Seasons and episodes stored without a rating take their series' rating
// rank when written and when the series rating changes.
func TestChildRatingRankTracksSeriesWrites(t *testing.T) {
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	for id := int64(1); id <= 2; id++ {
		rating := "TV-14"
		if id%2 == 0 {
			rating = "TV-MA"
		}
		show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: "Show", ContentRating: rating, ContentRatingSource: "tmdb:US"}
		if err := c.upsert(ctx, show, upsertOpts{browsable: true}); err != nil {
			t.Fatal(err)
		}
		for _, child := range []core.Title{
			{Key: core.SeasonKey(id, 1), Type: core.TypeSeason, ShowKey: show.Key, Season: 1, Title: "Season 1"},
			{Key: core.EpisodeKey(id, 1, 1), Type: core.TypeEpisode, ShowKey: show.Key, Season: 1, Episode: 1, Title: "Pilot"},
		} {
			if err := c.upsert(ctx, child, upsertOpts{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	var rank int
	key := int64(core.SeasonKey(2, 1))
	if err := c.db.QueryRowContext(ctx, `SELECT content_rating_rank FROM catalog_titles WHERE key=?`, key).Scan(&rank); err != nil ||
		rank != int(contentrating.LevelOf("TV-MA")) {
		t.Fatalf("season rank = %d, %v", rank, err)
	}
	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET content_rating='TV-Y',content_rating_rank=? WHERE key=?`,
		int(contentrating.LevelOf("TV-Y")), int64(core.ShowKey(2))); err != nil {
		t.Fatal(err)
	}
	if err := c.db.QueryRowContext(ctx, `SELECT content_rating_rank FROM catalog_titles WHERE key=?`, key).Scan(&rank); err != nil ||
		rank != int(contentrating.LevelOf("TV-Y")) {
		t.Fatalf("season rank after show update = %d, %v", rank, err)
	}
}
