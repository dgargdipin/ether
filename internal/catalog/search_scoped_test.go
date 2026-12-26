package catalog

import (
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestScopedTitleSearchTakesWindowFromLibraryMembers(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := core.WithSearchLocalOnly(core.WithExplicitSearch(t.Context()))
	t.Cleanup(c.Close)
	released := time.Date(2012, 1, 1, 0, 0, 0, 0, time.UTC)
	member := core.MovieKey(50)
	var titles []core.Title
	for id := int64(1); id <= 50; id++ {
		titles = append(titles, core.Title{
			Key: core.MovieKey(id), Type: core.TypeMovie, Title: "American Addict",
			Year: 2012, Released: released, Popularity: float64(50 - id),
		})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	source := core.LocalCatalogueSource(37)
	if _, err := c.db.ExecContext(ctx, "INSERT INTO libraries_catalogue_members(source_id,key) VALUES (?,?)", source, member); err != nil {
		t.Fatal(err)
	}
	if err := c.PrepareSearch(ctx); err != nil {
		t.Fatal(err)
	}
	types := []core.MediaType{core.TypeMovie}
	filter := core.Filter{CatalogueSources: []string{source}}
	scope := core.WithLibraryVisibilityScope(ctx, filter)
	unscoped, err := c.Search(ctx, "American Addict", types, 1)
	if err != nil || len(unscoped) != 1 || unscoped[0].Key == member {
		t.Fatalf("global search should choose a more popular title: %v, %v", unscoped, err)
	}
	for _, query := range []string{"American Addict", "American Add", "Am", "American Addict (2012)"} {
		t.Run(query, func(t *testing.T) {
			keys, err := c.scopedSearchTitleKeys(ctx, filter, core.TypeMovie, query, 0, 1, true, nil)
			if err != nil || len(keys) != 1 || keys[0] != member {
				t.Fatalf("scoped SQL window = %v, %v, want %v", keys, err, member)
			}
			items, err := c.Search(scope, query, types, 1)
			if err != nil || len(items) != 1 || items[0].Key != member {
				t.Fatalf("scoped search = %v, %v, want %v", items, err, member)
			}
		})
	}
}

func TestScopedCatalogueWindowChecksLiteralMatches(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	ctx := t.Context()
	member, outside := core.MovieKey(1), core.MovieKey(2)
	released := time.Date(2012, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := c.upsertMany(ctx, []core.Title{
		{Key: member, Type: core.TypeMovie, Title: "American Addict", Year: 2012, Released: released},
		{Key: outside, Type: core.TypeMovie, Title: "American Addict", Year: 2012, Released: released, Popularity: 100},
	}, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	source := core.LocalCatalogueSource(37)
	if _, err := c.db.ExecContext(ctx, "INSERT INTO libraries_catalogue_members(source_id,key) VALUES (?,?)", source, member); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, "INSERT INTO catalog_alt_titles(key,title) VALUES (?,?)", member, "'Tis the Season for Love"); err != nil {
		t.Fatal(err)
	}
	scope := core.Filter{CatalogueSources: []string{source}}
	for _, query := range []string{"American Addict", "American Addict (2012)", "'Tis the Season for Love"} {
		t.Run(query, func(t *testing.T) {
			keys, capped, err := c.queryScopedTitleKeys(ctx, scope, core.TypeMovie, query, 0, 1, true, nil, scopedMemberSource{}, 0)
			if capped || err != nil || len(keys) != 1 || keys[0] != member {
				t.Fatalf("catalogue window = %v, capped=%v, err=%v, want %v", keys, capped, err, member)
			}
		})
	}
}

func TestScopedCatalogueRanksBeforeTakingWindow(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	ctx := t.Context()
	source := core.LocalCatalogueSource(37)
	// More than 5,000 scoped titles and more than the old 4,096
	// row-ID budget precede the prefixes and best infix.
	if _, err := c.db.ExecContext(ctx, `WITH RECURSIVE keys(k) AS (
		SELECT 1 UNION ALL SELECT k+1 FROM keys WHERE k<5100
	)
	INSERT INTO catalog_titles(key,type,title,popularity,browsable)
	SELECT k, 'movie', 'Only kel', 100, 1 FROM keys`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,original_title,popularity,browsable) VALUES
		(5101,'movie','Kel','',0,1),
		(5102,'movie','Kelp','',12,1),
		(5103,'movie','Local name','Kelvin',20,1),
		(5104,'movie','Kelowna','',20,1),
		(5105,'movie','Other kel','',110,1),
		(5106,'movie','Kel outside','',200,1),
		(5107,'movie','Only Vek','',0,1),
		(5108,'movie','Vektor','',1,1),
		(5109,'movie','Alt hit','',120,1),
		(5110,'movie','An','',0,1),
		(5111,'movie','Anora','Anora',10,1),
		(5112,'movie','An Officer and a Gentleman','',20,1),
		(5113,'movie','The Ant Bully','',30,1),
		(5114,'movie','Theater Camp','',40,1),
		(5115,'movie','Outside prefix','Annie',50,1),
		(5116,'movie','Été','',0,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_alt_titles(key,title) VALUES
		(5109,'Another kel'), (5109,'One more kel')`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id,key)
		SELECT ?,key FROM catalog_titles WHERE key NOT IN (5106,5115)`, source); err != nil {
		t.Fatal(err)
	}
	scope := core.Filter{CatalogueSources: []string{source}}
	for _, limit := range []int{3, 7} {
		want := []core.RatingKey{5101, 5103, 5104, 5102, 5109, 5105, 1}
		got, err := c.scopedSearchTitleKeys(ctx, scope, core.TypeMovie, "kel", 0, limit, true, nil)
		if err != nil || !slices.Equal(got, want[:limit]) {
			t.Fatalf("limit %d: got %v, %v, want %v", limit, got, err, want[:limit])
		}
	}
	smallScope := core.Filter{IncludeKeys: []core.RatingKey{5107, 5108, 5110, 5111, 5112, 5113, 5114, 5116}}
	for _, tc := range []struct {
		query string
		want  []core.RatingKey
		// wide is the ranking in the library scope when it differs from
		// smallScope: there "Alt hit" (popularity 120) is a title-prefix
		// match for "a" and leads.
		wide []core.RatingKey
	}{
		{"a", []core.RatingKey{5112, 5111, 5110}, []core.RatingKey{5109, 5112, 5111}},
		{"AN", []core.RatingKey{5110, 5112, 5111}, nil},
		{"the", []core.RatingKey{5113}, nil},
		{"ve", []core.RatingKey{5108}, nil},
		{"é", []core.RatingKey{5116}, nil},
	} {
		t.Run(tc.query, func(t *testing.T) {
			for _, filter := range []core.Filter{smallScope, scope} {
				want := tc.want
				if filter.IncludeKeys == nil && tc.wide != nil {
					want = tc.wide
				}
				// The supplemental hits can include a mid-word match or
				// a candidate outside the selected library.
				got, err := c.scopedSearchTitleKeys(ctx, filter, core.TypeMovie, tc.query, 0, 3, true, []core.RatingKey{5107, 5115})
				if err != nil || !slices.Equal(got, want) {
					t.Fatalf("short query: got %v, %v, want %v", got, err, want)
				}
			}
		})
	}
}
