package catalog

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/mediaservers" // Register the Step Aside index.
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSmallSectionTitlePagesSeek(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite query plan")
	}
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<1200)
INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,released_ts,browsable,detail,content_rating,content_rating_rank)
SELECT ?+n,'movie',n,'Movie',printf('movie-%04d',n/5),1500000000,1,1,
	CASE WHEN n%5=0 THEN 'R' ELSE 'PG' END,
	CASE WHEN n%5=0 THEN ? ELSE ? END FROM seq`,
		int64(core.MovieKey(0)), int(contentrating.LevelOf("R")), int(contentrating.LevelOf("PG")))
	const manualLibraryID core.LibraryID = 17
	exec(`UPDATE catalog_titles SET manual_type='movie', manual_library=CASE WHEN tmdb_id=1 THEN ? ELSE ? END
WHERE type='movie' AND tmdb_id IN (1,2)`, manualLibraryID, manualLibraryID+1)
	exec(`INSERT INTO media_server_hidden(protocol,key)
SELECT 'plex',key FROM catalog_titles WHERE type='movie' AND tmdb_id%9=0`)
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'hidden')`, core.MovieKey(4))

	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1800000000, 0)
	c.SetNow(func() time.Time { return now })
	owner := core.WithCatalogViewer(ctx, &core.User{ID: 1, IsOwner: true})
	restricted := core.WithCatalogViewer(ctx, &core.User{ID: 2, MaxContentRating: "PG"})
	q := core.BrowseQuery{
		Filter: core.Filter{
			Type: core.TypeMovie, ManualLibraryID: manualLibraryID,
			StepAsideProtocol: "plex", StepAsideRevision: 1,
		},
		Sort:  core.SortTitle,
		Limit: 1,
	}
	type row struct {
		key   core.RatingKey
		title string
	}
	reference := func(viewer context.Context, q core.BrowseQuery) ([]row, []any) {
		t.Helper()
		where, args, err := c.browseWhereTier(ctx, c.viewerPaging(viewer, q.Filter), false, browseAllTiers, c.config(), now.Unix())
		if err != nil {
			t.Fatal(err)
		}
		rows, err := db.QueryContext(ctx, `SELECT t.key,t.sort_title FROM catalog_titles t WHERE `+where+` ORDER BY t.sort_title,t.key`, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var result []row
		for rows.Next() {
			var item row
			if err := rows.Scan(&item.key, &item.title); err != nil {
				t.Fatal(err)
			}
			result = append(result, item)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return result, args
	}
	read := func(viewer context.Context, q core.BrowseQuery, want []row, seek bool, planArgs []any) {
		t.Helper()
		request, stats := store.WithQueryStats(viewer)
		page, err := c.Browse(request, q)
		if err != nil {
			t.Fatal(err)
		}
		if !page.TotalExact || page.Total != len(want) || len(page.Items) != q.Limit {
			t.Fatalf("offset %d: got %d items and total %d (exact %v), want %d items and total %d", q.Offset, len(page.Items), page.Total, page.TotalExact, q.Limit, len(want))
		}
		for i, title := range page.Items {
			if key := want[q.Offset+i].key; title.Key != key {
				t.Fatalf("offset %d item %d: got %v, want %v", q.Offset, i, title.Key, key)
			}
		}
		var pageSQL string
		for _, stmt := range stats.Statements() {
			if strings.HasPrefix(stmt.SQL, "SELECT t.key,t.sort_title FROM catalog_titles t") {
				pageSQL = stmt.SQL
			}
			if seek && strings.HasPrefix(stmt.SQL, "SELECT COUNT(*) FROM catalog_titles t") {
				t.Fatalf("recounted a section on a warm page: %s", stmt.SQL)
			}
		}
		if pageSQL == "" || strings.Contains(pageSQL, "(t.sort_title,t.key)>(?,?)") != seek {
			t.Fatalf("offset %d: expected indexed title walk with seek=%v, got %q", q.Offset, seek, pageSQL)
		}
		assertSmallSectionTitlePlan(t, db, pageSQL, planArgs)
	}

	q.Offset = 399
	ownerRows, ownerArgs := reference(owner, q)
	if len(ownerRows) < 2 || ownerRows[0].key != core.MovieKey(1) || ownerRows[1].key != core.MovieKey(3) {
		t.Fatal("fixture must show the manual title from this library and skip the one from the other library")
	}
	read(owner, q, ownerRows, false, append(ownerArgs, 1, 399))

	q.Filter.MaxContentRating = "PG"
	q.Filter.ExcludeCollectionNames = []string{"Hidden"}
	restrictedRows, restrictedArgs := reference(restricted, q)
	if len(restrictedRows) <= 408 || len(restrictedRows) >= len(ownerRows) {
		t.Fatalf("fixture must leave at least 409 titles visible and hide some from the restricted viewer, got %d restricted and %d owner rows", len(restrictedRows), len(ownerRows))
	}
	if restrictedRows[1].key != core.MovieKey(3) || restrictedRows[2].key != core.MovieKey(6) {
		t.Fatal("fixture must exclude movie 4 by label and movie 5 by rating")
	}
	// Same offset as the owner's latest checkpoint, but in a different
	// visible sequence. Several adjacent movies share a sort key.
	q.Offset = 400
	read(restricted, q, restrictedRows, false, append(restrictedArgs, 1, 400))
	q.Offset, q.Limit = 401, 3
	after := restrictedRows[400]
	read(restricted, q, restrictedRows, true, append(restrictedArgs, after.title, after.key, 3, 0))

	// Skip one previously unread match from the nearest earlier checkpoint.
	q.Offset, q.Limit = 405, 1
	after = restrictedRows[403]
	read(restricted, q, restrictedRows, true, append(restrictedArgs, after.title, after.key, 1, 1))

	// A policy write invalidates both the count and the ranked offsets even
	// when it bypasses the catalogue's local write generation.
	beforeLabelEdit := len(restrictedRows)
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'hidden')`, core.MovieKey(3))
	restrictedRows, restrictedArgs = reference(restricted, q)
	if len(restrictedRows) != beforeLabelEdit-1 {
		t.Fatalf("label edit changed the visible count from %d to %d, want one fewer", beforeLabelEdit, len(restrictedRows))
	}
	q.Offset = 406
	read(restricted, q, restrictedRows, false, append(restrictedArgs, 1, 406))

	exec(`UPDATE catalog_titles SET sort_title='aaa' WHERE key=?`, restrictedRows[406].key)
	c.writeGen.Add(1)
	restrictedRows, restrictedArgs = reference(restricted, q)
	q.Offset = 407
	read(restricted, q, restrictedRows, false, append(restrictedArgs, 1, 407))
}

func assertSmallSectionTitlePlan(t *testing.T, db *sql.DB, query string, args []any) {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var steps []string
	for rows.Next() {
		var id, parent, unused int
		var step string
		if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
			t.Fatal(err)
		}
		steps = append(steps, step)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(steps, "\n")
	if !strings.Contains(plan, "SEARCH t USING") ||
		!strings.Contains(plan, "catalog_plex_cover_sort_title_asc") ||
		strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("expected a title index range without a sort:\n%s", plan)
	}
}
