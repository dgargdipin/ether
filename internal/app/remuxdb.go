package app

import (
	"context"
	"strconv"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/remuxdb"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// newRemuxDB starts the RemuxDB lookups behind version details. They stay
// idle until the owner turns remuxdb.enabled on.
func (a *App) newRemuxDB() func(context.Context, *core.User, *core.Title, core.SelectedReleaseFile) (core.MediaInfo, bool) {
	svc := remuxdb.New(remuxdb.Options{
		Config:   func() config.RemuxDB { return a.cfg.Read().RemuxDB },
		OnUpdate: a.notifyRemuxDBDetails,
	})
	a.closers = append(a.closers, svc.Close)
	return func(ctx context.Context, viewer *core.User, title *core.Title, file core.SelectedReleaseFile) (core.MediaInfo, bool) {
		if viewer == nil || title == nil || !core.CanReadTitleTrackFacts(ctx, title.Key) ||
			file.InfoHash == "" || file.Size <= 0 || (file.Path == "" && file.FileIndex == nil) ||
			!a.cfg.Read().RemuxDB.Enabled {
			return core.MediaInfo{}, false
		}
		if remuxdb.TitleID(title) == "" && a.catalog != nil {
			resolved, _ := reqmemo.Do(ctx, "remuxdb:ids:"+strconv.FormatInt(int64(title.Key), 10), func() (*core.Title, error) {
				return a.remuxDBTitle(ctx, title), nil
			})
			if resolved != nil {
				title = resolved
			}
		}
		if core.IsTitleTrackDetail(ctx, title.Key) {
			return svc.Lookup(ctx, title, file, viewer.ID)
		}
		return svc.LookupCached(title, file)
	}
}

// remuxDBTitle fills a missing IMDb ID from the locally stored title or series.
func (a *App) remuxDBTitle(ctx context.Context, title *core.Title) *core.Title {
	copy := *title
	key, ids, kind := title.Key, title.IDs, title.Type
	if kind == core.TypeEpisode {
		key, ids, kind = title.EpisodeShowKey(), title.ShowIDs, core.TypeShow
	}
	if kind != core.TypeMovie && kind != core.TypeShow {
		return title
	}
	imdb := a.catalog.CachedIMDbID(ctx, key)
	if imdb == "" {
		if canonical := a.catalog.CachedMetadataMatch(ctx, kind, ids); canonical != 0 && canonical != key {
			imdb = a.catalog.CachedIMDbID(ctx, canonical)
		}
	}
	if title.Type == core.TypeEpisode {
		copy.ShowIDs.IMDB = imdb
	} else {
		copy.IDs.IMDB = imdb
	}
	return &copy
}

func (a *App) notifyRemuxDBDetails(ctx context.Context, updates []remuxdb.DetailUpdate) {
	for _, update := range updates {
		if a.frontends != nil && a.frontends.registry != nil {
			if inst, ok := a.frontends.registry.Instance("plex"); ok {
				if observer, ok := inst.(frontend.DetailMediaObserver); ok {
					observer.NotifyDetailMedia(update.Item, update.Kind, update.Title, update.ViewerID)
				}
			}
		}
		if a.sessionEvents != nil {
			err := a.sessionEvents.Publish(ctx, frontend.Event{
				Type: "LibraryChanged", Cause: frontend.EventCauseItemUpdated, ViewerID: update.ViewerID, Item: update.Item,
			})
			if err != nil && a.log != nil {
				a.log.Debug("RemuxDB detail notification failed", "err", err)
			}
		}
	}
}
