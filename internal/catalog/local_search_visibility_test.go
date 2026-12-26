package catalog

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestLocalBrowseAndSearchShareAdmission(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	c, err := New(db, nil, config.Catalog{ReleaseMode: config.ModeDigital}, nil,
		WithLibraryPolicies(LibraryPolicies{MovieRules: []core.LibraryExclusion{{
			Action: "hide", Scope: core.VisibilityEverywhere, MediaType: "movie", Match: "any",
			Rules: []core.CollectionRule{
				{Field: "country", Op: "notIn", Value: json.RawMessage(`["US"]`)},
				{Field: "language", Op: "notIn", Value: json.RawMessage(`["en"]`)},
			},
		}}}))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	source := core.LocalCatalogueSource(37)
	local, restricted, outside := core.MovieKey(101), core.MovieKey(102), core.MovieKey(103)
	for _, title := range []core.Title{
		{Key: local, Type: core.TypeMovie, Title: "Local Admission Sample", Year: 2024, Countries: []string{"JP"}, ContentRating: "PG"},
		{Key: restricted, Type: core.TypeMovie, Title: "Local Admission Sample Restricted", Year: 2024, ContentRating: "R"},
		{Key: outside, Type: core.TypeMovie, Title: "Local Admission Sample", Year: 2024, Popularity: 100,
			Released: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), ContentRating: "G"},
	} {
		if err := c.UpsertTitle(ctx, title, false); err != nil {
			t.Fatal(err)
		}
		if title.Key != outside {
			if _, err := db.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)`, source, title.Key); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := c.RebuildRank(ctx); err != nil {
		t.Fatal(err)
	}
	f := core.Filter{Type: core.TypeMovie, CatalogueSources: []string{source}, MaxContentRating: "PG"}
	for _, cursorPage := range []bool{false, true} {
		f.LocalOnly = cursorPage
		page, err := c.Browse(ctx, core.BrowseQuery{
			Filter: f, Sort: core.SortPopularity, Desc: true, Limit: 10, NoTotal: true, CursorPage: cursorPage,
		})
		if err != nil || len(page.Items) != 1 || page.Items[0].Key != local {
			t.Fatalf("local browse (cursor=%t): items=%+v err=%v", cursorPage, page.Items, err)
		}
	}
	checkSearch := func() {
		t.Helper()
		scoped := core.WithLibraryVisibilityScope(core.WithExplicitSearch(ctx), f)
		items, err := c.Search(scoped, "Local Admission Sample", []core.MediaType{core.TypeMovie}, 10)
		if err != nil || len(items) != 1 || items[0].Key != local {
			t.Fatalf("local search: items=%+v err=%v", items, err)
		}
	}
	checkSearch()
	if err := c.PrepareSearch(ctx); err != nil {
		t.Fatal(err)
	}
	checkSearch()
}
