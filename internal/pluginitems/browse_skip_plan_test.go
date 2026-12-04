package pluginitems

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const skipPlanLibrary core.LibraryID = 91

const skipPlanItems = 30_000

// skipPlanFixture loads skipPlanItems works whose "tags" facet is dense
// (80% carry "dense"), mid (20% carry "mid") or sparse (1% carry "sparse"),
// titled so the default sort is the insertion order.
func skipPlanFixture(t *testing.T) *Service {
	t.Helper()
	ctx := context.Background()
	s, db := openTestService(t, Options{})
	const pluginID, kindKey = "test.works", "works"
	if _, err := s.UpsertKind(ctx, pluginID, skipPlanLibrary, largeFacetTestDecl(), false); err != nil {
		t.Fatal(err)
	}
	// Seed the browse rows and tallies in bulk. This test exercises read
	// plans, so adaptive write chunks and background maintenance during
	// ingestion should not determine whether the fixture can be built.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
WITH RECURSIVE numbers(n) AS (
	SELECT 0 UNION ALL SELECT n+1 FROM numbers WHERE n+1 < ?
), names AS (
	SELECT n, substr('000000' || CAST(n AS TEXT), length(CAST(n AS TEXT))+1) AS suffix FROM numbers
)
INSERT INTO plugin_items (item_ref, seq, plugin_id, kind_key, library_id, external_id,
	level, title, sort_title, playable, added_at, updated_at, seen_at)
SELECT ? || suffix, n+1, ?, ?, ?, 'w' || suffix, 'work',
	'Work ' || suffix, 'work ' || suffix, 1, 0, 0, 0 FROM names`,
		skipPlanItems, string(core.NewItemRef(pluginID, kindKey, "w")), pluginID, kindKey, int64(skipPlanLibrary)); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO plugin_item_fields (item_ref, field, v_text, v_fold)
SELECT item_ref, 'tags', tag, tag
FROM plugin_items
CROSS JOIN (SELECT 'all' AS tag UNION ALL SELECT 'dense' UNION ALL SELECT 'mid' UNION ALL SELECT 'sparse') tags
WHERE tag = 'all' OR (tag = 'dense' AND (seq-1)%10 < 8)
	OR (tag = 'mid' AND (seq-1)%5 = 1) OR (tag = 'sparse' AND (seq-1)%100 = 7)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO plugin_item_tally (library_id, level, n)
SELECT library_id, level, COUNT(*) FROM plugin_items
GROUP BY library_id, level`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO plugin_item_field_tally (library_id, level, field, v_text, v_lower, v_fold, cnt, rep_ref)
SELECT i.library_id, levels.level, f.field, f.v_text, f.v_text, f.v_fold, COUNT(*), MIN(f.item_ref)
FROM plugin_item_fields f JOIN plugin_items i ON i.item_ref = f.item_ref
CROSS JOIN (SELECT 'work' AS level UNION ALL SELECT '') levels
GROUP BY i.library_id, levels.level, f.field, f.v_text, f.v_fold`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if store.DialectOf(db) == store.Postgres {
		// Index-only costing depends on the visibility map. Model a
		// maintained catalogue without racing autovacuum on fresh rows.
		if _, err := db.ExecContext(ctx, "VACUUM ANALYZE plugin_items"); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// SkipBrowse plans with Browse's limit cap, not with the n rows it skips:
// with n=5000 the sort-index plan is never chosen for a library under about
// 40,000 items, however dense the facet. Timings are logged for the plan
// limits n, MaxBrowseLimit and a page of 20; the plan choice is asserted.
func TestSkipBrowsePlanLimit(t *testing.T) {
	ctx := context.Background()
	s := skipPlanFixture(t)
	dialect := store.DialectOf(s.db)
	t.Run("cold title jump uses the ordered key index", func(t *testing.T) {
		query := browseBoundarySQL("sort_title", false, "i.library_id = ? AND i.level = ?")
		if !strings.Contains(query, "LIMIT 2 OFFSET ?") {
			t.Fatalf("boundary query must return at most two keys: %s", query)
		}
		args := []any{int64(skipPlanLibrary), "work", 21599}
		if dialect == store.SQLite {
			plan := explainSQLitePlan(t, ctx, s.db, query, args...)
			t.Log(plan)
			if !strings.Contains(plan, "COVERING INDEX plugin_items_level_sort") || strings.Contains(plan, "TEMP B-TREE") {
				t.Fatalf("expected a covering, ordered index walk: %s", plan)
			}
			return
		}
		explainRows, err := s.db.QueryContext(ctx, "EXPLAIN (ANALYZE, COSTS OFF) "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer explainRows.Close()
		var plan strings.Builder
		for explainRows.Next() {
			var line string
			if err := explainRows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&plan, line)
		}
		if err := explainRows.Err(); err != nil {
			t.Fatal(err)
		}
		t.Log(plan.String())
		if !strings.Contains(plan.String(), "Index Only Scan using plugin_items_level_sort") || strings.Contains(plan.String(), "Sort") {
			t.Fatalf("expected a covering, ordered index walk: %s", plan.String())
		}
	})
	const n, browseMax, pageLimit = 5000, MaxBrowseLimit, 20

	cases := []struct {
		facet              string
		skip               int  // rows to skip in one chain of steps
		wantSortIndexAtMax bool // the plan for limit MaxBrowseLimit (what SkipBrowse uses) drives from the sort index
		wantSortIndexAtN   bool // the plan for limit n does
	}{
		{facet: "dense", skip: 20_000, wantSortIndexAtMax: true},
		{facet: "mid", skip: 5_000},
		{facet: "sparse", skip: 200},
	}
	for _, c := range cases {
		t.Run(c.facet, func(t *testing.T) {
			q := BrowseQuery{LibraryID: skipPlanLibrary, Level: "work", Facets: map[string][]string{"tags": {c.facet}}, Limit: pageLimit}
			col, kind, desc, defaultDesc := parseBrowseSort(q)
			tally, err := s.browseTallyProbe(ctx, q, "", "work")
			if err != nil {
				t.Fatal(err)
			}
			atMax := shouldDriveFacetFromSortIndex(tally, col, kind, desc, defaultDesc, "work", nil, false, browseMax)
			atN := shouldDriveFacetFromSortIndex(tally, col, kind, desc, defaultDesc, "work", nil, false, n)
			if atMax != c.wantSortIndexAtMax || atN != c.wantSortIndexAtN {
				t.Fatalf("%s (%d of %d match): sort-index plan at limit %d = %v (want %v), at n=%d = %v (want %v)",
					c.facet, tally.total, tally.libTotal, browseMax, atMax, c.wantSortIndexAtMax, n, atN, c.wantSortIndexAtN)
			}
			if got := skipPlanLimit(n); got != browseMax {
				t.Fatalf("SkipBrowse plan limit for n=%d is %d, want %d", n, got, browseMax)
			}
			if got := skipPlanLimit(30); got != 30 {
				t.Fatalf("SkipBrowse plan limit for n=30 is %d, want 30", got)
			}

			// The chain of steps the Service takes to reach the offset, with
			// each plan limit: same cursor, and the time each takes.
			chain := func(planLimit int) (string, time.Duration) {
				var best time.Duration
				var cursor string
				for rep := 0; rep < 3; rep++ {
					start := time.Now()
					cursor = ""
					for done := 0; done < c.skip; {
						step := min(c.skip-done, n)
						sq := q
						sq.Cursor = cursor
						next, skipped, ok, err := s.skipBrowse(ctx, sq, step, planLimit)
						if err != nil || !ok || skipped != step {
							t.Fatalf("skipBrowse(%d, plan %d) = %q %d %v %v", step, planLimit, next, skipped, ok, err)
						}
						cursor, done = next, done+skipped
					}
					if d := time.Since(start); rep == 0 || d < best {
						best = d
					}
				}
				return cursor, best
			}
			curN, tN := chain(n)
			curMax, tMax := chain(browseMax)
			curPage, tPage := chain(pageLimit)
			if curN != curMax || curN != curPage {
				t.Fatalf("cursor differs between plans: n=%q max=%q page=%q", curN, curMax, curPage)
			}
			t.Logf("%s on %s: %d of %d match; skip to %d: plan limit n=%d %v, %d %v, %d %v",
				c.facet, dialect, tally.total, tally.libTotal, c.skip,
				n, tN.Round(time.Millisecond), browseMax, tMax.Round(time.Millisecond), pageLimit, tPage.Round(time.Millisecond))
		})
	}
}
