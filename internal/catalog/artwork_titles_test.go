package catalog

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestArtworkTitlesDoesNotProbeMissingEpisodesIndividually(t *testing.T) {
	c := newChunkTestCatalog(t)
	keys := make([]core.RatingKey, 150)
	for i := range keys {
		keys[i] = core.EpisodeKey(int64(i+1), 1, 1)
	}
	ctx, stats := store.WithQueryStats(t.Context())
	got, err := c.ArtworkTitles(ctx, keys)
	if err != nil || len(got) != 0 {
		t.Fatalf("missing episode artwork: %v, %v", got, err)
	}
	if stats.Queries() > 4 {
		t.Fatalf("missing episode artwork issued %d queries for %d keys", stats.Queries(), len(keys))
	}
}
