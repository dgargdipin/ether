package catalog

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresBoundedSingleGenreCountKeepsVisibility(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL bounded genre total")
	}
	c, err := New(db, nil, config.Catalog{ReleaseMode: config.ModeDigital}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	past := now.AddDate(-3, 0, 0)
	seed := []core.Title{
		{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Alpha", Released: past, ContentRating: "PG", Genres: []string{"Drama", "Comedy"}},
		{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Beta", Released: past, ContentRating: "PG", Genres: []string{"Drama"}},
		{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "Gamma", Released: past, ContentRating: "G", Genres: []string{"Drama"}},
		{Key: core.MovieKey(4), Type: core.TypeMovie, Title: "Above rating cap", Released: past, ContentRating: "R", Genres: []string{"Drama"}},
		{Key: core.MovieKey(5), Type: core.TypeMovie, Title: "Another genre", Released: past, ContentRating: "PG", Genres: []string{"Comedy"}},
		{Key: core.MovieKey(6), Type: core.TypeMovie, Title: "Upcoming", Released: now.AddDate(0, 0, 30), ContentRating: "PG", Genres: []string{"Drama"}},
	}
	if err := c.upsertMany(t.Context(), seed, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, rating string
		want         int
	}{{name: "uncapped", want: 4}, {name: "PG", rating: "PG", want: 3}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stats := store.WithQueryStats(core.WithBoundedItemTotals(t.Context()))
			stats.TrackAllStatements()
			page, err := c.Browse(ctx, core.BrowseQuery{
				Filter: core.Filter{Type: core.TypeMovie, Genres: []string{"Drama"}, MaxContentRating: tc.rating},
				Sort:   core.SortTitle, Limit: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			if !page.TotalExact || page.Total != tc.want || len(page.Items) != 1 {
				t.Fatalf("page total = %d (exact %t), items = %d, want exact total %d and one item", page.Total, page.TotalExact, len(page.Items), tc.want)
			}
			for _, stmt := range stats.Statements() {
				if strings.Contains(stmt.SQL, "genre_keys CROSS JOIN LATERAL") {
					return
				}
			}
			t.Fatal("listing did not use the bounded genre count")
		})
	}
}
