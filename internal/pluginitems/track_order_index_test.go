package pluginitems

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPluginIndexRetirementUpgradesSQLite(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("SQLite index retirement")
	}
	ctx := t.Context()
	legacy := store.WithMigrationCeiling(ctx, map[string]int{
		"pluginitems":                 pluginIndexRetirementVersion - 1,
		"plugin_library_browse_order": 2,
		titleRankPopularityMigration:  2,
	})
	dir := t.TempDir()
	db, err := store.Open(legacy, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Reconstruct representative indexes in each old component. The new
	// code keeps the receipts but omits these builds even at a capped version.
	for _, statement := range []string{
		`CREATE INDEX plugin_items_track_order_desc ON plugin_items(library_id,track_order DESC,item_ref DESC)`,
		`CREATE INDEX plugin_items_level_track_order_desc ON plugin_items(library_id,level,track_order DESC,item_ref DESC)`,
		`CREATE INDEX plugin_items_children_track_order_desc ON plugin_items(library_id,parent_ref,track_order DESC,item_ref DESC)`,
		`CREATE INDEX plugin_items_search_title ON plugin_items(library_id,sort_title)`,
		`CREATE INDEX plugin_items_level_title_desc ON plugin_items(library_id,level,sort_title DESC,item_ref)`,
		titleRankPopularityDDL(false),
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, _, err := store.OpenWith(ctx, store.Options{DataDir: dir, OnlineUpgrade: true, DeferPlannerStats: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { upgraded.Close() })
	if err := store.FinishOnlineUpgrade(ctx, upgraded); err != nil {
		t.Fatal(err)
	}
	var indexes, receipts int
	if err := upgraded.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name IN (
		'plugin_items_track_order_desc','plugin_items_level_track_order_desc','plugin_items_children_track_order_desc',
		'plugin_items_search_title','plugin_items_level_title_desc','plugin_items_union_popularity_desc'
	)`).Scan(&indexes); err != nil || indexes != 0 {
		t.Fatalf("old plugin indexes remaining = %d, error = %v", indexes, err)
	}
	if err := upgraded.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE (component='pluginitems' AND version IN (1,58,?,?))
		OR (component IN ('plugin_library_browse_order',?) AND version IN (2,3))`,
		pluginIndexRetirementVersion-1, pluginIndexRetirementVersion, titleRankPopularityMigration).Scan(&receipts); err != nil || receipts != 8 {
		t.Fatalf("old and new migration receipts = %d, error = %v", receipts, err)
	}
}

func TestTrackOrderUsesOneSQLiteIndexPerScope(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite index retirement")
	}
	const plugin = "review.trackorder"
	const library core.LibraryID = 17
	decl := sampleBookDecl()
	if _, err := s.UpsertKind(ctx, plugin, library, decl, false); err != nil {
		t.Fatal(err)
	}
	items := []core.KindItem{
		{ID: "album", Title: "Album", Level: "series"},
		{ID: "other", Title: "Other", Level: "series"},
		{ID: "b", Title: "B", Level: "book", ParentID: "album"},
		{ID: "a", Title: "A", Level: "book", ParentID: "album"},
		{ID: "c", Title: "C", Level: "book", ParentID: "album"},
		{ID: "d", Title: "D", Level: "book", ParentID: "other"},
	}
	if _, err := s.UpsertItems(ctx, plugin, decl.Key, items); err != nil {
		t.Fatal(err)
	}
	album := core.NewItemRef(plugin, decl.Key, "album")
	for _, tc := range []struct {
		name, where string
		args        []any
		level       string
		parent      core.ItemRef
		want        []string
	}{
		{name: "library", where: "i.library_id=?", args: []any{library}, want: []string{"album", "other", "a", "b", "c", "d"}},
		{name: "level", where: "i.library_id=? AND i.level=?", args: []any{library, "book"}, level: "book", want: []string{"a", "b", "c", "d"}},
		{name: "children", where: "i.library_id=? AND i.parent_ref=?", args: []any{library, album}, parent: album, want: []string{"a", "b", "c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "plugin_items"
			if tc.level != "" {
				prefix += "_level"
			} else if tc.parent != "" {
				prefix += "_children"
			}
			var old int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name=?`, prefix+"_track_order_desc").Scan(&old); err != nil || old != 0 {
				t.Fatalf("reverse index count = %d, error = %v", old, err)
			}
			for _, desc := range []bool{false, true} {
				direction := "asc"
				want := slices.Clone(tc.want)
				if desc {
					direction = "desc"
					slices.Reverse(want)
				}
				boundary, values := browseKeysetWhere("track_order", "str", desc, browseCursor{StrVal: "bound", ItemRef: "ref"})
				query := "SELECT i.item_ref FROM plugin_items i WHERE " + tc.where + boundary + " ORDER BY " + browseOrderBy("track_order", desc) + " LIMIT 2"
				plan := explainSQLitePlan(t, ctx, db, query, append(slices.Clone(tc.args), values...)...)
				if !strings.Contains(plan, prefix+"_track_order_asc") || strings.Contains(plan, "TEMP B-TREE") {
					t.Fatalf("%s did not use the single ordered seek: %s", direction, plan)
				}

				q := BrowseQuery{LibraryID: library, ParentRef: tc.parent, Level: tc.level, AnyLevel: tc.level == "", Sort: "track_order:" + direction, Limit: 2}
				var got []string
				for len(got) <= len(want) {
					page, err := s.Browse(ctx, q)
					if err != nil {
						t.Fatal(err)
					}
					for _, item := range page.Items {
						got = append(got, item.ID)
					}
					if page.NextCursor == "" {
						break
					}
					if q.Cursor == page.NextCursor {
						t.Fatalf("%s cursor did not advance", direction)
					}
					q.Cursor = page.NextCursor
				}
				if !slices.Equal(got, want) {
					t.Fatalf("%s pages = %v, want %v", direction, got, want)
				}
			}
		})
	}
}
