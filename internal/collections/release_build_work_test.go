package collections

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A rebuild recomputed a collection's release projection for every member
// row it stored, and each recompute read all of the collection's members:
// a 2,160-title collection held the SQLite writer for 39.7 s. The
// collection is now recomputed once per write, so a rebuild's work grows
// with its members: twice the members, twice the work.
// Work is what the database read (SQLite pages, PostgreSQL rows), never
// time.
func TestCollectionRebuildReleaseWorkGrowsWithMembers(t *testing.T) {
	ctx := t.Context()
	var db *sql.DB
	var work func() int64
	if os.Getenv(store.TestPostgresEnv) != "" {
		db = store.OpenTest(t)
		// One session, so its own counters hold the whole rebuild and the
		// fold after it.
		db.SetMaxOpenConns(1)
		db.SetConnMaxIdleTime(0)
		var version int
		if err := db.QueryRowContext(ctx, `SHOW server_version_num`).Scan(&version); err != nil {
			t.Fatal(err)
		}
		flush := func() {
			t.Helper()
			if _, err := db.ExecContext(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
				t.Fatal(err)
			}
		}
		if version < 150000 {
			flush = postgres14ReleaseWorkFlush(t, db)
		} else if _, err := db.ExecContext(ctx, `SET stats_fetch_consistency = none`); err != nil {
			t.Fatal(err)
		}
		work = func() int64 {
			t.Helper()
			flush()
			// Rows scanned and index entries read. Not heap fetches: an
			// index-only scan fetches none once vacuum has marked the
			// pages all-visible, so they follow autovacuum's timing.
			var rows int64
			if err := db.QueryRowContext(ctx, `SELECT
				(SELECT COALESCE(SUM(seq_tup_read),0) FROM pg_stat_user_tables WHERE schemaname=current_schema())+
				(SELECT COALESCE(SUM(idx_tup_read),0) FROM pg_stat_user_indexes WHERE schemaname=current_schema())`).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			return rows
		}
	} else {
		path := filepath.Join(t.TempDir(), "ether.db")
		stop := store.AccountSQLiteWork(path)
		t.Cleanup(stop)
		var err error
		if db, err = store.OpenPath(ctx, path); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		work = func() int64 {
			var pages int64
			for _, cost := range store.SQLiteWork(path) {
				pages += cost.Pages
			}
			return pages
		}
	}
	cat, err := catalog.New(db, nil, config.Catalog{}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	s, err := New(db, cat, slog.Default(), WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	const small, middle, large, catalogue = 100, 1000, 2000, 5 * 2000
	// Titles 1..2*large take part; a rebuild moves every position to
	// another title. As in a real library, the catalogue is many times the
	// largest collection: with one only twice its size, PostgreSQL may
	// rightly read every title in index order and probe its members
	// instead, a plan that follows the catalogue, not the collection.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO catalog_titles(key,type,title,released_ts,browsable) VALUES(?,'movie',?,?,1)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := range int64(catalogue) {
		if _, err := stmt.ExecContext(ctx, int64(core.MovieKey(i+1)), fmt.Sprintf("Title %d", i+1), 1_000_000+i); err != nil {
			t.Fatal(err)
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	rebuild := func(n int) int64 {
		t.Helper()
		sp := core.CollectionSpec{Name: fmt.Sprintf("Picks %d", n), MediaType: MediaMovie, Refresh: RefreshDaily,
			Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{core.MovieKey(1).String()}}}}
		row, err := s.insertRow(ctx, sp, 0)
		if err != nil {
			t.Fatal(err)
		}
		// Ranked, not in key order: each member is a lookup of its own.
		keys := func(first int) []core.RatingKey {
			out := make([]core.RatingKey, n)
			for i := range out {
				out[i] = core.MovieKey(int64(first + i*7919%n))
			}
			return out
		}
		if _, err := s.saveBuild(ctx, row.id, row.rawSpec, row.rawSpec, keys(1), nil, n, nil, "first", now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		// A plain directory collection: its projection reads the members.
		if _, err := db.ExecContext(ctx, `UPDATE collections_specs SET browse_mode=1 WHERE id=?`, row.id); err != nil {
			t.Fatal(err)
		}
		if err := cat.FoldCommittedCounters(ctx); err != nil {
			t.Fatal(err)
		}
		before := work()
		if _, err := s.saveBuild(ctx, row.id, row.rawSpec, row.rawSpec, keys(n+1), nil, n, nil, "second", now); err != nil {
			t.Fatal(err)
		}
		if err := cat.FoldCommittedCounters(ctx); err != nil {
			t.Fatal(err)
		}
		spent := work() - before
		// The projection holds the new members' first release.
		var projected, source sql.NullInt64
		if err := db.QueryRowContext(ctx, `SELECT (SELECT release_at FROM collections_release_projection WHERE id=?),
			(SELECT release_at FROM collections_release_source WHERE id=?)`, row.id, row.id).Scan(&projected, &source); err != nil {
			t.Fatal(err)
		}
		if !projected.Valid || projected != source || projected.Int64 != 1_000_000+int64(n) {
			t.Fatalf("%d members: projection holds %v, source %v, want %d", n, projected, source, 1_000_000+n)
		}
		// The same rebuild maintains the library scopes. A missing scope
		// refresh would save work but leave the previous members visible.
		var movie, show, aired sql.NullInt64
		if err := db.QueryRowContext(ctx, `SELECT movie_at,show_at,aired_show_at
			FROM collections_scope_projection WHERE id=?`, row.id).Scan(&movie, &show, &aired); err != nil {
			t.Fatal(err)
		}
		if movie != projected || show.Valid || aired.Valid {
			t.Fatalf("%d members: scope movie=%v show=%v aired=%v, want only movie=%v", n, movie, show, aired, projected)
		}
		return spent
	}
	smallWork, middleWork, largeWork := rebuild(small), rebuild(middle), rebuild(large)
	t.Logf("rebuild work: %d members %d, %d members %d, %d members %d", small, smallWork, middle, middleWork, large, largeWork)
	if smallWork <= 0 {
		t.Fatal("no work was counted")
	}
	// Each member costs a few index descents. From 100 to 2,000 members the
	// member indexes gain a level, which doubles the pages a descent reads
	// on SQLite: compare per member only where the depth no longer moves.
	// A refresh per member multiplied by the collection instead (×20 from
	// 100 to 2,000, ×2 from 1,000 to 2,000).
	if largeWork > 4*int64(large/small)*smallWork || 10*largeWork > 22*middleWork {
		t.Fatalf("rebuild work grows faster than its members: %d members %d, %d members %d, %d members %d",
			small, smallWork, middle, middleWork, large, largeWork)
	}
}

func postgres14ReleaseWorkFlush(t *testing.T, db *sql.DB) func() {
	t.Helper()
	// Read the marker through its statistics so sampling adds no table scans.
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE release_work_stats_marker (marker integer)`); err != nil {
		t.Fatal(err)
	}
	var inserted int64
	return func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()

		// PostgreSQL 14 sends counters to an asynchronous collector at idle
		// boundaries. Seeing the second insert confirms a later report has
		// arrived even if the first insert shared a report with the rebuild
		// and that report spanned several collector messages.
		for range 2 {
			if _, err := db.ExecContext(ctx, `INSERT INTO release_work_stats_marker DEFAULT VALUES`); err != nil {
				t.Fatal(err)
			}
			inserted++
			for {
				var reported int64
				if err := db.QueryRowContext(ctx, `SELECT pg_stat_get_tuples_inserted('release_work_stats_marker'::regclass)`).Scan(&reported); err != nil {
					t.Fatal(err)
				}
				if reported >= inserted {
					break
				}
				select {
				case <-ticker.C:
				case <-ctx.Done():
					t.Fatalf("waiting for PostgreSQL 14 statistics: marker %d, reported %d: %v", inserted, reported, ctx.Err())
				}
			}
		}
	}
}

func TestMemberPlanDeletesOnlySelectedSparsePositions(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s := &Service{db: db}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	// Adjacent positions near the upper bound must round-trip as integers.
	var seed, remove memberPlan
	for i := 0; i < 2*memberWriteChunk+3; i++ {
		pos := memberPosMax - 1000 + int64(i)
		seed.upserts = append(seed.upserts, memberRow{pos: pos, key: core.MovieKey(int64(i + 1)), shared: true})
		if i%2 == 0 {
			remove.deletes = append(remove.deletes, pos)
		}
	}
	for _, id := range []int64{71, 72} {
		if err := s.applyMemberPlan(ctx, tx, id, &seed); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.applyMemberPlan(ctx, tx, 71, &remove); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{71, 72} {
		got, err := readMemberRows(ctx, tx, id)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for i, want := range seed.upserts {
			if id == 71 && i%2 == 0 {
				continue
			}
			if n >= len(got) || got[n] != want {
				t.Fatalf("collection %d missing expected row %d at position %d", id, n, want.pos)
			}
			n++
		}
		if len(got) != n {
			t.Fatalf("collection %d has %d rows, want %d", id, len(got), n)
		}
	}
}
