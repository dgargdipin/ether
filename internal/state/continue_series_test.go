package state

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"testing"
	"time"
)

func TestContinueSeriesHistoryKeepsOldShowsAfterBinges(t *testing.T) {
	s, now := newTestState(t)
	ctx := context.Background()
	old := core.EpisodeKey(44, 1, 3)
	recent := core.EpisodeKey(45, 1, 2)
	at := now.Add(-163 * 24 * time.Hour)
	records := []ImportRecord{{Views: 1, UserID: 1, Key: old, ViewedAt: at}, {Views: 1, UserID: 2, Key: core.EpisodeKey(99, 1, 1), ViewedAt: *now}}
	for i := 0; i < 250; i++ {
		records = append(records, ImportRecord{Views: 1, UserID: 1, Key: recent, ViewedAt: now.Add(time.Duration(i) * time.Second)})
		records = append(records, ImportRecord{Views: 1, UserID: 1, Key: core.MovieKey(int64(i + 1)), ViewedAt: *now})
	}
	if err := s.ImportTransaction(ctx, func(*sql.Tx) (ImportBatch, error) { return ImportBatch{Records: records}, nil }); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ContinueSeriesHistory(ctx, 1, 50)
	if err != nil || len(rows) != 2 || rows[0].Key != recent || rows[1].Key != old || !rows[1].ViewedAt.Equal(at) {
		t.Fatalf("anchors: %+v %v", rows, err)
	}
	rows, err = s.ContinueSeriesHistory(ctx, 1, 1)
	if err != nil || len(rows) != 1 || rows[0].Key != recent {
		t.Fatalf("limit: %+v %v", rows, err)
	}
	providerShow, _ := core.AllocatedKey(core.KindShow, 1)
	olderEpisode, _ := core.AllocatedKey(core.KindEpisode, 1)
	newerEpisode, _ := core.AllocatedKey(core.KindEpisode, 2)
	s.ancestry = func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]Ancestry, error) {
		parents := map[core.RatingKey]Ancestry{}
		for _, key := range keys {
			if key == olderEpisode || key == newerEpisode {
				parents[key] = Ancestry{ShowKey: providerShow}
			}
		}
		return parents, nil
	}
	err = s.ImportTransaction(ctx, func(*sql.Tx) (ImportBatch, error) {
		return ImportBatch{Records: []ImportRecord{
			{Views: 1, UserID: 1, Key: olderEpisode, ViewedAt: now.Add(time.Hour)},
			{Views: 1, UserID: 1, Key: newerEpisode, ViewedAt: now.Add(2 * time.Hour)},
		}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, err = s.ContinueSeriesHistory(ctx, 1, 50)
	if err != nil || len(rows) != 3 || rows[0].Key != newerEpisode || rows[1].Key != recent || rows[2].Key != old {
		t.Fatalf("allocated and packed series anchors: %+v %v", rows, err)
	}
	rows, err = s.ContinueSeriesHistory(ctx, 0, 50)
	if err != nil || len(rows) != 0 {
		t.Fatalf("anonymous leaked history: %+v %v", rows, err)
	}
}

// The hot Home read has bounded output regardless of other viewers' history.
// The plan must seek this viewer before ranking episodes, then fetch only the
// selected snapshots by primary key.
func TestContinueSeriesHistoryViewerBoundedPlan(t *testing.T) {
	s, now := newTestState(t)
	args := []any{int64(1), int64(core.EpisodeKey(0, 0, 0)), int64(core.EpisodeKey(0, 0, 0)) + 1000000000000000, 2}
	insert := func(firstUser, users, events int) {
		t.Helper()
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO state_history(user_id,rating_key,viewed_at,completed) VALUES(?,?,?,1)`)
		if err != nil {
			t.Fatal(err)
		}
		defer stmt.Close()
		for uid := firstUser; uid < firstUser+users; uid++ {
			for n := 0; n < events; n++ {
				if _, err := stmt.ExecContext(ctx, uid, int64(core.EpisodeKey(int64(n%3+1), 1, n%9+1)), now.Add(time.Duration(n)*time.Second).UnixNano()); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	read := func() {
		t.Helper()
		measured, stats := store.WithQueryStats(ctx)
		got, err := s.ContinueSeriesHistory(measured, 1, 2)
		if err != nil || len(got) != 2 || stats.Queries() > 5 || stats.Rows() > 10 {
			t.Fatalf("history=%v err=%v queries=%d rows=%d", got, err, stats.Queries(), stats.Rows())
		}
		if got[0].Key != core.EpisodeKey(3, 1, 3) || got[1].Key != core.EpisodeKey(2, 1, 2) {
			t.Fatalf("anchors: %+v", got)
		}
	}
	plan := func(query string) string {
		t.Helper()
		prefix := "EXPLAIN QUERY PLAN "
		if store.DialectOf(s.db) == store.Postgres {
			prefix = "EXPLAIN "
		}
		rows, err := s.db.QueryContext(ctx, prefix+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var detail string
			if store.DialectOf(s.db) == store.Postgres {
				err = rows.Scan(&detail)
			} else {
				var id, parent, unused int
				err = rows.Scan(&id, &parent, &unused, &detail)
			}
			if err != nil {
				t.Fatal(err)
			}
			lines = append(lines, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(lines, "\n")
	}
	insert(1, 1, 300)
	read()
	for _, size := range []int{10, 100} {
		insert(2+size, size, 100)
		analyze := "ANALYZE state_history"
		if store.DialectOf(s.db) == store.Postgres {
			// Mark the bulk-loaded fixture all-visible so PostgreSQL can
			// cost an index-only read as it does after normal autovacuum.
			analyze = "VACUUM ANALYZE state_history"
		}
		if _, err := s.db.ExecContext(ctx, analyze); err != nil {
			t.Fatal(err)
		}
		read()
		p := plan(s.continueSeriesQuery())
		t.Logf("after %d other viewers:\n%s", size, p)
		if store.DialectOf(s.db) == store.Postgres {
			// PostgreSQL can use a bitmap scan of the playback-gate index
			// instead of reading the covering index. Either must bound the
			// history read by viewer, completion and packed episode range.
			bounded := false
			for line := range strings.SplitSeq(p, "\n") {
				if strings.Contains(line, "Index Cond:") && strings.Contains(line, "user_id =") &&
					strings.Contains(line, "completed =") && strings.Contains(line, "rating_key >=") && strings.Contains(line, "rating_key <") {
					bounded = true
					break
				}
			}
			if !bounded || !strings.Contains(p, "state_history_pkey") || strings.Contains(p, "Seq Scan on state_history") {
				t.Fatalf("unbounded plan:\n%s", p)
			}
		} else if !strings.Contains(p, "USING COVERING INDEX state_history_continue_series (user_id=? AND completed=? AND rating_key>? AND rating_key<?)") || !strings.Contains(p, "SEARCH h USING INTEGER PRIMARY KEY") || strings.Contains(p, "SCAN h") {
			t.Fatalf("unbounded plan:\n%s", p)
		}
	}
}

func TestContinueSeriesHistoryBreaksTiesBeforeLimiting(t *testing.T) {
	s, _ := newTestState(t)
	// The greatest id of a series need not be its latest view. There
	// are ties both within a series and across the page boundary.
	for _, e := range []struct {
		uid, show, at      int64
		episode, completed int
	}{
		{1, 3, 10, 3, 1}, {1, 1, 10, 1, 1}, {1, 2, 10, 1, 1}, {1, 3, 10, 1, 1}, {1, 1, 10, 2, 1},
		{1, 2, 9, 2, 1}, {1, 3, 11, 2, 0}, {2, 2, 10, 1, 1}, {1, 4, 12, 1, 1},
	} {
		if _, err := s.db.ExecContext(t.Context(), "INSERT INTO state_history(user_id,rating_key,viewed_at,completed) VALUES(?,?,?,?)", e.uid, int64(core.EpisodeKey(e.show, 1, e.episode)), e.at, e.completed); err != nil {
			t.Fatal(err)
		}
	}
	want := []core.RatingKey{core.EpisodeKey(4, 1, 1), core.EpisodeKey(1, 1, 2), core.EpisodeKey(3, 1, 1), core.EpisodeKey(2, 1, 1)}
	for _, limit := range []int{1, 2, 3, 4, 200} {
		got, err := s.ContinueSeriesHistory(t.Context(), 1, limit)
		if err != nil || len(got) != min(limit, len(want)) {
			t.Fatalf("limit %d: %v, %v", limit, got, err)
		}
		for i, h := range got {
			if h.Key != want[i] || h.UserID != 1 {
				t.Fatalf("limit %d row %d: %+v, want %v", limit, i, h, want[i])
			}
		}
	}
}

// The SQLite query must return the same rows in the same order as the
// window query PostgreSQL keeps, across ties, other viewers, incomplete
// views, negative times and ids that do not follow time.
func TestContinueSeriesSQLiteMatchesWindowQuery(t *testing.T) {
	ctx := t.Context()
	base := int64(core.EpisodeKey(0, 0, 0))
	for _, shows := range []int{1, 40, 1000} {
		for _, times := range []int{1, 1001} {
			db, err := store.OpenMemory(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if store.DialectOf(db) != store.SQLite {
				db.Close()
				t.Skip("SQLite query")
			}
			if _, err := db.ExecContext(ctx, `WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i<1000)
				INSERT INTO state_history(id,user_id,rating_key,viewed_at,completed)
				SELECT i, 1+(i%3=0), ?+(i*137%?)*10000000+i, (i*131%?)-5, i%11<>0 FROM seq`, base, shows, times); err != nil {
				db.Close()
				t.Fatal(err)
			}
			run := func(q string, uid int64, limit int) []int64 {
				rows, err := db.QueryContext(ctx, q, uid, base, base+1000000000000000, limit)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				var ids []int64
				for rows.Next() {
					var id int64
					var skip any
					if err := rows.Scan(&id, &skip, &skip, &skip, &skip, &skip, &skip, &skip); err != nil {
						t.Fatal(err)
					}
					ids = append(ids, id)
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				return ids
			}
			for _, uid := range []int64{1, 2, 5} {
				for _, limit := range []int{1, 2, 50} {
					want, got := run(continueSeriesQuery, uid, limit), run(continueSeriesSQLite, uid, limit)
					if !slices.Equal(want, got) || (uid != 5 && len(want) == 0) {
						t.Errorf("%d shows, %d times, user %d, limit %d: got %v, want %v", shows, times, uid, limit, got, want)
					}
				}
			}
			db.Close()
		}
	}
}
