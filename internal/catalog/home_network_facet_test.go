package catalog

import (
	"database/sql"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHomeNetworkIndexBackfillsExistingCatalogue(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite-cached", "file::memory:?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	before := store.WithMigrationCeiling(ctx, map[string]int{
		"network_index":                   0,
		"network_index_links_arr_sync":    0,
		"network_index_links_libraries":   0,
		"network_index_links_collections": 0,
	})
	if err := store.Migrate(before, db); err != nil {
		t.Fatal(err)
	}
	key := core.ShowKey(1)
	for _, query := range []string{
		`INSERT INTO catalog_titles(key,type,title,sort_title,browsable,detail,released_ts,content_rating_rank,year)
		 VALUES(?,'show','Fixture','Fixture',1,1,100,1,1990)`,
		`INSERT INTO catalog_studios(key,studio) VALUES(?,'Harbor TV')`,
		`INSERT INTO catalog_genres(key,genre) VALUES(?,'Animation')`,
		`INSERT INTO arr_downloaded_titles(key,source_id,arr_id,kind) VALUES(?,'fixture',1,'show')`,
	} {
		if _, err := db.ExecContext(ctx, query, key); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := store.Migrate(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	for _, scope := range []string{"nonmanual", "arr:fixture"} {
		var titles int
		if err := db.QueryRowContext(ctx, `SELECT titles FROM network_index_count_totals
			WHERE scope=? AND studio='harbor tv' AND rating_rank=1 AND eligible=1`, scope).Scan(&titles); err != nil || titles != 1 {
			t.Fatalf("%s count=%d err=%v", scope, titles, err)
		}
		var year int
		if err := db.QueryRowContext(ctx, `SELECT year FROM network_index_facets
			WHERE scope=? AND studio='harbor tv' AND genre='animation' AND key=?`, scope, key).Scan(&year); err != nil || year != 1990 {
			t.Fatalf("%s facet year=%d err=%v", scope, year, err)
		}
	}
}

func TestHomeNetworkFacetVisibilityAndRanking(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		key          core.RatingKey
		studio       string
		pop, release int
	}{
		{core.ShowKey(1), "Harbor TV", 10, 100},
		{core.ShowKey(2), "HARBOR TV", 10, 200},
		{core.ShowKey(3), "Harbor TV", 90, 200},
		{core.ShowKey(4), "Harbor TV Extra", 100, 200},
		{core.MovieKey(5), "Harbor TV", 100, 200},
	} {
		typ := core.TypeShow
		if fixture.key.Kind() == core.KindMovie {
			typ = core.TypeMovie
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,sort_title,browsable,detail,popularity,released_ts)
			VALUES(?,?,'Fixture','Fixture',1,1,?,?)`, fixture.key, typ, fixture.pop, fixture.release); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_studios(key,studio) VALUES(?,?)`, fixture.key, fixture.studio); err != nil {
			t.Fatal(err)
		}
	}
	filter := core.Filter{Type: core.TypeShow, LocalOnly: true, ExcludeKeys: []core.RatingKey{core.ShowKey(3)}}
	for _, ready := range []bool{false, true} {
		c.rankReady.Store(ready)
		items, err := c.HomeNetworkFacet(ctx, filter, "Harbor TV", 20)
		if err != nil {
			t.Fatal(err)
		}
		var keys []core.RatingKey
		for _, item := range items {
			keys = append(keys, item.Key)
		}
		if !slices.Equal(keys, []core.RatingKey{core.ShowKey(2), core.ShowKey(1)}) {
			t.Fatalf("rank snapshot ready=%t: returned %v", ready, keys)
		}
	}
	filter.ExcludeKeys = append(filter.ExcludeKeys, core.ShowKey(1), core.ShowKey(2))
	proofs, err := c.HomeNetworkPresence(ctx, []core.Filter{filter}, []string{"harbor tv", "harbor tv extra"})
	if err != nil || proofs["harbor tv"] != 0 || proofs["harbor tv extra"] != core.ShowKey(4) {
		t.Fatalf("batch presence = %v, err = %v", proofs, err)
	}
}

func TestHomeNetworkUnicodeAliasFindsStoredSpellings(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, studio := range []string{"Étoile TV", "étoile TV"} {
		key := core.ShowKey(int64(i + 1))
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,sort_title,browsable,detail,released_ts,rating)
			VALUES(?,'show','Fixture','Fixture',1,1,100,8)`, key); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO catalog_studios(key,studio) VALUES(?,?)", key, studio); err != nil {
			t.Fatal(err)
		}
	}
	for _, score := range []float64{0, 6} {
		filter := core.Filter{Type: core.TypeShow, LocalOnly: true, MinRating: score}
		proofs, err := c.HomeNetworkPresence(ctx, []core.Filter{filter}, []string{"étoile tv", "harbor tv"})
		if err != nil || len(proofs) != 1 || proofs["étoile tv"] == 0 {
			t.Fatalf("minimum score %v: proofs=%v err=%v", score, proofs, err)
		}
		items, err := c.HomeNetworkFacet(ctx, filter, "Étoile TV", 10)
		if err != nil || len(items) != 2 {
			t.Fatalf("minimum score %v: rail=%v err=%v", score, items, err)
		}
	}
}

func TestHomeNetworkPresenceFindsNarrowLibraryOutsideFacetWindow(t *testing.T) {
	const largeFacet = 2000
	ctx := t.Context()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	for i := 1; i <= largeFacet+1; i++ {
		key := core.ShowKey(int64(i))
		rating := 1
		if i <= largeFacet {
			rating = 4
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO catalog_titles(key,type,title,sort_title,browsable,detail,released_ts,content_rating_rank) VALUES(?,'show','Fixture','Fixture',1,1,100,?)", key, rating); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO catalog_studios(key,studio) VALUES(?,'Harbor TV')", key); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO network_index_links(key,scope) VALUES(?,'source:fixture')", key); err != nil {
			t.Fatal(err)
		}
		if i <= largeFacet {
			key = core.ShowKey(int64(largeFacet + 1 + i))
			if _, err := db.ExecContext(ctx, "INSERT INTO catalog_titles(key,type,title,sort_title,browsable,detail,released_ts,content_rating_rank) VALUES(?,'show','Other fixture','Other fixture',1,1,100,1)", key); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO network_index_links(key,scope) VALUES(?,'source:narrow')", key); err != nil {
			t.Fatal(err)
		}
	}
	for _, filter := range []core.Filter{
		{Type: core.TypeShow, LocalOnly: true, MaxContentRating: "TV-Y"},
		{Type: core.TypeShow, LocalOnly: true, MaxContentRating: "TV-PG", CatalogueSources: []string{"fixture"}},
		{Type: core.TypeShow, LocalOnly: true, CatalogueSources: []string{"narrow"}},
	} {
		want := core.ShowKey(largeFacet + 1)
		proofs, err := c.HomeNetworkPresence(ctx, []core.Filter{filter}, []string{"harbor tv", "summit channel"})
		if err != nil || len(proofs) != 1 || proofs["harbor tv"] != want {
			t.Fatalf("scoped proofs = %v, want harbor tv=%s, err=%v", proofs, want, err)
		}
		titles, err := c.HomeNetworkFacet(ctx, filter, "Harbor TV", 10)
		if err != nil || len(titles) != 1 || titles[0].Key != want {
			t.Fatalf("scoped page = %v, want harbor tv=%s, err=%v", titles, want, err)
		}
	}
}

func TestHomeNetworkIndexedRulesFindLateMatchesAfterRatingChange(t *testing.T) {
	const total = 2000
	ctx := t.Context()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := core.ShowKey(total)
	for i := 1; i <= total; i++ {
		key := core.ShowKey(int64(i))
		if _, err := db.ExecContext(ctx, "INSERT INTO catalog_titles(key,type,title,sort_title,browsable,detail,released_ts,year,content_rating_rank) VALUES(?,'show','Fixture','Fixture',1,1,?,?,1)", key, 100+i, 1989+i/total); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO catalog_studios(key,studio) VALUES(?,'Harbor TV')", key); err != nil {
			t.Fatal(err)
		}
	}
	rules := []core.LibraryExclusion{{Action: "show", MediaType: "show", Match: "all",
		Rules: []core.CollectionRule{{Field: "genre", Op: "is", Value: []byte(`"Animation"`)}}}}
	filters := []core.Filter{
		{Type: core.TypeShow, LocalOnly: true, ExtraFallback: "hide", ExtraRules: rules},
		{Type: core.TypeShow, LocalOnly: true, TabFallback: "hide", TabRules: rules},
		{Type: core.TypeShow, LocalOnly: true, Genres: []string{"Animation"}},
	}
	check := func(filter core.Filter, want core.RatingKey) {
		t.Helper()
		proofs, err := c.HomeNetworkPresence(ctx, []core.Filter{filter}, []string{"harbor tv"})
		if err != nil || proofs["harbor tv"] != want {
			t.Fatalf("proof=%v, want %s, err=%v", proofs, want, err)
		}
		titles, err := c.HomeNetworkFacet(ctx, filter, "Harbor TV", 10)
		if err != nil {
			t.Fatal(err)
		}
		var first core.RatingKey
		if len(titles) > 0 {
			first = titles[0].Key
		}
		if first != want || len(titles) > 1 {
			t.Fatalf("page=%v, want %s", titles, want)
		}
	}
	for _, filter := range filters {
		check(filter, 0)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO catalog_genres(key,genre) VALUES(?,'Animation')", want); err != nil {
		t.Fatal(err)
	}
	for _, filter := range filters {
		check(filter, want)
	}
	if _, err := db.ExecContext(ctx, "UPDATE catalog_titles SET content_rating_rank=4 WHERE key=?", want); err != nil {
		t.Fatal(err)
	}
	for _, filter := range filters {
		check(filter, want)
	}
	yearRule := []core.LibraryExclusion{{Action: "show", MediaType: "show", Match: "all",
		Rules: []core.CollectionRule{{Field: "year", Op: "between", Value: []byte(`[1990,1999]`)}}}}
	check(core.Filter{Type: core.TypeShow, LocalOnly: true, ExtraFallback: "hide", ExtraRules: yearRule}, want)
	check(core.Filter{Type: core.TypeShow, LocalOnly: true, YearFrom: 1990, YearTo: 1999}, want)
	if _, err := db.ExecContext(ctx, "DELETE FROM catalog_genres WHERE key=?", want); err != nil {
		t.Fatal(err)
	}
	for _, filter := range filters {
		check(filter, 0)
	}
}

func TestHomeNetworkKeywordAndScoreSeekOnlyAcceptVisibleNetworkMembers(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	harbor, summit := core.ShowKey(1), core.ShowKey(2)
	for _, seed := range []struct {
		key    core.RatingKey
		studio string
		score  int
	}{{harbor, "Harbor TV", 5}, {summit, "Summit Channel", 9}} {
		if _, err := db.ExecContext(ctx, "INSERT INTO catalog_titles(key,type,title,sort_title,browsable,detail,released_ts,rating) VALUES(?,'show','Fixture','Fixture',1,1,100,?)", seed.key, seed.score); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO catalog_studios(key,studio) VALUES(?,?)", seed.key, seed.studio); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO catalog_keywords(key,keyword) VALUES(?,'underwater')", summit); err != nil {
		t.Fatal(err)
	}
	rule := func(field, op, value string) core.Filter {
		return core.Filter{Type: core.TypeShow, LocalOnly: true, ExtraFallback: "hide",
			ExtraRules: []core.LibraryExclusion{{Action: "show", MediaType: "show", Match: "all",
				Rules: []core.CollectionRule{{Field: field, Op: op, Value: []byte(value)}}}}}
	}
	filters := []core.Filter{
		rule("keyword", "is", `"underwater"`),
		rule("rating", "gte", "8"),
		{Type: core.TypeShow, LocalOnly: true, Keywords: []string{"underwater"}},
		{Type: core.TypeShow, LocalOnly: true, MinRating: 8},
	}
	check := func(want core.RatingKey) {
		t.Helper()
		for _, filter := range filters {
			proofs, err := c.HomeNetworkPresence(ctx, []core.Filter{filter}, []string{"harbor tv", "summit channel"})
			if err != nil || proofs["harbor tv"] != want || proofs["summit channel"] != summit {
				t.Fatalf("network proofs=%v, want Harbor=%s and Summit=%s, err=%v", proofs, want, summit, err)
			}
			titles, err := c.HomeNetworkFacet(ctx, filter, "Harbor TV", 10)
			if err != nil || (want == 0 && len(titles) != 0) || (want != 0 && (len(titles) != 1 || titles[0].Key != want)) {
				t.Fatalf("Harbor rail=%v, want %s, err=%v", titles, want, err)
			}
		}
	}
	check(0)
	if _, err := db.ExecContext(ctx, "INSERT INTO catalog_keywords(key,keyword) VALUES(?,'underwater')", harbor); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE catalog_titles SET rating=8 WHERE key=?", harbor); err != nil {
		t.Fatal(err)
	}
	check(harbor)

	var memberships int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM network_index_members WHERE key=?", harbor).Scan(&memberships); err != nil || memberships != 1 {
		t.Fatalf("memberships=%d, want one catalogue partition, err=%v", memberships, err)
	}
}

func TestHomeNetworkDenseRulesUseScopedIntersections(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	type fixture struct {
		first, count int
		network      string
		rank, score  int
		keyword      bool
	}
	for _, f := range []fixture{
		{1, 96, "Mature Harbor", 4, 9, true},
		{200, 33, "Family Harbor", 1, 5, false},
		{400, 1, "Small Harbor", 1, 5, false},
		{500, 96, "Other Channel", 1, 9, true},
	} {
		for i := f.first; i < f.first+f.count; i++ {
			key := core.ShowKey(int64(i))
			if _, err := db.ExecContext(ctx, "INSERT INTO catalog_titles(key,type,title,sort_title,browsable,detail,released_ts,content_rating_rank,rating) VALUES(?,'show','Fixture','Fixture',1,1,100,?,?)", key, f.rank, f.score); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, "INSERT INTO catalog_studios(key,studio) VALUES(?,?)", key, f.network); err != nil {
				t.Fatal(err)
			}
			if f.keyword {
				if _, err := db.ExecContext(ctx, "INSERT INTO catalog_keywords(key,keyword) VALUES(?,'underwater')", key); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	names := []string{"mature harbor", "family harbor", "small harbor", "other channel"}
	for _, rule := range []core.CollectionRule{
		{Field: "rating", Op: "gte", Value: []byte("6")},
		{Field: "keyword", Op: "is", Value: []byte(`"underwater"`)},
	} {
		filter := core.Filter{Type: core.TypeShow, LocalOnly: true, MaxContentRating: "TV-Y", ExtraFallback: "hide",
			ExtraRules: []core.LibraryExclusion{{Action: "show", MediaType: "show", Match: "all", Rules: []core.CollectionRule{rule}}}}
		all, err := c.HomeNetworkPresence(ctx, []core.Filter{filter}, names)
		if err != nil || len(all) != 1 || all["other channel"] == 0 {
			t.Fatalf("%s proof=%v err=%v", rule.Field, all, err)
		}
		for _, name := range names[:3] {
			titles, err := c.HomeNetworkFacet(ctx, filter, name, 10)
			if err != nil || len(titles) != 0 {
				t.Fatalf("%s page for %s returned %v err=%v", rule.Field, name, titles, err)
			}
		}
	}
}

func TestHomeNetworkDraftKeywordIntersectsGenreAndScore(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const titles = 160
	for i := 1; i <= titles; i++ {
		key := core.ShowKey(int64(i))
		score := 4
		if i%2 == 0 {
			score = 8
		}
		exec(`INSERT INTO catalog_titles(key,type,title,sort_title,browsable,detail,released_ts,rating)
		 VALUES(?,'show','Fixture','Fixture',1,1,100,?)`, key, score)
		exec("INSERT INTO catalog_studios(key,studio) VALUES(?,'Harbor TV')", key)
		if i%2 == 0 {
			exec("INSERT INTO catalog_genres(key,genre) VALUES(?,'Animation')", key)
		} else {
			exec("INSERT INTO catalog_keywords(key,keyword) VALUES(?,'underwater')", key)
		}
	}
	base := core.Filter{Type: core.TypeShow, LocalOnly: true, Keywords: []string{"underwater"}}
	genre, score, both := base, base, base
	genre.Genres, score.MinRating = []string{"Animation"}, 6
	both.Genres, both.MinRating = genre.Genres, score.MinRating
	check := func(filter core.Filter, want core.RatingKey) {
		t.Helper()
		proofs, err := c.HomeNetworkPresence(ctx, []core.Filter{filter}, []string{"harbor tv"})
		if err != nil || proofs["harbor tv"] != want {
			t.Fatalf("presence=%v want=%v err=%v", proofs, want, err)
		}
		items, err := c.HomeNetworkFacet(ctx, filter, "Harbor TV", 5)
		var got core.RatingKey
		if len(items) > 0 {
			got = items[0].Key
		}
		if err != nil || got != want || len(items) > 1 {
			t.Fatalf("items=%v want=%v err=%v", items, want, err)
		}
	}
	for _, filter := range []core.Filter{genre, score, both} {
		check(filter, 0)
		check(filter, 0)
	}
	odd := core.ShowKey(titles - 1)
	exec("INSERT INTO catalog_genres(key,genre) VALUES(?,'Animation')", odd)
	check(genre, odd)
	exec("DELETE FROM catalog_genres WHERE key=?", odd)
	check(genre, 0)
	exec("UPDATE catalog_titles SET rating=8 WHERE key=?", odd)
	check(score, odd)
	exec("UPDATE catalog_titles SET rating=4 WHERE key=?", odd)
	check(score, 0)

	want := core.ShowKey(titles)
	exec("INSERT INTO catalog_keywords(key,keyword) VALUES(?,'underwater'),(?,'rare')", want, want)
	for _, filter := range []core.Filter{genre, score, both} {
		check(filter, want)
		filter.Keywords = []string{"rare"}
		check(filter, want)
	}
}
