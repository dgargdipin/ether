package pluginitems

import (
	"context"
	"runtime"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// While an online move holds background writers, a plugin sync batch waits
// for the hold before it takes its kind's mutex. A viewer's pin of the same
// kind (items found on demand, written pinned) completes during the hold;
// the batch writes once the hold ends.
func TestHeldSyncNeverParksTheKindMutex(t *testing.T) {
	ctx := context.Background()
	// A data directory, not the in-memory test database: only a file
	// database has the write gate that holds background writers.
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s, err := New(ctx, db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	const plugin = "community.books"
	if _, err := s.UpsertKind(ctx, plugin, 10, sampleBookDecl(), false); err != nil {
		t.Fatal(err)
	}
	release := store.HoldBackgroundWriters(ctx, db)
	defer release()
	waits := store.BackgroundHoldWaits(ctx, db)
	synced := make(chan error, 1)
	go func() {
		_, err := s.upsertItemsForSync(store.WithSQLiteBackgroundWriter(ctx), plugin, "book",
			[]core.KindItem{{ID: "series-sync", Level: "series", Title: "Synced"}})
		synced <- err
	}()
	// The batch has reached the hold: the gate counts it.
	for store.BackgroundHoldWaits(ctx, db) == waits {
		runtime.Gosched()
	}
	accepted, added, err := s.UpsertPinnedItemsWithAdded(ctx, plugin, "book",
		[]core.KindItem{{ID: "series-pin", Level: "series", Title: "Pinned"}})
	if err != nil || accepted != 1 || added != 1 {
		t.Fatalf("pin during the hold: accepted %d added %d err %v", accepted, added, err)
	}
	select {
	case err := <-synced:
		t.Fatalf("the held sync batch wrote during the hold (err %v)", err)
	default:
	}
	release()
	if err := <-synced; err != nil {
		t.Fatalf("sync batch after the hold: %v", err)
	}
	for _, id := range []string{"series-pin", "series-sync"} {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plugin_items WHERE item_ref = ?`,
			string(core.NewItemRef(plugin, "book", id))).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s stored %d times (err %v)", id, n, err)
		}
	}
}
