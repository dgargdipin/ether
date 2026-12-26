package pluginitems

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestTitleRankProjectionUpgradesExistingPluginItems(t *testing.T) {
	ctx := context.Background()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	const pluginID = "community.upgradeprojection"
	decl := plugins.MediaKindMeta{
		Key: "film", Label: "Films",
		Library: plugins.KindLibraryDecl{Name: "Films"},
		Levels:  []plugins.KindLevel{{Key: "film", Label: "Film", Playable: true}},
		Fields:  []plugins.KindField{{Key: "contentRating", Type: "string", Label: "Rating"}},
		Sync:    plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
	}
	if _, err := s.UpsertKind(ctx, pluginID, 45, decl, false); err != nil {
		t.Fatal(err)
	}
	item := core.KindItem{ID: "film1", Level: "film", Title: "Film", Index: 8,
		Fields: map[string]json.RawMessage{"contentRating": rawJSON(t, "PG")}}
	if n, err := s.UpsertItems(ctx, pluginID, decl.Key, []core.KindItem{item}); err != nil || n != 1 {
		t.Fatalf("seed item: count=%d err=%v", n, err)
	}

	// The pre-projection schema had neither these columns nor the later
	// admission trigger that references them. Leave the other later
	// structures installed to retain the numeric-facet upgrade coverage.
	d := store.DialectOf(db)
	dropTrigger := "DROP TRIGGER IF EXISTS plugin_items_shelf_admission_change"
	if d == store.Postgres {
		dropTrigger += " ON plugin_items"
	}
	if _, err := db.ExecContext(ctx, dropTrigger); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
DROP INDEX plugin_items_viewer_rating;
ALTER TABLE plugin_items DROP COLUMN browse_display_level;
ALTER TABLE plugin_items DROP COLUMN browse_rating_kind;
ALTER TABLE plugin_items DROP COLUMN browse_item_index;
ALTER TABLE plugin_items DROP COLUMN browse_disc;
`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE component='pluginitems' AND version IN (?,?)",
		titleRankProjectionVersion, shelfAdmissionItemUpdateVersion); err != nil {
		t.Fatal(err)
	}
	var installed int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations WHERE component='pluginitems' AND version=?", numericFacetMigrationVersion).Scan(&installed); err != nil || installed != 1 {
		t.Fatalf("numeric-facet migration missing from fixture: installed=%d err=%v", installed, err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	// Re-running the backfill on a populated schema is safe.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := populateTitleRankProjection(ctx, tx, store.DialectOf(db)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var level, index, disc int
	if err := db.QueryRowContext(ctx, "SELECT browse_display_level,browse_item_index,browse_disc FROM plugin_items WHERE plugin_id=?", pluginID).Scan(&level, &index, &disc); err != nil {
		t.Fatal(err)
	}
	if level != int(contentrating.Parental) || index != 8 || disc != 1 {
		t.Fatalf("projection after upgrade = (%d, %d, %d)", level, index, disc)
	}
}
