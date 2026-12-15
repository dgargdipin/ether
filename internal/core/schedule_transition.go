package core

import (
	"slices"
	"time"
)

// NextTransition returns the first instant after now at which Allows changes,
// or zero if the schedule has no future change. Only local hour boundaries,
// date-filter edges and UTC offset changes can change the answer.
func (s *Schedule) NextTransition(now time.Time) time.Time {
	if s.IsZero() {
		return time.Time{}
	}

	var hours []int
	week := time.Date(2024, 1, 7, 0, 0, 0, 0, time.UTC)
	previous := s.allowsWeekTime(week.Add(-time.Hour))
	hasOpenHour := previous
	for hour := 0; hour < 7*24; hour++ {
		open := s.allowsWeekTime(week.Add(time.Duration(hour) * time.Hour))
		hasOpenHour = hasOpenHour || open
		if open != previous && !slices.Contains(hours, hour%24) {
			hours = append(hours, hour%24)
		}
		previous = open
	}
	if !hasOpenHour {
		return time.Time{}
	}
	slices.Sort(hours)

	// The Gregorian weekday/calendar pattern repeats every 400 years.
	// One-off range edges start a fresh search. Moving holidays can vary
	// across Gregorian cycles, so search the supported four-digit years.
	lastYear := now.Year() + 400
	datesEnd := 0
	allDatesEnd := len(s.Dates) != 0
	for _, r := range s.Dates {
		if r.Yearly || r.To == "" {
			allDatesEnd = false
		} else if to, err := time.Parse(time.DateOnly, r.To); err == nil {
			datesEnd = max(datesEnd, to.AddDate(0, 0, 1).Year())
		}
		if !r.Yearly {
			for _, date := range []string{r.From, r.To} {
				if edge, err := time.Parse(time.DateOnly, date); err == nil {
					lastYear = max(lastYear, edge.Year()+401)
				}
			}
		}
	}
	if len(s.Holidays) != 0 {
		lastYear = max(lastYear, 9999)
	}
	if allDatesEnd {
		lastYear = min(lastYear, datesEnd)
	}

	loc := now.Location()
	open := s.Allows(now)
	var edges []time.Time
	edgeYear := -1
	for at := now; at.Year() <= lastYear; {
		_, offset := at.Zone()
		_, zoneEnd := at.ZoneBounds()
		if !zoneEnd.IsZero() && !zoneEnd.After(at) {
			// The POSIX rule lookup can report a synthetic year end
			// one day early in a leap year. Resume at the next UTC day.
			zoneEnd = at.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
		}
		local := at.UTC().Add(time.Duration(offset) * time.Second)
		if local.Year() != edgeYear {
			edgeYear = local.Year()
			edges = s.dateEdges(edgeYear)
		}

		var next time.Time
		for _, edge := range edges {
			if edge.After(local) {
				next = edge
				break
			}
		}
		if len(hours) != 0 && s.allowsDate(at) {
			today := civil(local).time()
			hourEdge := today.AddDate(0, 0, 1).Add(time.Duration(hours[0]) * time.Hour)
			for _, hour := range hours {
				if candidate := today.Add(time.Duration(hour) * time.Hour); candidate.After(local) {
					hourEdge = candidate
					break
				}
			}
			if next.IsZero() || hourEdge.Before(next) {
				next = hourEdge
			}
		}
		if next.IsZero() {
			// A rollback can re-enter a date that has just ended.
			if !zoneEnd.After(at) || zoneEnd.Sub(at) > 48*time.Hour {
				return time.Time{}
			}
		} else {
			next = next.Add(-time.Duration(offset) * time.Second)
		}
		// An offset change can skip an edge, repeat one, or itself change
		// the active hour/date. Re-evaluate at that instant using the new offset.
		if zoneEnd.After(at) && (next.IsZero() || zoneEnd.Before(next)) {
			next = zoneEnd
		}
		at = next.In(loc)
		if s.Allows(at) != open {
			return at
		}
	}
	return time.Time{}
}

// dateEdges lists civil midnights (represented in UTC) where a date filter
// can change. One-off edges can lie years ahead and require no daily scan.
func (s *Schedule) dateEdges(year int) []time.Time {
	var edges []time.Time
	filterMonths := len(s.Months) != 0 && !allScheduleMonths(s.Months)
	if filterMonths {
		for _, month := range s.Months {
			start := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC)
			edges = append(edges, start, start.AddDate(0, 1, 0))
		}
	}
	for _, r := range s.Dates {
		if !r.Yearly {
			if from, err := time.Parse(time.DateOnly, r.From); err == nil {
				edges = append(edges, from)
			}
			if to, err := time.Parse(time.DateOnly, r.To); err == nil {
				edges = append(edges, to.AddDate(0, 0, 1))
			}
			continue
		}
		from, errFrom := time.Parse("01-02", r.From)
		to, errTo := time.Parse("01-02", r.To)
		if errFrom == nil && errTo == nil {
			start := time.Date(year, from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
			end := time.Date(year, to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)
			if end.Month() == to.Month() {
				end = end.AddDate(0, 0, 1)
			}
			edges = append(edges, start, end)
		}
	}
	for _, id := range s.Holidays {
		for y := year - 1; y <= year; y++ {
			for _, window := range HolidayWindows(id, y) {
				edges = append(edges, window.From.time(), window.To.add(1).time())
			}
		}
	}
	if len(s.Holidays) != 0 || slices.ContainsFunc(s.Dates, func(r DateRange) bool { return r.Yearly }) ||
		filterMonths {
		edges = append(edges, time.Date(year+1, 1, 1, 0, 0, 0, 0, time.UTC))
	}
	slices.SortFunc(edges, time.Time.Compare)
	return edges
}

func allScheduleMonths(months []int) bool {
	for month := 1; month <= 12; month++ {
		if !slices.Contains(months, month) {
			return false
		}
	}
	return true
}
