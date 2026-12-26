package app

import (
	"context"
	"strconv"

	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/watchlist"
)

func (a *App) extraHomeRows(ctx context.Context, u *core.User, hc core.HubContext, section string, limit int) []core.Hub {
	var rows experience.PreviewRows
	if section == "home" {
		rows.Availability = a.newlyAvailableHomeHubs
	}
	if a.watchlist != nil {
		rows.Watchlist = func(ctx context.Context, viewer *core.User, limit int) ([]core.Hub, error) {
			return a.watchlist.Hubs(ctx, viewer, limit, hc.Language)
		}
	}
	if a.discoveryPersonal != nil {
		if section == "home" {
			rows.Personal = a.discoveryPersonal.Hubs
		} else {
			rows.Personal = func(ctx context.Context, viewer *core.User, limit int) ([]core.Hub, error) {
				row, err := a.discoveryPersonal.Rediscover(ctx, viewer, limit)
				if err != nil || len(row.Items) == 0 {
					return nil, err
				}
				return []core.Hub{row}, nil
			}
		}
	}
	if a.livetv != nil {
		rows.Live = func(ctx context.Context, viewer *core.User, count int) (core.Hub, error) {
			return a.livetv.HomeHubAt(ctx, viewer, hc.Now, count)
		}
	}
	if a.registrar != nil {
		rows.LiveEnabled = func() bool { return a.registrar.Status().PlexPass }
	}
	return rows.Rows(ctx, u, hc, section, limit)
}

// newlyAvailableHomeHubs shares verified availability and viewer exclusions
// between the Designer and every Home adapter.
func (a *App) newlyAvailableHomeHubs(ctx context.Context, viewer *core.User, limit int) ([]core.Hub, error) {
	if a.availability == nil {
		return nil, nil
	}
	ctx = core.WithCatalogViewer(ctx, viewer)
	windows := a.homeAvailabilityWindows(ctx, viewer)
	return experience.SelectAvailabilityRows(ctx, viewer, limit, func(ctx context.Context, fetch int) []core.Hub {
		return labelAvailabilityHubs(a.availability.Hubs(ctx, fetch, windows))
	}, a.personalize.FilterRecommendations), nil
}

func labelAvailabilityHubs(hubs []core.Hub) []core.Hub {
	for i := range hubs {
		hubs[i].TitleMessage = rowtext.Label(hubs[i].Title)
	}
	return hubs
}

func (a *App) homeAvailabilityWindows(ctx context.Context, viewer *core.User) []availability.HomeWindow {
	rows := a.personalize.AvailabilityRows(ctx, viewer)
	var windows []availability.HomeWindow
	for _, media := range []core.MediaType{core.TypeMovie, core.TypeEpisode} {
		kind := personalize.KindNewlyAvailMovies
		if media == core.TypeEpisode {
			kind = personalize.KindNewlyAvailEpisodes
		}
		first := true
		for _, row := range rows {
			if row.Source.Kind != kind {
				continue
			}
			for _, scope := range a.personalize.HomeTitleScopes(ctx, viewer, row) {
				window := availability.HomeWindow{
					Media: media, Window: row.Source.Param("window", "2-months"), Filter: scope.Filter,
				}
				if !first || scope.Filter != nil {
					window.RowID = row.ID
				}
				if scope.Library != 0 {
					window.RowID += "@" + strconv.FormatInt(int64(scope.Library), 10)
				}
				windows = append(windows, window)
			}
			first = false
		}
		if first {
			windows = append(windows, availability.HomeWindow{Media: media, Window: "2-months"})
		}
	}
	return windows
}

// tvDiscoveryRows scopes native Watchlist and playable-episode rows to the
// library before any row limit is applied.
func (a *App) tvDiscoveryRows(ctx context.Context, viewer *core.User, hc core.HubContext, limit int, rows []core.Row) []core.Hub {
	ctx = core.WithCatalogViewer(ctx, viewer)
	library := core.LibraryID(hc.SectionID)
	if viewer != nil && !viewer.AllowsLibrary(library) {
		return nil
	}
	scope := func(items []core.Title, media core.MediaType) []core.Title {
		keys := make([]core.RatingKey, 0, len(items))
		for _, title := range items {
			if title.Type == media {
				keys = append(keys, libraryProfileKey(&title))
			}
		}
		if len(keys) == 0 {
			return nil
		}
		members, _, scoped, err := a.libraryRecommendationMembers(ctx, library, keys)
		if err != nil {
			return nil
		}
		out := make([]core.Title, 0, len(keys))
		for _, title := range items {
			if title.Type == media && (!scoped || members[libraryProfileKey(&title)]) {
				out = append(out, title)
			}
		}
		return out
	}
	var windows []availability.HomeWindow
	var savedRows []core.Row
	for _, row := range rows {
		switch row.Source.Kind {
		case personalize.KindNewlyAvailEpisodes:
			windows = append(windows, availability.HomeWindow{
				Media: core.TypeEpisode, Window: row.Source.Param("window", "2-months"), RowID: row.ID,
			})
		case personalize.KindWatchlist:
			savedRows = append(savedRows, row)
		}
	}
	var hubs []core.Hub
	if a.availability != nil && len(windows) != 0 {
		hubs = experience.SelectAvailabilityRows(ctx, viewer, limit, func(ctx context.Context, fetch int) []core.Hub {
			return labelAvailabilityHubs(a.availability.ScopedHubs(ctx, fetch, windows, func(items []core.Title) []core.Title {
				return scope(items, core.TypeEpisode)
			}))
		}, a.personalize.FilterRecommendations)
	}
	if a.watchlist != nil && len(savedRows) != 0 {
		saved, _ := a.watchlist.ScopedHubs(watchlist.WithHomeLibrary(watchlist.WithHomeMedia(ctx, core.TypeShow), library), viewer, limit, hc.Language, savedRows, func(items []core.Title) []core.Title {
			return scope(items, core.TypeShow)
		})
		hubs = append(hubs, saved...)
	}
	return hubs
}
