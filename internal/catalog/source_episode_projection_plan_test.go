package catalog

import (
	"context"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// The projection runs once per title on some paths (a play queue for a long
// show asks for every episode), so it must reach catalog_titles by key and
// never walk the episodes.
func TestEpisodeProjectionQueryPlanSeeksByKey(t *testing.T) {
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("SQLite query plan")
	}
	rows, err := c.db.QueryContext(ctx, `EXPLAIN QUERY PLAN `+episodeProjectionQuery("VALUES (CAST(? AS BIGINT),CAST(? AS TEXT),CAST(? AS TEXT))"),
		int64(4000000010010001), "tvdb", "absolute")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(details, "\n")
	for _, d := range details {
		if d == "SCAN e" || strings.HasPrefix(d, "SCAN e ") ||
			d == "SCAN s" || strings.HasPrefix(d, "SCAN s ") ||
			(strings.HasPrefix(d, "SEARCH e ") && strings.Contains(d, "(type=?)")) {
			t.Errorf("projection walks a catalogue table instead of seeking by key: %s\n%s", d, plan)
		}
	}
	if !strings.Contains(plan, "SEARCH e USING INTEGER PRIMARY KEY") {
		t.Errorf("projection does not reach catalog_titles by key:\n%s", plan)
	}
}
