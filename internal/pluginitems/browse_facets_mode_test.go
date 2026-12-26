package pluginitems

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestSparsePresenceAndEnumFacetPickerScope(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{})
	const lib = core.LibraryID(92)
	const plugin = "test.presence"
	decl := sampleBookDecl()
	decl.Fields = append(decl.Fields,
		plugins.KindField{Key: "local", Label: "Local file", Type: "bool", Indexed: true, Presence: true},
		plugins.KindField{Key: "legacy", Label: "Legacy flag", Type: "bool", Indexed: true},
		plugins.KindField{Key: "availability", Label: "Availability", Type: "enum", Indexed: true, Enum: []string{"yes", "no"}, FacetValues: []string{"yes"}},
	)
	decl.Browse.Facets = append(decl.Browse.Facets, "local", "availability")
	if _, err := s.UpsertKind(ctx, plugin, lib, decl, false); err != nil {
		t.Fatal(err)
	}
	_, err := s.UpsertItems(ctx, plugin, decl.Key, []core.KindItem{
		{ID: "yes", Level: "series", Title: "Yes", Fields: map[string]json.RawMessage{
			"local": rawJSON(t, true), "availability": rawJSON(t, "yes"),
		}},
		{ID: "no", Level: "series", Title: "No", Fields: map[string]json.RawMessage{
			"local": rawJSON(t, false), "legacy": rawJSON(t, false), "availability": rawJSON(t, "no"),
		}},
		{ID: "omitted", Level: "series", Title: "Omitted"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var indexed int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM plugin_item_fields WHERE field='local'").Scan(&indexed); err != nil || indexed != 1 {
		t.Fatalf("presence index rows = %d, %v", indexed, err)
	}
	checkTotal := func(q BrowseQuery, want int) {
		t.Helper()
		q.LibraryID, q.Level = lib, "series"
		p, err := s.Browse(ctx, q)
		if err != nil || p.Total != want || len(p.Items) != want {
			t.Fatalf("browse %+v = %+v, %v, want %d", q, p, err, want)
		}
	}
	checkTotal(BrowseQuery{Empty: map[string]bool{"local": true}}, 2)
	checkTotal(BrowseQuery{Facets: map[string][]string{"local": {"true"}}}, 1)
	checkTotal(BrowseQuery{Facets: map[string][]string{"legacy": {"false"}}}, 1)
	checkTotal(BrowseQuery{Facets: map[string][]string{"availability": {"no"}}}, 1)
	for _, field := range []struct{ key, value string }{{"local", "true"}, {"availability", "yes"}} {
		p, err := s.Facets(ctx, lib, "series", field.key, 1)
		if err != nil || p.Truncated || len(p.Values) != 1 || p.Values[0].Value != field.value || p.Values[0].Count != 1 {
			t.Fatalf("facet %s = %+v, %v", field.key, p, err)
		}
	}
	rules, err := s.FieldValues(ctx, FieldValuesQuery{LibraryID: lib, Level: "series", FieldKey: "availability", IncludeDeclared: true})
	if err != nil || len(rules.Values) != 2 {
		t.Fatalf("Rules vocabulary = %+v, %v", rules, err)
	}
	collections, err := s.FacetCollections(ctx, FacetCollectionsQuery{LibraryID: lib, Level: "series", FieldKey: "availability", Limit: 1})
	if err != nil || collections.More || len(collections.Items) != 1 || collections.Items[0].ID != "yes" {
		t.Fatalf("facet collections = %+v, %v", collections, err)
	}
}

func TestBrowseFacetAllAndNoneModes(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestService(t, Options{DisableWriteChunkBudget: true})
	if _, err := s.UpsertKind(ctx, "community.books", 10, sampleBookDecl(), false); err != nil {
		t.Fatal(err)
	}
	book := func(id, title, author, format string, pages int, year int, tags []string) core.KindItem {
		return core.KindItem{
			ID: id, Level: "book", ParentID: "s1", Title: title, Year: year, Playable: true,
			Fields: map[string]json.RawMessage{
				"author": rawJSON(t, []string{author}),
				"format": rawJSON(t, format),
				"pages":  rawJSON(t, pages),
				"tags":   rawJSON(t, tags),
			},
		}
	}
	items := []core.KindItem{
		{ID: "s1", Level: "series", Title: "Series"},
		book("b1", "Alpha", "Ann Author", "epub", 100, 2001, []string{"scifi", "space"}),
		book("b2", "Beta", "Ann Author", "pdf", 200, 2002, []string{"scifi"}),
		book("b3", "Gamma", "Bob Writer", "epub", 300, 2003, []string{"space", "noir"}),
		book("b4", "Delta", "Bob Writer", "cbz", 0, 2004, []string{"noir"}),
	}
	if _, err := s.UpsertItems(ctx, "community.books", "book", items); err != nil {
		t.Fatal(err)
	}
	ids := func(q BrowseQuery) []string {
		t.Helper()
		q.LibraryID = 10
		q.Level = "book"
		q.Sort = "title"
		q.Limit = 50
		page, err := s.Browse(ctx, q)
		if err != nil {
			t.Fatalf("Browse %+v: %v", q, err)
		}
		if page.Total != len(page.Items) {
			t.Fatalf("Browse %+v total = %d with %d items", q, page.Total, len(page.Items))
		}
		out := make([]string, len(page.Items))
		for i, it := range page.Items {
			out[i] = it.ID
		}
		return out
	}
	for _, tc := range []struct {
		name string
		q    BrowseQuery
		want []string
	}{
		{"all tags", BrowseQuery{AllFacets: map[string][]string{"tags": {"scifi", "space"}}}, []string{"b1"}},
		{"none tags", BrowseQuery{ExcludeFacets: map[string][]string{"tags": {"scifi"}}}, []string{"b4", "b3"}},
		{"any plus none", BrowseQuery{Facets: map[string][]string{"tags": {"space"}}, ExcludeFacets: map[string][]string{"tags": {"noir"}}}, []string{"b1"}},
		{"none int range", BrowseQuery{ExcludeFacets: map[string][]string{"pages": {"150..350"}}}, []string{"b1", "b4"}},
		{"none int zero", BrowseQuery{ExcludeFacets: map[string][]string{"pages": {"0"}}}, []string{"b1", "b2", "b3"}},
		{"all int ranges", BrowseQuery{AllFacets: map[string][]string{"pages": {"50..250", "150..350"}}}, []string{"b2"}},
		{"none people", BrowseQuery{ExcludeFacets: map[string][]string{"author": {"Ann Author"}}}, []string{"b4", "b3"}},
		{"all people and format via any", BrowseQuery{Facets: map[string][]string{"format": {"epub"}}, AllFacets: map[string][]string{"author": {"Bob Writer"}}}, []string{"b3"}},
		{"none envelope year", BrowseQuery{ExcludeFacets: map[string][]string{"year": {"2002", "2004"}}}, []string{"b1", "b3"}},
	} {
		if got := ids(tc.q); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	// Search applies the same modes through its facet path.
	page, err := s.Search(ctx, SearchQuery{
		LibraryID: 10, Query: "a", Level: "book", Limit: 50,
		ExcludeFacets: map[string][]string{"tags": {"scifi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range page.Items {
		if it.ID == "b1" || it.ID == "b2" {
			t.Fatalf("search with excludeFacets returned excluded item %q in %+v", it.ID, page.Items)
		}
	}
	// Oversized facet sets are refused instead of building unbounded SQL.
	many := make([]string, MaxBrowseFacetValues+1)
	for i := range many {
		many[i] = "x"
	}
	if _, err := s.Browse(ctx, BrowseQuery{LibraryID: 10, Level: "book", AllFacets: map[string][]string{"tags": many}}); err == nil {
		t.Fatal("expected facet bound error")
	}
}

func TestBrowseFacetAnyGroupsIntersection(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestService(t, Options{DisableWriteChunkBudget: true})
	if _, err := s.UpsertKind(ctx, "community.books", 10, sampleBookDecl(), false); err != nil {
		t.Fatal(err)
	}
	album := func(id, title string, genres []string) core.KindItem {
		return core.KindItem{
			ID: id, Level: "book", ParentID: "s1", Title: title, Playable: true,
			Fields: map[string]json.RawMessage{
				"tags": rawJSON(t, genres),
			},
		}
	}
	items := []core.KindItem{
		{ID: "s1", Level: "series", Title: "Catalog"},
		album("a1", "Alpha", []string{"Rock", "Live"}),
		album("a2", "Beta", []string{"Alternative Rock", "Live Recording"}),
		album("a3", "Gamma", []string{"Hard Rock", "Studio"}),
		album("a4", "Delta", []string{"Jazz", "Live"}),
		album("a5", "Epsilon", []string{"Rock", "Hard Rock"}),
		album("a6", "Zeta", []string{"Live", "Live Recording"}),
	}
	if _, err := s.UpsertItems(ctx, "community.books", "book", items); err != nil {
		t.Fatal(err)
	}

	groups := []core.KindBrowseFacetGroup{
		{Field: "tags", Values: []string{"Rock", "Hard Rock", "Alternative Rock"}},
		{Field: "tags", Values: []string{"Live", "Live Recording"}},
	}

	page, err := s.Browse(ctx, BrowseQuery{
		LibraryID: 10,
		Level:     "book",
		Sort:      "title",
		AnyGroups: groups,
		Limit:     50,
	})
	if err != nil {
		t.Fatalf("Browse anyGroups: %v", err)
	}
	got := make([]string, len(page.Items))
	for i, it := range page.Items {
		got[i] = it.ID
	}
	want := []string{"a1", "a2"}
	if !slices.Equal(got, want) || !page.TotalExact || page.Total != 2 {
		t.Fatalf("Browse anyGroups = %v (total=%d exact=%v), want %v (total=2 exact=true)", got, page.Total, page.TotalExact, want)
	}

	// Cheap multi-page omits total for un-tallied multi-group queries; exact computes it.
	cheapPage, err := s.Browse(ctx, BrowseQuery{
		LibraryID:  10,
		Level:      "book",
		Sort:       "title",
		AnyGroups:  groups,
		NoTotal:    true,
		CheapTotal: true,
		Limit:      1,
	})
	if err != nil {
		t.Fatalf("Browse anyGroups cheap: %v", err)
	}
	if len(cheapPage.Items) != 1 || cheapPage.Items[0].ID != "a1" || cheapPage.TotalExact {
		t.Fatalf("cheap multi-page = len=%d total=%d exact=%v, want len=1 exact=false", len(cheapPage.Items), cheapPage.Total, cheapPage.TotalExact)
	}
	exactPage, err := s.Browse(ctx, BrowseQuery{
		LibraryID: 10,
		Level:     "book",
		Sort:      "title",
		AnyGroups: groups,
		Limit:     1,
	})
	if err != nil {
		t.Fatalf("Browse anyGroups exact: %v", err)
	}
	if !exactPage.TotalExact || exactPage.Total != 2 {
		t.Fatalf("exact multi-page = total=%d exact=%v, want 2 / true", exactPage.Total, exactPage.TotalExact)
	}

	// Search applies the same anyGroups intersection.
	sPage, err := s.Search(ctx, SearchQuery{
		LibraryID: 10,
		Level:     "book",
		Query:     "Live",
		AnyGroups: groups,
		Limit:     50,
	})
	if err != nil {
		t.Fatalf("Search anyGroups: %v", err)
	}
	sGot := make([]string, len(sPage.Items))
	for i, it := range sPage.Items {
		sGot[i] = it.ID
	}
	if !slices.Equal(sGot, want) {
		t.Fatalf("Search anyGroups = %v, want %v", sGot, want)
	}

	// Bounds: group count (> MaxBrowseAnyGroups) and combined facet values (> MaxBrowseFacetValues) are refused.
	tooManyGroups := make([]core.KindBrowseFacetGroup, MaxBrowseAnyGroups+1)
	for i := range tooManyGroups {
		tooManyGroups[i] = core.KindBrowseFacetGroup{Field: "tags", Values: []string{"Rock"}}
	}
	if _, err := s.Browse(ctx, BrowseQuery{LibraryID: 10, Level: "book", AnyGroups: tooManyGroups}); err == nil {
		t.Fatal("expected anyGroups count bound error")
	}
	bigVals := make([]string, MaxBrowseFacetValues)
	for i := range bigVals {
		bigVals[i] = "Rock"
	}
	if _, err := s.Browse(ctx, BrowseQuery{
		LibraryID: 10,
		Level:     "book",
		Facets:    map[string][]string{"tags": {"Live"}},
		AnyGroups: []core.KindBrowseFacetGroup{{Field: "tags", Values: bigVals}},
	}); err == nil {
		t.Fatal("expected combined facet value bound error across facets and anyGroups")
	}
}
