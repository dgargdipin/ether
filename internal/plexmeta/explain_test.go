package plexmeta

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestLookupUsesPrimaryKey(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	s := New(db, Options{Now: func() time.Time { return now }})
	t.Cleanup(s.Close)
	if err := s.store(context.Background(), core.MovieKey(550), movieGUID, Overlay{Summary: "x"}, now); err != nil {
		t.Fatal(err)
	}
	switch store.DialectOf(db) {
	case store.Postgres:
		rows, err := db.Query(`EXPLAIN SELECT guid,payload,fetched_at FROM plexmeta_titles WHERE rating_key=$1`, int64(core.MovieKey(550)))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var plan strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(line)
			plan.WriteByte('\n')
		}
		got := plan.String()
		if !strings.Contains(got, "Index") && !strings.Contains(got, "index") {
			t.Fatalf("postgres plan did not use index:\n%s", got)
		}
	default:
		rows, err := db.Query(`EXPLAIN QUERY PLAN SELECT guid,payload,fetched_at FROM plexmeta_titles WHERE rating_key=?`, int64(core.MovieKey(550)))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var plan strings.Builder
		for rows.Next() {
			var sel, order, from int
			var detail string
			if err := rows.Scan(&sel, &order, &from, &detail); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(detail)
			plan.WriteByte('\n')
		}
		got := strings.ToLower(plan.String())
		if !strings.Contains(got, "primary key") && !strings.Contains(got, "search") {
			t.Fatalf("sqlite plan was not a key lookup:\n%s", plan.String())
		}
	}
}

func TestCachedManySQLiteAvoidsTemporaryKeyIndex(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "plexmeta.db")
	db, err := store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := New(db, Options{})
	t.Cleanup(s.Close)

	stale := time.Now().Add(-2 * cacheTTL).Truncate(time.Second)
	hit, empty, malformed, null := core.MovieKey(550), core.MovieKey(551), core.MovieKey(552), core.MovieKey(553)
	if err := s.store(ctx, hit, movieGUID, Overlay{Summary: "cached", ContentRating: "R"}, stale); err != nil {
		t.Fatal(err)
	}
	if err := s.store(ctx, empty, movieGUID, Overlay{}, stale); err != nil {
		t.Fatal(err)
	}
	for key, payload := range map[core.RatingKey]string{malformed: "{", null: "null"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO plexmeta_titles(rating_key,guid,payload,fetched_at) VALUES(?,?,?,?)`,
			key, movieGUID, payload, stale.Unix()); err != nil {
			t.Fatal(err)
		}
	}

	keys := []core.RatingKey{null, empty, hit, malformed}
	for id := int64(1); id <= 256; id++ {
		keys = append(keys, core.MovieKey(id))
	}
	measured, stats := store.WithQueryStats(ctx)
	got := s.CachedMany(measured, append(keys, 0, hit, empty))
	cached, emptyHit := got[empty]
	if len(got) != 2 || got[hit].GUID != movieGUID || got[hit].Summary != "cached" ||
		got[hit].ContentRating != "R" || !got[hit].FetchedAt.Equal(stale) ||
		!emptyHit || !cached.Empty() {
		t.Fatalf("unexpected overlays: %+v", got)
	}
	statements := stats.Statements()
	if stats.Reads() != 1 || stats.Writes() != 0 || len(statements) != 1 || stats.Rows() != 4 {
		t.Fatalf("batch issued %d reads and %d writes, returned %d SQL rows", stats.Reads(), stats.Writes(), stats.Rows())
	}

	reader, err := store.OpenSQLitePlanReader(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	source, arg := store.IntegerKeyRows(store.SQLite, keys)
	args := []any{arg}
	previous := `SELECT rating_key,guid,payload,fetched_at FROM plexmeta_titles WHERE rating_key IN (` + source + `)`
	oldSteps, err := store.SQLiteStatementSteps(ctx, reader, previous, args)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := store.SQLiteStatementSteps(ctx, reader, statements[0].SQL, args)
	if err != nil {
		t.Fatal(err)
	}
	if steps >= oldSteps {
		t.Fatalf("metadata batch used %d VM steps, previous query used %d", steps, oldSteps)
	}
}
