package silo

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func invalidQuery(w http.ResponseWriter, field, detail string) {
	validationFailure(w, "query."+field, "invalid", detail)
}

func validationFailure(w http.ResponseWriter, location, code, detail string) {
	requestID, err := controlCommandID()
	if err != nil {
		http.Error(w, "Validation failed", http.StatusUnprocessableEntity)
		return
	}
	w.Header().Set("X-Request-ID", requestID)
	problemReply(w, http.StatusUnprocessableEntity, map[string]any{
		"type":  "https://siloserver.org/docs/api/v2/problems/validation_failed",
		"title": "Validation failed", "status": http.StatusUnprocessableEntity, "detail": detail,
		"instance": "urn:silo:request:" + requestID,
		"errors":   []map[string]string{{"location": location, "code": code, "detail": detail}},
	})
}

func (i *instance) calendar(w http.ResponseWriter, r *http.Request) {
	v, token, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if r.Header.Get("X-Profile-Id") == "" {
		validationFailure(w, "header.x-profile-id", "required", "The X-Profile-Id header is required.")
		return
	}
	q := r.URL.Query()
	start, err := time.Parse(time.DateOnly, q.Get("start"))
	if err != nil {
		invalidQuery(w, "start", "expected a calendar date, YYYY-MM-DD")
		return
	}
	end, err := time.Parse(time.DateOnly, q.Get("end"))
	switch {
	case err != nil:
		invalidQuery(w, "end", "expected a calendar date, YYYY-MM-DD")
		return
	case end.Before(start):
		invalidQuery(w, "end", "end must not be before start")
		return
	case end.Sub(start) > 30*24*time.Hour:
		invalidQuery(w, "end", "the window cannot exceed 31 days")
		return
	}
	filter := q.Get("filter")
	switch filter {
	case "", "all", "everything", "following", "favorites", "watchlist", "popular", "trending":
	default:
		invalidQuery(w, "filter", "unknown calendar filter")
		return
	}
	location := time.UTC
	if zone := q.Get("timezone"); zone != "" {
		location, err = time.LoadLocation(zone)
		if err != nil {
			invalidQuery(w, "timezone", "expected an IANA time zone name")
			return
		}
	}
	view := ""
	if library := q.Get("library_id"); library != "" {
		view, err = i.nativeID(r.Context(), "library", library)
		if err != nil {
			invalidQuery(w, "library_id", "expected a library id")
			return
		}
	}
	if i.host.ReleaseCalendar == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	rows, err := i.host.ReleaseCalendar(r.Context(), v, frontend.ReleaseCalendarQuery{Start: start, End: end, Filter: filter, Location: location, LibraryID: view})
	if errors.Is(err, frontend.ErrNotFound) {
		notFound(w)
		return
	}
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	type localEvent struct {
		frontend.ReleaseEvent
		localDate string
	}
	localRows := make([]localEvent, 0, len(rows))
	for _, row := range rows {
		localDate := row.Date
		if !row.AirAt.IsZero() {
			localDate = row.AirAt.In(location).Format(time.DateOnly)
		}
		if localDate >= q.Get("start") && localDate <= q.Get("end") {
			localRows = append(localRows, localEvent{row, localDate})
		}
	}
	slices.SortStableFunc(localRows, func(a, b localEvent) int {
		if date := strings.Compare(a.localDate, b.localDate); date != 0 {
			return date
		}
		if a.AirAt.IsZero() != b.AirAt.IsZero() {
			if a.AirAt.IsZero() {
				return 1
			}
			return -1
		}
		return a.AirAt.Compare(b.AirAt)
	})
	type day struct {
		Date  string           `json:"date"`
		Items []map[string]any `json:"items"`
	}
	days := []day{}
	var titles []frontend.Title
	seenArt := map[frontend.RatingKey]bool{}
	for _, row := range localRows {
		key, typ := row.Key, frontend.TypeMovie
		if row.Series != 0 {
			key, typ = row.Series, frontend.TypeShow
		}
		if !seenArt[key] {
			seenArt[key] = true
			titles = append(titles, frontend.Title{Key: key, Type: typ, PosterPath: row.Poster})
		}
	}
	art := i.sectionArtwork(r, v, token, titles)
	for _, row := range localRows {
		item := map[string]any{
			"content_id": ids.RatingKeyGUID(row.Key), "type": row.Type, "title": row.Title,
			"air_date": row.Date, "local_air_date": row.localDate, "watched": row.Watched, "badges": nonNil(row.Badges),
		}
		if row.AirTime != "" {
			item["air_time"] = row.AirTime
		}
		if row.AirTimezone != "" {
			item["air_timezone"] = row.AirTimezone
		}
		if !row.AirAt.IsZero() {
			item["air_at"] = collectionTime(row.AirAt)
		}
		key := row.Key
		if row.Series != 0 {
			key = row.Series
			item["series_id"], item["season_number"] = ids.RatingKeyGUID(row.Series), row.Season
		}
		if row.Episode != 0 {
			item["episode_number"], item["episode_title"] = row.Episode, row.EpisodeTitle
		}
		artwork := map[string]any{}
		i.paintCatalogArtwork(r, art[key], artwork)
		for _, field := range []string{"poster_url", "poster_thumbhash"} {
			if val := artwork[field]; val != nil {
				item[field] = val
			}
		}
		if len(days) == 0 || days[len(days)-1].Date != row.localDate {
			days = append(days, day{Date: row.localDate})
		}
		days[len(days)-1].Items = append(days[len(days)-1].Items, item)
	}
	reply(w, 200, map[string]any{"events": days})
}
