package calendar

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// ViewerWindow serves a dated client calendar from the same mirror and
// watch-state sources as the owner's calendar, under the current viewer policy.
//
// A personal calendar reads only the dated window of the titles the viewer
// follows (interests) and their cached picks. Other filters read the
// catalogue's dated window and narrow it afterwards.
func (s *Service) ViewerWindow(ctx context.Context, q frontend.ReleaseCalendarQuery, picks map[core.RatingKey]bool, interests func() ([]core.RatingKey, error), allowed func([]core.Title) (map[core.RatingKey]bool, error), followed func([]core.RatingKey) (map[core.RatingKey]bool, error), userData func([]core.RatingKey) (map[core.RatingKey]core.WatchStatus, error)) ([]frontend.ReleaseEvent, error) {
	s.WakeUpcoming()
	if q.Personal && q.Filter == "picks" && len(picks) == 0 {
		return nil, nil
	}
	mirror, ok := s.o.Catalog.(interface {
		CalendarWindowSelected(context.Context, time.Time, time.Time, int, bool, func([]core.Title) ([]core.Title, error), func([]catalog.ScheduleEntry) ([]catalog.ScheduleEntry, error)) ([]catalog.ScheduleEntry, error)
		CalendarRootsWindow(context.Context, time.Time, time.Time, int, bool, []core.RatingKey, func([]core.Title) ([]core.Title, error), func([]catalog.ScheduleEntry) ([]catalog.ScheduleEntry, error)) ([]catalog.ScheduleEntry, error)
		CalendarTrendingKeys(context.Context) ([]core.RatingKey, error)
	})
	if !ok {
		return nil, core.ErrNotAvailable
	}
	var roots []core.RatingKey
	if q.Personal {
		if q.Filter != "picks" && interests != nil {
			done := core.MeasureSearch(ctx, "interest")
			followedRoots, err := interests()
			done()
			if err != nil {
				return nil, err
			}
			roots = append(roots, followedRoots...)
		}
		if q.Filter != "mine" {
			for key := range picks {
				roots = append(roots, key)
			}
		}
	}
	location := q.Location
	if location == nil {
		location = time.UTC
	}
	start, end := q.Start, q.End.AddDate(0, 0, 1)
	localStart := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, location)
	localEnd := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, location)
	if localStart.Before(start) {
		start = localStart
	}
	if localEnd.After(end) {
		end = localEnd
	}
	var watch map[core.RatingKey]core.WatchStatus
	var activity map[core.RatingKey]bool
	trending := make(map[core.RatingKey]bool)
	if q.Filter == "trending" || q.Filter == "popular" {
		keys, err := mirror.CalendarTrendingKeys(ctx)
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			trending[key] = true
		}
	}
	now := s.o.Now()
	today := now.In(location).Format(time.DateOnly)
	firstDate, lastDate := q.Start.Format(time.DateOnly), q.End.Format(time.DateOnly)
	var out []frontend.ReleaseEvent
	checkedVisibility := false
	window := mirror.CalendarWindowSelected
	if q.Personal {
		window = func(ctx context.Context, from, until time.Time, limit int, movieFallback bool, selectTitles func([]core.Title) ([]core.Title, error), selectEntries func([]catalog.ScheduleEntry) ([]catalog.ScheduleEntry, error)) ([]catalog.ScheduleEntry, error) {
			return mirror.CalendarRootsWindow(ctx, from, until, limit, movieFallback, roots, selectTitles, selectEntries)
		}
	}
	_, err := window(ctx, start, end, maxEntries, q.Personal, func(candidates []core.Title) ([]core.Title, error) {
		if len(candidates) == 0 {
			return nil, nil
		}
		done := core.MeasureSearch(ctx, "interest")
		defer done()
		keys, roots := calendarKeys(candidates)
		batchWatch, err := userData(keys)
		if err != nil {
			return nil, err
		}
		var batchActivity map[core.RatingKey]bool
		if q.Personal || q.Filter == "following" {
			batchActivity, err = followed(roots)
			if err != nil {
				return nil, err
			}
		}
		selected := slices.DeleteFunc(candidates, func(t core.Title) bool {
			root := calendarRoot(t)
			st := batchWatch[root]
			if q.Personal {
				// Layout projection can change season and episode numbers.
				// Keep picked roots until the premiere check can use the projected coordinates.
				reason := personalReason(t, st, batchActivity[root], false, q.ExcludeFavorites)
				if q.Filter == "picks" && reason != "" {
					return true
				}
				return reason == "" && (q.Filter == "mine" || !picks[root])
			}
			switch q.Filter {
			case "following":
				return !st.IsFavorite && !st.InWatchlist && !batchActivity[root]
			case "favorites":
				return !st.IsFavorite
			case "watchlist":
				return !st.InWatchlist
			case "trending", "popular":
				return !trending[root]
			}
			return false
		})
		watch, activity = batchWatch, batchActivity
		return selected, nil
	}, func(entries []catalog.ScheduleEntry) ([]catalog.ScheduleEntry, error) {
		titles := make([]core.Title, 0, len(entries))
		for _, entry := range entries {
			titles = append(titles, entry.Title)
		}
		visibilityDone := core.MeasureSearch(ctx, "visibility")
		visible, err := allowed(titles)
		visibilityDone()
		if err != nil {
			return nil, err
		}
		checkedVisibility = true
		eventsDone := core.MeasureSearch(ctx, "events")
		defer eventsDone()
		kept := entries[:0]
		for _, e := range entries {
			t := e.Title
			root := calendarRoot(t)
			st := watch[root]
			if !visible[t.Key] || t.Released.IsZero() && t.HomeReleased.IsZero() {
				continue
			}
			reason := ""
			if q.Personal {
				reason = personalReason(t, st, activity[root], picks[root], q.ExcludeFavorites)
				if reason == "" || q.Filter == "mine" && reason == "pick" || q.Filter == "picks" && reason != "pick" {
					continue
				}
			}
			air := t.Released.UTC()
			if t.Type == core.TypeMovie && !t.HomeReleased.IsZero() {
				air = t.HomeReleased.UTC()
			}
			date, localDate := air.Format(time.DateOnly), air.Format(time.DateOnly)
			event := frontend.ReleaseEvent{Key: t.Key, Type: string(t.Type), Title: t.Title, Date: date,
				Poster: t.PosterPath, Watched: watch[t.Key].ViewCount > 0, Badges: []string{}}
			if t.Type == core.TypeEpisode && episodeHasAirTime(e) || t.Type != core.TypeEpisode && q.Personal && !air.Equal(air.Truncate(24*time.Hour)) {
				event.AirAt, event.AirTime, event.AirTimezone = air, air.Format("15:04"), "UTC"
				localDate = air.In(location).Format(time.DateOnly)
			}
			if localDate < firstDate || localDate > lastDate {
				continue
			}
			// A pick is a suggestion, so a past one has nothing to offer. Past
			// episodes, premieres and movies the viewer follows stay, so the
			// calendar can be paged backwards.
			if reason == "pick" && localDate < today {
				continue
			}
			if t.ShowKey != 0 {
				event.Series, event.Title, event.Poster = t.ShowKey, t.ShowTitle, e.ShowPoster
				event.Season = t.Season
				if t.Type == core.TypeSeason {
					event.Type = "season_premiere"
				} else {
					event.Episode, event.EpisodeTitle = t.Episode, t.Title
				}
				switch {
				case t.Episode <= 1 && t.Season == 1:
					event.Badges = append(event.Badges, "series_premiere")
				case t.Episode <= 1:
					event.Badges = append(event.Badges, "season_premiere")
				}
				if e.SeasonEpisodes > 1 && t.Episode == e.SeasonEpisodes {
					event.Badges = append(event.Badges, "finale")
				}
			} else if e.ReleaseKind != "" {
				event.Badges = append(event.Badges, e.ReleaseKind)
			}
			if q.Personal {
				event.Reason, event.Card = reason, t
				aired := !air.After(now)
				if event.AirAt.IsZero() {
					aired = localDate <= today
				}
				event.Available = aired && e.Playable && t.Type != core.TypeSeason
			}
			out = append(out, event)
			kept = append(kept, e)
			if len(out) == maxEntries {
				break
			}
		}
		return kept, nil
	})
	if err != nil {
		return nil, err
	}
	if !checkedVisibility && q.LibraryID != "" {
		if _, err := allowed(nil); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// A saved show is an explicit follow, while an episode play (including a
// completed one) means the viewer is watching the series.
func personalReason(t core.Title, st core.WatchStatus, watching, picked, excludeFavorites bool) string {
	favorite := st.IsFavorite && !excludeFavorites
	show := t.Type == core.TypeEpisode || t.Type == core.TypeSeason
	switch {
	case show && (watching || st.ViewCount > 0 || st.ViewOffset > 0):
		return "watching"
	case show && favorite:
		return "following"
	case st.InWatchlist:
		return "watchlist"
	case t.Type == core.TypeMovie && favorite:
		return "favorite"
	case picked && (t.Type == core.TypeMovie || show && t.Season == 1 && (t.Type == core.TypeSeason || t.Episode == 1)):
		return "pick"
	default:
		return ""
	}
}

func calendarRoot(t core.Title) core.RatingKey {
	if t.ShowKey != 0 {
		return t.ShowKey
	}
	return t.Key
}

// calendarKeys gathers the batch of item and series IDs for watch data and
// the distinct roots for the follow check.
func calendarKeys(titles []core.Title) (keys, roots []core.RatingKey) {
	seen := map[core.RatingKey]bool{}
	for _, title := range titles {
		keys = append(keys, title.Key)
		root := calendarRoot(title)
		if !seen[root] {
			seen[root] = true
			roots = append(roots, root)
			if root != title.Key {
				keys = append(keys, root)
			}
		}
	}
	return keys, roots
}
