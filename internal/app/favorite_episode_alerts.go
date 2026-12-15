package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/notify"
)

type episodeCatalogResult uint8

const (
	episodeCatalogAvailable episodeCatalogResult = iota
	episodeCatalogUnavailable
	episodeCatalogRetryable
	episodeCatalogCancelled
)

func classifyEpisodeCatalogResult(ctx context.Context, err error) episodeCatalogResult {
	switch {
	case ctx.Err() != nil:
		return episodeCatalogCancelled
	case err == nil:
		return episodeCatalogAvailable
	case errors.Is(err, core.ErrNotFound), errors.Is(err, core.ErrUnauthorized):
		return episodeCatalogUnavailable
	default:
		return episodeCatalogRetryable
	}
}

// favoriteEpisodeCandidates never exposes an episode without the inherited
// show and section policy. Discovery availability is deliberately not used:
// these alerts describe air dates, not playable releases.
func (a *App) favoriteEpisodeCandidates(ctx context.Context, viewer *core.User) ([]core.Title, error) {
	entries, err := a.favorites.List(ctx, viewer, favorites.KindTitle, 0)
	if err != nil {
		return nil, err
	}
	visibility := experienceVisibility(a.safety, a.catalog.Get, nil, nil, []experience.Library{{ID: 1, Name: "Movies", Type: core.TypeMovie}, {ID: 2, Name: "TV Shows", Type: core.TypeShow}})
	var result []core.Title
	for _, entry := range entries {
		key, err := core.ParseRatingKey(entry.Subject.ID)
		if err != nil || key.Kind() != core.KindShow {
			continue
		}
		show, err := a.catalog.Get(ctx, key)
		switch classifyEpisodeCatalogResult(ctx, err) {
		case episodeCatalogCancelled:
			return nil, ctx.Err()
		case episodeCatalogUnavailable:
			continue
		case episodeCatalogRetryable:
			return nil, fmt.Errorf("read favorite show %s: %w", key, err)
		}
		if show == nil || !visibility.Playable(ctx, viewer, show) {
			continue
		}
		episodes, err := a.catalog.Grandchildren(ctx, key)
		switch classifyEpisodeCatalogResult(ctx, err) {
		case episodeCatalogCancelled:
			return nil, ctx.Err()
		case episodeCatalogUnavailable:
			continue
		case episodeCatalogRetryable:
			return nil, fmt.Errorf("read episodes of favorite show %s: %w", key, err)
		}
		for i := range episodes {
			episode := &episodes[i]
			if episode.ShowKey != key || episode.Released.Before(entry.AddedAt) || !visibility.Playable(ctx, viewer, episode) {
				continue
			}
			result = append(result, *episode)
		}
	}
	return result, nil
}

func (a *App) runFavoriteEpisodeAlerts(ctx context.Context) {
	detector := notify.FavoriteEpisodeDetector{
		Preferences: &notify.ViewerAlerts{DB: a.db, Active: a.users.ActiveUser},
		Episodes:    a.favoriteEpisodeCandidates,
		OnDetected:  a.onFavoriteEpisodeAired,
		OnViewerAlert: func(ctx context.Context, viewerID int64, item core.RatingKey) {
			if a.sessionEvents != nil {
				event := frontend.Event{Type: frontend.EventEpisodeAlert, ViewerID: viewerID, Item: item}
				if err := a.sessionEvents.Publish(ctx, event); err != nil {
					a.log.Warn("publish viewer episode alert", "err", err)
				}
			}
		},
	}
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()
	for {
		if err := detector.Scan(ctx); err != nil && ctx.Err() == nil {
			a.log.Warn("favorite episode alert scan failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *App) viewerPush() *notify.ViewerPush {
	return &notify.ViewerPush{Notifications: a.notifications, Preferences: &notify.ViewerAlerts{DB: a.db, Active: a.users.ActiveUser}, Allowed: func(ctx context.Context, viewer *core.User, key core.RatingKey) (bool, error) {
		episode, err := a.catalog.Get(ctx, key)
		switch classifyEpisodeCatalogResult(ctx, err) {
		case episodeCatalogCancelled:
			return false, ctx.Err()
		case episodeCatalogUnavailable:
			return false, nil
		case episodeCatalogRetryable:
			return false, err
		}
		if episode == nil || episode.Type != core.TypeEpisode || episode.ShowKey == 0 {
			return false, nil
		}
		visibility := experienceVisibility(a.safety, a.catalog.Get, nil, nil, []experience.Library{{ID: 1, Name: "Movies", Type: core.TypeMovie}, {ID: 2, Name: "TV Shows", Type: core.TypeShow}})
		if !visibility.Playable(ctx, viewer, episode) {
			return false, nil
		}
		return a.favorites.Has(ctx, viewer, favorites.Subject{Kind: favorites.KindTitle, ID: episode.ShowKey.String()})
	}}
}

func (a *App) runViewerPush(ctx context.Context) {
	push := a.viewerPush()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := push.Drain(ctx); err != nil && ctx.Err() == nil {
			a.log.Warn("viewer push delivery failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// frontendEpisodeAlerts rechecks the active viewer, inherited catalog policy
// and favorite at read time. Detection and playback need not occur together.
func (a *App) frontendEpisodeAlerts(ctx context.Context, viewer *core.Viewer, item core.RatingKey) ([]frontend.EpisodeAlert, error) {
	if viewer == nil {
		return nil, core.ErrUnauthorized
	}
	active, err := a.users.ActiveUser(ctx, viewer.ID)
	if err != nil || active == nil {
		return nil, core.ErrUnauthorized
	}
	prefs := notify.ViewerAlerts{DB: a.db}
	rows, err := prefs.RecentEpisodes(ctx, active.ID, item)
	if err != nil {
		return nil, err
	}
	result := make([]frontend.EpisodeAlert, 0, len(rows))
	var itemErrors []error
	for _, row := range rows {
		episode, err := a.themeTitle(core.WithLiveApp(ctx, "silo"), active, row.Episode)
		switch classifyEpisodeCatalogResult(ctx, err) {
		case episodeCatalogCancelled:
			return nil, ctx.Err()
		case episodeCatalogUnavailable:
			continue
		case episodeCatalogRetryable:
			itemErrors = append(itemErrors, fmt.Errorf("read favorite episode %s: %w", row.Episode, err))
			continue
		}
		if episode == nil || episode.Type != core.TypeEpisode || episode.ShowKey == 0 {
			continue
		}
		following, err := a.favorites.Has(ctx, active, favorites.Subject{Kind: favorites.KindTitle, ID: episode.ShowKey.String()})
		if err != nil {
			return nil, err
		}
		if following {
			result = append(result, frontend.EpisodeAlert{Episode: *episode, CreatedAt: row.CreatedAt})
		}
	}
	return result, errors.Join(itemErrors...)
}
