package calendar

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// ViewerWindow serves a dated client calendar from the same mirror and
// watch-state sources as the owner's calendar, under the current viewer policy.
func (s *Service) ViewerWindow(ctx context.Context, q frontend.ReleaseCalendarQuery, picks map[core.RatingKey]bool, allowed func([]core.Title) (map[core.RatingKey]bool, error), followed func([]core.RatingKey) (map[core.RatingKey]bool, error), userData func([]core.RatingKey) (map[core.RatingKey]core.WatchStatus, error)) ([]frontend.ReleaseEvent, error) {
	if q.Personal && q.Filter == "picks" && len(picks) == 0 {
		return nil, nil
	}
	mirror, ok := s.o.Catalog.(interface {
		CalendarWindow(context.Context, time.Time, time.Time, int, bool) ([]catalog.ScheduleEntry, error)
		CalendarTrendingKeys(context.Context) []core.RatingKey
	})
	if !ok {
		return nil, core.ErrNotAvailable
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
	entries, err := mirror.CalendarWindow(ctx, start, end, maxEntries, q.Personal)
	if err != nil {
		return nil, err
	}
	var titles []core.Title
	var keys, roots []core.RatingKey
	seen := map[core.RatingKey]bool{}
	for _, e := range entries {
		titles = append(titles, e.Title)
		keys = append(keys, e.Title.Key)
		root := calendarRoot(e.Title)
		if !seen[root] {
			seen[root] = true
			roots = append(roots, root)
			if root != e.Title.Key {
				keys = append(keys, root)
			}
		}
	}
	visible, err := allowed(titles)
	if err != nil {
		return nil, err
	}
	watch, err := userData(keys)
	if err != nil {
		return nil, err
	}
	var activity map[core.RatingKey]bool
	if q.Personal || q.Filter == "following" {
		activity, err = followed(roots)
		if err != nil {
			return nil, err
		}
	}
	trending := map[core.RatingKey]bool{}
	if q.Filter == "trending" || q.Filter == "popular" {
		for _, key := range mirror.CalendarTrendingKeys(ctx) {
			trending[key] = true
		}
	}
	now := s.o.Now()
	today := now.In(location).Format(time.DateOnly)
	firstDate, lastDate := q.Start.Format(time.DateOnly), q.End.Format(time.DateOnly)
	out := make([]frontend.ReleaseEvent, 0)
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
		switch q.Filter {
		case "following":
			if !st.IsFavorite && !st.InWatchlist && !activity[root] {
				continue
			}
		case "favorites":
			if !st.IsFavorite {
				continue
			}
		case "watchlist":
			if !st.InWatchlist {
				continue
			}
		case "trending", "popular":
			if !trending[root] {
				continue
			}
		}
		// Date-only episode metadata is stored at UTC midnight. A precise
		// timestamp in the mirror carries an instant, with UTC as its
		// source zone when the provider supplied no separate zone.
		air := t.Released.UTC()
		if t.Type == core.TypeMovie && !t.HomeReleased.IsZero() {
			air = t.HomeReleased.UTC()
		}
		date, localDate := air.Format(time.DateOnly), air.Format(time.DateOnly)
		event := frontend.ReleaseEvent{Key: t.Key, Type: string(t.Type), Title: t.Title, Date: date,
			Poster: t.PosterPath, Watched: watch[t.Key].ViewCount > 0, Badges: []string{}}
		if (t.Type == core.TypeEpisode || q.Personal) && !air.Equal(air.Truncate(24*time.Hour)) {
			event.AirAt, event.AirTime, event.AirTimezone = air, air.Format("15:04"), "UTC"
			localDate = air.In(location).Format(time.DateOnly)
		}
		if localDate < firstDate || localDate > lastDate {
			continue
		}
		if q.Personal && localDate < today && (reason == "pick" || t.Type != core.TypeMovie) {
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
	}
	slices.SortStableFunc(out, func(a, b frontend.ReleaseEvent) int {
		if n := strings.Compare(a.Date, b.Date); n != 0 {
			return n
		}
		if n := strings.Compare(a.Title, b.Title); n != 0 {
			return n
		}
		if a.Season != b.Season {
			return a.Season - b.Season
		}
		if a.Episode != b.Episode {
			return a.Episode - b.Episode
		}
		return strings.Compare(a.Key.String(), b.Key.String())
	})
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
