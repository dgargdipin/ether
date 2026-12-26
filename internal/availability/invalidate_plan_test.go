package availability

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// Invalidate and the console evidence lookup must find releases by id and by
// checked_id through indexes, not by scanning availability_releases.
func TestReleaseLookupsByCheckedIDUseIndexes(t *testing.T) {
	x := setup(t)
	idIndex := "sqlite_autoindex_availability_releases_1"
	if store.DialectOf(x.s.db) == store.Postgres {
		idIndex = "availability_releases_pkey"
		// Give the planner selective lookups on a table large enough for an
		// index scan to cost less than reading all rows.
		if _, err := x.s.db.ExecContext(t.Context(), `INSERT INTO availability_releases
(id,rating_key,source_id,generation,payload,title,name,protocol,first_seen,last_seen,checked_id)
SELECT 'id-' || n, n, 'source', 'generation', '{}', '', '', '', 0, 0, 'checked-' || n
FROM generate_series(1,10000) AS n`); err != nil {
			t.Fatal(err)
		}
		if _, err := x.s.db.ExecContext(t.Context(), `ANALYZE availability_releases`); err != nil {
			t.Fatal(err)
		}
	}
	const checkedIndex = "availability_releases_checked_id"
	for _, tc := range []struct {
		name, query string
		args        []any
		indexes     []string
	}{
		{"invalidate-id", invalidateReleaseSQL + `id=?`, []any{"id-1"}, []string{idIndex}},
		{"invalidate-checked", invalidateReleaseSQL + `checked_id=? AND id<>?`, []any{"checked-1", "checked-1"}, []string{checkedIndex}},
		{"console-evidence", `SELECT id FROM availability_releases WHERE id=? UNION SELECT id FROM availability_releases WHERE checked_id=?`, []any{"id-1", "checked-1"}, []string{idIndex, checkedIndex}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := queryPlanText(t, x, tc.query, tc.args...)
			for _, index := range tc.indexes {
				if !strings.Contains(plan, index) {
					t.Errorf("expected %s in plan:\n%s", index, plan)
				}
			}
			if strings.Contains(plan, "SCAN availability_releases") || strings.Contains(plan, "Seq Scan on availability_releases") {
				t.Errorf("plan scans availability_releases:\n%s", plan)
			}
		})
	}
}
