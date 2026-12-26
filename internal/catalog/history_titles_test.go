package catalog

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRankedHistoryTitlesBatchesYearChecks(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	ctx := t.Context()
	movies := upsertGenreMovies(t, ctx, c, 5)
	keys := []core.RatingKey{movies[4].Key, movies[3].Key, core.MovieKey(99), movies[2].Key, movies[1].Key, movies[0].Key}

	census := store.StartCensus()
	defer census.Stop()
	titles := c.RankedHistoryTitles(ctx, keys)
	if len(titles) != len(movies) {
		t.Fatalf("got %d titles, want %d", len(titles), len(movies))
	}
	for i, title := range titles {
		want := movies[len(movies)-1-i]
		if title.Key != want.Key || !title.Released.Equal(want.Released) {
			t.Fatalf("row %d = %s released %s, want %s released %s", i, title.Key, title.Released, want.Key, want.Released)
		}
	}
	if idle := c.BackgroundIdle(); idle != nil {
		select {
		case <-idle:
		case <-time.After(5 * time.Second):
			t.Fatal("year checker did not finish")
		}
	}
	var reads, rows int64
	for _, origin := range census.Origins() {
		if origin.Origin != "catalogue year correction" {
			continue
		}
		for _, stmt := range origin.SQL {
			if strings.Contains(stmt.SQL, "year_source, detail, released_ts FROM catalog_titles WHERE key IN") {
				reads += stmt.Count
				rows += stmt.Rows
			}
		}
	}
	if reads != 1 || rows != int64(len(movies)) {
		t.Fatalf("year eligibility read %d rows in %d statements, want %d rows in one statement", rows, reads, len(movies))
	}
}
