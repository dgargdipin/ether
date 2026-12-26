package newznab

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func fetchLogIdle(l *fetchLog) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.idle == nil
}

func countFetchRows(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM newznab_fetches`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Closing the fetch record waits for its writer until the deadline, then
// cancels the write in progress (and its retries), counts what was not
// written as dropped, and returns only once the writer has stopped or a
// short grace has passed.
func TestFetchLogCloseCancelsWriter(t *testing.T) {
	for _, tc := range []struct {
		name     string
		records  int
		inFlight bool // the deadline passes while a write is under way
	}{
		{"idle", 0, false},
		{"written before the deadline", 3, false},
		{"write in flight cancelled at the deadline", 3, true},
		{"write in flight, more batches queued", fetchLogBatch + 8, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			l := &fetchLog{}
			var attempts atomic.Int32
			entered := make(chan struct{})
			ended := make(chan error, 1)
			if tc.inFlight {
				// The first attempt fails as a lost connection would, so the
				// write is being retried; the retry then stays inside the
				// write until it is cancelled.
				l.write = func(ctx context.Context, _ *sql.DB, _ []fetchLogItem) error {
					if attempts.Add(1) == 1 {
						return driver.ErrBadConn
					}
					close(entered)
					<-ctx.Done()
					ended <- ctx.Err()
					return ctx.Err()
				}
			}
			for i := range tc.records {
				l.add(db, fetchLogItem{rec: &fetchRecord{id: fmt.Sprint("x", i), requests: 1, outcome: FetchDownloaded}})
			}
			var deadline chan time.Time // nil: no deadline, wait for the writer
			if tc.inFlight {
				select {
				case <-entered:
				case <-time.After(10 * time.Second):
					t.Fatal("the writer never entered its write")
				}
				deadline = make(chan time.Time)
				close(deadline)
			}
			l.close(deadline)
			if !fetchLogIdle(l) {
				t.Fatal("the fetch record writer is still running after close")
			}
			want, dropped := tc.records, 0
			if tc.inFlight {
				want, dropped = 0, tc.records
				if err := <-ended; !errors.Is(err, context.Canceled) {
					t.Fatalf("write in flight ended with %v, want cancelled", err)
				}
				if n := attempts.Load(); n != 2 {
					t.Fatalf("%d write attempts, want the first and its one retry, none after the cancel", n)
				}
			}
			if got := countFetchRows(t, db); got != want || int(l.dropped.Load()) != dropped {
				t.Fatalf("rows %d dropped %d, want %d and %d", got, l.dropped.Load(), want, dropped)
			}
			l.add(db, fetchLogItem{rec: &fetchRecord{id: "late", requests: 1, outcome: FetchDownloaded}})
			if int(l.dropped.Load()) != dropped+1 {
				t.Fatal("a record added after close was not dropped")
			}
		})
	}
}
