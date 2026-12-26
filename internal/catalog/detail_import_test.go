package catalog

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestIdenticalDetailImportPreservesTitleTimestamps(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Unix(1_800_000_000, 0)
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	item := core.Title{Key: core.MovieKey(47), Type: core.TypeMovie, IDs: core.IDs{TMDB: 47}, Title: "First title"}
	assertStored := func(name string, fetched, detail time.Time) {
		t.Helper()
		var gotName string
		var gotFetched, gotDetail int64
		if err := db.QueryRowContext(ctx, `SELECT title,fetched_at,detail_at FROM catalog_titles WHERE key=?`, int64(item.Key)).Scan(&gotName, &gotFetched, &gotDetail); err != nil {
			t.Fatal(err)
		}
		if gotName != name || gotFetched != fetched.Unix() || gotDetail != detail.Unix() {
			t.Fatalf("stored title = %q, fetched %d, detail %d; want %q, fetched %d, detail %d", gotName, gotFetched, gotDetail, name, fetched.Unix(), detail.Unix())
		}
	}
	original := now
	for range 2 {
		if err := c.UpsertDetailedTitles(ctx, []core.Title{item}); err != nil {
			t.Fatal(err)
		}
		assertStored(item.Title, original, original)
		now = now.Add(time.Minute)
	}
	item.Title = "Renamed title"
	if err := c.UpsertDetailedTitles(ctx, []core.Title{item}); err != nil {
		t.Fatal(err)
	}
	renamedAt := now
	assertStored(item.Title, renamedAt, renamedAt)
	now = now.Add(time.Minute)
	if err := c.UpsertDetailedTitle(ctx, item); err != nil {
		t.Fatal(err)
	}
	assertStored(item.Title, renamedAt, now)
}
