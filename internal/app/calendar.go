package app

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/state"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/calendar"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// buildCalendar wires the owner's release calendar to watch state,
// watchlists, Look Ahead collections, the catalogue mirror and the owner's
// content policy.
func (a *App) buildCalendar() {
	a.calendar = calendar.New(calendar.Options{
		Catalog: a.catalog,
		DB:      a.db,
		Viewers: a.users.Users,
		Followed: func(ctx context.Context, since time.Time) ([]calendar.Activity, error) {
			acts, err := a.state.FollowedShows(ctx, since)
			if err != nil {
				return nil, err
			}
			out := make([]calendar.Activity, len(acts))
			for i, x := range acts {
				out[i] = calendar.Activity{UserID: x.UserID, Show: x.Show, LastViewed: x.LastViewed}
			}
			return out, nil
		},
		WatchedPage: a.state.CalendarWatched,
		Watchlisted: a.watchlist.Watchlisted,
		LookAheads: func(ctx context.Context, from, until time.Time, tasteLimit int) ([]calendar.LookAhead, error) {
			las, err := a.collections.LookAheads(ctx, from, until, tasteLimit)
			if err != nil {
				return nil, err
			}
			out := make([]calendar.LookAhead, len(las))
			for i, x := range las {
				out[i] = calendar.LookAhead{Name: x.Name, Members: x.Members}
			}
			return out, nil
		},
		Allowed: func(ctx context.Context, u *core.User, t *core.Title) bool {
			return experienceVisibility(a.safety, a.catalog.StoredTitle, nil, nil, serverLibraries(a.spikeLibrary != nil)).Playable(ctx, u, t)
		},
		UpcomingMovies: func(ctx context.Context) error {
			_, err := a.catalog.List(ctx, "upcoming", core.TypeMovie, 100)
			return err
		},
		Image:  admin.ImageURL,
		Logger: a.log.With("component", "calendar"),
	})
	// The database records every follow as it is written (calendar_follow);
	// these only wake the leader, so a new follow is mirrored now rather
	// than at the next scheduled check.
	a.closers = append(a.closers, a.state.Subscribe(func(ev state.Event) {
		switch ev.Kind {
		case state.EventProgress, state.EventCompleted, state.EventScrobble:
			if ev.Key.Kind() == core.KindEpisode {
				a.calendar.Wake()
			}
		}
	}))
	a.cfg.Subscribe(func(config.Config) { a.calendar.SourcesChanged() })
}

func (a *App) viewerReleaseCalendar(exp frontend.Experience) frontend.ReleaseCalendar {
	visibility, ok := exp.(interface {
		ScheduledVisibility(context.Context, *core.Viewer, string, []core.Title) (map[core.RatingKey]bool, error)
	})
	if !ok {
		return nil
	}
	return func(ctx context.Context, viewer *frontend.Viewer, q frontend.ReleaseCalendarQuery) ([]frontend.ReleaseEvent, error) {
		if a.calendar == nil {
			return nil, core.ErrNotAvailable
		}
		var picks map[core.RatingKey]bool
		if q.Personal {
			ctx = core.WithCatalogViewer(ctx, viewer)
			if q.Filter != "mine" {
				picks = a.llm.CachedHomePickKeys(viewer.ID)
			}
		}
		interests := func() ([]core.RatingKey, error) {
			return a.state.CalendarInterests(ctx, viewer.ID, !q.ExcludeFavorites)
		}
		return a.calendar.ViewerWindow(ctx, q, picks, interests, func(titles []core.Title) (map[core.RatingKey]bool, error) {
			return visibility.ScheduledVisibility(ctx, viewer, q.LibraryID, titles)
		}, func(keys []core.RatingKey) (map[core.RatingKey]bool, error) {
			if q.Personal {
				// Movie interests come from favorites, watchlist and picks.
				// Play activity only determines whether a series is followed.
				shows := make([]core.RatingKey, 0, len(keys))
				for _, key := range keys {
					if key.Kind() == core.KindShow {
						shows = append(shows, key)
					}
				}
				keys = shows
			}
			return a.state.CalendarFollowed(ctx, viewer.ID, keys)
		}, func(keys []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
			return a.state.PageUserData(ctx, viewer.ID, keys)
		})
	}
}
