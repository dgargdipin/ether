package app

import (
	"bytes"
	"database/sql"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const sqliteJumpPendingRows = `SELECT type,value,pending,d FROM catalog_jump_delta
 WHERE pending<>0 OR d<>0 ORDER BY type,value`

const sqliteFoldedJumpCounts = `SELECT type,value,SUM(n) FROM (
 SELECT type,value,n FROM catalog_facet_tally WHERE facet='first'
 UNION ALL SELECT type,value,d FROM catalog_jump_delta
 ) counts GROUP BY type,value HAVING SUM(n)<>0 ORDER BY type,value`

// The summary must account for every raw delta, including rows whose signed
// changes cancel. Check empty buckets too, since the triggers only update rows.
func assertSQLiteJumpSummary(t *testing.T, db *sql.DB) {
	t.Helper()
	if diff := queryLines(t, db, `WITH RECURSIVE positions(i) AS (
  SELECT 1 UNION ALL SELECT i+1 FROM positions WHERE i<28
 ), types(type) AS (VALUES ('movie'),('show'),('show_unaired')),
 buckets AS (SELECT type,substr('#ABCDEFGHIJKLMNOPQRSTUVWXYZ~',i,1) AS value FROM types CROSS JOIN positions),
 expected AS (
  SELECT b.type,b.value,COUNT(r.id) AS pending,COALESCE(SUM(r.d),0) AS d FROM buckets b
  LEFT JOIN catalog_facet_tally_delta r ON r.type=b.type AND r.facet='first' AND r.value=b.value
  GROUP BY b.type,b.value
 ) SELECT COALESCE(e.type,j.type),COALESCE(e.value,j.value),e.pending,j.pending,e.d,j.d
 FROM expected e FULL JOIN catalog_jump_delta j USING(type,value)
 WHERE e.pending IS NOT j.pending OR e.d IS NOT j.d ORDER BY 1,2`); diff != "" {
		t.Fatalf("jump summary mismatch (type, bucket, expected pending, actual pending, expected delta, actual delta):\n%s", diff)
	}
}

func TestSQLiteJumpDeltaUpgrade(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	old, err := store.Open(store.WithMigrationCeiling(ctx, map[string]int{"catalog_jump_delta": 0}), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { old.Close() })
	if upgradeTableExists(t, old, store.SQLite, "catalog_jump_delta") {
		t.Fatal("upgrade fixture already has a jump summary")
	}
	if _, err := old.ExecContext(ctx, `INSERT INTO catalog_facet_tally_delta(type,facet,value,rating_rank,d) VALUES
 ('movie','first','A',1,1),('movie','first','A',2,-1),('movie','studio','A',1,1),
 ('show','first','#',1,1),('show_unaired','first','~',1,-1)`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	assertSQLiteJumpSummary(t, db)
	if got, want := queryLines(t, db, sqliteJumpPendingRows), "movie|A|2|0|\nshow|#|1|1|\nshow_unaired|~|1|-1|\n"; got != want {
		t.Fatalf("jump summary after upgrade = %q, want %q", got, want)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM catalog_facet_tally_delta
 WHERE type='movie' AND facet='first' AND value='A' AND d=-1`); err != nil {
		t.Fatal(err)
	}
	assertSQLiteJumpSummary(t, db)
	if got, want := queryLines(t, db, sqliteJumpPendingRows), "movie|A|1|1|\nshow|#|1|1|\nshow_unaired|~|1|-1|\n"; got != want {
		t.Fatalf("jump summary after removing the negative delta = %q, want %q", got, want)
	}
}

func TestSQLiteLogicalRestoreRebuildsJumpDelta(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	open := func() *sql.DB {
		t.Helper()
		db, err := store.Open(ctx, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	source, target := open(), open()
	if _, err := source.ExecContext(ctx, `UPDATE catalog_tally_horizon SET ts=? WHERE id=1`, now.Unix()); err != nil {
		t.Fatal(err)
	}
	alpha := core.MovieKey(1)
	if _, err := source.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable) VALUES
 (?,'movie','Alpha','alpha',?,1),(?,'movie','Beta','beta',?,1)`,
		alpha, now.Add(-24*time.Hour).Unix(), core.MovieKey(2), now.Add(24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	assertSQLiteJumpSummary(t, source)
	if got, want := queryLines(t, source, sqliteJumpPendingRows), "movie|A|1|1|\nmovie|B|2|0|\n"; got != want {
		t.Fatalf("source jump summary = %q, want %q", got, want)
	}
	want := queryLines(t, source, sqliteFoldedJumpCounts)
	if want != "movie|A|1|\n" {
		t.Fatalf("source folded jump counts = %q, want one movie in A", want)
	}
	var dump bytes.Buffer
	if err := store.ExportLogical(ctx, source, &dump); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(dump.Bytes(), []byte(`{"table":"catalog_jump_delta"`)) {
		t.Fatal("logical backup exported the local jump summary")
	}
	// Restore must replace stale local state, including an empty bucket
	// that a later title mutation will need.
	if _, err := target.ExecContext(ctx, `UPDATE catalog_jump_delta SET pending=7,d=7 WHERE type='movie' AND value='A';
 DELETE FROM catalog_jump_delta WHERE type='movie' AND value='Z'`); err != nil {
		t.Fatal(err)
	}
	if err := store.ImportLogical(store.WithRestoreNow(ctx, now), target, &dump); err != nil {
		t.Fatal(err)
	}
	assertSQLiteJumpSummary(t, target)
	if got, want := queryLines(t, target, sqliteJumpPendingRows), "movie|B|1|-1|\n"; got != want {
		t.Fatalf("restored jump summary = %q, want %q", got, want)
	}
	if got := queryLines(t, target, sqliteFoldedJumpCounts); got != want {
		t.Fatalf("restored folded jump counts = %q, want %q", got, want)
	}
	if _, err := target.ExecContext(ctx, `UPDATE catalog_titles SET title='Zulu',sort_title='zulu' WHERE key=?`, alpha); err != nil {
		t.Fatal(err)
	}
	assertSQLiteJumpSummary(t, target)
	if got, want := queryLines(t, target, sqliteFoldedJumpCounts), "movie|Z|1|\n"; got != want {
		t.Fatalf("folded jump counts after renaming the restored movie = %q, want %q", got, want)
	}
}
