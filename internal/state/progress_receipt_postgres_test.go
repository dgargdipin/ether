package state

import (
	"context"
	"database/sql"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresProgressReceiptUnavailableDatabase(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("PostgreSQL fixture required")
	}
	db := store.OpenTest(t)
	s := New(db, Options{Availability: store.NewAvailability(nil)})
	t.Cleanup(func() {
		if err := s.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if _, err := db.Exec(`CREATE TABLE test_receipt(value INTEGER)`); err != nil {
		t.Fatal(err)
	}
	blocker, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback()
	if _, err = blocker.Exec(`LOCK TABLE state_watch IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	receipt := func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO test_receipt VALUES(1)`)
		return err
	}
	if err = s.ProgressWithReceipt(ctx, 1, core.MovieKey(1), time.Minute, 10*time.Minute, "playing", receipt); err == nil {
		t.Fatal("unavailable write acknowledged")
	}
	if err = blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err = db.QueryRow(`SELECT COUNT(*) FROM test_receipt`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("receipt persisted after timeout: %d %v", n, err)
	}
	ctx = context.Background()
	if err = s.ProgressWithReceipt(ctx, 1, core.MovieKey(1), time.Minute, 10*time.Minute, "playing", receipt); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresOverlappingSeasonAndEpisodeWatchUpdates(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("PostgreSQL fixture required")
	}
	db := store.OpenTest(t)
	a, b := New(db, Options{}), New(db, Options{})
	season := core.SeasonKey(10, 1)
	first, second := core.EpisodeKey(10, 1, 1), core.EpisodeKey(10, 1, 2)
	if _, err := db.Exec(`INSERT INTO state_watch(user_id, rating_key) VALUES(1,?)`, second); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO state_watch_listing(user_id) VALUES(1) ON CONFLICT(user_id) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	var arrived sync.WaitGroup
	arrived.Add(2)
	go func() {
		arrived.Wait()
		close(ready)
	}()

	// Stage the lock each writer would already hold in the failing
	// interleaving: the season writer has saved its first episode and
	// acquired the listing row, and the other writer has saved the
	// second episode but has yet to acquire that same listing row.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	withFirstLock := func(query string, args ...any) context.Context {
		var once sync.Once
		return context.WithValue(ctx, progressReceiptKey{}, func(tx *sql.Tx) error {
			var locked int64
			if err := tx.QueryRowContext(ctx, query, args...).Scan(&locked); err != nil {
				return err
			}
			once.Do(arrived.Done)
			select {
			case <-ready:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}
	seasonCtx := withFirstLock(`SELECT user_id FROM state_watch_listing WHERE user_id=1 FOR UPDATE`)
	episodeCtx := withFirstLock(`SELECT rating_key FROM state_watch WHERE user_id=1 AND rating_key=? FOR UPDATE`, second)
	results := make(chan error, 2)
	go func() { results <- a.ScrobbleTree(seasonCtx, 1, season, []core.RatingKey{first, second}, true) }()
	go func() { results <- b.ScrobbleTree(episodeCtx, 1, second, []core.RatingKey{second}, true) }()
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	got, err := a.Get(ctx, 1, second)
	if err != nil || got.ViewCount != 2 {
		t.Fatalf("shared episode views = %d, err = %v", got.ViewCount, err)
	}
}
