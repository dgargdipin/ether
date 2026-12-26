package service

import (
	"database/sql"
	"os"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestMediUXSyncIndexRetirement(t *testing.T) {
	ctx := t.Context()
	check := func(t *testing.T, db *sql.DB, hasSyncIndex bool, wantVersions ...int) {
		t.Helper()
		indexes, err := store.SchemaIndexManifest(t.Context(), db)
		if err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]bool{
			"artwork_mediux_app_sync":       hasSyncIndex,
			"artwork_mediux_app_owner":      true,
			"artwork_mediux_asset_target":   true,
			"artwork_mediux_preview_expiry": true,
		} {
			if found := slices.ContainsFunc(indexes, func(index store.ExpectedIndex) bool { return index.Name == name }); found != want {
				t.Errorf("index %s present = %t, want %t", name, found, want)
			}
		}
		rows, err := db.QueryContext(t.Context(), `SELECT version FROM schema_migrations WHERE component='artwork_mediux' ORDER BY version`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var versions []int
		for rows.Next() {
			var version int
			if err := rows.Scan(&version); err != nil {
				t.Fatal(err)
			}
			versions = append(versions, version)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(versions, wantVersions) {
			t.Fatalf("migration receipts = %v, want %v", versions, wantVersions)
		}
	}

	t.Run("fresh", func(t *testing.T) {
		check(t, store.OpenTest(t), false, 1, 2)
	})
	t.Run("source build upgrade", func(t *testing.T) {
		// Use the real v1 schema and receipt, then restore the one difference
		// in the source build's DDL. Receipts persist only component/version.
		old := store.WithMigrationCeiling(ctx, map[string]int{"artwork_mediux": 1})
		var db *sql.DB
		var err error
		if target := os.Getenv(store.TestPostgresEnv); target != "" {
			db, err = store.OpenTestPostgres(old, target)
		} else {
			db, err = store.Open(old, t.TempDir())
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		check(t, db, false, 1)

		for _, statement := range []string{
			`CREATE INDEX artwork_mediux_app_sync ON artwork_mediux_application(next_sync,id) WHERE next_sync>0`,
			`INSERT INTO artwork_mediux_application(id,owner,target,created,next_sync,selection,payload) VALUES('saved-app',1,74,1,2,'saved','{}')`,
			`INSERT INTO artwork_mediux_asset(application,asset,target,kind,payload,applied,prior_type,prior_stamp) VALUES('saved-app','saved-poster',74,'poster','{}','stamp','','')`,
		} {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatal(err)
			}
		}
		check(t, db, true, 1)
		if err := store.Migrate(ctx, db); err != nil {
			t.Fatal(err)
		}
		check(t, db, false, 1, 2)

		var stamp string
		var due int64
		if err := db.QueryRowContext(ctx, `SELECT asset.applied, app.next_sync
			FROM artwork_mediux_asset asset JOIN artwork_mediux_application app ON app.id=asset.application
			WHERE app.id='saved-app' AND asset.asset='saved-poster'`).Scan(&stamp, &due); err != nil || stamp != "stamp" || due != 2 {
			t.Fatalf("preserved asset stamp = %q, due = %d, error = %v", stamp, due, err)
		}
	})
}
