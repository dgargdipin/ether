package vault

import (
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresLibraryOrderIndexUpgrade(t *testing.T) {
	for _, mode := range []struct {
		name           string
		online, resume bool
	}{
		{name: "offline"},
		{name: "online", online: true},
		{name: "resume_offline", resume: true},
		{name: "resume_online", online: true, resume: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			url, ok := store.NewTestPostgresTarget(t)
			if !ok {
				t.Skip("PostgreSQL test target is unavailable")
			}
			ctx := t.Context()
			open := func(ctx context.Context, online bool) *sql.DB {
				t.Helper()
				db, _, err := store.OpenWith(ctx, store.Options{URL: url, DeferPostgresIndexes: online})
				if err != nil {
					t.Fatal(err)
				}
				return db
			}
			const component = "vault_library_indexes"
			old := open(store.WithMigrationCeiling(ctx, map[string]int{component: 1}), false)
			defer old.Close()
			legacy, missing, current := libraryOrderIndexName(SortAdded), libraryOrderIndexName(SortHealth), libraryOrderIndexName(SortSize)
			oid := func(db *sql.DB, name string) int64 {
				t.Helper()
				var id int64
				if err := db.QueryRowContext(ctx, `SELECT COALESCE(to_regclass(?)::oid::bigint, 0)`, name).Scan(&id); err != nil {
					t.Fatal(err)
				}
				return id
			}
			legacyDef := strings.Replace(libraryOrderIndexDefinition(store.Postgres, SortAdded), " NULLS FIRST", "", 1)
			if _, err := old.ExecContext(ctx, "DROP INDEX "+legacy+", "+missing+"; CREATE INDEX "+legacy+" ON "+legacyDef); err != nil {
				t.Fatal(err)
			}
			legacyOID, currentOID := oid(old, legacy), oid(old, current)
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}

			checkReceipt := func(db *sql.DB, want int) {
				t.Helper()
				applied, err := store.AppliedMigrations(ctx, db)
				if err != nil || applied[component] != want {
					t.Fatalf("%s version = %d, want %d (%v)", component, applied[component], want, err)
				}
			}
			if mode.resume {
				interrupted := open(ctx, true)
				t.Cleanup(func() { interrupted.Close() })
				func() {
					build, cancel := context.WithCancel(ctx)
					defer cancel()
					// The legacy index is built first. Interrupt the next build
					// while the replacement still has its temporary name.
					defer store.HoldIndexBuilds(func(_ context.Context, index string) {
						if index == missing {
							cancel()
						}
					})()
					store.RunDeferredPostgresIndexes(build, interrupted, nil, slog.Default())
					if build.Err() != context.Canceled {
						t.Fatal("replacement did not reach the intended interruption")
					}
				}()
				checkReceipt(interrupted, 1)
				if oid(interrupted, legacy) != legacyOID || oid(interrupted, missing) != 0 {
					t.Fatal("interruption changed the published indexes")
				}
				if err := interrupted.Close(); err != nil {
					t.Fatal(err)
				}
			}

			db := open(ctx, mode.online)
			defer db.Close()
			if mode.online {
				if oid(db, legacy) != legacyOID || oid(db, missing) != 0 {
					t.Fatal("opening the database changed the indexes before readiness")
				}
				finishCtx, cancel := context.WithTimeout(ctx, time.Minute)
				defer cancel()
				store.RunDeferredPostgresIndexes(finishCtx, db, nil, slog.Default())
				if err := finishCtx.Err(); err != nil {
					t.Fatal(err)
				}
			}
			for _, sort := range []ListSort{SortLastUsed, SortKind, SortSize, SortAdded, SortUses, SortHealth} {
				name := libraryOrderIndexName(sort)
				var options int
				if err := db.QueryRowContext(ctx, `SELECT indoption[0] FROM pg_index
 WHERE indexrelid=to_regclass(?) AND indisvalid`, name).Scan(&options); err != nil {
					t.Fatal(err)
				}
				if options != 2 { // B-tree NULLS FIRST without DESC.
					t.Fatalf("%s first-column options = %d, want 2", name, options)
				}
			}
			if oid(db, legacy) == legacyOID || oid(db, current) != currentOID {
				t.Fatal("upgrade should replace the legacy index and retain the current index")
			}
			checkReceipt(db, 2)
			if mode.resume {
				var temporary int
				if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_indexes
 WHERE schemaname=current_schema() AND left(indexname,14)='ether_upgrade_'`).Scan(&temporary); err != nil || temporary != 0 {
					t.Fatalf("temporary indexes after resume = %d, want 0 (%v)", temporary, err)
				}
			}
		})
	}
}
