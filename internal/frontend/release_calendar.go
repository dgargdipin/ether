package frontend

import (
	"context"
	"time"
)

type ReleaseCalendarQuery struct {
	Start, End time.Time
	Location   *time.Location
	Filter     string
	LibraryID  string

	// Personal maps the dated window to a viewer's own interests and cached
	// Home picks. Filter is all, mine or picks in this mode.
	Personal         bool
	ExcludeFavorites bool
}

type ReleaseEvent struct {
	Key, Series     RatingKey
	Type, Title     string
	EpisodeTitle    string
	Season, Episode int
	Date            string // Source calendar date.
	AirAt           time.Time
	AirTime         string
	AirTimezone     string
	Poster          string
	Watched         bool
	Available       bool
	Reason          string
	Card            Title
	Badges          []string
}

type ReleaseCalendar func(context.Context, *Viewer, ReleaseCalendarQuery) ([]ReleaseEvent, error)
