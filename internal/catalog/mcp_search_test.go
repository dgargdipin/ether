package catalog

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestMCPTitleSearchUsesStoredIndexWhenCold(t *testing.T) {
	c, ctx := coldSpellTestCatalog(t)
	c.RunPostgresStoredLexicon(ctx)
	if ready, err := c.StoredSearchReady(ctx); err != nil || !ready {
		t.Fatal("stored search was unavailable")
	}
	type searchCase struct {
		query string
		kind  core.MediaType
		key   core.RatingKey
	}
	cases := []searchCase{
		{query: "star", key: core.MovieKey(5)},
		{query: "matirx", kind: core.TypeMovie, key: core.MovieKey(6)},
		{query: "amelie", kind: core.TypeMovie, key: core.MovieKey(3)},
		{query: "The Gilded Age 2022", kind: core.TypeShow, key: core.ShowKey(1)},
		{query: "up", key: core.MovieKey(9)},
	}
	type summary struct {
		key   core.RatingKey
		kind  core.MediaType
		title string
		year  int
	}
	read := func(ctx context.Context, tc searchCase) []summary {
		t.Helper()
		var kinds []core.MediaType
		if tc.kind != "" {
			kinds = []core.MediaType{tc.kind}
		}
		items, err := c.Search(ctx, tc.query, kinds, 25)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]summary, 0, len(items))
		for _, item := range items {
			out = append(out, summary{key: item.Key, kind: item.Type, title: item.Title, year: item.Year})
		}
		if len(out) == 0 || out[0].key != tc.key {
			t.Fatalf("search %q returned %v, want %v first", tc.query, out, tc.key)
		}
		return out
	}

	cold := make([][]summary, len(cases))
	for i, tc := range cases {
		cold[i] = read(WithMCPTitleSearch(ctx), tc)
		if c.searchIndexBuilding() || c.searchIx.ix.Load() != nil {
			t.Fatalf("search %q started a whole-catalogue snapshot", tc.query)
		}
	}
	waitSearchIndex(t, c, ctx)
	for i, tc := range cases {
		measured, stats := store.WithQueryStats(WithMCPTitleSearch(ctx))
		stats.TrackAllStatements()
		warm := read(measured, tc)
		for _, stmt := range stats.Statements() {
			if strings.Contains(stmt.SQL, "'air_added'") {
				t.Errorf("search %q loaded unused container dates: %s", tc.query, stmt.SQL)
			}
		}
		if want := read(ctx, tc); !slices.Equal(cold[i], want) || !slices.Equal(warm, want) {
			t.Errorf("search %q cold %v, warm %v, want %v", tc.query, cold[i], warm, want)
		}
	}
}
