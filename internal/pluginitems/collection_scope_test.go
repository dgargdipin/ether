package pluginitems

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestCollectionScopeUsesSharedDurableItemRefs(t *testing.T) {
	ctx := context.Background()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	const plugin = "community.books"
	if _, err := s.UpsertKind(ctx, plugin, 10, sampleBookDecl(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertItems(ctx, plugin, "book", []core.KindItem{
		{ID: "dune", Level: "series", Title: "Dune"},
		{ID: "dune-messiah", Level: "series", Title: "Dune Messiah"},
		{ID: "dune-children", Level: "series", Title: "Children of Dune"},
	}); err != nil {
		t.Fatal(err)
	}
	refs := []core.ItemRef{core.NewItemRef(plugin, "book", "dune")}
	if store.DialectOf(db) == store.SQLite {
		q := BrowseQuery{LibraryID: 10, MemberRefs: refs, AnyLevel: true}
		plan, err := s.buildBrowsePlan(ctx, q, "", "", "sort_title", "text", false, false, 1, browseTallyInfo{})
		if err != nil {
			t.Fatal(err)
		}
		sql, args := plan.pageSQLAndArgs(false, "i.item_ref", plan.baseWhere, plan.baseArgs, "i.sort_title", 2)
		detail := explainPlanText(t, db, "EXPLAIN QUERY PLAN "+sql, args...)
		if !strings.Contains(detail, "SEARCH i USING INDEX sqlite_autoindex_plugin_items_1 (item_ref=?)") {
			t.Fatalf("collection browse did not seek by member ref:\n%s", detail)
		}
		t.Logf("collection browse plan:\n%s", detail)
	}

	browse, err := s.Browse(ctx, BrowseQuery{LibraryID: 10, MemberRefs: refs, AnyLevel: true})
	if err != nil || browse.Total != 1 || len(browse.Items) != 1 || browse.Items[0].ID != "dune" {
		t.Fatalf("browse = %+v, err = %v", browse, err)
	}
	search, err := s.Search(ctx, SearchQuery{LibraryID: 10, MemberRefs: refs, Query: "Dune"})
	if err != nil || search.Total != 1 || len(search.Items) != 1 || search.Items[0].ID != "dune" {
		t.Fatalf("search = %+v, err = %v", search, err)
	}
}

func TestIndexedCollectionPagesAndPlaylistGrants(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	const plugin, disc, child = "community.books", "album", "chapter"
	decl := sampleBookDecl()
	decl.Browse.Sorts = append(decl.Browse.Sorts, "field:pages")
	if _, err := s.UpsertKind(ctx, plugin, 10, decl, false); err != nil {
		t.Fatal(err)
	}
	items := []core.KindItem{
		{ID: disc, Level: "series", Title: "The Dune Series", Fields: map[string]json.RawMessage{"pages": rawJSON(t, 3)}},
		{ID: child, ParentID: disc, Level: "book", Title: "Dune Chapter"},
		{ID: "elsewhere", Level: "series", Title: "Dune Elsewhere", Fields: map[string]json.RawMessage{"pages": rawJSON(t, 11)}},
	}
	if _, err := s.UpsertItems(ctx, plugin, "book", items); err != nil {
		t.Fatal(err)
	}
	ref := func(id string) core.ItemRef { return core.NewItemRef(plugin, "book", id) }
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := s.ReplaceCollectionItemsTx(ctx, tx, 7, []core.ItemRef{ref(disc), ref("elsewhere")}); err != nil {
		t.Fatal(err)
	}
	list := ref("playlist")
	if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_item_members(item_ref,position,member_ref) VALUES(?,?,?),(?,?,?),(?,?,?)`,
		list, 5, ref(child), list, 5000, ref("elsewhere"), list, 9999, ref("outside")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	q := BrowseQuery{LibraryID: 10, CollectionID: 7, AnyLevel: true, Limit: 1}
	plan, err := s.buildBrowsePlan(ctx, q, "", "", "sort_title", "str", false, false, 1, browseTallyInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if store.DialectOf(db) == store.SQLite {
		sql, args := plan.pageSQLAndArgs(false, "i.item_ref", plan.baseWhere, plan.baseArgs, browseOrderBy("sort_title", false), 2)
		detail := explainPlanText(t, db, "EXPLAIN QUERY PLAN "+sql, args...)
		if !strings.Contains(detail, "plugin_collection_sort_title_asc") || strings.Contains(detail, "TEMP B-TREE") {
			t.Fatalf("collection page must use the member order:\n%s", detail)
		}
		t.Logf("member page plan:\n%s", detail)
	}
	first, err := s.Browse(ctx, q)
	if err != nil || first.Total != 2 || len(first.Items) != 1 || first.Items[0].ID != "elsewhere" || first.NextCursor == "" {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	q.Cursor = first.NextCursor
	next, err := s.Browse(ctx, q)
	if err != nil || next.Total != 2 || len(next.Items) != 1 || next.Items[0].ID != disc || next.NextCursor != "" {
		t.Fatalf("next page = %+v, %v", next, err)
	}
	search, err := s.Search(ctx, SearchQuery{LibraryID: 10, CollectionID: 7, Query: "Dune"})
	if err != nil || search.Total != 2 || len(search.Items) != 2 {
		t.Fatalf("search = %+v, %v", search, err)
	}
	grants := []PlaylistGrant{{CollectionID: 7}}
	members, positions, nextPosition, err := s.GrantedPlaylistPage(ctx, BrowseQuery{LibraryID: 10, AnyLevel: true}, list, grants, -1, 1, 0)
	if err != nil || len(members) != 1 || members[0].ID != child || positions[0] != 5 || nextPosition != 5 {
		t.Fatalf("first playlist page = %+v, %v, %v, %v", members, positions, nextPosition, err)
	}
	members, positions, nextPosition, err = s.GrantedPlaylistPage(ctx, BrowseQuery{LibraryID: 10, AnyLevel: true}, list, grants, positions[0], 1, 0)
	if err != nil || len(members) != 1 || members[0].ID != "elsewhere" || positions[0] != 5000 || nextPosition != -1 {
		t.Fatalf("next playlist page = %+v, %v, %v, %v", members, positions, nextPosition, err)
	}

	field := q
	field.Cursor, field.Sort = "", "field:pages:asc"
	fieldPage, err := s.Browse(ctx, field)
	if err != nil || len(fieldPage.Items) != 1 || fieldPage.Items[0].ID != disc {
		t.Fatalf("field page = %+v, %v", fieldPage, err)
	}

	members, positions, nextPosition, err = s.GrantedPlaylistPage(ctx, BrowseQuery{LibraryID: 10, AnyLevel: true}, list, grants, -1, 10, 500)
	if err != nil || len(members) != 2 || positions[0] != 5 || nextPosition != -1 {
		t.Fatalf("bounded playlist = %v, %v, %v, %v", members, positions, nextPosition, err)
	}

	items[0].Title = "Aardvark"
	items[0].Fields["pages"] = rawJSON(t, 20)
	if _, err := s.UpsertItems(ctx, plugin, "book", items[:1]); err != nil {
		t.Fatal(err)
	}
	q.Cursor = ""
	renamed, err := s.Browse(ctx, q)
	if err != nil || renamed.Total != 2 || len(renamed.Items) != 1 || renamed.Items[0].ID != disc {
		t.Fatalf("renamed first page = %+v, %v", renamed, err)
	}
	fieldPage, err = s.Browse(ctx, field)
	if err != nil || len(fieldPage.Items) != 1 || fieldPage.Items[0].ID != "elsewhere" {
		t.Fatalf("updated field page = %+v, %v", fieldPage, err)
	}

}

func TestCollectionDeepOffsetUsesAnchors(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	const plugin = "community.books"
	if _, err := s.UpsertKind(ctx, plugin, 10, sampleBookDecl(), false); err != nil {
		t.Fatal(err)
	}
	items := make([]core.KindItem, 800)
	refs := make([]core.ItemRef, len(items))
	for n := range items {
		id := fmt.Sprintf("row-%03d", n)
		items[n] = core.KindItem{ID: id, Title: id, Level: "series", Year: 2000}
		refs[n] = core.NewItemRef(plugin, "book", id)
	}
	if _, err := s.UpsertItems(ctx, plugin, "book", items); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := s.ReplaceCollectionItemsTx(ctx, tx, 13, refs); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ sort, want string }{{"title", "row-700"}, {"year:desc", "row-099"}} {
		q := BrowseQuery{LibraryID: 10, CollectionID: 13, Level: "series", Limit: 1, Sort: tc.sort}
		cursor, skipped, ok, err := s.SkipBrowse(ctx, q, 700)
		if err != nil || !ok || skipped != 700 || cursor == "" {
			t.Fatalf("%s seek = %q %d %v %v", tc.sort, cursor, skipped, ok, err)
		}
		q.Cursor = cursor
		page, err := s.Browse(ctx, q)
		if err != nil || page.Total != len(items) || len(page.Items) != 1 || page.Items[0].ID != tc.want {
			t.Fatalf("%s page = %+v, %v", tc.sort, page, err)
		}
	}
}

func TestCollectionSearchLateHitAndFilteredOffset(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true, IsLeader: func() bool { return false }})
	const plugin = "community.books"
	decl := sampleBookDecl()
	decl.Fields = append(decl.Fields, plugins.KindField{Key: "contentRating", Type: "string", Label: "Rating", Indexed: true})
	decl.Fields = append(decl.Fields, plugins.KindField{Key: "reviewTag", Type: "string", Label: "Review tag", Indexed: true})
	decl.Browse.Sorts = append(decl.Browse.Sorts, "field:pages")
	if _, err := s.UpsertKind(ctx, plugin, 10, decl, false); err != nil {
		t.Fatal(err)
	}
	batch := make([]core.KindItem, 2550)
	refs := make([]core.ItemRef, len(batch))
	for n := range batch {
		id := fmt.Sprintf("row-%04d", n)
		title := "Book " + id
		band, tag, score := "R", "other", float64(1)
		if n >= 2200 {
			band, score = "G", 9
		}
		if n == 2549 {
			title += " tailneedle"
		}
		if n >= 2510 {
			tag = "chosen"
		}
		batch[n] = core.KindItem{ID: id, Title: title, Level: "series", Year: 1000 + n, Rating: score, Fields: map[string]json.RawMessage{
			"contentRating": rawJSON(t, band), "pages": rawJSON(t, n), "reviewTag": rawJSON(t, tag)}}
		if tag == "chosen" {
			batch[n].Fields["author"] = rawJSON(t, []map[string]string{{"name": "Shelf Author"}})
		}
		refs[n] = core.NewItemRef(plugin, "book", id)
	}
	if _, err := s.UpsertItems(ctx, plugin, "book", batch); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = s.ReplaceCollectionItemsTx(ctx, tx, 41, refs); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ sort, want string }{
		{"title:asc", "row-2500"}, {"field:pages:asc", "row-2500"}, {"field:pages:desc", "row-0049"},
	} {
		deep := BrowseQuery{CollectionID: 41, LibraryID: 10, AnyLevel: true, Sort: tc.sort, Limit: 4}
		key, skipped, usable, err := s.SkipBrowse(ctx, deep, 2500)
		if err != nil || !usable || skipped != 2500 || key == "" {
			t.Fatalf("%s rank skip = %q %d %t, %v", tc.sort, key, skipped, usable, err)
		}
		deep.Cursor = key
		page, err := s.Browse(ctx, deep)
		if err != nil || len(page.Items) != 4 || page.Items[0].ID != tc.want {
			t.Fatalf("%s rank page = %+v, %v", tc.sort, page, err)
		}
	}
	hits, err := s.Search(ctx, SearchQuery{CollectionID: 41, LibraryID: 10, Query: "tailneedle", Limit: 1})
	if err != nil || len(hits.Items) != 1 || hits.Items[0].ID != "row-2549" {
		t.Fatalf("late hit = %+v, %v", hits, err)
	}
	common := SearchQuery{CollectionID: 41, LibraryID: 10, Query: "book", Limit: 1}
	first, err := s.Search(ctx, common)
	if err != nil || first.NextCursor == "" || len(first.Items) != 1 {
		t.Fatalf("first search page = %+v, %v", first, err)
	}
	common.Cursor = first.NextCursor
	next, err := s.Search(ctx, common)
	if err != nil || len(next.Items) != 1 || next.Items[0].Key == first.Items[0].Key {
		t.Fatalf("next search page = %+v, %v", next, err)
	}
	byYear := SearchQuery{CollectionID: 41, LibraryID: 10, Query: "book", Limit: 1, Sort: "year:desc"}
	recent, err := s.Search(ctx, byYear)
	if err != nil || recent.NextCursor == "" || len(recent.Items) != 1 || recent.Items[0].ID != "row-2549" {
		t.Fatalf("search sorted by year = %+v, %v", recent, err)
	}
	byYear.Cursor = recent.NextCursor
	recent, err = s.Search(ctx, byYear)
	if err != nil || len(recent.Items) != 1 || recent.Items[0].ID != "row-2548" {
		t.Fatalf("search year continuation = %+v, %v", recent, err)
	}
	byPages := SearchQuery{CollectionID: 41, LibraryID: 10, Query: "book", Limit: 1, Sort: "field:pages:desc"}
	longest, err := s.Search(ctx, byPages)
	if err != nil || longest.NextCursor == "" || len(longest.Items) != 1 || longest.Items[0].ID != "row-2549" {
		t.Fatalf("search sorted by pages = %+v, %v", longest, err)
	}
	byPages.Cursor = longest.NextCursor
	longest, err = s.Search(ctx, byPages)
	if err != nil || len(longest.Items) != 1 || longest.Items[0].ID != "row-2548" {
		t.Fatalf("search pages continuation = %+v, %v", longest, err)
	}
	byPages.Query, byPages.Cursor, byPages.Offset = "tailneedle", "", 1
	noMatch, err := s.Search(ctx, byPages)
	if err != nil || len(noMatch.Items) != 0 {
		t.Fatalf("offset after only numeric search match = %+v, %v", noMatch, err)
	}
	filteredNumeric := BrowseQuery{CollectionID: 41, LibraryID: 10, Sort: "field:pages:asc", AnyLevel: true, Limit: 5,
		Facets: map[string][]string{"reviewTag": {"chosen"}}}
	anchored, skippedCount, usable, err := s.SkipBrowse(ctx, filteredNumeric, 30)
	if err != nil || !usable || skippedCount != 30 || anchored == "" {
		t.Fatalf("numeric facet skip %q %d %t %v", anchored, skippedCount, usable, err)
	}
	filteredNumeric.Cursor = anchored
	filteredPage, err := s.Browse(ctx, filteredNumeric)
	if err != nil || len(filteredPage.Items) != 5 || filteredPage.Items[0].ID != "row-2540" {
		t.Fatalf("numeric facet page = %+v, %v", filteredPage, err)
	}
	filteredNumeric.Cursor, filteredNumeric.Facets = "", nil
	filteredNumeric.TabPolicy, err = s.CompilePolicy(ctx, 10, []core.LibraryExclusion{{Action: "show", Match: "all", MediaType: "mixed",
		Rules: []core.CollectionRule{{Field: "browse:reviewTag", Op: "is", Value: rawJSON(t, "chosen")}}}}, "hide")
	if err != nil {
		t.Fatal(err)
	}
	filteredPage, err = s.Browse(ctx, filteredNumeric)
	if err != nil || len(filteredPage.Items) != 5 || filteredPage.Items[0].ID != "row-2510" {
		t.Fatalf("numeric owner filter from the eligible side = %+v, %v", filteredPage, err)
	}
	for _, tc := range []struct {
		q     BrowseQuery
		count int
		first string
	}{
		{BrowseQuery{Facets: map[string][]string{"pages": {"1950..2549"}}}, 600, "row-1950"},
		{BrowseQuery{ExcludeFacets: map[string][]string{"reviewTag": {"other"}}}, 40, "row-2510"},
		{BrowseQuery{PersonID: core.PluginPersonID("Shelf Author")}, 40, "row-2510"},
	} {
		tc.q.CollectionID, tc.q.LibraryID, tc.q.AnyLevel, tc.q.Limit, tc.q.Sort = 41, 10, true, 5, "field:pages:asc"
		plan, err := s.buildBrowsePlan(ctx, tc.q, "", "", "field:pages", "field", false, false, 5, browseTallyInfo{})
		if err != nil || plan.collectionDriver == nil || plan.collectionDriver.estCount != tc.count {
			t.Fatalf("collection facet driver=%+v, %v, want estimate %d", plan.collectionDriver, err, tc.count)
		}
		page, err := s.Browse(ctx, tc.q)
		if err != nil || len(page.Items) != 5 || page.Items[0].ID != tc.first {
			t.Fatalf("facet-led page=%+v, %v", page, err)
		}
	}
	setupViewerStateTables(t, db)
	if _, err := db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count,last_viewed_at) VALUES(1,?,1,1)`, hits.Items[0].Key); err != nil {
		t.Fatal(err)
	}
	byHistory := SearchQuery{CollectionID: 41, LibraryID: 10, ViewerID: 1, Query: "book", Limit: 1, Sort: "lastViewed:desc"}
	viewed, err := s.Search(ctx, byHistory)
	if err != nil || viewed.NextCursor == "" || len(viewed.Items) != 1 || viewed.Items[0].ID != "row-2549" {
		t.Fatalf("search sorted by viewing date = %+v, %v", viewed, err)
	}
	byHistory.Cursor = viewed.NextCursor
	viewed, err = s.Search(ctx, byHistory)
	if err != nil || len(viewed.Items) != 1 || viewed.Items[0].ID != "row-0000" {
		t.Fatalf("search viewing date continuation = %+v, %v", viewed, err)
	}
	byHistory.Cursor, byHistory.Offset = "", 2
	viewed, err = s.Search(ctx, byHistory)
	if err != nil || len(viewed.Items) != 1 || viewed.Items[0].ID != "row-0001" {
		t.Fatalf("search viewing date offset across phases = %+v, %v", viewed, err)
	}
	byHistory.Query, byHistory.Offset = "tailneedle", 1
	viewed, err = s.Search(ctx, byHistory)
	if err != nil || len(viewed.Items) != 0 {
		t.Fatalf("search viewing date offset after the only match = %+v, %v", viewed, err)
	}
	browse := BrowseQuery{CollectionID: 41, LibraryID: 10, AnyLevel: true, MaxContentRating: "PG", Limit: 20}
	cursor, skipped, ok, err := s.SkipBrowse(ctx, browse, 300)
	if err != nil || !ok || skipped != 300 || cursor == "" {
		t.Fatalf("cold filtered offset = %q, %d, %t, %v", cursor, skipped, ok, err)
	}
	browse.Cursor = cursor
	page, err := s.Browse(ctx, browse)
	if err != nil || len(page.Items) != 20 || page.Items[0].ID != "row-2500" || page.TotalExact {
		t.Fatalf("eligible page = %+v, %v", page, err)
	}
	browse.Cursor = ""
	browse.Sort = "field:pages:asc"
	page, err = s.Browse(ctx, browse)
	if err != nil || len(page.Items) != 20 || page.Items[0].ID != "row-2200" {
		t.Fatalf("numeric eligible page = %+v, %v", page, err)
	}
	browse.MaxContentRating = ""
	browse.TabPolicy, err = s.CompilePolicy(ctx, 10, []core.LibraryExclusion{{Action: "show", Match: "all", MediaType: "mixed",
		Rules: []core.CollectionRule{{Field: "rating", Op: "gte", Value: rawJSON(t, 9)}}}}, "hide")
	if err != nil {
		t.Fatal(err)
	}
	page, err = s.Browse(ctx, browse)
	if err != nil || len(page.Items) != 20 || page.Items[0].ID != "row-2200" {
		t.Fatalf("numeric visibility page = %+v, %v", page, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count,last_viewed_at)
		SELECT 1,?+seq,1,1 FROM plugin_items WHERE library_id=10 AND external_id BETWEEN 'row-2200' AND 'row-2299'`, core.PluginKeyOffset); err != nil {
		t.Fatal(err)
	}
	browse.ViewerID = 1
	watched := true
	browse.Watched = &watched
	browse.Cursor = ""
	cursor, skipped, ok, err = s.SkipBrowse(ctx, browse, 80)
	if err != nil || !ok || skipped != 80 || cursor == "" {
		t.Fatalf("cold filtered rank = %q %d %t, %v", cursor, skipped, ok, err)
	}
	browse.Cursor = cursor
	cursor, skipped, ok, err = s.SkipBrowse(ctx, browse, 15)
	if err != nil || !ok || skipped != 15 || cursor == "" {
		t.Fatalf("cached filtered rank = %q %d %t, %v", cursor, skipped, ok, err)
	}
	browse.Cursor = cursor
	page, err = s.Browse(ctx, browse)
	if err != nil || len(page.Items) != 6 || page.Items[0].ID != "row-2295" {
		t.Fatalf("watched ranked page = %+v, %v", page, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE state_watch SET view_count=0 WHERE user_id=1 AND rating_key=(SELECT ?+seq FROM plugin_items WHERE external_id='row-2295')`, core.PluginKeyOffset); err != nil {
		t.Fatal(err)
	}
	browse.Cursor = ""
	cursor, skipped, ok, err = s.SkipBrowse(ctx, browse, 95)
	if err != nil || !ok || skipped != 95 || cursor == "" {
		t.Fatalf("updated viewer rank = %q %d %t, %v", cursor, skipped, ok, err)
	}
	browse.Cursor = cursor
	page, err = s.Browse(ctx, browse)
	if err != nil || len(page.Items) != 5 || page.Items[0].ID != "row-2296" {
		t.Fatalf("updated watched ranked page = %+v, %v", page, err)
	}
	browse.Watched, browse.Cursor = nil, ""
	browse.TabPolicy, err = s.CompilePolicy(ctx, 10, []core.LibraryExclusion{{Action: "show", Match: "all", MediaType: "mixed", Rules: []core.CollectionRule{
		{Field: "rating", Op: "gte", Value: rawJSON(t, 9)}, {Field: "year", Op: "gte", Value: rawJSON(t, 3000)},
	}}}, "hide")
	if err != nil {
		t.Fatal(err)
	}
	cursor, skipped, ok, err = s.SkipBrowse(ctx, browse, 330)
	if err != nil || !ok || skipped != 330 || cursor == "" {
		t.Fatalf("custom policy ranked skip = %q %d %t, %v", cursor, skipped, ok, err)
	}
	browse.Cursor = cursor
	page, err = s.Browse(ctx, browse)
	if err != nil || len(page.Items) != 20 || page.Items[0].ID != "row-2530" {
		t.Fatalf("custom policy ranked page = %+v, %v", page, err)
	}
	purge, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer purge.Rollback()
	if err := store.PurgeViewer(ctx, purge, 1); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := purge.QueryRowContext(ctx, "SELECT COUNT(*) FROM plugin_collection_rank_admission WHERE user_id=1").Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("viewer purge left %d rank buckets: %v", remaining, err)
	}
}

func TestCollectionSearchPostingsFollowItemUpdates(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true, IsLeader: func() bool { return false }})
	const plugin = "community.books"
	decl := sampleBookDecl()
	decl.Browse.Sorts = append(decl.Browse.Sorts, "field:pages")
	if _, err := s.UpsertKind(ctx, plugin, 10, decl, false); err != nil {
		t.Fatal(err)
	}
	edited := core.KindItem{ID: "updated", Title: "Book tailneedle", Level: "series", Year: 2001}
	other := core.KindItem{ID: "other", Title: "Other book", Level: "series", Year: 1999}
	unpicked := core.KindItem{ID: "unpicked", Title: "Unpicked book", Level: "series"}
	if _, err := s.UpsertItems(ctx, plugin, "book", []core.KindItem{edited, other, unpicked}); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	refs := []core.ItemRef{core.NewItemRef(plugin, "book", edited.ID), core.NewItemRef(plugin, "book", other.ID)}
	if err := s.ReplaceCollectionItemsTx(ctx, tx, 41, refs); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	edited.Title = "Updated book freshneedle"
	edited.Year = 700
	unpicked.Title = "Updated unpicked book"
	writeCtx, stats := store.WithQueryStats(ctx)
	if _, err = s.UpsertItems(writeCtx, plugin, "book", []core.KindItem{edited, unpicked}); err != nil {
		t.Fatal(err)
	}
	if store.DialectOf(db) == store.SQLite {
		var postingWrites int64
		for _, statement := range stats.Statements() {
			if strings.Contains(statement.SQL, "INSERT INTO plugin_collection_terms(") ||
				strings.Contains(statement.SQL, "DELETE FROM plugin_collection_terms ") {
				postingWrites += statement.Count
			}
		}
		if postingWrites != 2 {
			t.Fatalf("collection posting writes = %d, want one delete and one insert for the picked item", postingWrites)
		}
	}
	newHit, err := s.Search(ctx, SearchQuery{CollectionID: 41, LibraryID: 10, Query: "freshneedle", Limit: 1})
	if err != nil || len(newHit.Items) != 1 || newHit.Items[0].ID != edited.ID {
		t.Fatalf("updated posting = %+v, %v", newHit, err)
	}
	oldHit, err := s.Search(ctx, SearchQuery{CollectionID: 41, LibraryID: 10, Query: "tailneedle", Limit: 1})
	if err != nil || len(oldHit.Items) != 0 {
		t.Fatalf("obsolete posting = %+v, %v", oldHit, err)
	}
	recent, err := s.Search(ctx, SearchQuery{CollectionID: 41, LibraryID: 10, Query: "book", Limit: 1, Sort: "year:desc"})
	if err != nil || len(recent.Items) != 1 || recent.Items[0].ID != other.ID {
		t.Fatalf("updated search year order = %+v, %v", recent, err)
	}
	byYear := BrowseQuery{CollectionID: 41, LibraryID: 10, AnyLevel: true, Sort: "year:desc", Limit: 1}
	anchor, skipped, usable, err := s.SkipBrowse(ctx, byYear, 1)
	if err != nil || skipped != 1 || !usable || anchor == "" {
		t.Fatalf("updated rank = %q %d %t, %v", anchor, skipped, usable, err)
	}
	byYear.Cursor = anchor
	tail, err := s.Browse(ctx, byYear)
	if err != nil || len(tail.Items) != 1 || tail.Items[0].ID != edited.ID {
		t.Fatalf("updated rank page = %+v, %v", tail, err)
	}
	assertMissingPage := func(wantID string) {
		t.Helper()
		byPages := BrowseQuery{CollectionID: 41, LibraryID: 10, AnyLevel: true, Sort: "field:pages:desc", Limit: 1}
		anchor, skipped, usable, err := s.SkipBrowse(ctx, byPages, 1)
		if err != nil || skipped != 1 || !usable || anchor == "" {
			t.Fatalf("missing numeric rank = %q %d %t, %v", anchor, skipped, usable, err)
		}
		byPages.Cursor = anchor
		tail, err := s.Browse(ctx, byPages)
		if err != nil || len(tail.Items) != 1 || tail.Items[0].ID != wantID {
			t.Fatalf("missing numeric rank page = %+v, %v, want %s", tail, err, wantID)
		}
	}
	assertMissingPage(edited.ID)
	if store.DialectOf(db) == store.SQLite {
		// Omit the title refresh to recreate a stale rank from migration 64.
		if _, err := db.ExecContext(ctx, `DROP TRIGGER plugin_collection_items_rank_change_sort_title`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE plugin_items SET sort_title=? WHERE item_ref=?`, SortTitle("Aardvark"), refs[0]); err != nil {
			t.Fatal(err)
		}
		var staleTitle string
		if err := db.QueryRowContext(ctx, `SELECT v_text FROM plugin_collection_rank_rows
			WHERE collection_id=41 AND item_ref=? AND scope='' AND ordering='missing:pages'`, refs[0]).Scan(&staleTitle); err != nil {
			t.Fatal(err)
		}
		if staleTitle != SortTitle(edited.Title) {
			t.Fatalf("expected stale title before migration, got %q", staleTitle)
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE component='pluginitems' AND version=?`, collectionMissingRankRepairVersion); err != nil {
			t.Fatal(err)
		}
		if err := store.Migrate(ctx, db); err != nil {
			t.Fatal(err)
		}
		assertMissingPage(other.ID)
	}
}

func TestPlaylistLateTrackAndLargeAlbumGrant(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	const plugin = "community.books"
	decl := sampleBookDecl()
	decl.Fields = append(decl.Fields, plugins.KindField{Key: "contentRating", Type: "string", Label: "Rating", Indexed: true})
	if _, err := s.UpsertKind(ctx, plugin, 10, decl, false); err != nil {
		t.Fatal(err)
	}
	rating := func(v string) map[string]json.RawMessage {
		return map[string]json.RawMessage{"contentRating": rawJSON(t, v)}
	}
	items := []core.KindItem{{ID: "album", Title: "Album", Level: "series"}, {ID: "other", Title: "Other", Level: "series", Fields: rating("R")}}
	for n := 0; n < 2100; n++ {
		id := fmt.Sprintf("track-%04d", n)
		title := "Track " + id
		if n == 0 {
			title = "Zulu"
		}
		items = append(items, core.KindItem{ID: id, Title: title, Level: "book", ParentID: "album", Fields: rating("G")})
	}
	if _, err := s.UpsertItems(ctx, plugin, "book", items); err != nil {
		t.Fatal(err)
	}
	ref := func(id string) core.ItemRef { return core.NewItemRef(plugin, "book", id) }
	edges := make([]core.ItemRef, 501, 2601)
	for n := range edges {
		edges[n] = ref("other")
	}
	for _, item := range items[2:] {
		edges = append(edges, ref(item.ID))
	}
	raw, err := json.Marshal(edges)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = s.ReplaceCollectionItemsTx(ctx, tx, 71, []core.ItemRef{ref("album")}); err != nil {
		t.Fatal(err)
	}
	playlist := ref("playlist")
	if err = writeMembersTx(ctx, tx, store.DialectOf(db) == store.Postgres, playlist, len(edges), string(raw)); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	grants := []PlaylistGrant{{CollectionID: 71}}
	q := BrowseQuery{LibraryID: 10, AnyLevel: true, MaxContentRating: "PG", Sort: "title:desc"}
	got, err := s.GrantedPlaylistOrderedPage(ctx, q, playlist, grants, "", 2)
	if err != nil || len(got.Items) != 2 || got.Items[0].Title != "Zulu" || got.Positions[0] != 501 || got.NextCursor == "" {
		t.Fatalf("late descending track = %+v, %v", got, err)
	}
	q.Sort = ""
	cursor := encodeBrowseCursor(newBrowseCursor("position", false, "2599", browseSortValue{Int: 2599}))
	got, err = s.GrantedPlaylistOrderedPage(ctx, q, playlist, grants, cursor, 1)
	if err != nil || len(got.Items) != 1 || got.Items[0].ID != "track-2099" || got.Positions[0] != 2600 || got.NextCursor != "" {
		t.Fatalf("large album tail = %+v, %v", got, err)
	}
}

func TestPickedChapterRepublishUpdatesBrowseAndSearch(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	const plugin = "review.synthetic"
	if _, err := s.UpsertKind(ctx, plugin, 15, sampleBookDecl(), false); err != nil {
		t.Fatal(err)
	}
	item := core.KindItem{ID: "bookish", Title: "Parent", Level: "series", Hints: json.RawMessage(`{"parts":["Original Quokka"]}`)}
	if _, err := s.UpsertItems(ctx, plugin, "book", []core.KindItem{item}); err != nil {
		t.Fatal(err)
	}
	ref := core.NewItemRef(plugin, "book", item.ID)
	saved, _, err := s.GetByRef(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	key, ok := core.PluginPartKey(saved.Key, 0)
	if !ok {
		t.Fatal("missing synthetic key")
	}
	hinted, err := s.EnsurePartsFromHints(ctx, saved)
	if err != nil || len(hinted) != 1 {
		t.Fatalf("stored hint = %+v, %v", hinted, err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = s.ReplaceCollectionPicksTx(ctx, tx, 8, []core.CollectionItemPick{
		{Ref: ref, Part: key, Title: "Original Quokka", Index: 1},
		{Ref: ref, Part: hinted[0].Key, Title: "Original Quokka", Index: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	count := func(query string) int {
		got, err := s.Search(ctx, SearchQuery{LibraryID: 15, CollectionID: 8, Query: query, Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		return len(got.Items)
	}
	if count("quokka") != 2 {
		t.Fatal("fixture missing original posting")
	}
	item.Hints = json.RawMessage(`{"parts":["Renamed Wallaby"]}`)
	if _, err := s.UpsertItems(ctx, plugin, "book", []core.KindItem{item}); err != nil {
		t.Fatal(err)
	}
	old, new := count("quokka"), count("wallaby")
	page, err := s.Browse(ctx, BrowseQuery{LibraryID: 15, CollectionID: 8, AnyLevel: true, Limit: 5})
	if old != 0 || new != 2 || err != nil || len(page.Items) != 2 || page.Items[0].Title != "Renamed Wallaby" || page.Items[1].Title != "Renamed Wallaby" {
		t.Fatalf("old=%d new=%d browse=%+v err=%v", old, new, page.Items, err)
	}
	stored, _, _, err := s.GetPartByKey(ctx, hinted[0].Key)
	if err != nil || stored.Name != "Renamed Wallaby" {
		t.Fatalf("stored chapter was not renamed: %+v, %v", stored, err)
	}
}

func TestCollectionRatingKeyFollowsReinsertedSource(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	const plugin, libraryID, collectionID = "test.pick-rating-key", 15, 8
	decl := sampleBookDecl()
	if _, err := s.UpsertKind(ctx, plugin, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}
	item := core.KindItem{ID: "book", Level: "series", Title: "Book", Hints: json.RawMessage(`{"parts":["Chapter"]}`)}
	ref := core.NewItemRef(plugin, decl.Key, item.ID)
	publish := func() core.RatingKey {
		t.Helper()
		if _, err := s.UpsertItems(ctx, plugin, decl.Key, []core.KindItem{item}); err != nil {
			t.Fatal(err)
		}
		saved, _, err := s.GetByRef(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		return saved.Key
	}
	oldKey := publish()
	partKey, ok := core.PluginPartKey(oldKey, 0)
	if !ok {
		t.Fatal("missing part key")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := s.ReplaceCollectionPicksTx(ctx, tx, collectionID, []core.CollectionItemPick{{Ref: ref}, {Ref: ref, Part: partKey}}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertPick := func(pickedRef string, key core.RatingKey) {
		t.Helper()
		var got core.RatingKey
		if err := db.QueryRowContext(ctx, `SELECT rating_key FROM plugin_collection_items
			WHERE collection_id=? AND item_ref=? AND live=1`, collectionID, pickedRef).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != key {
			t.Fatalf("pick %s has rating key %d, want %d", pickedRef, got, key)
		}
	}
	assertPick(string(ref), oldKey)
	assertPick(partKey.String(), partKey)

	if err := s.DeleteItems(ctx, plugin, decl.Key, []string{item.ID}); err != nil {
		t.Fatal(err)
	}
	newKey := publish()
	if newKey == oldKey {
		t.Fatalf("reinserted item reused rating key %d", oldKey)
	}
	assertPick(string(ref), newKey)
	assertPick(partKey.String(), partKey)
}
