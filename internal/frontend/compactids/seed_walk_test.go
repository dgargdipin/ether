package compactids

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// The walk over an indexed column yields each of its values once, in order,
// from the one after the cursor.
func TestDistinctNamesWalk(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE seed_walk(key BIGINT, name TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO seed_walk(key,name) VALUES (1,'b'),(2,'b'),(3,'a'),(4,''),(5,'d'),(6,'c'),(7,'c')`); err != nil {
		t.Fatal(err)
	}
	walk := func(after string, limit int) string {
		rows, err := db.QueryContext(ctx, "SELECT r.name FROM "+SeedSource{Table: "seed_walk", Distinct: "name"}.distinctNames()+" r ORDER BY r.name", after, limit)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			out = append(out, name)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(out, ",")
	}
	for _, tc := range []struct {
		after string
		limit int
		want  string
	}{{"", 10, "a,b,c,d"}, {"", 2, "a,b"}, {"b", 10, "c,d"}, {"d", 10, ""}} {
		if got := walk(tc.after, tc.limit); got != tc.want {
			t.Errorf("after %q, at most %d: %q, want %q", tc.after, tc.limit, got, tc.want)
		}
	}
}
