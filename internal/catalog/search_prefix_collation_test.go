package catalog

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// A prefix finds every name that starts with it in a database whose language
// sorts otherwise: Czech has "ch" after "h".
func TestScopedNamePrefixInACzechDatabase(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("SQLite compares bytes")
	}
	var known bool
	if err := c.db.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_collation WHERE collname='cs-CZ-x-icu')`).Scan(&known); err != nil || !known {
		t.Skipf("no Czech collation: %v", err)
	}
	for needle, want := range map[string]int{"c": 3, "ch": 2, "h": 1} {
		where, args := scopedNamePrefix(store.Postgres, `lower(n.name COLLATE "cs-CZ-x-icu")`, needle)
		var got int
		if err := c.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM (VALUES ('Chata'),('Chobotnice'),('Cesta'),('Hrad')) AS n(name) WHERE `+where, args...).Scan(&got); err != nil || got != want {
			t.Errorf("%q finds %d names, want %d (%v)", needle, got, want, err)
		}
	}
}
