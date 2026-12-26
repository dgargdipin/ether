package catalog

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestTitleUnionMoviePopularityMergesLivePrefixes(t *testing.T) {
	ctx := core.WithBoundedItemTotals(t.Context())
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	movie := core.MovieKey
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	future := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	for _, row := range []struct {
		id         int64
		title      string
		popularity float64
		browsable  int
		adult      int
		at         int64
	}{
		{1, "Zulu", 9, 1, 0, released},
		{2, "alpha", 2, 1, 0, released},
		{3, "", -2, 1, 0, released},
		{4, "Éclair", 0, 1, 0, released},
		{5, "ä", -2, 1, 0, released},
		{6, "Excluded member", 100, 0, 0, future},
		{7, "Outside member scope", 100, 0, 0, future},
		{8, "Future member", 8, 0, 0, future},
		{9, "Adult member", 100, 1, 1, released},
		{10, "Zero member", 0, 0, 0, future},
	} {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles
			(key,type,title,sort_title,popularity,browsable,adult,released_ts)
			VALUES (?,'movie',?,?,?,?,?,?)`, movie(row.id), row.title, strings.ToLower(row.title),
			row.popularity, row.browsable, row.adult, row.at); err != nil {
			t.Fatal(err)
		}
	}
	source := core.LocalCatalogueSource(10)
	for _, id := range []int64{1, 6, 8, 9, 10} {
		if _, err := c.db.ExecContext(ctx, "INSERT INTO libraries_catalogue_members(source_id,key) VALUES (?,?)", source, movie(id)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.RebuildRank(ctx); err != nil {
		t.Fatal(err)
	}
	// Promote a movie after the rank snapshot and tie it with a different
	// title prefix and the plugin source.
	if _, err := c.db.ExecContext(ctx, "UPDATE catalog_titles SET popularity=9 WHERE key=?", movie(2)); err != nil {
		t.Fatal(err)
	}
	filters := []core.Filter{
		{Type: core.TypeMovie},
		{Type: core.TypeMovie, CatalogueSources: []string{source}, ExcludeKeys: []core.RatingKey{movie(6)}},
	}
	plugin, missing := core.PluginKey(1), core.PluginKey(2)
	pluginRank := core.TitleBrowseRank{
		SQL: `SELECT CAST(? AS BIGINT) AS rating_key, CAST(9 AS DOUBLE PRECISION) AS sort_value, 'aardvark' AS sort_title
			UNION ALL SELECT CAST(? AS BIGINT), CAST(NULL AS DOUBLE PRECISION), 'beta'`,
		Args:           []any{plugin, missing},
		MembershipSQL:  "SELECT CAST(? AS BIGINT) AS rating_key UNION ALL SELECT CAST(? AS BIGINT)",
		MembershipArgs: []any{plugin, missing},
		PluginLibrary:  40,
	}
	want := []core.RatingKey{movie(1), movie(2), plugin, movie(8), movie(3), movie(5), movie(4), movie(10), missing}
	req, stats := store.WithQueryStats(ctx)
	for offset := 0; offset <= len(want)+1; offset++ {
		q := core.BrowseQuery{Sort: core.SortPopularity, Desc: true, Offset: offset, Limit: 1}
		page, err := c.BrowseTitleUnion(req, q, filters, pluginRank)
		var keys []core.RatingKey
		for _, item := range page.Items {
			keys = append(keys, item.Key)
		}
		expected := want[min(offset, len(want)):min(offset+q.Limit, len(want))]
		if err != nil || !page.TotalExact || page.Total != len(want) || !slices.Equal(keys, expected) {
			t.Fatalf("offset %d: keys %v, total %d (exact %t), err %v; want %v, exact total %d",
				offset, keys, page.Total, page.TotalExact, err, expected, len(want))
		}
	}
	var ranked int64
	for _, stmt := range stats.Statements() {
		if strings.Count(stmt.SQL, "ORDER BY t.popularity DESC,t.key ASC LIMIT ?") == 3 {
			ranked += stmt.Count
		}
	}
	if ranked != int64(len(want)) {
		t.Fatalf("bounded live rank pages = %d, want %d", ranked, len(want))
	}
}
