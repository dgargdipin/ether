package sessions

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func retireTestQueues(t *testing.T) (*PlayQueues, *sql.DB) {
	t.Helper()
	db := store.OpenTest(t)
	qs := NewPlayQueues()
	var counter int64
	qs.Configure(nil, &PlayQueuePersistence{
		DB: db,
		Counter: func(_ context.Context, _ string, n int) (int64, error) {
			counter += int64(n)
			return counter - int64(n) + 1, nil
		},
		Invalidate: func(int64) {},
		Warn:       func(string, error) {},
	})
	return qs, db
}

func TestCreateSharedRetiresOnlyPreviousQueueForClient(t *testing.T) {
	qs, db := retireTestQueues(t)
	now := time.Now()
	for i := 0; i < 20; i++ {
		if _, err := qs.CreateWith(1, fmt.Sprintf("client-%d", i), []core.RatingKey{core.MovieKey(1)}, now, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := qs.CreateWith(1, "client-3", []core.RatingKey{core.MovieKey(2)}, now, nil); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM plex_playqueues WHERE user_id=1`).Scan(&n); err != nil || n != 20 {
		t.Fatalf("client-3's old queue was not retired: %d queues, %v", n, err)
	}
}

// Retirement uses current persisted ownership, including a reassigned queue.
func TestRetireQueueClientUsesCurrentOwnership(t *testing.T) {
	qs, db := retireTestQueues(t)
	now := time.Now()
	a, err := qs.CreateWith(1, "other", []core.RatingKey{core.MovieKey(1)}, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := qs.CreateWith(1, "late", []core.RatingKey{core.MovieKey(1)}, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := qs.Take(a.ID, 1, "mine", now); !ok {
		t.Fatal("take failed")
	}
	qs.Forget(a.ID)
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, c := range []struct {
		client string
		want   int64
	}{{"mine", a.ID}, {"late", b.ID}} {
		got, err := retireQueueClient(ctx, tx, store.DialectOf(db), 1, c.client, 0)
		if err != nil || len(got) != 1 || got[0] != c.want {
			t.Fatalf("client %q: retired %v, %v; want [%d]", c.client, got, err, c.want)
		}
	}
}
