package experience

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// Reproduce finishing a resumed episode, autoplaying ten seconds of the next,
// and returning home. Notifications must observe committed state, not the old
// halfway resume point; ordinary heartbeats must not reshuffle library shelves.
func TestWatchRefreshAfterCompletionAndAutoplayStop(t *testing.T) {
	db := store.OpenTest(t)
	watch := state.New(db, state.Options{})
	ctx := context.Background()
	defer func() { _ = watch.Close(ctx) }()
	first, next := core.EpisodeKey(40290, 16, 3), core.EpisodeKey(40290, 16, 4)
	const user = int64(7)
	var notifications []core.WatchStatus
	unsubscribe := subscribeWatchRefresh(ctx, watch, func(ctx context.Context, u int64, k core.RatingKey) {
		if u != user {
			t.Fatalf("wrong user %d", u)
		}
		st, err := watch.Get(ctx, u, k)
		if err != nil {
			t.Fatal(err)
		}
		notifications = append(notifications, st)
	}, false)
	defer unsubscribe()
	progress := func(k core.RatingKey, sec int, mode string) {
		t.Helper()
		if err := watch.Progress(ctx, user, k, time.Duration(sec)*time.Second, 40*time.Minute, mode); err != nil {
			t.Fatal(err)
		}
		if err := watch.Flush(ctx); err != nil {
			t.Fatal(err)
		}
	}
	progress(first, 1200, "playing")
	progress(first, 1250, "playing")
	if len(notifications) != 0 {
		t.Fatal("ordinary playing heartbeats refresh the library")
	}
	progress(first, 2390, "playing")
	if len(notifications) != 1 || notifications[0].ViewCount != 1 || notifications[0].ViewOffset != 0 {
		t.Fatalf("completion missing or delivered before commit: %+v", notifications)
	}
	progress(first, 2400, "stopped")
	progress(next, 0, "playing")
	progress(next, 10, "playing")
	progress(next, 10, "stopped")
	if len(notifications) != 3 || notifications[2].Key != next || notifications[2].ViewCount != 0 || notifications[2].ViewOffset != 0 {
		t.Fatalf("autoplay exit did not invalidate the next episode: %+v", notifications)
	}
	progress(next, 600, "paused")
	if len(notifications) != 4 || notifications[3].ViewOffset != 10*time.Minute {
		t.Fatalf("pause refresh: %+v", notifications)
	}
	// Crossing completion on a stop emits both Progress and Completed internally,
	// but should produce one library invalidation.
	progress(next, 2400, "stopped")
	if len(notifications) != 5 {
		t.Fatalf("duplicate completion invalidations: %d", len(notifications))
	}
	unsubscribe()
	progress(next, 600, "paused")
	if len(notifications) != 5 {
		t.Fatal("subscription leaked after shutdown")
	}
}

func TestWatchRefreshUnmountWaitsForExecutingCallback(t *testing.T) {
	db := store.OpenTest(t)
	// Prepare and retain the connection on the real clock before the bubble.
	db.SetConnMaxIdleTime(0)
	if err := db.PingContext(t.Context()); err != nil {
		t.Fatalf("prepare watch database: %v", err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		watch := state.New(db, state.Options{})
		defer watch.Close(ctx)
		entered, release := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		releaseCallback := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseCallback()
		var calls atomic.Int32
		unsub := subscribeWatchRefresh(ctx, watch, func(context.Context, int64, core.RatingKey) {
			if calls.Add(1) == 1 {
				close(entered)
				<-release
			}
		}, false)
		key := core.MovieKey(9)
		updateDone := make(chan error, 1)
		entryDeadline := time.NewTimer(time.Second)
		defer entryDeadline.Stop()
		go func() {
			updateDone <- watch.Scrobble(state.WithOrigin(ctx, state.Origin{Surface: "jellyfin"}), 1, key)
		}()
		select {
		case err := <-updateDone:
			if err != nil {
				t.Fatalf("scrobble before unmount: %v", err)
			}
		case <-entryDeadline.C:
			t.Fatal("scrobble did not complete before the callback deadline")
		}
		select {
		case <-entered:
		case <-entryDeadline.C:
			t.Fatal("callback did not run after scrobble")
		}
		closed := make(chan struct{})
		go func() { unsub(); close(closed) }()
		// Let unmount reach the drain before checking that the callback holds it.
		synctest.Wait()
		select {
		case <-closed:
			t.Fatal("unmount returned with executing callback")
		default:
		}
		releaseCallback()
		select {
		case <-closed:
		case <-time.After(time.Second):
			t.Fatal("unmount did not finish")
		}
		unsub()
		if err := watch.Unscrobble(ctx, 1, key); err != nil {
			t.Fatalf("unscrobble after unmount: %v", err)
		}
		synctest.Wait()
		if calls.Load() != 1 {
			t.Fatal("callback executed after unmount")
		}
	})
}

func TestAccountImportRefreshesWithoutHistoryChurn(t *testing.T) {
	db := store.OpenTest(t)
	watch := state.New(db, state.Options{})
	ctx := context.Background()
	defer func() { _ = watch.Close(ctx) }()
	const user = int64(7)
	var keys []core.RatingKey
	unsubscribe := subscribeWatchRefresh(ctx, watch, func(_ context.Context, _ int64, k core.RatingKey) {
		keys = append(keys, k)
	}, false)
	defer unsubscribe()
	if err := watch.ImportTransaction(ctx, func(*sql.Tx) (state.ImportBatch, error) {
		return state.ImportBatch{Records: []state.ImportRecord{{
			UserID: user, Key: core.MovieKey(1), Views: 1, ViewedAt: time.Unix(10, 0),
		}}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := watch.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("history import refreshed the library: %+v", keys)
	}
	watched := true
	if err := watch.ApplyRemote(ctx, user, core.MovieKey(2), &watched, time.Unix(20, 0), nil, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := watch.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || keys[0] != core.MovieKey(2) {
		t.Fatalf("account import refresh %+v", keys)
	}
	if _, ok, err := watch.ClaimSync(ctx, "n", time.Now(), time.Minute); err != nil || ok {
		t.Fatalf("account import queued an upload %v %v", ok, err)
	}
}
