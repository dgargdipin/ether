package app

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// seriesYearConflict answers the resolver: does the catalogue (local mirror,
// then TMDB through the same search the console uses) hold a different show
// with this title that first aired in year? A reboot or namesake does; a show
// an indexer merely listed under the wrong year does not.
func (a *App) seriesYearConflict(ctx context.Context, show core.RatingKey, title string, year int) (bool, error) {
	if a.catalog == nil {
		return false, errors.New("catalogue unavailable")
	}
	if core.KeepWork(ctx) {
		// Avoid catalogue search, which can hydrate results and schedule artwork.
		found, err := a.catalog.SeriesReleaseYearConflict(ctx, show, title, year)
		if found || err != nil {
			return found, err
		}
		if a.tmdb == nil || !a.tmdb.HasKey() {
			return false, core.ErrSourceUnavailable
		}
		page, err := a.tmdb.SearchTVByYear(ctx, title, 1, year)
		if err != nil {
			return false, err
		}
		for _, tv := range page.Results {
			if core.ShowKey(tv.ID) != show && tmdbYear(tv.FirstAirDate) == year && (releaseparse.TitlesMatch(tv.Name, title) || releaseparse.TitlesMatch(tv.OriginalName, title)) {
				return true, nil
			}
		}
		if page.TotalPages > 1 {
			return false, core.ErrSourceUnavailable
		}
		return false, nil
	}
	// The same title search answers every candidate year in this resolve.
	shows, err := reqmemo.Do(ctx, "app:series-year-search:"+title, func() ([]core.Title, error) {
		return a.catalog.SearchAll(ctx, title, []core.MediaType{core.TypeShow}, 20)
	})
	if err != nil {
		return false, err
	}
	for _, t := range shows {
		if t.Key == show || t.Year != year {
			continue
		}
		if releaseparse.TitlesMatch(t.Title, title) || (t.OriginalTitle != "" && releaseparse.TitlesMatch(t.OriginalTitle, title)) {
			return true, nil
		}
	}
	return false, nil
}

func (a *App) seriesNamesake(ctx context.Context, show core.RatingKey, title string, year int) (bool, error) {
	if a.catalog == nil {
		return false, errors.New("catalogue unavailable")
	}
	return a.catalog.SeriesNamesake(ctx, show, title, year)
}
