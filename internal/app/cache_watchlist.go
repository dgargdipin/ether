package app

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/cachefill"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/watchlist"
)

// The queue is written on membership/availability edges. We never enumerate
// watchlists to replenish the cache, including after eviction or restart.
func (a *App) cacheWatchlistIntents(ctx context.Context) ([]cachefill.WarmIntent, error) {
	if a.watchlist == nil {
		return nil, nil
	}
	settings, err := a.watchlist.Settings(ctx)
	if err != nil || !settings.Prewarm {
		return nil, err
	}
	users, err := a.users.Users(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[int64]core.User{}
	for _, u := range users {
		byID[u.ID] = u
	}
	due, err := a.watchlist.DueWarmIntents(ctx, time.Now())
	if err != nil {
		return nil, err
	}
	out := make([]cachefill.WarmIntent, 0, len(due))
	for _, item := range due {
		// Unknown RSS authors have no viewer activity evidence.
		out = append(out, cachefill.WarmIntent{User: byID[item.UserID], Key: item.Key, Added: item.Added, UserID: item.UserID, Revision: item.Revision})
	}
	return out, nil
}

func (a *App) cacheWatchlistDone(ctx context.Context, intent cachefill.WarmIntent) error {
	return a.watchlist.AcknowledgeWarmIntent(ctx, intent.UserID, intent.Key, intent.Revision)
}

func (a *App) cacheWatchlistDefer(ctx context.Context, intents []cachefill.WarmIntent) error {
	batch := make([]watchlist.WarmIntent, 0, len(intents))
	for _, item := range intents {
		batch = append(batch, watchlist.WarmIntent{UserID: item.UserID, Key: item.Key, Revision: item.Revision})
	}
	return a.watchlist.DeferWarmIntents(ctx, batch, time.Now().Add(30*time.Minute))
}

func (a *App) cacheWatchlistPosition(ctx context.Context, uid int64, show core.RatingKey) (core.WatchStatus, error) {
	return a.state.ShowPosition(ctx, uid, show)
}
