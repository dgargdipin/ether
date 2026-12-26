package app

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestLegacyTablesSurviveRollingUpgrade(t *testing.T) {
	run := func(t *testing.T, open func(context.Context) (*sql.DB, error)) {
		ctx := t.Context()
		through := func(version int) context.Context {
			return store.WithMigrationCeiling(ctx, map[string]int{
				"artwork_vault": version, "markers_retention": version,
			})
		}
		openAt := func(version int) *sql.DB {
			t.Helper()
			db, err := open(through(version))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			return db
		}
		exec := func(db *sql.DB, query string, args ...any) {
			t.Helper()
			if _, err := db.ExecContext(ctx, query, args...); err != nil {
				t.Fatalf("%s: %v", query, err)
			}
		}
		const key int64 = 1<<40 + 123
		const runtimeMS = 90 * 60 * 1000
		writeLegacyRows := func(db *sql.DB, played int64) {
			t.Helper()
			exec(db, `INSERT INTO artwork_home_titles(key) VALUES(?) ON CONFLICT(key) DO NOTHING`, key)
			exec(db, `INSERT INTO markers_refresh_queue VALUES(?,?,?) ON CONFLICT(rating_key,runtime_ms) DO UPDATE SET last_played=excluded.last_played`, key, runtimeMS, played)
		}
		checkLegacyRows := func(db *sql.DB, played int64) {
			t.Helper()
			var shown bool
			if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artwork_home_titles WHERE key IN (?,?))`, key, key+1).Scan(&shown); err != nil || !shown {
				t.Fatalf("legacy Home membership: %v (%v)", shown, err)
			}
			var gotKey, gotRuntime, gotPlayed int64
			if err := db.QueryRowContext(ctx, `SELECT rating_key,runtime_ms,last_played FROM markers_refresh_queue ORDER BY last_played DESC LIMIT 500`).Scan(&gotKey, &gotRuntime, &gotPlayed); err != nil || gotKey != key || gotRuntime != runtimeMS || gotPlayed != played {
				t.Fatalf("legacy marker queue: got (%d, %d, %d), want (%d, %d, %d) (%v)", gotKey, gotRuntime, gotPlayed, key, runtimeMS, played, err)
			}
		}
		markerIndex := func(db *sql.DB) store.ExpectedIndex {
			t.Helper()
			indexes, err := store.SchemaIndexManifest(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			for _, index := range indexes {
				if index.Table == "markers_refresh_queue" && index.Name == "markers_refresh_queue_played" {
					return index
				}
			}
			t.Fatal("missing markers_refresh_queue_played index")
			return store.ExpectedIndex{}
		}
		checkUpgrade := func(db *sql.DB, wantIndex store.ExpectedIndex) {
			t.Helper()
			if err := store.Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
			if got := markerIndex(db); got != wantIndex {
				t.Fatalf("marker index: got %+v, want %+v", got, wantIndex)
			}
			for _, component := range []string{"artwork_vault", "markers_retention"} {
				var count int
				if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE component=? AND version IN (1,2,3)`, component).Scan(&count); err != nil || count != 3 {
					t.Fatalf("%s migration receipts: got %d, want 3 (%v)", component, count, err)
				}
			}
		}

		old := openAt(1)
		writeLegacyRows(old, 2_200_000_000)
		wantIndex := markerIndex(old)
		var backup bytes.Buffer
		if err := store.ExportLogical(ctx, old, &backup); err != nil {
			t.Fatal(err)
		}
		if err := store.Migrate(through(2), old); err != nil {
			t.Fatal(err)
		}
		checkLegacyRows(old, 2_200_000_000)
		checkUpgrade(old, wantIndex)
		checkLegacyRows(old, 2_200_000_000)
		writeLegacyRows(old, 2_200_000_001)
		checkLegacyRows(old, 2_200_000_001)

		repaired := openAt(2)
		// Reproduce the original v2 schema with its receipts still recorded.
		exec(repaired, `DROP TABLE artwork_home_titles`)
		exec(repaired, `DROP TABLE markers_refresh_queue`)
		checkUpgrade(repaired, wantIndex)
		if err := store.ImportLogical(ctx, repaired, &backup); err != nil {
			t.Fatalf("restore pre-upgrade backup into repaired schema: %v", err)
		}
		checkLegacyRows(repaired, 2_200_000_000)
		writeLegacyRows(repaired, 2_200_000_001)
		checkLegacyRows(repaired, 2_200_000_001)
	}

	t.Run("sqlite", func(t *testing.T) {
		run(t, func(ctx context.Context) (*sql.DB, error) {
			return store.Open(ctx, t.TempDir())
		})
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv(store.TestPostgresEnv)
		if dsn == "" {
			t.Skip("ETHER_TEST_POSTGRES is not configured")
		}
		run(t, func(ctx context.Context) (*sql.DB, error) {
			return store.OpenTestPostgres(ctx, dsn)
		})
	})
}
