package pluginitems

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
	_ "github.com/braedonsaunders/ether/internal/watchlist"
)

func TestTitleBrowseRankPagesAcrossStores(t *testing.T) {
	ctx := context.Background()
	pluginsStore, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	c, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)

	const pluginID = "community.titleunion"
	const libraryID core.LibraryID = 43
	decl := plugins.MediaKindMeta{
		Key: "film", Label: "Films",
		Library: plugins.KindLibraryDecl{Name: "Films"},
		Levels:  []plugins.KindLevel{{Key: "film", Label: "Film", Playable: true}},
		Fields:  []plugins.KindField{{Key: "popularity", Type: "float", Label: "Popularity"}},
		Sync:    plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
	}
	if _, err := pluginsStore.UpsertKind(ctx, pluginID, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}
	insert := func(first, end int) {
		t.Helper()
		items := make([]core.KindItem, 0, end-first)
		for i := first; i < end; i++ {
			items = append(items, core.KindItem{ID: fmt.Sprint(i), Level: "film", Playable: true,
				Title: fmt.Sprintf("Film %05d", i), Fields: map[string]json.RawMessage{"popularity": json.RawMessage(fmt.Sprint(i + 10))},
			})
		}
		for batch := range slices.Chunk(items, 100) {
			if n, err := pluginsStore.UpsertItems(ctx, pluginID, decl.Key, batch); err != nil || n != len(batch) {
				t.Fatalf("upserted %d of %d items: %v", n, len(batch), err)
			}
		}
	}
	insert(0, 5)
	native := core.MovieKey(1)
	if err := c.UpsertTitle(ctx, core.Title{Key: native, Type: core.TypeMovie, Title: "First Film", Popularity: 10_000,
		Released: now.AddDate(-1, 0, 0)}, true); err != nil {
		t.Fatal(err)
	}
	pluginKey := func(i int) core.RatingKey {
		t.Helper()
		ref := core.NewItemRef(pluginID, decl.Key, fmt.Sprint(i))
		items, err := pluginsStore.GetByRefs(ctx, []core.ItemRef{ref})
		if err != nil || items[ref].Item.Key == 0 {
			t.Fatalf("read plugin fixture item %d: %v", i, err)
		}
		return items[ref].Item.Key
	}
	watched := pluginKey(0)
	if _, err := db.ExecContext(ctx, "INSERT INTO state_watch(user_id,rating_key,view_count) VALUES(?,?,1)", 7, watched); err != nil {
		t.Fatal(err)
	}
	unplayed := false
	read := func(offset, total int, overlap bool, want ...core.RatingKey) int64 {
		t.Helper()
		req, stats := store.WithQueryStats(ctx)
		rank, err := pluginsStore.TitleBrowseRank(req, BrowseQuery{
			LibraryID: libraryID, Level: decl.Key, ViewerID: 7, Watched: &unplayed,
		}, core.SortPopularity, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		ranks := []core.TitleBrowseRank{rank}
		if overlap {
			ranks = append(ranks, rank)
		}
		page, err := c.BrowseTitleUnion(req, core.BrowseQuery{Sort: core.SortPopularity, Desc: true, Offset: offset, Limit: len(want)},
			[]core.Filter{{Type: core.TypeMovie}}, ranks...)
		if err != nil {
			t.Fatal(err)
		}
		var got []core.RatingKey
		for _, item := range page.Items {
			got = append(got, item.Key)
		}
		if !page.TotalExact || page.Total != total || !slices.Equal(got, want) {
			t.Fatalf("offset %d: keys=%v total=%d exact=%t, want %v and exact total %d", offset, got, page.Total, page.TotalExact, want, total)
		}
		if n := stats.Queries(); n > 12 {
			t.Fatalf("offset %d: %d SQL queries, ceiling 12", offset, n)
		}
		if n := stats.MaxRows(); n > 2 {
			t.Fatalf("offset %d: read %d rows in a statement for a two-title page", offset, n)
		}
		return stats.Queries()
	}
	c.ClearTitleSnapshots()
	small := read(0, 5, false, native, pluginKey(4))
	insert(5, 1600)
	if _, err := db.ExecContext(ctx, "ANALYZE plugin_items"); err != nil {
		t.Fatal(err)
	}
	for _, desc := range []bool{false, true} {
		direction := "asc"
		if desc {
			direction = "desc"
		}
		rank, err := pluginsStore.TitleBrowseRank(ctx, BrowseQuery{
			LibraryID: libraryID, Level: decl.Key, Sort: "rating:" + direction, ViewerID: 7, Watched: &unplayed,
		}, core.SortPopularity, nil, false, TitleRankPolicy{Decl: decl, LevelTypes: map[core.MediaType][]string{core.TypeMovie: {decl.Key}}})
		if err != nil {
			t.Fatal(err)
		}
		// This is the bounded source page the union wraps before merging.
		query := "SELECT * FROM (" + rank.SQL + " ORDER BY sort_value " + direction + " NULLS LAST, rating_key ASC LIMIT ?) source_page"
		args := append(append([]any(nil), rank.Args...), 2)
		var plan string
		postgres := store.DialectOf(db) == store.Postgres
		if postgres {
			if err := db.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+query, args...).Scan(&plan); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(plan, `"Node Type": "Sort"`) || strings.Contains(plan, `"Node Type": "Incremental Sort"`) {
				t.Fatalf("bounded plugin popularity source sorts in PostgreSQL: %s", plan)
			}
		} else {
			plan = explainSQLitePlan(t, ctx, db, query, args...)
			if strings.Contains(plan, "TEMP B-TREE FOR ORDER BY") || !desc && strings.Contains(plan, "TEMP B-TREE") {
				t.Fatalf("bounded plugin popularity source sorts in SQLite: %s", plan)
			}
		}
		if want := titleRankPopularityIndex(postgres && desc); !strings.Contains(plan, want) {
			t.Fatalf("bounded plugin popularity source uses %q, want index %s", plan, want)
		}
	}
	c.ClearTitleSnapshots()
	if large := read(0, 1600, false, native, pluginKey(1599)); large > small {
		t.Fatalf("growing the plugin store increased SQL queries from %d to %d", small, large)
	}
	read(1598, 1600, false, pluginKey(2), pluginKey(1))
	read(1598, 1600, true, pluginKey(2), pluginKey(1))

	viewerCtx := core.WithCatalogViewer(ctx, &core.User{ID: 7})
	cached := func(offset, limit, total int, expectCount, expectRank bool, want ...core.RatingKey) {
		t.Helper()
		req, stats := store.WithQueryStats(viewerCtx)
		rank, err := pluginsStore.TitleBrowseRank(req, BrowseQuery{
			LibraryID: libraryID, Level: decl.Key, ViewerID: 7, Watched: &unplayed,
		}, core.SortPopularity, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		page, err := c.BrowseCachedTitleUnion(req, core.BrowseQuery{Sort: core.SortPopularity, Desc: true, Offset: offset, Limit: limit},
			[]core.Filter{{Type: core.TypeMovie}}, rank)
		if err != nil {
			t.Fatal(err)
		}
		var got []core.RatingKey
		for _, item := range page.Items {
			got = append(got, item.Key)
		}
		if !page.TotalExact || page.Total != total || !slices.Equal(got, want) {
			t.Fatalf("cached offset %d: keys=%v total=%d exact=%t, want %v and exact total %d", offset, got, page.Total, page.TotalExact, want, total)
		}
		var counted, ranked bool
		for _, stmt := range stats.Statements() {
			counted = counted || strings.Contains(stmt.SQL, " AS title_union_total")
			ranked = ranked || strings.Contains(stmt.SQL, "ORDER BY sort_value")
		}
		if counted != expectCount || ranked != expectRank {
			t.Fatalf("cached offset %d limit %d: count=%t rank=%t, want count=%t rank=%t", offset, limit, counted, ranked, expectCount, expectRank)
		}
	}
	last := pluginKey(1599)
	cached(0, 0, 1600, true, false)
	cached(0, 2, 1600, false, true, native, last)
	now = now.Add(2 * time.Minute)
	cached(0, 2, 1600, false, false, native, last)
	cached(0, 0, 1600, false, false)
	cached(1598, 2, 1600, false, false, pluginKey(2), pluginKey(1))

	// A committed watch change invalidates the ranks even though no title
	// or library changed. A plugin import invalidates the same viewer page.
	if _, err := db.ExecContext(ctx, "INSERT INTO state_watch(user_id,rating_key,view_count) VALUES(?,?,1)", 7, last); err != nil {
		t.Fatal(err)
	}
	cached(0, 2, 1599, true, true, native, pluginKey(1598))
	insert(1600, 1601)
	cached(0, 2, 1600, true, true, native, pluginKey(1600))

}

func TestTitleRankProjectedViewerPolicy(t *testing.T) {
	ctx := context.Background()
	pluginsStore, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)

	const pluginID = "community.titlepolicy"
	const libraryID core.LibraryID = 45
	decl := plugins.MediaKindMeta{
		Key: "film", Label: "Films",
		Library: plugins.KindLibraryDecl{Name: "Films"},
		Levels:  []plugins.KindLevel{{Key: "film", Label: "Film", Playable: true}},
		Fields: []plugins.KindField{
			{Key: "genre", Type: "strings", Label: "Genre"},
			{Key: "contentRating", Type: "string", Label: "Rating"},
		},
		Sync: plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
	}
	if _, err := pluginsStore.UpsertKind(ctx, pluginID, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}
	items := []core.KindItem{
		{ID: "comedy", Level: "film", Title: "Last by name", Index: 1, Fields: map[string]json.RawMessage{
			"genre": rawJSON(t, []string{"Comedy"}), "contentRating": rawJSON(t, "PG"),
		}},
		{ID: "drama", Level: "film", Title: "First by name", Index: 2, Fields: map[string]json.RawMessage{
			"genre": rawJSON(t, []string{"Drama"}), "contentRating": rawJSON(t, "PG-13"),
		}},
		{ID: "horror", Level: "film", Title: "Horror", Index: 3, Fields: map[string]json.RawMessage{
			"genre": rawJSON(t, []string{"Horror"}), "contentRating": rawJSON(t, "PG"),
		}},
		{ID: "unrated", Level: "film", Title: "Unrated", Index: 4},
	}
	if n, err := pluginsStore.UpsertItems(ctx, pluginID, decl.Key, items); err != nil || n != len(items) {
		t.Fatalf("upserted %d of %d items: %v", n, len(items), err)
	}
	key := func(id string) core.RatingKey {
		t.Helper()
		ref := core.NewItemRef(pluginID, decl.Key, id)
		rows, err := pluginsStore.GetByRefs(ctx, []core.ItemRef{ref})
		if err != nil || rows[ref].Item.Key == 0 {
			t.Fatalf("read %s: %v", id, err)
		}
		return rows[ref].Item.Key
	}
	comedy, drama := key("comedy"), key("drama")
	rules, err := libraryfilter.CompilePolicy([]core.LibraryExclusion{{MediaType: "movie", Action: "hide", Match: "all",
		Rules: []core.CollectionRule{{Field: "genre", Op: "is", Value: rawJSON(t, "Horror")}},
	}}, "show")
	if err != nil {
		t.Fatal(err)
	}

	check := func(policy libraryfilter.PluginTitlePolicy, offset, limit, total int, want ...core.RatingKey) {
		t.Helper()
		req, stats := store.WithQueryStats(ctx)
		rank, err := pluginsStore.TitleBrowseRank(req, BrowseQuery{LibraryID: libraryID, Level: "film"}, core.SortIndex, nil, false,
			TitleRankPolicy{Viewer: policy, Decl: decl, LevelTypes: map[core.MediaType][]string{core.TypeMovie: {"film"}}})
		if err != nil {
			t.Fatal(err)
		}
		page, err := c.BrowseTitleUnion(req, core.BrowseQuery{Sort: core.SortIndex, Offset: offset, Limit: limit}, nil, rank)
		if err != nil {
			t.Fatal(err)
		}
		var got []core.RatingKey
		for _, item := range page.Items {
			got = append(got, item.Key)
		}
		if !page.TotalExact || page.Total != total || !slices.Equal(got, want) {
			t.Fatalf("offset %d: keys=%v total=%d exact=%t, want %v and exact total %d", offset, got, page.Total, page.TotalExact, want, total)
		}
		if n := stats.Queries(); n > 2 {
			t.Fatalf("offset %d: %d SQL queries, ceiling 2", offset, n)
		}
	}
	viewer := libraryfilter.PluginTitlePolicy{Rules: rules, RatingCap: "PG-13"}
	check(viewer, 0, 2, 2, comedy, drama)
	check(viewer, 1, 1, 2, drama)
	check(viewer, 0, 0, 2)
	viewer.RatingCap = "G"
	check(viewer, 0, 2, 0)

	viewer.RatingCap = ""
	viewer.Movie.ContentRatings = []string{"PG"}
	check(viewer, 0, 2, 1, comedy)
	viewer.UseOwnerTags = true
	viewer.Movie.IncludeCollectionNames = []string{"shared"}
	if _, err := db.ExecContext(ctx, "INSERT INTO catalog_owner_tags(key,tag) VALUES(?,?)", drama, "shared"); err != nil {
		t.Fatal(err)
	}
	check(viewer, 0, 2, 0)
	viewer.Movie.ContentRatings = []string{"PG-13"}
	check(viewer, 0, 2, 1, drama)
}

func TestProjectedTitleFiltersApplyToPluginAndCollectionRanks(t *testing.T) {
	ctx := context.Background()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	premiere := now.Add(150 * time.Second)
	c, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	const (
		pluginID                    = "community.rootfilters"
		libraryID    core.LibraryID = 46
		collectionID                = 97
	)
	decl := plugins.MediaKindMeta{
		Key: "film", Label: "Films",
		Library: plugins.KindLibraryDecl{Name: "Films"},
		Levels:  []plugins.KindLevel{{Key: "film", Label: "Film", Playable: true}},
		Fields: []plugins.KindField{
			{Key: "genres", Type: "strings", Label: "Genres"},
			{Key: "contentRating", Type: "string", Label: "Rating"},
			{Key: "studio", Type: "string", Label: "Studio"},
		},
		Sync: plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
	}
	if _, err := s.UpsertKind(ctx, pluginID, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}
	items := []core.KindItem{
		{ID: "horror", Level: "film", Title: "Movie Night", Year: 1995, Fields: map[string]json.RawMessage{
			"genres": rawJSON(t, []string{"Horror"}), "contentRating": rawJSON(t, "R"), "studio": rawJSON(t, "Studio, Inc."),
		}},
		{ID: "comedy", Level: "film", Title: "Movie Morning", Year: 2004, Fields: map[string]json.RawMessage{
			"genres": rawJSON(t, []string{"Comedy"}), "contentRating": rawJSON(t, "PG"), "studio": rawJSON(t, "Second Studio"),
		}},
		{ID: "drama", Level: "film", Title: "Afternoon", Year: 1998, Released: premiere.Unix(), Fields: map[string]json.RawMessage{
			"genres": rawJSON(t, []string{"Drama"}), "contentRating": rawJSON(t, "PG"),
		}},
	}
	if n, err := s.UpsertItems(ctx, pluginID, decl.Key, items); err != nil || n != len(items) {
		t.Fatalf("upserted %d of %d items: %v", n, len(items), err)
	}
	var refs []core.ItemRef
	for _, item := range items {
		refs = append(refs, core.NewItemRef(pluginID, decl.Key, item.ID))
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := s.ReplaceCollectionItemsTx(ctx, tx, collectionID, refs); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	found, err := s.GetByRefs(ctx, refs)
	if err != nil || len(found) != len(refs) {
		t.Fatalf("read stored items: %d, %v", len(found), err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES (?,'a'),(?,'b'),(?,'b')`,
		found[refs[0]].Item.Key, found[refs[0]].Item.Key, found[refs[1]].Item.Key); err != nil {
		t.Fatal(err)
	}
	policy := TitleRankPolicy{Decl: decl, LevelTypes: map[core.MediaType][]string{core.TypeMovie: {decl.Key}}}
	rank, err := s.TitleBrowseRank(ctx, BrowseQuery{LibraryID: libraryID, Level: decl.Key}, core.SortTitle, nil, false, policy)
	if err != nil {
		t.Fatal(err)
	}
	picks, err := s.TitleBrowseRank(ctx, BrowseQuery{LibraryID: libraryID, CollectionID: collectionID, AnyLevel: true}, core.SortTitle, nil, false, policy)
	if err != nil {
		t.Fatal(err)
	}
	if rank.WholeItemScope == "" || rank.WholeItemScope != picks.WholeItemScope {
		t.Fatalf("equivalent recursive scopes: source %q, collection %q", rank.WholeItemScope, picks.WholeItemScope)
	}
	var count int
	if err := db.QueryRowContext(ctx, rank.CountSQL, rank.CountArgs...).Scan(&count); err != nil || count != len(items) {
		t.Fatalf("source tally: count %d, err %v", count, err)
	}
	page, err := c.BrowseTitleUnion(ctx, core.BrowseQuery{Sort: core.SortTitle, Offset: 1, Limit: 2}, nil, picks, rank)
	want := []core.RatingKey{found[refs[1]].Item.Key, found[refs[0]].Item.Key}
	if err != nil || page.Total != len(items) || len(page.Items) != len(want) ||
		page.Items[0].Key != want[0] || page.Items[1].Key != want[1] {
		t.Fatalf("overlapping scopes returned %+v, err %v", page, err)
	}
	for _, tc := range []struct {
		name   string
		filter core.Filter
		want   []core.RatingKey
	}{
		{"name prefix", core.Filter{NameStartsWith: "Movie"}, []core.RatingKey{found[refs[1]].Item.Key, found[refs[0]].Item.Key}},
		{"name lower bound", core.Filter{NameStartsWithOrGreater: "Movie"}, []core.RatingKey{found[refs[1]].Item.Key, found[refs[0]].Item.Key}},
		{"one year", core.Filter{YearFrom: 1995, YearTo: 1995}, []core.RatingKey{found[refs[0]].Item.Key}},
		{"year list", core.Filter{Years: []int{1998, 2004}}, []core.RatingKey{found[refs[2]].Item.Key, found[refs[1]].Item.Key}},
		{"studios", core.Filter{Studios: []string{"Studio, Inc.", "Second Studio"}}, []core.RatingKey{found[refs[1]].Item.Key, found[refs[0]].Item.Key}},
		{"rating", core.Filter{ContentRatings: []string{"R"}}, []core.RatingKey{found[refs[0]].Item.Key}},
		{"genre without an indexed facet", core.Filter{Genres: []string{"Horror"}}, []core.RatingKey{found[refs[0]].Item.Key}},
		{"any requested genre", core.Filter{Genres: []string{"Horror", "Comedy"}}, []core.RatingKey{found[refs[1]].Item.Key, found[refs[0]].Item.Key}},
		{"any owner tag", core.Filter{Tags: []string{" A ", "B"}}, []core.RatingKey{found[refs[1]].Item.Key, found[refs[0]].Item.Key}},
		{"combined", core.Filter{NameStartsWith: "Movie", Genres: []string{"Horror"}, ContentRatings: []string{"PG"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter, _ := core.SplitPluginTitleFilter(tc.filter)
			var ranks []core.TitleBrowseRank
			for _, collection := range []int64{0, collectionID} {
				q := BrowseQuery{LibraryID: libraryID, CollectionID: collection, Level: decl.Key, TitleFilter: filter, Limit: 10}
				rank, err := s.TitleBrowseRank(ctx, q, core.SortTitle, nil, false)
				if err != nil {
					t.Fatal(err)
				}
				ranks = append(ranks, rank)
				page, err := s.Browse(ctx, q)
				var got []core.RatingKey
				for _, item := range page.Items {
					got = append(got, item.Key)
				}
				if err != nil || page.Total != len(tc.want) || !page.TotalExact || !slices.Equal(got, tc.want) {
					t.Fatalf("collection %d: got %v (total %d exact %t, err %v), want %v", collection, got, page.Total, page.TotalExact, err, tc.want)
				}
			}
			page, err := c.BrowseTitleUnion(ctx, core.BrowseQuery{Sort: core.SortTitle, Limit: 10}, nil, ranks...)
			var got []core.RatingKey
			for _, item := range page.Items {
				got = append(got, item.Key)
			}
			if err != nil || page.Total != len(tc.want) || !page.TotalExact || !slices.Equal(got, tc.want) {
				t.Fatalf("combined ranks: got %v (total %d exact %t, err %v), want %v", got, page.Total, page.TotalExact, err, tc.want)
			}
		})
	}

	// This viewer can see the plugin only through the saved collection.
	// A premiere ends the upcoming exception, and the digital age cutoff
	// subsequently admits the title again with no catalogue write.
	req := core.WithCatalogViewer(ctx, &core.User{ID: 7})
	const digitalAge = 120 * 24 * time.Hour
	checkDigital := func(want int, cold bool) {
		t.Helper()
		traced, stats := store.WithQueryStats(req)
		limited := policy
		limited.Viewer = libraryfilter.PluginTitlePolicy{
			RatingCap: "PG-13", DigitalOnly: true, AllowUpcoming: true,
			Now: now.Unix(), ReleaseCutoff: now.Add(-digitalAge).Unix(),
		}
		picks, err := s.TitleBrowseRank(traced, BrowseQuery{LibraryID: libraryID, CollectionID: collectionID, AnyLevel: true}, core.SortTitle, nil, false, limited)
		if err != nil {
			t.Fatal(err)
		}
		page, err := c.BrowseCachedTitleUnion(traced, core.BrowseQuery{Sort: core.SortTitle, Limit: 10}, nil, picks)
		if err != nil || page.Total != want || len(page.Items) != want {
			t.Fatalf("at %s: got total %d and %d items, want %d, err %v", now, page.Total, len(page.Items), want, err)
		}
		var counted bool
		for _, stmt := range stats.Statements() {
			counted = counted || strings.Contains(stmt.SQL, " AS title_union_total")
		}
		if counted != cold {
			t.Fatalf("at %s: count queried = %t, want %t", now, counted, cold)
		}
	}
	checkDigital(1, true)
	now = premiere.Add(-time.Second)
	checkDigital(1, false)
	now = premiere.Add(2 * time.Second)
	checkDigital(0, true)
	checkDigital(0, false)
	now = premiere.Add(digitalAge + time.Second)
	checkDigital(1, true)
	checkDigital(1, false)

	// A native premiere changes the root count even when the other
	// candidates overlap across a plugin library and its collection.
	movie := core.MovieKey(9200001)
	release := now.Add(150 * time.Second)
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,browsable,adult,released_ts)
		VALUES(?,'movie',9200001,'Movie Premiere','movie premiere',1,0,?)`, movie, release.Unix()); err != nil {
		t.Fatal(err)
	}
	checkMixed := func(want int) {
		t.Helper()
		for _, viewer := range []*core.User{{ID: 1, IsOwner: true}, {ID: 7}} {
			view := core.WithCatalogViewer(ctx, viewer)
			filters := []core.Filter{{Type: core.TypeMovie}}
			for _, limit := range []int{0, 10} {
				page, err := c.BrowseCachedTitleUnion(view, core.BrowseQuery{Sort: core.SortTitle, Limit: limit}, filters, rank, picks)
				if err != nil || page.Total != want || len(page.Items) != min(want, limit) {
					t.Fatalf("viewer %d at %s limit %d: got total %d and %d items, want %d, err %v",
						viewer.ID, now, limit, page.Total, len(page.Items), want, err)
				}
			}
		}
	}
	checkMixed(3)
	now = release.Add(2 * time.Second)
	checkMixed(4)
	checkMixed(4)
}
