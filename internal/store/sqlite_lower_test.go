package store

import (
	"database/sql"
	"strings"
	"testing"
)

func TestSQLiteUnicodeLowerAndFoldHelpers(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite-cached", memoryDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Built-in lower() stays SQLite's C ASCII-only folder so existing LOWER()
	// expression indexes need no REINDEX and ASCII queries pay zero Go cost.
	var asciiLower, uniLower string
	if err := db.QueryRowContext(ctx, `SELECT lower('Éclair'), unicode_lower('Éclair')`).Scan(&asciiLower, &uniLower); err != nil {
		t.Fatal(err)
	}
	if asciiLower != "Éclair" {
		t.Fatalf("built-in lower('Éclair') = %q, want untouched SQLite C lower ('Éclair')", asciiLower)
	}
	if uniLower != "éclair" {
		t.Fatalf("unicode_lower('Éclair') = %q, want 'éclair'", uniLower)
	}
	var nullFold sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT unicode_lower(NULL)`).Scan(&nullFold); err != nil || nullFold.Valid {
		t.Fatalf("unicode_lower(NULL) = (%v, %v), want NULL", nullFold, err)
	}

	if got := FoldColumnValue("Matrix"); got != nil {
		t.Fatalf("FoldColumnValue(ASCII) = %v, want nil", got)
	}
	if got := FoldColumnValue(""); got != nil {
		t.Fatalf("FoldColumnValue(empty) = %v, want nil", got)
	}
	if got := FoldColumnValue("Éclair"); got != "éclair" {
		t.Fatalf("FoldColumnValue(Unicode) = %v, want 'éclair'", got)
	}

	// Verify Fold* helpers stay plain LOWER() for Postgres and ASCII SQLite,
	// and use GLOB + unicode_lower for non-ASCII SQLite.
	if got := FoldEqSQL(Postgres, "title", "éclair"); got != "LOWER(title)=?" {
		t.Fatalf("Postgres FoldEqSQL = %q", got)
	}
	if got := FoldEqSQL(SQLite, "title", "matrix"); got != "LOWER(title)=?" {
		t.Fatalf("SQLite ASCII FoldEqSQL = %q", got)
	}
	if got := FoldEqSQL(SQLite, "title", "éclair"); !strings.Contains(got, "GLOB") || !strings.Contains(got, "unicode_lower(title)=?") {
		t.Fatalf("SQLite Unicode FoldEqSQL = %q", got)
	}
	if got := FoldLikeSQL(Postgres, "title", "%éclair%"); got != `LOWER(title) LIKE ? ESCAPE '\'` {
		t.Fatalf("Postgres FoldLikeSQL = %q", got)
	}
	if got := FoldLikeSQL(SQLite, "title", "%matrix%"); got != `LOWER(title) LIKE ? ESCAPE '\'` {
		t.Fatalf("SQLite ASCII FoldLikeSQL = %q", got)
	}
	if got := FoldLikeSQL(SQLite, "title", "%éclair%"); !strings.Contains(got, "GLOB") || !strings.Contains(got, "unicode_lower(title) LIKE ?") {
		t.Fatalf("SQLite Unicode FoldLikeSQL = %q", got)
	}
	if got, args := FoldInSQL(Postgres, "genre", []string{"drama", "comédie"}); got != "LOWER(genre) IN (?,?)" || len(args) != 2 {
		t.Fatalf("Postgres FoldInSQL = (%q, %v)", got, args)
	}
	if got, args := FoldInSQL(SQLite, "genre", []string{"drama", "action"}); got != "LOWER(genre) IN (?,?)" || len(args) != 2 {
		t.Fatalf("SQLite ASCII FoldInSQL = (%q, %v)", got, args)
	}
	if got, args := FoldInSQL(SQLite, "genre", []string{"comédie"}); !strings.Contains(got, "unicode_lower(genre)=?") || len(args) != 1 || args[0] != "comédie" {
		t.Fatalf("SQLite single Unicode FoldInSQL = (%q, %v)", got, args)
	}
	if got, args := FoldInSQL(SQLite, "genre", []string{"comédie", "drama"}); !strings.Contains(got, "LOWER(genre) IN (?)") || !strings.Contains(got, "unicode_lower(genre)=?") || len(args) != 2 || args[0] != "drama" || args[1] != "comédie" {
		t.Fatalf("SQLite mixed FoldInSQL = (%q, %v)", got, args)
	}

	// Verify FoldShadow* helpers emit plain LOWER() on Postgres and ASCII SQLite,
	// and use plain partial shadow indexes (no custom functions in DDL) on Unicode SQLite.
	if got, args := FoldShadowEqSQL(Postgres, "name", "name_fold", "éclair"); got != "LOWER(name)=?" || len(args) != 1 {
		t.Fatalf("Postgres FoldShadowEqSQL = (%q, %v)", got, args)
	}
	if got, args := FoldShadowEqSQL(SQLite, "name", "name_fold", "matrix"); got != "LOWER(name)=?" || len(args) != 1 {
		t.Fatalf("SQLite ASCII FoldShadowEqSQL = (%q, %v)", got, args)
	}
	if got, args := FoldShadowLikeSQL(SQLite, "name", "name_fold", "%matrix%"); got != `LOWER(name) LIKE ? ESCAPE '\'` || len(args) != 1 {
		t.Fatalf("SQLite ASCII FoldShadowLikeSQL = (%q, %v)", got, args)
	}
	if got, args := FoldShadowInSQL(Postgres, "genre", "genre_fold", []string{"drama", "comédie"}); got != "LOWER(genre) IN (?,?)" || len(args) != 2 {
		t.Fatalf("Postgres FoldShadowInSQL = (%q, %v)", got, args)
	}

	if _, err := db.ExecContext(ctx, `
		CREATE TABLE fold_test(id INTEGER PRIMARY KEY, name TEXT NOT NULL, name_fold TEXT);
		CREATE INDEX fold_test_lower ON fold_test(LOWER(name));
		CREATE INDEX fold_test_fold ON fold_test(name_fold) WHERE name_fold IS NOT NULL;
		CREATE INDEX fold_test_unfolded ON fold_test(name_fold, id) WHERE name_fold IS NULL AND name GLOB '`+SQLiteNonASCIIGlob+`';
	`); err != nil {
		t.Fatal(err)
	}
	// Seed enough rows for ANALYZE so SQLite chooses MULTI-INDEX OR over a scan.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 200; i++ {
		if _, err := tx.ExecContext(ctx, `INSERT INTO fold_test(id, name, name_fold) VALUES(?, ?, NULL)`, i, "Plain Title"); err != nil {
			t.Fatal(err)
		}
	}
	for i, row := range []struct {
		name string
		fold any
	}{
		{"Matrix", FoldColumnValue("Matrix")},
		{"Éclair", FoldColumnValue("Éclair")},
		{"L'Équipe", FoldColumnValue("L'Équipe")},
		{"Война", nil}, // intentionally unfolded (simulates pre-backfill / rollback write)
		{"Éditions Lumière", FoldColumnValue("Éditions Lumière")},
	} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO fold_test(id, name, name_fold) VALUES(?, ?, ?)`, 1000+i, row.name, row.fold); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}

	pred, predArgs := FoldShadowEqSQL(SQLite, "name", "name_fold", "éclair")
	planRows, err := db.QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT name FROM fold_test WHERE `+pred, predArgs...)
	if err != nil {
		t.Fatal(err)
	}
	var plans []string
	for planRows.Next() {
		var detail string
		if err := planRows.Scan(new(int), new(int), new(int), &detail); err != nil {
			t.Fatal(err)
		}
		plans = append(plans, detail)
	}
	planRows.Close()
	joinedPlan := strings.Join(plans, "\n")
	if !strings.Contains(joinedPlan, "fold_test_fold") || !strings.Contains(joinedPlan, "fold_test_unfolded") {
		t.Fatalf("Unicode shadow query plan =\n%s\nwant fold_test_fold + fold_test_unfolded", joinedPlan)
	}

	var got string
	if err := db.QueryRowContext(ctx, `SELECT name FROM fold_test WHERE `+pred, predArgs...).Scan(&got); err != nil || got != "Éclair" {
		t.Fatalf("Unicode folded query = (%q, %v), want Éclair", got, err)
	}
	// Unfolded non-ASCII row must also match before backfill.
	unfoldPred, unfoldArgs := FoldShadowEqSQL(SQLite, "name", "name_fold", "война")
	if err := db.QueryRowContext(ctx, `SELECT name FROM fold_test WHERE `+unfoldPred, unfoldArgs...).Scan(&got); err != nil || got != "Война" {
		t.Fatalf("Unicode unfolded query = (%q, %v), want Война", got, err)
	}
	// Three-valued NOT(...) must keep ASCII rows (where name_fold IS NULL).
	var notCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM fold_test WHERE id>=1000 AND NOT (`+pred+`)`, predArgs...).Scan(&notCount); err != nil || notCount != 4 {
		t.Fatalf("NOT(FoldShadowEqSQL) count = (%d, %v), want 4 (Matrix, L'Équipe, Война, Éditions Lumière)", notCount, err)
	}

	likePred, likeArgs := FoldShadowLikeSQL(SQLite, "name", "name_fold", "%éditions%")
	if err := db.QueryRowContext(ctx, `SELECT name FROM fold_test WHERE `+likePred, likeArgs...).Scan(&got); err != nil || got != "Éditions Lumière" {
		t.Fatalf("Unicode shadow LIKE = (%q, %v), want Éditions Lumière", got, err)
	}

	inPred, inArgs := FoldShadowInSQL(SQLite, "name", "name_fold", []string{"matrix", "война", "éclair"})
	rows, err := db.QueryContext(ctx, `SELECT name FROM fold_test WHERE `+inPred+` ORDER BY name`, inArgs...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	if len(names) != 3 || names[0] != "Matrix" || names[1] != "Éclair" || names[2] != "Война" {
		t.Fatalf("mixed FoldShadowInSQL rows = %v, want [Matrix Éclair Война]", names)
	}
}
