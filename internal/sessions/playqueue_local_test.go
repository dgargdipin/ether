package sessions

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestLocalPlayQueueExpiryOnlyWritesWhenNeeded(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wantWrites int
	}{
		{name: "idle"},
		{name: "uncached expired queue", wantWrites: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			queues := NewPlayQueues()
			queues.localDB = db
			now := time.Now().Truncate(time.Millisecond)
			const ttl = 6 * time.Hour
			// A queue exactly at the cutoff still belongs to the client.
			if _, err := db.Exec(`INSERT INTO plex_playqueues(id,user_id,rev,data,updated_at) VALUES(1,1,1,'{}',?)`, now.Add(-ttl).UnixMilli()); err != nil {
				t.Fatal(err)
			}
			if tc.wantWrites > 0 {
				if _, err := db.Exec(`INSERT INTO plex_playqueues(id,user_id,rev,data,updated_at) VALUES(2,1,1,'{}',?)`, now.Add(-ttl-time.Millisecond).UnixMilli()); err != nil {
					t.Fatal(err)
				}
			}

			var writes int
			queues.localWrites = store.NewOutbox(store.OutboxOptions[int64, localPlayQueueWrite]{
				Apply: func(ctx context.Context, id int64, op localPlayQueueWrite) error {
					writes++
					return queues.saveLocalQueue(ctx, id, op)
				},
			})
			queues.Expire(now, ttl)
			ctx, cancel := context.WithTimeout(context.Background(), playQueueDBTimeout)
			defer cancel()
			// Close drains the outbox and synchronizes reads of writes.
			if err := queues.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if writes != tc.wantWrites {
				t.Fatalf("expiry made %d write attempts, want %d", writes, tc.wantWrites)
			}
			var count, id int
			if err := db.QueryRow(`SELECT COUNT(*), COALESCE(MIN(id),0) FROM plex_playqueues`).Scan(&count, &id); err != nil {
				t.Fatal(err)
			}
			if count != 1 || id != 1 {
				t.Fatalf("expected only the queue at the cutoff, got %d queues with minimum ID %d", count, id)
			}
		})
	}
}
