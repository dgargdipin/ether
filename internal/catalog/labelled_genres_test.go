package catalog

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestLabelledGenreFacetReusesExactCountsUntilVisibilityChanges(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite genre count cache")
	}
	now := time.Unix(1_800_000_000, 0)
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	movie1, movie2, show := core.MovieKey(1), core.MovieKey(2), core.ShowKey(3)
	exec(`INSERT INTO catalog_titles(key,type,title,browsable,released_ts) VALUES
		(?,'movie','First',1,?),(?,'movie','Second',1,?),(?,'show','Show',1,?)`,
		movie1, now.Unix()-60, movie2, now.Unix()-60, show, now.Unix()-60)
	exec(`INSERT INTO catalog_genres(key,genre) VALUES (?,'Drama'),(?,'Drama'),(?,'History'),(?,'Documentary')`, movie1, movie2, movie2, show)
	read := func(f core.Filter, aggregate bool, want ...core.FacetValue) {
		t.Helper()
		measured, stats := store.WithQueryStats(ctx)
		stats.TrackAllStatements()
		values, err := c.FacetFilter(measured, f, "genre")
		if err != nil || !reflect.DeepEqual(values, want) {
			t.Fatalf("genre facet %+v: %+v (%v), want %+v", f.Type, values, err, want)
		}
		var counted bool
		for _, statement := range stats.Statements() {
			counted = counted || strings.Contains(statement.SQL, "FROM catalog_genres")
		}
		if counted != aggregate {
			t.Fatalf("saw genre aggregate %t, want %t", counted, aggregate)
		}
	}
	genre := func(name string, count int) core.FacetValue {
		return core.FacetValue{Key: name, Title: name, Count: count}
	}
	movies := core.Filter{Type: core.TypeMovie, ExcludeCollectionNames: []string{"hidden"}}
	shows := core.Filter{Type: core.TypeShow, ExcludeCollectionNames: []string{"hidden"}}
	read(movies, true, genre("Drama", 2), genre("History", 1))
	read(shows, true, genre("Documentary", 1))
	read(movies, false, genre("Drama", 2), genre("History", 1))
	read(shows, false, genre("Documentary", 1))

	exec(`UPDATE catalog_titles SET content_rating='G', content_rating_rank=? WHERE key=?`, contentrating.EnforceLevelOf("G"), movie1)
	exec(`UPDATE catalog_titles SET content_rating='PG', content_rating_rank=? WHERE key=?`, contentrating.EnforceLevelOf("PG"), movie2)
	first, second := movies, movies
	first.CatalogViewerID, first.MaxContentRating = 7, "G"
	second.CatalogViewerID, second.MaxContentRating = 8, "PG"
	read(first, true, genre("Drama", 1))
	read(second, true, genre("Drama", 2), genre("History", 1))
	read(first, false, genre("Drama", 1))
	read(second, false, genre("Drama", 2), genre("History", 1))
	second.MaxContentRating = "G"
	read(second, true, genre("Drama", 1))
	read(second, false, genre("Drama", 1))
	read(first, false, genre("Drama", 1))

	// The owner tag write bypasses the catalogue's in-memory generation.
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES (?,'hidden')`, movie2)
	read(movies, true, genre("Drama", 1))
	read(movies, false, genre("Drama", 1))
	unrestricted := movies
	unrestricted.ExcludeCollectionNames = []string{"other"}
	read(unrestricted, true, genre("Drama", 2), genre("History", 1))
	read(movies, false, genre("Drama", 1))

	// A newly stored genre also changes the durable policy revision.
	exec(`INSERT INTO catalog_genres(key,genre) VALUES (?,'Music')`, movie1)
	read(movies, true, genre("Drama", 1), genre("Music", 1))
	now = now.Add(time.Minute)
	read(movies, true, genre("Drama", 1), genre("Music", 1))
}
