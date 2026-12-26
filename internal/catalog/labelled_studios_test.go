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

func TestLabelledStudioFacetMatchesLiveCountsAndOrder(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite facet cache")
	}
	now := time.Unix(1_800_000_000, 0)
	c, err := New(db, nil, config.Catalog{ReleaseMode: config.ModeDigital}, nil, WithNow(func() time.Time { return now }))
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

	movie1, movie2, blocked, recent := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.MovieKey(4)
	exec(`INSERT INTO catalog_titles(key,type,browsable,released_ts,content_rating_rank,collection_name) VALUES
		(?,'movie',1,?,?,'shared'),(?,'movie',1,?,?,'shared'),
		(?,'movie',1,?,?,'shared'),(?,'movie',1,?,?,'shared')`,
		movie1, homeReleaseCutoff(now)-1, contentrating.EnforceLevelOf("G"),
		movie2, homeReleaseCutoff(now)-1, contentrating.EnforceLevelOf("PG"),
		blocked, homeReleaseCutoff(now)-1, contentrating.EnforceLevelOf("G"),
		recent, now.Unix()-60, contentrating.EnforceLevelOf("G"))
	exec(`INSERT INTO catalog_studios(key,studio) VALUES (?,'Alpha'),(?,'Zulu'),(?,'Zulu'),(?,'Blocked'),(?,'New')`, movie1, movie1, movie2, blocked, recent)
	exec(`INSERT INTO catalog_genres(key,genre) VALUES (?,'Drama'),(?,'Drama'),(?,'Science Fiction')`, movie1, movie2, blocked)
	filter := core.Filter{Type: core.TypeMovie, CatalogViewerID: 7, MaxContentRating: "PG",
		IncludeCollectionNames: []string{"shared"}, ExcludeCollectionNames: []string{"hidden"}, ExcludeGenres: []string{"Science Fiction"}}

	read := func(f core.Filter, aggregate bool, want ...core.FacetValue) {
		t.Helper()
		live, err := c.countFacet(ctx, c.viewerPaging(ctx, f), "studioAll")
		if err != nil || !reflect.DeepEqual(live, want) {
			t.Fatalf("live counts %v (%v), want %v", live, err, want)
		}
		measured, stats := store.WithQueryStats(ctx)
		stats.TrackAllStatements()
		got, err := c.FacetFilter(measured, f, "studioAll")
		if err != nil || !reflect.DeepEqual(got, live) {
			t.Fatalf("studio facet %v (%v), live counts %v", got, err, live)
		}
		var counted bool
		for _, statement := range stats.Statements() {
			counted = counted || strings.Contains(statement.SQL, "SELECT s.studio, COUNT(*) FROM catalog_studios")
		}
		if counted != aggregate {
			t.Fatalf("saw studio aggregate %t, want %t", counted, aggregate)
		}
	}
	value := func(name string, count int) core.FacetValue {
		return core.FacetValue{Key: name, Title: name, Count: count}
	}
	alpha, zulu, newStudio := value("Alpha", 1), value("Zulu", 1), value("New", 1)
	if got, err := c.FacetFilter(ctx, filter, "genre"); err != nil || !reflect.DeepEqual(got, []core.FacetValue{value("Drama", 2)}) {
		t.Fatalf("genre facet %v (%v)", got, err)
	}
	read(filter, true, alpha, value("Zulu", 2))
	read(filter, false, alpha, value("Zulu", 2))
	otherViewer := filter
	otherViewer.CatalogViewerID, otherViewer.MaxContentRating = 8, "G"
	read(otherViewer, true, alpha, zulu)
	read(otherViewer, false, alpha, zulu)

	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES (?,'hidden')`, movie2)
	read(filter, true, alpha, zulu)
	read(filter, false, alpha, zulu)
	exec(`INSERT INTO catalog_home_release_sources(key) VALUES (?)`, recent)
	read(filter, true, alpha, newStudio, zulu)
	read(filter, false, alpha, newStudio, zulu)
	exec(`DELETE FROM catalog_studios WHERE key=? AND studio='Alpha'`, movie1)
	read(filter, true, newStudio, zulu)
	read(filter, false, newStudio, zulu)

	// Full studio listings can exceed the bounded cache entry size.
	exec(`WITH RECURSIVE names(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM names WHERE n<200)
		INSERT INTO catalog_studios(key,studio) SELECT ?,printf('Studio %03d',n) FROM names`, movie1)
	for range 2 {
		got, err := c.FacetFilter(ctx, filter, "studioAll")
		if err != nil || len(got) != 202 || !reflect.DeepEqual(got[0], newStudio) || !reflect.DeepEqual(got[201], zulu) {
			t.Fatalf("complete studio list: length=%d err=%v", len(got), err)
		}
	}
}
