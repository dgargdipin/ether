package pluginitems

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestTitleBrowseRankMixedPremiereDate(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	c, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE IF NOT EXISTS libraries_catalogue_members (
		source_id TEXT NOT NULL, key BIGINT NOT NULL, PRIMARY KEY(source_id,key))`)
	exec(`CREATE TABLE IF NOT EXISTS availability_gate (
		policy TEXT NOT NULL, rating_key BIGINT NOT NULL, closed BIGINT NOT NULL, PRIMARY KEY(policy,rating_key))`)

	historical, movie, epoch, missing, ownedFuture, future := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.MovieKey(4), core.MovieKey(5), core.MovieKey(6)
	show, heldShow := core.ShowKey(1), core.ShowKey(2)
	tie := now.AddDate(0, 0, -2).Unix()
	for _, row := range []struct {
		key                core.RatingKey
		typ                core.MediaType
		stamp              int64
		browsable, atEpoch int
	}{
		{historical, core.TypeMovie, -100, 1, 0},
		{movie, core.TypeMovie, tie, 1, 0},
		{epoch, core.TypeMovie, 0, 1, 1},
		{missing, core.TypeMovie, 0, 0, 0},
		{ownedFuture, core.TypeMovie, now.Add(time.Hour).Unix(), 0, 0},
		{future, core.TypeMovie, now.Add(time.Hour).Unix(), 1, 0},
		{show, core.TypeShow, tie, 1, 0},
		{heldShow, core.TypeShow, tie, 1, 0},
	} {
		exec(`INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable,release_epoch)
			VALUES(?,?,'Native title','native title',?,?,?)`,
			row.key, row.typ, row.stamp, row.browsable, row.atEpoch)
	}
	for i, parent := range []core.RatingKey{show, heldShow} {
		ep := core.EpisodeKey(int64(i+1), 1, 1)
		exec(`INSERT INTO catalog_titles(key,type,show_key,season,episode,title,sort_title,released_ts)
			VALUES(?,'episode',?,1,1,'Episode','episode',?)`, ep, parent, tie)
		exec(`INSERT INTO availability_gate(policy,rating_key,closed) VALUES('premiere',?,?)`, ep, i)
	}
	source := core.LocalCatalogueSource(34)
	for _, key := range []core.RatingKey{movie, show, missing, ownedFuture} {
		exec("INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)", source, key)
	}
	filters := []core.Filter{
		{Type: core.TypeMovie},
		{Type: core.TypeShow, GatePolicy: "premiere", GateShowAired: true, ShowGateCutoff: tie - 1},
		{Type: core.TypeMovie, CatalogueSources: []string{source}},
		{Type: core.TypeShow, CatalogueSources: []string{source}, ExcludeKeys: []core.RatingKey{show}},
	}

	const pluginID, libraryID, collectionID = "community.premiere", 43, 97
	decl := sampleBookDecl()
	if _, err := s.UpsertKind(ctx, pluginID, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertItems(ctx, pluginID, decl.Key, []core.KindItem{
		{ID: "dated", Level: "series", Title: "Plugin premiere", Released: tie, Hints: json.RawMessage(`{"parts":["Part"]}`)},
		{ID: "undated", Level: "series", Title: "Undated plugin"},
	}); err != nil {
		t.Fatal(err)
	}
	datedRef := core.NewItemRef(pluginID, decl.Key, "dated")
	undatedRef := core.NewItemRef(pluginID, decl.Key, "undated")
	items, err := s.GetByRefs(ctx, []core.ItemRef{datedRef, undatedRef})
	if err != nil || len(items) != 2 {
		t.Fatalf("load plugin fixtures: %v, %v", items, err)
	}
	dated, undated := items[datedRef].Item.Key, items[undatedRef].Item.Key
	part, ok := core.PluginPartKey(dated, 0)
	if !ok {
		t.Fatal("missing part key")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := s.ReplaceCollectionPicksTx(ctx, tx, collectionID, []core.CollectionItemPick{
		{Ref: datedRef}, {Ref: datedRef, Part: part},
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	policy := TitleRankPolicy{Decl: decl, LevelTypes: map[core.MediaType][]string{core.TypeMovie: {"series"}}}
	var ranks []core.TitleBrowseRank
	for _, q := range []BrowseQuery{
		{LibraryID: libraryID, Level: "series"},
		{LibraryID: libraryID, CollectionID: collectionID, AnyLevel: true},
	} {
		rank, err := s.TitleBrowseRank(ctx, q, core.SortReleased, nil, false, policy)
		if err != nil {
			t.Fatal(err)
		}
		ranks = append(ranks, rank)
	}
	if ranks[0].WholeItemScope == "" || ranks[0].WholeItemScope != ranks[1].WholeItemScope {
		t.Fatal("fixture must overlap through the plugin library and collection")
	}

	viewer := core.WithCatalogViewer(ctx, &core.User{ID: 1, IsOwner: true})
	bounded := core.WithBoundedItemTotals(viewer)
	read := func(q core.BrowseQuery, total int, want []core.RatingKey) []store.StatementStat {
		t.Helper()
		req, stats := store.WithQueryStats(bounded)
		page, err := c.BrowseCachedTitleUnion(req, q, filters, ranks...)
		var got []core.RatingKey
		for _, row := range page.Items {
			got = append(got, row.Key)
		}
		if err != nil || !page.TotalExact || page.Total != total || !slices.Equal(got, want) {
			t.Fatalf("desc=%t offset=%d: got %v (total %d exact %t, err %v), want %v with total %d",
				q.Desc, q.Offset, got, page.Total, page.TotalExact, err, want, total)
		}
		return stats.Statements()
	}
	for _, tc := range []struct {
		desc  bool
		order string
		keys  []core.RatingKey
	}{
		{false, "t.released_ts ASC, t.key DESC", []core.RatingKey{historical, part, dated, show, movie, ownedFuture, undated, missing, epoch}},
		{true, "t.released_ts DESC, t.key ASC", []core.RatingKey{ownedFuture, movie, show, dated, part, historical, epoch, missing, undated}},
	} {
		const limit = 3
		for offset := 0; offset <= len(tc.keys); offset += limit {
			q := core.BrowseQuery{Sort: core.SortReleased, Desc: tc.desc, Offset: offset, Limit: limit}
			want := tc.keys[offset:min(offset+limit, len(tc.keys))]
			statements := read(q, len(tc.keys), want)
			if offset == 0 && store.DialectOf(db) == store.Postgres {
				var ranked, counted bool
				for _, stmt := range statements {
					ranked = ranked || strings.Count(stmt.SQL, "ORDER BY (t.released_ts=0), "+tc.order+" LIMIT") == 2 &&
						strings.Contains(stmt.SQL, "r.part_key>0") && strings.Contains(stmt.SQL, "availability_gate")
					counted = counted || strings.Contains(stmt.SQL, " AS title_union_total") &&
						strings.Count(stmt.SQL, ") type_matches") == 2 && strings.Count(stmt.SQL, "CASE WHEN") >= 2
				}
				if !ranked || !counted {
					t.Fatalf("desc=%t: expected per-type native rank and bounded count, ranked=%t counted=%t", tc.desc, ranked, counted)
				}
				read(q, len(tc.keys), want)
			}
		}
	}
	// Updating a stored date moves the title immediately in the cached browse.
	if err := c.UpsertTitle(ctx, core.Title{Key: historical, Type: core.TypeMovie, Title: "Moved premiere", Released: now.AddDate(0, 0, -1)}, true); err != nil {
		t.Fatal(err)
	}
	read(core.BrowseQuery{Sort: core.SortReleased, Offset: 3, Limit: 3}, 9, []core.RatingKey{movie, historical, ownedFuture})
}
