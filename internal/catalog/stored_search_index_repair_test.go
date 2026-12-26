package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestSQLitePostingsUpgradeRetiresDamagedIndex(t *testing.T) {
	if path := os.Getenv("ETHER_TEST_KILL_POSTINGS_RETIREMENT"); path != "" {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		for cursor, done := "retire:4", false; !done; {
			if cursor, done, err = rebuildSQLitePostings(t.Context(), tx, cursor); err != nil {
				t.Fatalf("old retirement cursor did not finish the drop: %v", err)
			}
		}
		var leftovers int
		if err := tx.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE tbl_name=?`, postingsRetired).Scan(&leftovers); err != nil || leftovers != 0 {
			t.Fatalf("retired objects after drop: %d, %v", leftovers, err)
		}
		fmt.Println("retired postings dropped before commit")
		self, err := os.FindProcess(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		if err := self.Kill(); err != nil {
			t.Fatal(err)
		}
		t.Fatal("the fixture process survived the kill")
	}
	for _, phase := range []string{"copy", "retire", "missing-live-before-retire", "missing-live-on-resume", "incomplete-live"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			path := filepath.Join(dir, "ether.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			if _, err := db.ExecContext(ctx, `
				PRAGMA journal_mode=WAL;
				CREATE TABLE catalog_search_postings(
				 gram TEXT NOT NULL, tier INTEGER NOT NULL, impact INTEGER NOT NULL, key INTEGER NOT NULL,
				 kind TEXT NOT NULL, year INTEGER NOT NULL, undated INTEGER NOT NULL, band INTEGER NOT NULL,
				 PRIMARY KEY(gram,key));
				INSERT INTO catalog_search_postings VALUES
				 ('a',1,5,11,'movie',2024,0,2), ('b',1,5,12,'movie',2024,0,2), ('c',1,5,13,'movie',2024,0,2);
				CREATE INDEX catalog_search_postings_key ON catalog_search_postings(key,gram,tier);
				CREATE INDEX catalog_search_postings_impact ON catalog_search_postings(gram,band DESC,tier,key,kind,year) WHERE key<>12;
				CREATE TABLE fixture_watch(id INTEGER PRIMARY KEY, value TEXT);
				CREATE INDEX fixture_watch_lookup ON fixture_watch(value);
				INSERT INTO fixture_watch VALUES(1,'unchanged');
				PRAGMA writable_schema=ON;
				UPDATE sqlite_schema SET sql=replace(sql,' WHERE key<>12','') WHERE name='catalog_search_postings_impact';
				PRAGMA schema_version=99;
				PRAGMA writable_schema=OFF;`); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, err = sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			want := postingsRepairRows(t, ctx, db, "catalog_search_postings")
			var finding string
			if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&finding); err != nil ||
				!strings.Contains(finding, "catalog_search_postings_impact") {
				t.Fatalf("fixture must contain a damaged index: %q, %v", finding, err)
			}
			missingLive := strings.HasPrefix(phase, "missing-live")
			if phase != "copy" {
				// Advance the actual copy/exchange code, stopping exactly
				// where the beta 9 retirement DELETE would start.
				cursor := ""
				for turns := 0; cursor != "retire"; turns++ {
					if turns == 12 {
						t.Fatalf("did not reach retire, cursor=%q", cursor)
					}
					tx, err := db.BeginTx(ctx, nil)
					if err != nil {
						t.Fatal(err)
					}
					next, done, err := rebuildSQLitePostings(ctx, tx, cursor)
					if err != nil || done {
						_ = tx.Rollback()
						t.Fatalf("copy/exchange cursor %q: next=%q done=%v err=%v", cursor, next, done, err)
					}
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
					cursor = next
				}
				if got := postingsRepairRows(t, ctx, db, "catalog_search_postings"); got != want {
					t.Fatalf("corrupt source index changed the copied postings: %q", got)
				}
				_, err := db.ExecContext(ctx, `DELETE FROM catalog_search_postings_retired
					WHERE rowid IN (SELECT rowid FROM catalog_search_postings_retired LIMIT 1000)`)
				var sqliteErr *sqlite.Error
				if !errors.As(err, &sqliteErr) || sqliteErr.Code() != sqlite3.SQLITE_CORRUPT_INDEX {
					t.Fatalf("beta 9 retirement should fail with 779: %v", err)
				}
				if phase == "retire" {
					if _, err := db.ExecContext(ctx, "CREATE INDEX extra_retired_lookup ON catalog_search_postings_retired(year)"); err != nil {
						t.Fatal(err)
					}
					if err := db.Close(); err != nil {
						t.Fatal(err)
					}
					exe, err := os.Executable()
					if err != nil {
						t.Fatal(err)
					}
					cmd := exec.CommandContext(ctx, exe, "-test.run=^TestSQLitePostingsUpgradeRetiresDamagedIndex$")
					cmd.Env = append(os.Environ(), "ETHER_TEST_KILL_POSTINGS_RETIREMENT="+path)
					out, err := cmd.CombinedOutput()
					var exit *exec.ExitError
					if !errors.As(err, &exit) || !strings.Contains(string(out), "retired postings dropped before commit") {
						t.Fatalf("crash after uncommitted drop: %v\n%s", err, out)
					}
					db, err = sql.Open("sqlite", path)
					if err != nil {
						t.Fatal(err)
					}
					defer db.Close()
					db.SetMaxOpenConns(1)
					if got := postingsRepairRows(t, ctx, db, postingsRetired); got != want {
						t.Fatalf("interrupted drop changed retired postings: got %q want %q", got, want)
					}
					if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&finding); err != nil ||
						!strings.Contains(finding, "catalog_search_postings_impact") {
						t.Fatalf("rollback should also restore the old index: %q, %v", finding, err)
					}
				}
				if phase != "missing-live-before-retire" {
					if _, err := db.ExecContext(ctx, `
						CREATE TABLE schema_migration_progress(component TEXT NOT NULL,version INTEGER NOT NULL,cursor TEXT NOT NULL,
						 PRIMARY KEY(component,version));
						INSERT INTO schema_migration_progress VALUES('catalog_search_rank_order',1,'retire:4');`); err != nil {
						t.Fatal(err)
					}
				}
				if missingLive || phase == "incomplete-live" {
					if _, err := db.ExecContext(ctx, `DROP TABLE catalog_search_postings`); err != nil {
						t.Fatal(err)
					}
					if !missingLive {
						if _, err := db.ExecContext(ctx, `CREATE TABLE catalog_search_postings(
							gram TEXT NOT NULL, tier INTEGER NOT NULL, impact INTEGER NOT NULL, key BIGINT NOT NULL,
							PRIMARY KEY(gram,tier,impact DESC,key)) WITHOUT ROWID`); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			ceiling := store.KnownMigrations()
			for component := range ceiling {
				ceiling[component] = 0
			}
			ceiling[storedSearchRankOrder] = 1
			db, _, err = store.OpenWith(store.WithMigrationCeiling(ctx, ceiling), store.Options{
				DataDir: dir, OnlineUpgrade: true, DeferPlannerStats: true, DeferMigrationScan: true,
			})
			if err != nil {
				t.Fatalf("opening a pending upgrade: %v", err)
			}
			defer db.Close()
			if upgrade := store.OnlineUpgrade(ctx, db); !upgrade.Pending() {
				t.Fatalf("upgrade was not pending at startup: %+v", upgrade)
			}
			err = store.FinishOnlineUpgrade(ctx, db)
			if missingLive || phase == "incomplete-live" {
				if !errors.Is(err, errPostingsReplacementMissing) {
					t.Fatalf("retiring postings without their replacement should fail: %v", err)
				}
				if got := postingsRepairRows(t, ctx, db, postingsRetired); got != want {
					t.Fatalf("the only postings were changed: got %q want %q", got, want)
				}
				if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&finding); err != nil ||
					!strings.Contains(finding, "catalog_search_postings_impact") {
					t.Fatalf("the retired indexes should remain untouched: %q, %v", finding, err)
				}
				if upgrade := store.OnlineUpgrade(ctx, db); !upgrade.Pending() {
					t.Fatalf("upgrade recorded a finished step without the live table: %+v", upgrade)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := postingsRepairRows(t, ctx, db, "catalog_search_postings"); got != want {
				t.Fatalf("live postings after repair: got %q want %q", got, want)
			}
			var receipts, leftovers int
			var watch string
			if err := db.QueryRowContext(ctx, `SELECT
				(SELECT COUNT(*) FROM schema_migrations WHERE component='catalog_search_rank_order' AND version=1),
				(SELECT COUNT(*) FROM sqlite_schema WHERE name IN ('catalog_search_postings_retired','catalog_search_postings_next')),
					(SELECT value FROM fixture_watch INDEXED BY fixture_watch_lookup WHERE value='unchanged')`).Scan(&receipts, &leftovers, &watch); err != nil ||
				receipts != 1 || leftovers != 0 || watch != "unchanged" {
				t.Fatalf("receipts=%d leftovers=%d watch=%q err=%v", receipts, leftovers, watch, err)
			}
			if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&finding); err != nil || finding != "ok" {
				t.Fatalf("repaired integrity: %q, %v", finding, err)
			}
		})
	}
}

func postingsRepairRows(t *testing.T, ctx context.Context, db *sql.DB, table string) string {
	t.Helper()
	var got string
	if err := db.QueryRowContext(ctx, `SELECT group_concat(line,'|') FROM (SELECT
		gram||':'||tier||':'||impact||':'||key||':'||kind||':'||year||':'||undated||':'||band AS line
		FROM `+table+` NOT INDEXED ORDER BY key,gram)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	return got
}
