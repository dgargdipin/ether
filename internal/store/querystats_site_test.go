package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// A statement two code paths share is counted, with its arguments, where
// each path issued it, even when its rows are closed somewhere else.
func TestQueryStatsAttributesSharedStatementToEachSite(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "sites.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store.CaptureCallSites(true)
	store.CaptureStatementArgs(true)
	defer store.CaptureCallSites(false)
	defer store.CaptureStatementArgs(false)
	reqCtx, stats := store.WithQueryStats(ctx)
	read := func(n int) *sql.Rows {
		rows, err := db.QueryContext(reqCtx, `SELECT ?`, n)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	drain := func(rows *sql.Rows) {
		for rows.Next() {
		}
		rows.Close()
	}
	drain(read(1)) // the first site
	for i := range 2 {
		rows, err := db.QueryContext(reqCtx, `SELECT ?`, 2+i) // the second site
		if err != nil {
			t.Fatal(err)
		}
		drain(rows)
	}
	sites := map[int64]store.StatementStat{}
	for _, st := range stats.Statements() {
		sites[st.Count] = st
	}
	first, second := sites[1], sites[2]
	if len(sites) != 2 || first.Site == "" || second.Site == "" || first.Site == second.Site {
		t.Fatalf("statements were not attributed per call site: %+v", stats.Statements())
	}
	if !strings.Contains(first.Site, "querystats_site_test.go") || len(first.Args) != 1 || len(second.Args) != 2 {
		t.Fatalf("wrong site or arguments: first %+v, second %+v", first, second)
	}
}
