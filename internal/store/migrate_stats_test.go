package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// A migration's new index on an analysed table must leave the migration with
// statistics, or a later backfill in the same upgrade is planned on SQLite's
// default estimates (catalog/28 took ten minutes that way).
func TestMigrationAnalysesNewIndexesOnAnalysedTables(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	analyse := func() {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := analyseNewIndexes(ctx, tx); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	has := func(idx string) bool {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_stat1 WHERE idx=?`, idx).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n > 0
	}
	exec(`CREATE TABLE a(k INTEGER PRIMARY KEY, x INT, y INT); CREATE INDEX a_x ON a(x);
		CREATE TABLE b(k INTEGER PRIMARY KEY, x INT); CREATE INDEX b_x ON b(x);
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<500) INSERT INTO a SELECT i, i%5, i FROM n;`)
	analyse() // no statistics yet: a fresh database is left alone
	var stat1 int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name='sqlite_stat1'`).Scan(&stat1); err != nil || stat1 != 0 {
		t.Fatalf("fresh database gained statistics: %d %v", stat1, err)
	}
	exec(`ANALYZE`)
	exec(`CREATE INDEX a_y ON a(y); CREATE INDEX b_x2 ON b(x, k)`)
	analyse()
	if !has("a_y") {
		t.Fatal("new index on an analysed table has no statistics")
	}
	if has("b_x2") {
		t.Fatal("index on a table without statistics was analysed")
	}
}

func TestMigrationSkipsEmptyFullIndexesUntilPopulated(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db := openSQLitePool(sqliteFileURI(path)+"?_txlock=immediate", 1, false)
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE "emptied table"(id INTEGER PRIMARY KEY, value INTEGER);
		CREATE INDEX original_value ON "emptied table"(value);
		INSERT INTO "emptied table" VALUES (1, 1);
		ANALYZE;
		PRAGMA analysis_limit=10;`); err != nil {
		t.Fatal(err)
	}
	migrate := func(version int, script string) []StatementStat {
		t.Helper()
		ctx, stats := WithQueryStats(ctx)
		if err := migrateSQLiteSteps(ctx, db, nil, nil, []migration{
			{component: "stats_test", version: version, sql: script},
		}); err != nil {
			t.Fatal(err)
		}
		return stats.Statements()
	}
	stat := func(index string) string {
		t.Helper()
		var value string
		if err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT stat FROM sqlite_stat1 WHERE idx=?), '')`, index).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	for _, statement := range migrate(1, `DELETE FROM "emptied table";
		CREATE INDEX missing_full ON "emptied table"(value, id);`) {
		if strings.HasPrefix(statement.SQL, "ANALYZE ") {
			t.Fatalf("empty full index triggered a statistics reload: %s", statement.SQL)
		}
	}
	if stat("original_value") == "" || stat("missing_full") != "" {
		t.Fatal("empty table should keep its earlier statistics without gaining a full index entry")
	}
	migrate(2, `CREATE INDEX missing_partial ON "emptied table"(value) WHERE value>0;`)
	if got, _, _ := strings.Cut(stat("missing_partial"), " "); got != "0" {
		t.Fatalf("empty partial index row count = %q, want 0", got)
	}
	// A later data migration can populate the same full index. Its original
	// table and index names are unchanged, and it must get complete stats.
	migrate(3, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<500)
		INSERT INTO "emptied table" SELECT i, CASE WHEN i<450 THEN 1 ELSE i END FROM n;`)
	if got := stat("missing_full"); got != "500 10 1" {
		t.Fatalf("new full index statistics = %q, want 500 10 1", got)
	}
	var samples int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_stat4 WHERE idx='missing_full'`).Scan(&samples); err != nil || samples == 0 {
		t.Fatalf("new full index STAT4 samples = %d, err = %v", samples, err)
	}
	var limit int
	if err := db.QueryRowContext(ctx, `PRAGMA analysis_limit`).Scan(&limit); err != nil || limit != 10 {
		t.Fatalf("analysis limit after migration = %d, err = %v", limit, err)
	}
}

func TestBackfillMarkerDoesNotAnalyseUnrelatedIndexes(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db := openSQLitePool(sqliteFileURI(path)+"?_txlock=immediate", 1, false)
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE library(id INTEGER PRIMARY KEY, title TEXT);
		INSERT INTO library VALUES (1, 'a');
		ANALYZE;
		CREATE INDEX library_title ON library(title);`); err != nil {
		t.Fatal(err)
	}
	run := func(version int, script string) int {
		t.Helper()
		if err := migrateSQLiteSteps(ctx, db, nil, nil, []migration{
			{component: "stats_marker_test", version: version, sql: script},
		}); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_stat1 WHERE idx IN ('library_title', 'library_title_id')`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if got := run(1, BackfillPending("library_backfill")); got != 0 {
		t.Fatalf("marker analysed %d unrelated indexes", got)
	}
	var cursor string
	if err := db.QueryRowContext(ctx, `SELECT cursor FROM schema_migration_progress WHERE component='library_backfill' AND version=1`).Scan(&cursor); err != nil || cursor != backfillStart {
		t.Fatalf("backfill cursor = %q, err = %v", cursor, err)
	}
	if got := run(2, `CREATE INDEX library_title_id ON library(title, id);`+BackfillPending("library_id_backfill")); got != 2 {
		t.Fatalf("schema migration analysed %d indexes, want 2", got)
	}
}
