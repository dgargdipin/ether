package collections_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Opening a never-built collection evaluates it without writing, and a
// detached saver stores that same evaluation. A reopen reads the saved build.
// It holds at 1x and 10x the matching titles.
func TestReadRequestFirstOpenWritesNothingAndSavesDetached(t *testing.T) {
	for _, extra := range []int{10, 100} {
		t.Run(fmt.Sprintf("%d more titles", extra), func(t *testing.T) { testReadRequestFirstOpen(t, extra) })
	}
}

func testReadRequestFirstOpen(t *testing.T, extra int) {
	ctx := context.Background()
	rebuilt := make(chan collections.RebuildEvent, 8)
	svc, cat := setup(t, collections.WithOnRebuilt(func(e collections.RebuildEvent) { rebuilt <- e }))
	want := []core.RatingKey{core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)}
	for i := range extra {
		k := core.MovieKey(int64(1000 + i))
		title := core.Title{Key: k, Type: core.TypeMovie, IDs: core.IDs{TMDB: int64(1000 + i)}, Title: fmt.Sprintf("Space Film %d", i),
			Genres: []string{"Science Fiction"}, Year: 1990, Released: time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC), Popularity: 20, VoteCount: 500}
		if err := cat.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
		want = append(want, k)
	}
	slices.Sort(want)
	// Two rules: a single-facet shelf is served from the index and never builds.
	sp := core.CollectionSpec{
		Name:      "Science Fiction since 1980",
		MediaType: "movie",
		Sources:   []core.CollectionSource{{Kind: "catalog"}},
		Match:     "all",
		Rules: []core.CollectionRule{
			{Field: "genre", Op: "in", Value: json.RawMessage(`["Science Fiction"]`)},
			{Field: "year", Op: "gte", Value: json.RawMessage(`1980`)},
		},
		BrowseInApps: true,
	}
	saved, err := svc.CreateSpecDeferred(ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	key, err := core.ParseRatingKey(saved.RatingKey)
	if err != nil {
		t.Fatal(err)
	}
	owner := &core.User{ID: 1, IsOwner: true}
	open := func(name string) {
		t.Helper()
		reqCtx, stats := store.WithQueryStats(core.WithReadRequest(ctx))
		page, err := svc.Items(reqCtx, owner, key, 0, len(want))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var got []core.RatingKey
		for _, item := range page.Items {
			got = append(got, item.Key)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("%s: titles = %v, want %v", name, got, want)
		}
		if stats.Writes() != 0 || stats.WriteTransactions() != 0 {
			t.Fatalf("%s: wrote %d statements in %d transactions", name, stats.Writes(), stats.WriteTransactions())
		}
	}
	open("first open")
	select {
	case e := <-rebuilt:
		if e.ItemCount != len(want) {
			t.Fatalf("saved build = %+v", e)
		}
	case <-t.Context().Done():
		t.Fatal("the detached save never ran")
	}
	titles, at, err := svc.SavedBuild(ctx, saved.ID)
	if err != nil || at.IsZero() || len(titles) != len(want) {
		t.Fatalf("saved build = %d titles at %v, err %v", len(titles), at, err)
	}
	open("reopen")
	// A plain read of the saved build builds nothing: it neither evaluates
	// nor stores again.
	if _, err := svc.Items(ctx, owner, key, 0, len(want)); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-rebuilt:
		t.Fatalf("reopen rebuilt: %+v", e)
	default:
	}
}
