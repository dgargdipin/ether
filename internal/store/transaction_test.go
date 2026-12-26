package store

import "testing"

func TestPostgresRankReadDoesNotChangeSessionJIT(t *testing.T) {
	pgURL(t)
	db := OpenTest(t)
	db.SetMaxOpenConns(1)
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `SET jit = on`); err != nil {
		t.Fatal(err)
	}
	assertSessionJIT := func() {
		t.Helper()
		var jit string
		if err := db.QueryRowContext(ctx, `SHOW jit`).Scan(&jit); err != nil || jit != "on" {
			t.Fatalf("session jit = %q, %v, want on", jit, err)
		}
	}
	const settings = `SELECT current_setting('jit'), current_setting('transaction_read_only')`
	var jit, readOnly string
	if err := ScanReadWithoutJIT(ctx, db, settings, nil, &jit, &readOnly); err != nil || jit != "off" || readOnly != "on" {
		t.Fatalf("aggregate jit = %q, read only = %q, error = %v", jit, readOnly, err)
	}
	assertSessionJIT()

	rows, err := QueryReadWithoutJIT(ctx, db, settings)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("ranked query returned no settings: %v", rows.Err())
	}
	if err := rows.Scan(&jit, &readOnly); err != nil || jit != "off" || readOnly != "on" {
		t.Fatalf("ranked query jit = %q, read only = %q, error = %v", jit, readOnly, err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	assertSessionJIT()

	var unused int
	if err := ScanReadWithoutJIT(ctx, db, `SELECT 1 / 0`, nil, &unused); err == nil {
		t.Fatal("expected failing ranked aggregate")
	}
	assertSessionJIT()
}
