package experience

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type batchedFacetShelfLibraries struct {
	lastViewedShelfPluginLibs
	buckets    []frontend.FacetBucket
	emptyGenre string
	batches    [][]frontend.ItemQuery
}

func (f *batchedFacetShelfLibraries) FacetBuckets(context.Context, core.Library, string) ([]frontend.FacetBucket, error) {
	return f.buckets, nil
}

func (f *batchedFacetShelfLibraries) BrowseBatch(_ context.Context, lib core.Library, queries []frontend.ItemQuery) ([]PluginBrowsePage, error) {
	f.batches = append(f.batches, queries)
	pages := make([]PluginBrowsePage, len(queries))
	for i, query := range queries {
		if slices.Contains(query.Filter.Facets["genres"], f.emptyGenre) {
			continue
		}
		pages[i].Items = []core.Title{{Key: core.PluginKey(int64(i + 1)), LibraryID: lib.ID, Type: core.TypeMovie}}
	}
	return pages, nil
}

func TestAutomaticPluginRowsShareOneBoundedBrowseBatch(t *testing.T) {
	lib := core.Library{ID: 88, Source: core.LibraryPlugin, PluginID: "test", KindKey: "movie", MediaType: core.TypeMovie}
	facets := []frontend.ViewFacet{{ID: "genres", Type: "strings"}, {ID: "cast", Type: "people"}, {ID: "tags", Type: "strings"}}
	plug := &batchedFacetShelfLibraries{lastViewedShelfPluginLibs: lastViewedShelfPluginLibs{
		fakePluginLibraries: fakePluginLibraries{libs: []core.Library{lib}},
		pres:                PluginPresentation{Media: core.MediaClassVideo, Facets: facets},
	}}
	for i := range 18 {
		id := fmt.Sprintf("bucket-%02d", i)
		plug.buckets = append(plug.buckets, frontend.FacetBucket{ID: id, Label: id, Count: 100})
	}
	svc, _ := peopleFixture()
	svc.d.PluginLibraries = plug
	svc.d.State = nil
	svc.d.LibraryPresentation = func(_ core.Presentations, mt core.MediaType) (core.MediaType, string, bool) {
		return mt, "movies", true
	}

	at := time.Date(2026, time.December, 15, 12, 0, 0, 0, time.Local)
	ctx := context.WithValue(t.Context(), pluginRowsTimeKey{}, at)
	day := at.Format("2006-01-02")
	plug.emptyGenre = dailyFacetPool(plug.buckets, lib.ID, "genres", day, pluginFacetPoolSize)[0].ID
	rows, err := svc.PluginLibraryCandidateRows(ctx, &core.Viewer{ID: 1, IsOwner: true}, "88", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(plug.batches) != 1 || len(plug.batches[0]) != 2+2*pluginFacetProbes {
		t.Fatalf("expected standard shelves and both facet pools in one bounded batch, got %v", plug.batches)
	}
	wantIDs := []string{"plugin:88:released", "plugin:88:added"}
	for _, field := range []string{"genres", "tags"} {
		pool := dailyFacetPool(plug.buckets, lib.ID, field, day, pluginFacetPoolSize)
		added := 0
		for _, bucket := range pool[:pluginFacetProbes] {
			if field == "genres" && bucket.ID == plug.emptyGenre {
				continue
			}
			wantIDs = append(wantIDs, "plugin:88:facet:"+field+":"+bucket.ID)
			added++
			if added == pluginFacetShelves {
				break
			}
		}
	}
	gotIDs := make([]string, len(rows))
	for i, row := range rows {
		gotIDs[i] = row.ID
	}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("shelf IDs = %v, want %v", gotIDs, wantIDs)
	}
}

func TestDailyFacetPoolRotatesWithoutAlphabeticalTies(t *testing.T) {
	buckets := make([]frontend.FacetBucket, 0, 31)
	for i := 0; i < 30; i++ {
		id := fmt.Sprintf("dev-%02d", i)
		buckets = append(buckets, frontend.FacetBucket{ID: id, Label: id, Count: 500})
	}
	buckets = append(buckets, frontend.FacetBucket{ID: "aaa-small", Label: "aaa-small", Count: 1})

	const day = "2026-11-19"
	pool := dailyFacetPool(buckets, core.LibraryID(9), "developers", day, 24)
	if len(pool) != 24 {
		t.Fatalf("pool has %d buckets, want 24", len(pool))
	}
	for _, b := range pool {
		if b.ID == "aaa-small" {
			t.Fatal("smallest bucket entered the pool ahead of larger buckets")
		}
	}

	again := dailyFacetPool(buckets, core.LibraryID(9), "developers", day, 24)
	for i := range pool {
		if again[i].ID != pool[i].ID {
			t.Fatalf("pool is not stable within a day: [%d] %q != %q", i, again[i].ID, pool[i].ID)
		}
	}

	alphabetical := true
	for i := range pool {
		if pool[i].ID != fmt.Sprintf("dev-%02d", i) {
			alphabetical = false
			break
		}
	}
	if alphabetical {
		t.Fatal("equal-size buckets fell back to A-Z order")
	}

	inPool := func(pool []frontend.FacetBucket) map[string]bool {
		set := make(map[string]bool, len(pool))
		for _, b := range pool {
			set[b.ID] = true
		}
		return set
	}
	nextDay := dailyFacetPool(buckets, core.LibraryID(9), "developers", "2026-11-20", 24)
	today, tomorrow := inPool(pool), inPool(nextDay)
	rotated := false
	for id := range today {
		if !tomorrow[id] {
			rotated = true
		}
	}
	for id := range tomorrow {
		if !today[id] {
			rotated = true
		}
	}
	if !rotated {
		t.Fatal("equal-size buckets did not rotate between days")
	}

	otherLibrary := dailyFacetPool(buckets, core.LibraryID(10), "developers", day, 24)
	same := len(otherLibrary) == len(pool)
	if same {
		for i := range pool {
			if otherLibrary[i].ID != pool[i].ID {
				same = false
				break
			}
		}
	}
	if same {
		t.Fatal("pool should differ between libraries on the same day")
	}
}

func TestNextNonPeopleStringFacetSkipsPeopleAndNumericFacets(t *testing.T) {
	facets := []frontend.ViewFacet{
		{ID: "developers", Type: "strings"},
		{ID: "voiceCast", Type: "people"},
		{ID: "year", Type: "int"},
		{ID: "genres", Type: "strings"},
	}
	facet, ok := nextNonPeopleStringFacet(facets)
	if !ok || facet.ID != "genres" {
		t.Fatalf("nextNonPeopleStringFacet = %+v, %v; want genres", facet, ok)
	}
	if _, ok := nextNonPeopleStringFacet(facets[:3]); ok {
		t.Fatal("nextNonPeopleStringFacet should report none when only people/numeric facets follow")
	}
}
