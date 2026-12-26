package catalog

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func TestRootSearchOrderBeforeAndAfterSnapshotPublication(t *testing.T) {
	c, _ := coldSpellTestCatalog(t)
	defer c.Close()
	ctx := core.WithExplicitSearch(core.WithLocalResponse(t.Context()))
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	star, watch, infix, folded, outside := core.MovieKey(20), core.ShowKey(21), core.MovieKey(22), core.MovieKey(23), core.MovieKey(24)
	titles := []core.Title{
		{Key: star, Type: core.TypeMovie, Title: "Star", Popularity: 10, Released: released},
		{Key: watch, Type: core.TypeShow, Title: "Star Watch", Released: released},
		{Key: infix, Type: core.TypeMovie, Title: "Northstar", Released: released},
		{Key: folded, Type: core.TypeMovie, Title: "S.T.A.R.", Released: released},
	}
	var prefixes []core.RatingKey
	for i := range 20 {
		key := core.MovieKey(int64(100 + i))
		titles = append(titles, core.Title{
			Key: key, Type: core.TypeMovie, Title: fmt.Sprintf("Star Signal %02d", i), Popularity: 2, Released: released,
		})
		prefixes = append(prefixes, key)
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	c.RunPostgresStoredLexicon(ctx)
	if ready, err := c.StoredSearchReady(ctx); err != nil || !ready {
		t.Fatal("stored search is still pending")
	}
	tail := &tailBuilder{day: c.now()}
	tail.add(false, tmdb.ExportRow{ID: 24, Popularity: 1}, "Star Beacon")
	names := &namesBuilder{}
	names.add(outside, "Star Beacon", released, "", tailPosterNone)
	c.setTailIndex(tail.build(names.build()))

	checkOrder := func(state string, want []core.RatingKey) {
		t.Helper()
		got, err := c.Search(ctx, "star", nil, 25)
		if err != nil {
			t.Fatalf("%s search: %v", state, err)
		}
		keys := make([]core.RatingKey, 0, len(got))
		for _, title := range got {
			keys = append(keys, title.Key)
		}
		if !slices.Equal(keys, want) {
			t.Fatalf("%s search returned %v, want %v", state, keys, want)
		}
	}

	// Use the retry deadline to hold the snapshot absent without racing the
	// first wait. The literal window includes the infix and the tail result.
	c.searchIx.next = c.now().Add(time.Hour)
	literal := append([]core.RatingKey{star, core.MovieKey(5)}, prefixes...)
	checkOrder("cold", append(literal, watch, outside, infix))

	c.searchIx.next = time.Time{}
	waitSearchIndex(t, c, ctx)
	ranked := append([]core.RatingKey{star, folded, core.MovieKey(5)}, prefixes...)
	checkOrder("warm", append(ranked, watch, outside))
}
