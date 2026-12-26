package vela

import (
	"cmp"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func offersCalendar(settings map[string]any) bool {
	enabled, set := settings["offerCalendar"].(bool)
	return !set || enabled
}

func (i *instance) calendar(w http.ResponseWriter, r *http.Request) {
	w, r = timeResponse(w, r, "viewer", "query", "candidates", "interest", "hydrate", "visibility", "events", "cards", "encode")
	ctx := frontend.WithLocalResponse(frontend.WithQuietIdentity(r.Context()))
	r = r.WithContext(ctx)
	viewerDone := frontend.MeasureSearch(ctx, "viewer")
	v, token, err := i.viewer(r)
	viewerDone()
	if err != nil {
		fail(w, err, r)
		return
	}
	queryDone := frontend.MeasureSearch(ctx, "query")
	settings, _ := i.velaSettings()
	if !offersCalendar(settings) || i.host.ReleaseCalendar == nil {
		problem(w, http.StatusNotFound, "not-found", "not_found")
		return
	}
	query := r.URL.Query()
	start, startErr := time.Parse(time.DateOnly, query.Get("start"))
	end, endErr := time.Parse(time.DateOnly, query.Get("end"))
	zone := query.Get("timezone")
	location, zoneErr := time.LoadLocation(zone)
	filter := "all"
	if query.Has("filter") {
		filter = query.Get("filter")
	}
	valid := startErr == nil && endErr == nil && !end.Before(start) && !end.After(start.AddDate(0, 0, 41)) &&
		zone != "" && zone != "Local" && zoneErr == nil && (filter == "all" || filter == "mine" || filter == "picks")
	queryDone()
	if !valid {
		problem(w, http.StatusBadRequest, "request", "invalid_request")
		return
	}
	rows, err := i.host.ReleaseCalendar(ctx, v, frontend.ReleaseCalendarQuery{
		Start: start, End: end, Location: location, Filter: filter,
		Personal: true, ExcludeFavorites: !offersFavorites(settings),
	})
	if err != nil {
		fail(w, err, r)
		return
	}
	slices.SortFunc(rows, func(a, b frontend.ReleaseEvent) int {
		return cmp.Or(cmp.Compare(calendarDate(a, location), calendarDate(b, location)),
			a.AirAt.Compare(b.AirAt), cmp.Compare(a.Card.Title, b.Card.Title), cmp.Compare(a.Key, b.Key))
	})
	titles := make([]frontend.Title, len(rows))
	for n, row := range rows {
		titles[n] = row.Card
	}
	cardsDone := frontend.MeasureSearch(ctx, "cards")
	wired, err := i.titles(r.WithContext(frontend.WithCalendarArtwork(frontend.WithStoredArtwork(ctx))), v, token, titles)
	cardsDone()
	if err != nil {
		fail(w, err, r)
		return
	}
	eventsDone := frontend.MeasureSearch(ctx, "events")
	events := make([]object, 0, len(rows))
	for n, row := range rows {
		if images, _ := wired[n]["artwork"].([]object); len(images) == 0 {
			delete(wired[n], "artwork")
		}
		event := object{"id": ids.RatingKeyGUID(row.Key), "date": calendarDate(row, location), "kind": row.Type,
			"title": wired[n], "reason": row.Reason, "watched": row.Watched, "available": row.Available}
		if !row.AirAt.IsZero() {
			event["airAt"] = row.AirAt
		}
		if row.Series != 0 {
			event["kind"] = "episode"
			showID := ids.RatingKeyGUID(row.Series)
			event["show"] = object{"id": showID, "name": row.Title}
			if row.Type == "season_premiere" || row.Episode == 1 {
				event["id"] = showID + ":premiere:" + strconv.Itoa(row.Season)
			}
			event["season"] = row.Season
			if row.Type == "episode" {
				event["episode"] = row.Episode
				if row.EpisodeTitle != "" {
					event["episodeName"] = row.EpisodeTitle
				}
			}
		}
		if len(row.Badges) > 0 {
			event["badges"] = row.Badges
		}
		events = append(events, event)
	}
	eventsDone()
	varyLanguage(w)
	cache(w, r, object{"events": events})
}

func calendarDate(row frontend.ReleaseEvent, location *time.Location) string {
	if !row.AirAt.IsZero() {
		return row.AirAt.In(location).Format(time.DateOnly)
	}
	return row.Date
}
