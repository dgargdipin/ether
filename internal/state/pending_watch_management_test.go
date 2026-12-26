package state

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestClearHistoryOrdersAcceptedWatchWrites(t *testing.T) {
	const viewer = 7
	ctx, s, run := pendingWatchManagementFixture(t)
	key := core.MovieKey(11)
	if err := s.Scrobble(ctx, viewer, key); err != nil {
		t.Fatal(err)
	}
	run(viewer, func() error { return s.ClearWatchHistory(ctx, viewer, nil) })
	if got, err := s.Get(ctx, viewer, key); err != nil || got.ViewCount != 0 {
		t.Fatalf("a previously accepted mark returned after clearing history: %+v, %v", got, err)
	}
	if entries, err := s.History(ctx, viewer, time.Time{}, 10); err != nil || len(entries) != 0 {
		t.Fatalf("history after clearing: %v, %v", entries, err)
	}
}

func TestHideContinueOrdersAcceptedProgress(t *testing.T) {
	const viewer = 7
	ctx, s, run := pendingWatchManagementFixture(t)
	key := core.MovieKey(11)
	if err := s.Progress(ctx, viewer, key, 10*time.Minute, time.Hour, "paused"); err != nil {
		t.Fatal(err)
	}
	run(viewer, func() error { return s.HideContinue(ctx, viewer, key) })
	if _, hidden, err := s.ContinueHiddenAt(ctx, viewer, key); err != nil || !hidden {
		t.Fatalf("previously accepted progress undid the dismissal: hidden=%v, %v", hidden, err)
	}
	row, ok, err := s.ClaimSync(ctx, "node-a", time.Now(), time.Minute)
	if err != nil || !ok || row.Kind != SyncContinueRemoved {
		t.Fatalf("queued dismissal = %+v, found=%v, err=%v", row, ok, err)
	}
}

// Hold the real pending-writes worker until the operation either fences
// admission or returns. Both routes must order already accepted activity.
func pendingWatchManagementFixture(t *testing.T) (context.Context, *State, func(int64, func() error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("standalone SQLite pending watch writes")
	}
	s := New(db, Options{})
	pending := &pendingWrites{s: s, entries: make(map[progressKey]pendingWrite),
		wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	s.pending = pending
	start := sync.OnceFunc(func() { go pending.run() })
	t.Cleanup(func() {
		start()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := pending.close(ctx); err != nil {
			t.Errorf("draining fixture: %v", err)
		}
	})
	run := func(viewer int64, operation func() error) {
		t.Helper()
		result := make(chan error, 1)
		go func() { result <- operation() }()
		for {
			select {
			case err := <-result:
				start()
				if err != nil {
					t.Fatal(err)
				}
				if idle := s.WatchWritesIdle(); idle != nil {
					select {
					case <-idle:
					case <-ctx.Done():
						t.Fatal("pending watch writes did not finish")
					}
				}
				return
			case <-ctx.Done():
				t.Fatal("watch management operation did not finish")
			default:
				pending.mu.Lock()
				fenced := pending.fences[viewer] != nil
				pending.mu.Unlock()
				if fenced {
					start()
				}
				time.Sleep(time.Millisecond)
			}
		}
	}
	return ctx, s, run
}
