package state

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHistoryTopAggregatesAndLifetime(t *testing.T) {
	s, _ := newTestState(t)
	ctx := context.Background()
	ep := core.EpisodeKey(23, 2, 1)
	movie := core.MovieKey(1)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// Raw history writes (including imports) must maintain both indices.
	for i, k := range []core.RatingKey{ep, ep, movie} {
		_, err := s.db.ExecContext(ctx, `INSERT INTO state_history(user_id,rating_key,viewed_at,completed,view_type) VALUES(?,?,?,?,0)`, 1, int64(k), at.Add(time.Duration(i)*time.Second).UnixNano(), 1)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []core.KeyKind{core.KindEpisode, core.KindSeason, core.KindShow} {
		rows, err := s.HistoryTop(ctx, core.HistoryQuery{}, kind)
		if err != nil || len(rows) != 1 || rows[0].Count != 2 || len(rows[0].Users) != 1 {
			t.Fatalf("%d: %+v %v", kind, rows, err)
		}
	}
	since := at.Add(time.Second).Unix()
	rows, err := s.HistoryTop(ctx, core.HistoryQuery{Since: &since}, core.KindShow)
	if err != nil || len(rows) != 1 || rows[0].Count != 1 {
		t.Fatalf("time range %+v %v", rows, err)
	}
	hist, _ := s.History(ctx, 1, time.Time{}, 100)
	for _, h := range hist {
		if h.Key == ep {
			if err := s.DeleteHistory(ctx, 1, h.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	empty, err := s.HistoryTop(ctx, core.HistoryQuery{}, core.KindShow)
	if err != nil || len(empty) != 0 {
		t.Fatalf("deleted history still ranked %+v %v", empty, err)
	}
	life, err := s.LifetimeUsers(ctx, ep, core.HistoryQuery{})
	if err != nil || len(life) != 1 || life[0].Count != 2 {
		t.Fatalf("lifetime lost %+v %v", life, err)
	}
	// The behaviour assertions above apply to both engines; the plan syntax below is SQLite-only.
	if store.DialectOf(s.db) != store.SQLite {
		return
	}
	// The maintained ranking index, rather than a temporary grouped catalog scan.
	plan, err := s.db.QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT rating_key,history_views,last_history FROM state_history_rank WHERE user_id=0 AND kind=2 AND history_views>0 ORDER BY history_views DESC,last_history DESC,rating_key LIMIT 10`)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	for plan.Next() {
		var id, parent, unused int
		var detail string
		if err := plan.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		if detail == "USE TEMP B-TREE FOR ORDER BY" {
			t.Fatal("ranking index not used")
		}
	}
}

func TestHistoryTopBatchesRankedUsers(t *testing.T) {
	s, _ := newTestState(t)
	ctx := t.Context()
	second := int64(100)
	at := second * int64(time.Second)
	const keys = 101
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := int64(keys); i > 0; i-- {
		key := core.MovieKey(i)
		for _, uid := range []int64{i + keys, i} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO state_history(user_id,rating_key,viewed_at) VALUES(?,?,?)`, uid, int64(key), at); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		query   core.HistoryQuery
		kind    core.KeyKind
		results int
		reads   int64
	}{
		{"default", core.HistoryQuery{}, core.KindMovie, 100, 2},
		{"two batches", core.HistoryQuery{Limit: keys}, core.KindMovie, keys, 3},
		{"dated batches", core.HistoryQuery{Limit: keys, At: &second}, core.KindMovie, keys, 3},
		{"empty", core.HistoryQuery{}, core.KindShow, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, stats := store.WithQueryStats(ctx)
			got, err := s.HistoryTop(request, tc.query, tc.kind)
			if err != nil || len(got) != tc.results {
				t.Fatalf("HistoryTop returned %d items, want %d (err %v)", len(got), tc.results, err)
			}
			if stats.Queries() != tc.reads {
				t.Fatalf("HistoryTop ran %d statements, want %d", stats.Queries(), tc.reads)
			}
			if tc.results == 0 && got != nil {
				t.Fatalf("empty HistoryTop returned %#v, want nil", got)
			}
			for i, row := range got {
				id := int64(i + 1)
				want := core.HistoryCount{Key: core.MovieKey(id), Count: 2, LastAt: at, Users: []int64{id, id + keys}}
				if !reflect.DeepEqual(row, want) {
					t.Fatalf("HistoryTop row %d = %+v, want %+v", i, row, want)
				}
			}
		})
	}
}

func TestHistoryTopCapsDistinctUsersBeforeViewerFilter(t *testing.T) {
	s, _ := newTestState(t)
	ctx := t.Context()
	key := core.MovieKey(42)
	second := int64(100)
	at := second * int64(time.Second)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	insert := func(uid, viewedAt int64) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, `INSERT INTO state_history(user_id,rating_key,viewed_at) VALUES(?,?,?)`, uid, int64(key), viewedAt); err != nil {
			t.Fatal(err)
		}
	}
	for uid := int64(501); uid > 0; uid-- {
		insert(uid, at)
	}
	insert(1, at+1) // A duplicate viewer within the same second.
	insert(-1, at+2)
	insert(-2, at-int64(time.Second))
	insert(-3, at+int64(time.Second))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	all := make([]int64, 500)
	for i := range all {
		all[i] = int64(i + 1)
	}
	for _, tc := range []struct {
		name  string
		query core.HistoryQuery
		users []int64
	}{
		{"all history", core.HistoryQuery{}, all},
		{"date range", core.HistoryQuery{Since: &second, Until: &second}, append([]int64{-1}, all[:499]...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := tc.query
			for _, viewer := range []int64{0, 1, 501} {
				query.UserID = viewer
				rows, err := s.HistoryTop(ctx, query, core.KindMovie)
				if err != nil || len(rows) != 1 || rows[0].Key != key {
					t.Fatalf("viewer %d: HistoryTop = %+v, err %v", viewer, rows, err)
				}
				users := rows[0].Users
				switch viewer {
				case 0:
					if !slices.Equal(users, tc.users) {
						t.Fatalf("viewer 0: expected 500 ordered distinct users starting at %d, got %v", tc.users[0], users)
					}
				case 1:
					if !slices.Equal(users, []int64{1}) {
						t.Fatalf("viewer 1: users = %v, want [1]", users)
					}
				case 501:
					if users != nil || rows[0].Count != 1 {
						t.Fatalf("viewer 501: expected a ranked item with no users, got %+v", rows[0])
					}
				}
			}
		})
	}
}

func TestHistoryOrderedMigrationAdoptsExistingColumns(t *testing.T) {
	s, _ := newTestState(t)
	if store.DialectOf(s.db) == store.Postgres {
		// Replaying state/8's shape probe needs a fresh connection: its first
		// SELECT * was prepared before that migration added the columns.
		s.db.SetMaxIdleConns(0)
	}
	if _, err := s.db.Exec(`DELETE FROM schema_migrations WHERE component='state' AND version=8`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(context.Background(), s.db); err != nil {
		t.Fatalf("already-present prerelease columns: %v", err)
	}
}
