package app

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestDropDeadTables(t *testing.T) {
	ctx := context.Background()
	tables := []string{
		"collections_defaults", "collections_legacy_plugin_sections",
		"invites_claims", "invites_links", "invites_pins", "newznab_feed_modes",
		"onair_copy", "plugin_collection_anchor_state", "plugin_collection_anchors",
		"plugins_catalogue_entries",
	}
	run := func(t *testing.T, fresh, old *sql.DB, dialect store.Dialect) {
		t.Helper()
		ceiling := store.WithMigrationCeiling(ctx, map[string]int{
			"collections": 28, "invites": 2, "newznab": 9, "onair": 5,
			"pluginitems": 49, "plugins_catalogue": 2,
		})
		if err := store.Migrate(ceiling, old); err != nil {
			t.Fatal(err)
		}
		// Simulate tables already present at the beta schema versions. Their
		// column definitions are immaterial to the drop and restore paths.
		for _, table := range tables {
			if _, err := old.ExecContext(ctx, "CREATE TABLE "+table+" (id TEXT PRIMARY KEY)"); err != nil {
				t.Fatal(err)
			}
			if _, err := old.ExecContext(ctx, "INSERT INTO "+table+" VALUES ('old row')"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := old.ExecContext(ctx, "INSERT INTO collections_meta VALUES ('test-retained', 'kept')"); err != nil {
			t.Fatal(err)
		}
		var dump bytes.Buffer
		if err := store.ExportLogical(ctx, old, &dump); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(dump.Bytes(), []byte(`"table":"local_personal_scan_rank_guard"`)) {
			t.Fatal("SQLite scan guard leaked into logical backup")
		}

		for _, db := range []*sql.DB{fresh, old} {
			if err := store.Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
			for _, table := range tables {
				if upgradeTableExists(t, db, dialect, table) {
					t.Errorf("retired table %s survived migration", table)
				}
			}
		}
		if err := store.ImportLogical(ctx, fresh, &dump); err != nil {
			t.Fatalf("restore a backup with retired table rows: %v", err)
		}
		for _, db := range []*sql.DB{fresh, old} {
			var value string
			if err := db.QueryRowContext(ctx, "SELECT v FROM collections_meta WHERE k='test-retained'").Scan(&value); err != nil || value != "kept" {
				t.Fatalf("live row value=%q, err=%v", value, err)
			}
		}
	}

	t.Run("sqlite", func(t *testing.T) {
		dir := t.TempDir()
		fresh := openSQLiteRW(t, filepath.Join(dir, "fresh.db"))
		t.Cleanup(func() { fresh.Close() })
		old := openSQLiteRW(t, filepath.Join(dir, "old.db"))
		t.Cleanup(func() { old.Close() })
		run(t, fresh, old, store.SQLite)
	})
	if dsn := os.Getenv(store.TestPostgresEnv); dsn != "" {
		t.Run("postgres", func(t *testing.T) {
			run(t, newPostgresSchema(t, dsn), newPostgresSchema(t, dsn), store.Postgres)
		})
	}
}
