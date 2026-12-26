package experience

import (
	"context"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/state"
)

// BindWatchRefresh exposes committed watch changes without leaking state event
// types into a frontend. Each mount owns its subscription and close fence.
func BindWatchRefresh(watch *state.State) frontend.WatchRefreshSubscriber {
	if watch == nil {
		return nil
	}
	return func(ctx context.Context, refresh func(context.Context, int64, core.RatingKey), explicitOnly bool) func() {
		return subscribeWatchRefresh(ctx, watch, refresh, explicitOnly)
	}
}

// BindHomeInvalidation exposes committed viewer-home invalidations without
// leaking state event types into a frontend. Each mount owns its subscription and close fence.
func BindHomeInvalidation(watch *state.State) frontend.HomeInvalidationSubscriber {
	if watch == nil {
		return nil
	}
	return func(invalidate func(int64)) func() {
		var mu sync.Mutex
		active := true
		unsubscribe := watch.Subscribe(func(ev state.Event) {
			mu.Lock()
			defer mu.Unlock()
			if !active {
				return
			}
			switch ev.Kind {
			case state.EventProgress:
				if ev.State != "stopped" {
					return
				}
			case state.EventCompleted, state.EventScrobble, state.EventUnscrobble, state.EventRated:
			default:
				return
			}
			invalidate(ev.UserID)
		})
		return func() {
			mu.Lock()
			active = false
			mu.Unlock()
			unsubscribe()
		}
	}
}

// State emits only after committing, including deferred cluster writes. Do not
// refresh the library on every playing heartbeat: it churns recommendation rows
// and duplicates the separate session-status notifications. Explicit Plex scrobbles
// update client state without manufacturing a library metadata frame.
func subscribeWatchRefresh(ctx context.Context, watch *state.State, refresh func(context.Context, int64, core.RatingKey), explicitOnly bool) func() {
	var mu sync.Mutex
	var running sync.WaitGroup
	active := true
	unsubscribe := watch.SubscribeWithReadContext(ctx, func(ctx context.Context, ev state.Event) {
		mu.Lock()
		if !active || ctx.Err() != nil {
			mu.Unlock()
			return
		}
		running.Add(1)
		mu.Unlock()
		defer running.Done()
		// A Plex-account import is not a local playback timeline. Refresh the
		// library for the mark, resume position or rating, and do not treat
		// it as an upload.
		if ev.Account && (ev.Kind == state.EventScrobble || ev.Kind == state.EventUnscrobble || ev.Kind == state.EventRated ||
			(ev.Kind == state.EventProgress && ev.ResumeSet)) {
			refresh(ctx, ev.UserID, ev.Key)
			return
		}
		if ev.Imported {
			return
		}

		// Cross-surface explicit state changes previously came through the shared
		// event publisher; Plex-origin explicit writes do not emit metadata frames.
		if !ev.Origin.SuppressMetadataRefresh && (ev.Kind == state.EventScrobble || ev.Kind == state.EventUnscrobble) {
			refresh(ctx, ev.UserID, ev.Key)
			return
		}
		if explicitOnly {
			return
		}
		if ev.Kind == state.EventCompleted ||
			(ev.Kind == state.EventProgress && !ev.Completed && (ev.State == "paused" || ev.State == "stopped")) {
			refresh(ctx, ev.UserID, ev.Key)
		}
	})
	return func() {
		// State may already have queued an event for this subscriber. Shut off
		// admission before waiting so no further callback can join the drain.
		mu.Lock()
		active = false
		mu.Unlock()
		running.Wait()
		unsubscribe()
	}
}
