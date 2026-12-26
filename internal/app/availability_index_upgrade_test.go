package app

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestAvailabilityConsoleIndexUpgrade(t *testing.T) {
	const console = "availability_console_reads"
	const retired = "availability_title_checks_retired"
	const liveIndex = "availability_releases_state"
	const legacyIndex = "availability_console_checks"

	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		t.Run(string(dialect), func(t *testing.T) {
			dsn := os.Getenv(store.TestPostgresEnv)
			if dialect == store.Postgres && dsn == "" {
				t.Skip("ETHER_TEST_POSTGRES is not set")
			}
			for _, mode := range []string{"finish online", "finish offline after online open", "preview receipt already recorded"} {
				t.Run(mode, func(t *testing.T) {
					ctx := t.Context()
					recorded := mode == "preview receipt already recorded"
					options := store.Options{DataDir: t.TempDir(), Logger: quietLog(), DeferPlannerStats: true}
					if dialect == store.Postgres {
						options.URL = postgresSchemaURL(t, dsn)
					}
					open := func(ctx context.Context, online bool) *sql.DB {
						t.Helper()
						opts := options
						opts.OnlineUpgrade, opts.DeferPostgresIndexes = online, online
						db, _, err := store.OpenWith(ctx, opts)
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { db.Close() })
						return db
					}
					assertIndex := func(db *sql.DB, name string, want bool) {
						t.Helper()
						if dialect == store.SQLite {
							if got := sqliteIndexExists(t, db, name); got != want {
								t.Fatalf("index %s exists = %t, want %t", name, got, want)
							}
						} else if got, err := store.PostgresIndexValid(ctx, db, name); err != nil || got != want {
							t.Fatalf("index %s valid = %t, want %t: %v", name, got, want, err)
						}
					}
					assertReceipt := func(db *sql.DB, name string, want bool) {
						t.Helper()
						if got, err := store.Applied(ctx, db, name, 1); err != nil || got != want {
							t.Fatalf("receipt %s/1 present = %t, want %t: %v", name, got, want, err)
						}
					}
					assertReleaseCounts := func(db *sql.DB) {
						t.Helper()
						got := queryLines(t, db, `SELECT state,COUNT(*) FROM availability_releases GROUP BY state ORDER BY state`)
						if got != "observed|1|\nverified|1|\n" {
							t.Fatalf("availability counts = %q", got)
						}
					}

					ceiling := map[string]int{console: 0, retired: 0}
					if recorded {
						ceiling[console] = 1
					}
					old := open(store.WithMigrationCeiling(ctx, ceiling), false)
					if _, err := old.ExecContext(ctx, `INSERT INTO availability_title_checks(rating_key,checked_at) VALUES (1,123);
						INSERT INTO availability_releases(id,rating_key,source_id,generation,payload,title,name,protocol,first_seen,last_seen,state)
						VALUES ('one',1,'feed','generation','{}','One','One','torrent',100,100,'observed'),
						       ('two',2,'feed','generation','{}','Two','Two','torrent',101,101,'verified')`); err != nil {
						t.Fatal(err)
					}
					if recorded {
						if _, err := old.ExecContext(ctx, `CREATE INDEX availability_console_checks
							ON availability_title_checks(gate_policy,kind,rating_key,checked_at)`); err != nil {
							t.Fatal(err)
						}
					}
					if err := old.Close(); err != nil {
						t.Fatal(err)
					}

					db := open(ctx, true)
					assertReceipt(db, console, recorded)
					assertReceipt(db, retired, false)
					assertIndex(db, liveIndex, recorded)
					assertIndex(db, legacyIndex, recorded)
					assertReleaseCounts(db)
					if got := queryLines(t, db, `SELECT checked_at FROM availability_title_checks`); got != "123|\n" {
						t.Fatalf("pending retirement changed the legacy rows: %q", got)
					}

					switch {
					case mode == "finish offline after online open":
						if err := db.Close(); err != nil {
							t.Fatal(err)
						}
						db = open(ctx, false)
					case dialect == store.Postgres:
						runDeferredPostgres(t, db)
					default:
						if err := store.FinishOnlineUpgrade(ctx, db); err != nil {
							t.Fatal(err)
						}
					}
					assertReceipt(db, console, true)
					assertReceipt(db, retired, true)
					assertIndex(db, liveIndex, true)
					assertIndex(db, legacyIndex, false)
					assertReleaseCounts(db)
					if _, err := db.ExecContext(ctx, `SELECT 1 FROM availability_title_checks LIMIT 0`); err == nil {
						t.Fatal("retirement left the title checks table in place")
					}
				})
			}
		})
	}
}
