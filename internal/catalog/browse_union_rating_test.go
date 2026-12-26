package catalog

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestTitleUnionRatingLiveMixedPages(t *testing.T) {
	ctx := core.WithBoundedItemTotals(t.Context())
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	movie, show := core.MovieKey, core.ShowKey
	const released = int64(1577836800)
	for _, row := range []struct {
		key     core.RatingKey
		typ     core.MediaType
		rating  float64
		library core.LibraryID
		adult   int
		at      int64
	}{
		{movie(1), core.TypeMovie, 2, 0, 0, released},
		{movie(2), core.TypeMovie, 0, 0, 0, released},
		{movie(3), core.TypeMovie, -2, 10, 0, released},
		{movie(4), core.TypeMovie, 4, 20, 0, released},
		{movie(5), core.TypeMovie, 100, 30, 0, released},
		{movie(6), core.TypeMovie, 100, 0, 1, released},
		{show(1), core.TypeShow, 6, 0, 0, released},
		{show(2), core.TypeShow, 0, 0, 0, released},
		{show(3), core.TypeShow, 100, 0, 0, 0},
		{show(4), core.TypeShow, 100, 0, 0, time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC).Unix()},
	} {
		manualType := core.MediaType("")
		if row.library != 0 {
			manualType = row.typ
		}
		if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles
			(key,type,title,sort_title,rating,manual_type,manual_library,adult,released_ts,browsable)
			VALUES (?,?,'Title','title',?,?,?,?,?,1)`, row.key, row.typ, row.rating, manualType, row.library, row.adult, row.at); err != nil {
			t.Fatal(err)
		}
	}
	filters := []core.Filter{
		{Type: core.TypeMovie, ManualLibraryID: 10, ExtraFallback: "show"},
		{Type: core.TypeMovie, ManualLibraryID: 20},
		{Type: core.TypeShow},
	}
	plugin, unratedPlugin := core.PluginKey(1), core.PluginKey(2)
	pluginRank := core.TitleBrowseRank{
		SQL: `SELECT CAST(? AS BIGINT) AS rating_key, CAST(6 AS DOUBLE PRECISION) AS sort_value, 'alpha' AS sort_title
			UNION ALL SELECT CAST(? AS BIGINT), CAST(NULL AS DOUBLE PRECISION), 'alpha'`,
		Args:           []any{plugin, unratedPlugin},
		MembershipSQL:  "SELECT CAST(? AS BIGINT) AS rating_key UNION ALL SELECT CAST(? AS BIGINT)",
		MembershipArgs: []any{plugin, unratedPlugin},
		PluginLibrary:  40,
	}
	before, err := c.BrowseTitleUnion(ctx, core.BrowseQuery{Sort: core.SortRating, Desc: true, Limit: 1}, filters, pluginRank)
	if err != nil || len(before.Items) != 1 || before.Items[0].Key != show(1) {
		t.Fatalf("before rating update: %+v, %v", before, err)
	}
	if err := c.UpsertTitle(ctx, core.Title{
		Key: movie(1), Type: core.TypeMovie, Title: "Title", Released: time.Unix(released, 0), Rating: 6,
	}, true); err != nil {
		t.Fatal(err)
	}
	for _, order := range []struct {
		desc bool
		keys []core.RatingKey
	}{
		{false, []core.RatingKey{movie(3), movie(4), movie(1), show(1), plugin, movie(2), show(2), unratedPlugin}},
		{true, []core.RatingKey{movie(1), show(1), plugin, movie(4), movie(3), movie(2), show(2), unratedPlugin}},
	} {
		const limit = 3
		for offset := 0; offset <= len(order.keys)+1; offset += limit {
			req, stats := store.WithQueryStats(ctx)
			page, err := c.BrowseTitleUnion(req, core.BrowseQuery{Sort: core.SortRating, Desc: order.desc, Offset: offset, Limit: limit}, filters, pluginRank)
			if err != nil {
				t.Fatal(err)
			}
			var got []core.RatingKey
			for _, item := range page.Items {
				got = append(got, item.Key)
			}
			total := len(order.keys)
			want := order.keys[min(offset, total):min(offset+limit, total)]
			if !page.TotalExact || page.Total != total || !slices.Equal(got, want) {
				t.Fatalf("desc=%t offset=%d: keys %v, total %d (exact %t); want %v, exact total %d", order.desc, offset, got, page.Total, page.TotalExact, want, total)
			}
			if offset != 0 {
				continue
			}
			dir := " ASC"
			if order.desc {
				dir = " DESC"
			}
			var ranked bool
			var tallies int64
			for _, stmt := range stats.Statements() {
				if strings.HasPrefix(stmt.SQL, "SELECT rating_key, 0, sort_value, sort_title") {
					ranked = strings.Count(stmt.SQL, "ORDER BY t.rating"+dir+", t.key ASC LIMIT") == 4 &&
						strings.Count(stmt.SQL, "ORDER BY t.key ASC LIMIT") == 2
				}
				if strings.Contains(stmt.SQL, "FROM catalog_browse_tally WHERE") {
					tallies += stmt.Count
				}
			}
			if !ranked || tallies != 2 {
				t.Fatalf("desc=%t: expected live rank ranges and two disjoint tally reads; ranked=%t tallies=%d", order.desc, ranked, tallies)
			}
		}
	}
	count, err := c.BrowseTitleUnion(t.Context(), core.BrowseQuery{Sort: core.SortRating}, filters, pluginRank)
	if err != nil || !count.TotalExact || count.Total != 8 || len(count.Items) != 0 {
		t.Fatalf("exact count without a page: %+v, %v", count, err)
	}
}

func TestTitleUnionRatingBoundedCountPreservesStepAside(t *testing.T) {
	ctx := core.WithBoundedItemTotals(t.Context())
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	movie, hidden, show := core.MovieKey(1), core.MovieKey(2), core.ShowKey(1)
	for _, title := range []core.Title{
		{Key: movie, Type: core.TypeMovie, Title: "Movie", Rating: 4},
		{Key: hidden, Type: core.TypeMovie, Title: "Held movie", Rating: 5},
		{Key: show, Type: core.TypeShow, Title: "Series", Rating: 6},
	} {
		title.Released = time.Unix(1577836800, 0)
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS media_server_hidden (protocol TEXT NOT NULL, key BIGINT NOT NULL, PRIMARY KEY(protocol,key))`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO media_server_hidden(protocol,key) VALUES ('jellyfin',?)`, hidden); err != nil {
		t.Fatal(err)
	}
	filters := []core.Filter{{Type: core.TypeMovie, StepAsideProtocol: "jellyfin"}, {Type: core.TypeShow}}
	req, stats := store.WithQueryStats(ctx)
	page, err := c.BrowseTitleUnion(req, core.BrowseQuery{Sort: core.SortRating, Offset: 1, Limit: 1}, filters)
	if err != nil || !page.TotalExact || page.Total != 2 || len(page.Items) != 1 || page.Items[0].Key != show {
		t.Fatalf("second admitted title: %+v, %v", page, err)
	}
	var partitioned bool
	for _, stmt := range stats.Statements() {
		if strings.Contains(stmt.SQL, " AS title_union_total") && strings.Count(stmt.SQL, ") type_matches") == 2 &&
			strings.Contains(stmt.SQL, "FROM media_server_hidden") {
			partitioned = true
		}
	}
	if !partitioned {
		t.Fatal("expected a bounded count over both type scopes with Step Aside")
	}

	// Another native library can admit the held movie. Its narrower key
	// scope also overlaps the ordinary movie and must count it only once.
	filters = append(filters, core.Filter{Type: core.TypeMovie, IncludeKeys: []core.RatingKey{movie, hidden}})
	page, err = c.BrowseTitleUnion(ctx, core.BrowseQuery{Sort: core.SortRating, Offset: 1, Limit: 1}, filters)
	if err != nil || !page.TotalExact || page.Total != 3 || len(page.Items) != 1 || page.Items[0].Key != hidden {
		t.Fatalf("second title across different native scopes: %+v, %v", page, err)
	}
}

func TestTitleUnionRatingWalksMixedCatalogueSources(t *testing.T) {
	ctx := core.WithBoundedItemTotals(t.Context())
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	broad, owned, outside, excluded := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.MovieKey(4)
	show := core.ShowKey(1)
	released := time.Unix(1577836800, 0)
	future := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, row := range []struct {
		title     core.Title
		browsable bool
	}{
		{core.Title{Key: broad, Type: core.TypeMovie, Title: "Released movie", Released: released, Rating: 5}, true},
		{core.Title{Key: owned, Type: core.TypeMovie, Title: "Owned movie", Released: future, Rating: 8}, false},
		{core.Title{Key: outside, Type: core.TypeMovie, Title: "Outside source", Released: future, Rating: 10}, false},
		{core.Title{Key: excluded, Type: core.TypeMovie, Title: "Excluded movie", Released: future, Rating: 9}, false},
		{core.Title{Key: show, Type: core.TypeShow, Title: "Unrated series", Released: released}, true},
	} {
		if err := c.UpsertTitle(ctx, row.title, row.browsable); err != nil {
			t.Fatal(err)
		}
	}
	source := core.LocalCatalogueSource(10)
	for _, key := range []core.RatingKey{broad, owned, excluded} {
		if _, err := c.db.ExecContext(ctx, "INSERT INTO libraries_catalogue_members(source_id,key) VALUES (?,?)", source, key); err != nil {
			t.Fatal(err)
		}
	}
	filters := []core.Filter{
		{Type: core.TypeMovie},
		{Type: core.TypeMovie, CatalogueSources: []string{source}, ExtraFallback: "show", ExcludeKeys: []core.RatingKey{excluded}},
		{Type: core.TypeShow},
	}
	keys := func(page core.Page) []core.RatingKey {
		var keys []core.RatingKey
		for _, item := range page.Items {
			keys = append(keys, item.Key)
		}
		return keys
	}
	for i, want := range [][]core.RatingKey{{broad}, {owned, broad}, {show}} {
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: filters[i], Sort: core.SortRating, Desc: true, Limit: 10})
		if err != nil || !page.TotalExact || page.Total != len(want) || !slices.Equal(keys(page), want) {
			t.Fatalf("browse scope %d: keys %v, total %d (exact %t), err %v; want %v", i, keys(page), page.Total, page.TotalExact, err, want)
		}
	}

	// The owned title bypasses ordinary release admission, and the shared
	// title appears once. The page split must leave the unrated item last.
	req, stats := store.WithQueryStats(ctx)
	for _, order := range []struct {
		desc  bool
		first []core.RatingKey
	}{
		{false, []core.RatingKey{broad, owned}},
		{true, []core.RatingKey{owned, broad}},
	} {
		for i, want := range [][]core.RatingKey{order.first, {show}} {
			page, err := c.BrowseTitleUnion(req, core.BrowseQuery{Sort: core.SortRating, Desc: order.desc, Offset: i * 2, Limit: 2}, filters)
			if err != nil || !page.TotalExact || page.Total != 3 || !slices.Equal(keys(page), want) {
				t.Fatalf("union desc=%t page %d: keys %v, total %d (exact %t), err %v; want %v", order.desc, i, keys(page), page.Total, page.TotalExact, err, want)
			}
		}
	}
	var rankedAsc, rankedDesc, counted bool
	for _, stmt := range stats.Statements() {
		if strings.Contains(stmt.SQL, "FROM catalog_browse_tally WHERE") {
			t.Fatal("overlapping source scopes must use the count fallback")
		}
		if !strings.Contains(stmt.SQL, "AND CASE WHEN ") || !strings.Contains(stmt.SQL, "libraries_catalogue_members") {
			continue
		}
		rankedAsc = rankedAsc || strings.Count(stmt.SQL, "ORDER BY t.rating ASC, t.key ASC LIMIT") == 4
		rankedDesc = rankedDesc || strings.Count(stmt.SQL, "ORDER BY t.rating DESC, t.key ASC LIMIT") == 4
		counted = counted || (strings.Contains(stmt.SQL, " AS title_union_total") && strings.Count(stmt.SQL, ") type_matches") == 2)
	}
	if !rankedAsc || !rankedDesc || !counted {
		t.Fatalf("expected live rating ranges and per-type capped counts with source membership; asc=%t desc=%t counted=%t", rankedAsc, rankedDesc, counted)
	}
}
