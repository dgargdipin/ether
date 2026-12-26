package availability

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestRetireTitleChecksAdvancesAndResumes(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `CREATE TABLE availability_title_checks (rating_key BIGINT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `WITH RECURSIVE keys(k) AS (
		SELECT 1 UNION ALL SELECT k+1 FROM keys WHERE k<?
	) INSERT INTO availability_title_checks SELECT k FROM keys`, titleChecksRetirePage+1); err != nil {
		t.Fatal(err)
	}

	turn := func(cursor string, wantDone bool) string {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		next, done, err := retireTitleChecks(ctx, tx, cursor)
		if err != nil || done != wantDone || (!done && next == cursor) {
			t.Fatalf("retire at %q advanced to %q, done=%v, err=%v", cursor, next, done, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return next
	}
	assertRows := func(want int) {
		t.Helper()
		var got int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM availability_title_checks`).Scan(&got); err != nil || got != want {
			t.Fatalf("old title checks has %d rows, want %d: %v", got, want, err)
		}
	}

	cursor := turn("", false)
	assertRows(titleChecksRetirePage + 1)
	cursor = turn(cursor, false)
	assertRows(1)
	cursor = turn(cursor, false)
	assertRows(0)
	cursor = turn(cursor, false)
	turn(cursor, true)
	turn(cursor, true) // The drop committed but the migration record did not.
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM availability_title_checks`).Scan(&n); err == nil {
		t.Fatal("old title checks table still exists")
	}
}
