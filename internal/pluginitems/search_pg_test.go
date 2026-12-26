package pluginitems

import (
	"context"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresProviderPickerUsesFullTextBeforeLibraryAdmission(t *testing.T) {
	s, db := openTestService(t, Options{})
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL full-text plan")
	}
	ctx := core.WithNoContainerExpand(core.WithExplicitSearch(core.WithLocalResponse(context.Background())))
	const libraryID core.LibraryID = 41
	decl := sampleBookDecl()
	for plugin, id := range map[string]core.LibraryID{"test.picker": libraryID, "test.other": libraryID + 1} {
		if _, err := s.UpsertKind(ctx, plugin, id, decl, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.UpsertItems(ctx, "test.picker", decl.Key, []core.KindItem{
		{ID: "series", Level: "series", Title: "Shelf A"},
		{ID: "exact", ParentID: "series", Level: "book", Title: "Beacon"},
		{ID: "prefix", ParentID: "series", Level: "book", Title: "Beacon Stories", Rating: 9},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertItems(ctx, "test.other", decl.Key, []core.KindItem{
		{ID: "series", Level: "series", Title: "Shelf B"},
		{ID: "otherwise-first", ParentID: "series", Level: "book", Title: "Beacon", Rating: 10},
		{ID: "outside-library", ParentID: "series", Level: "book", Title: "Quasar"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO plugin_items
		(item_ref,seq,plugin_id,kind_key,library_id,external_id,level,title,sort_title,added_at,updated_at,seen_at,search_tsv)
		SELECT 'picker-filler-'||n,10000+n,'test.picker','book',?,n::text,'book','Unrelated','unrelated',1,1,1,
			to_tsvector('simple','unrelated') FROM generate_series(1,3000) n`, int64(libraryID)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `VACUUM ANALYZE plugin_items`); err != nil {
		t.Fatal(err)
	}

	q := SearchQuery{LibraryID: libraryID, Query: "quasar", NoTotal: true, Limit: 1}
	request, stats := store.WithQueryStats(ctx)
	page, err := s.Search(request, q)
	if err != nil || len(page.Items) != 0 || page.NextCursor != "" {
		t.Fatalf("cross-library miss = %+v, %v", page, err)
	}
	var sql string
	for _, stmt := range stats.Statements() {
		if strings.Contains(stmt.SQL, "ts_rank(i.search_tsv") {
			sql = stmt.SQL
			break
		}
	}
	if !strings.Contains(sql, "OFFSET 0) i WHERE i.library_id = ?") {
		t.Fatalf("expected library admission outside the full-text read, got %s", sql)
	}
	exactTitle, exactSort, prefixTitle, prefixSort := searchTitleTierArgs(q.Query)
	term := postgresSearchTerms(tokenizeSearchQuery(q.Query), "", false)
	var plan string
	if err := db.QueryRowContext(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+sql, term, int64(q.LibraryID),
		exactTitle, exactSort, prefixTitle, prefixSort, exactTitle, exactSort, prefixTitle, prefixSort, term,
		q.Limit+1, 0).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, `"Index Name": "plugin_items_search_tsv"`) || strings.Contains(plan, `"Node Type": "Seq Scan"`) {
		t.Fatalf("expected full-text index read for the cross-library miss, got %s", plan)
	}

	q.Query = "beacon"
	page, err = s.Search(ctx, q)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != "exact" || page.NextCursor == "" {
		t.Fatalf("first page = %+v, %v", page, err)
	}
	q.Cursor = page.NextCursor
	page, err = s.Search(ctx, q)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != "prefix" || page.NextCursor != "" {
		t.Fatalf("second page = %+v, %v", page, err)
	}
	q.Cursor, q.Level = "", "series"
	page, err = s.Search(ctx, q)
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("level-filtered page = %+v, %v", page, err)
	}
}
