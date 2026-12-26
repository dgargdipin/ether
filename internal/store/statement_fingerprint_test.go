package store

import "testing"

func TestFingerprintStatementCollapsesScalarINLists(t *testing.T) {
	const want = "select title2 from items where id in (?) and score >= ?"
	for _, tc := range []struct {
		dialect Dialect
		query   string
	}{
		{SQLite, "SELECT title2 FROM items WHERE id IN (?1, ?2, ?) AND score>=12.5e-2"},
		{SQLite, "SELECT title2 FROM items WHERE id IN (-1, +2, 0x12) AND score >= .5"},
		{Postgres, "/* ignored */ SELECT title2 FROM items WHERE id IN ($1,$2) AND score >= $3"},
		{Postgres, "SELECT title2 FROM items WHERE id IN (E'secret', $tag$other secret$tag$) AND score >= NULL"},
	} {
		if got, write := FingerprintStatement(tc.query, tc.dialect); got != want || write {
			t.Errorf("FingerprintStatement(%q) = %q, %v; want %q, false", tc.query, got, write, want)
		}
	}
}

func TestFingerprintStatementPreservesSQLShapeAndClassifiesWrites(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  string
		write bool
	}{
		{`SELECT "IN (1, 2)" FROM items WHERE id IN (SELECT id FROM other)`, `select "IN (1, 2)" from items where id in (select id from other)`, false},
		{"SELECT id IN ($1, lower($2)) FROM items", "select id in (?, lower (?)) from items", false},
		{"WITH changed AS (UPDATE items SET title = 'private' RETURNING id) SELECT id FROM changed", "with changed as (update items set title = ? returning id) select id from changed", true},
		{"BEGIN READ ONLY", "begin read only", false},
		{"BEGIN", "begin", true},
	} {
		if got, write := FingerprintStatement(tc.query, Postgres); got != tc.want || write != tc.write {
			t.Errorf("FingerprintStatement(%q) = %q, %v; want %q, %v", tc.query, got, write, tc.want, tc.write)
		}
	}
}
