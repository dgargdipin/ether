package pluginitems

import (
	"os"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresUnlistedStatusSeeksSparseIndex(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("requires PostgreSQL")
	}
	s, db := openTestService(t, Options{})
	ctx := t.Context()
	const listed = 25_000
	const library = 10
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// The requested library dominates the table. A hidden item in a later
	// library must never make the requested library appear to have one.
	exec(`INSERT INTO plugin_items (
		item_ref, seq, plugin_id, kind_key, library_id, external_id, level,
		title, sort_title, added_at, updated_at, seen_at, item_flags
	)
	SELECT 'pk:test:clip:' || n, n, 'test', 'clip',
		CASE WHEN n <= $1 THEN $2::bigint ELSE $2 + 1 END, n::text, 'clip',
		n::text, n::text, 0, 0, 0, CASE WHEN n <= $1 THEN 0 ELSE $3 END
	FROM generate_series(1, $1::integer + 1) n`, listed, library, itemFlagHidden)
	exec(`ANALYZE plugin_items`)

	store.CaptureStatementArgs(true)
	t.Cleanup(func() { store.CaptureStatementArgs(false) })
	check := func(wantFound bool) {
		t.Helper()
		ctx, stats := store.WithQueryStats(ctx)
		found, pending, err := s.UnlistedStatus(ctx, library)
		if err != nil || found != wantFound || pending {
			t.Fatalf("unlisted=%t pending=%t err=%v, want unlisted=%t and ready", found, pending, err, wantFound)
		}
		for _, stmt := range stats.Statements() {
			if !strings.Contains(stmt.SQL, "FROM plugin_items") {
				continue
			}
			if len(stmt.Args) != 1 {
				t.Fatalf("expected one visibility probe, got %+v", stmt)
			}
			rows, err := db.QueryContext(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+stmt.SQL, stmt.Args[0]...)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var lines []string
			for rows.Next() {
				var line string
				if err := rows.Scan(&line); err != nil {
					t.Fatal(err)
				}
				lines = append(lines, line)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			plan := strings.Join(lines, "\n")
			t.Logf("unlisted=%t\n%s", wantFound, plan)
			if !strings.Contains(plan, "using "+hiddenLibraryIndex) || strings.Contains(plan, "Seq Scan") {
				t.Fatalf("expected a sparse visibility index seek, got\n%s", plan)
			}
			return
		}
		t.Fatal("no visibility probe recorded")
	}
	check(false)
	exec(`UPDATE plugin_items SET item_flags=item_flags | ? WHERE seq=?`, itemFlagHidden, listed)
	check(true)

	exec(`DROP INDEX plugin_items_hidden_library`)
	exec(`DELETE FROM schema_migrations WHERE component='pluginitems' AND version=?`, hiddenIndexVersion)
	// Reopen the receipt in a new catalogue snapshot. Successful receipts
	// are otherwise memoized for the lifetime of the database handle.
	readCtx, done, err := s.beginCatalogueRead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	readCtx, stats := store.WithQueryStats(readCtx)
	if found, pending, err := s.UnlistedStatus(readCtx, library); err != nil || found || !pending {
		t.Fatalf("unlisted=%t pending=%t err=%v, want pending", found, pending, err)
	}
	for _, stmt := range stats.Statements() {
		if strings.Contains(stmt.SQL, "FROM plugin_items") {
			t.Fatalf("pending check searched the catalogue: %s", stmt.SQL)
		}
	}
}
