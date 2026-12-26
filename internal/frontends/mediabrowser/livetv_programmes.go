package mediabrowser

import (
	"cmp"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/authhdr"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

const (
	mediaBrowserGuideHorizon  = 14 * 24 * time.Hour
	mediaBrowserGuideHistory  = 24 * time.Hour
	mediaBrowserGuideSpan     = mediaBrowserGuideHistory + mediaBrowserGuideHorizon
	mediaBrowserGuidePageSize = 1000
)

type programmeList []string

func (l *programmeList) UnmarshalJSON(data []byte) error {
	var values []string
	if err := json.Unmarshal(data, &values); err != nil {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		values = []string{value}
	}
	*l = values
	return nil
}

type programmeProjection struct {
	Fields, EnableImageTypes     programmeList
	EnableImages, EnableUserData *bool
	ImageTypeLimit               *int
}

type programmeQuery struct {
	programmeProjection
	ChannelIDs, Genres, GenreIDs, SortBy, SortOrder    programmeList
	MinStartDate, MaxStartDate, MinEndDate, MaxEndDate string
	SeriesTimerID                                      string
	Limit, StartIndex                                  *int
	IsMovie, IsSeries, IsSports, IsNews, IsKids        *bool
	IsAiring, HasAired, EnableTotalRecordCount         *bool
}

type programmeFlag struct {
	name, category string
	flag           **bool
}

func (q *programmeQuery) categoryFields() []programmeFlag {
	return []programmeFlag{
		{"IsMovie", "movie", &q.IsMovie}, {"IsSeries", "series", &q.IsSeries},
		{"IsSports", "sports", &q.IsSports}, {"IsNews", "news", &q.IsNews},
		{"IsKids", "kids", &q.IsKids},
	}
}

func (q *programmeQuery) categoryFilter() frontend.LiveGuideFilter {
	var filter frontend.LiveGuideFilter
	for _, field := range q.categoryFields() {
		if *field.flag == nil {
			continue
		}
		if **field.flag {
			filter.IncludeCategories = append(filter.IncludeCategories, field.category)
		} else {
			filter.ExcludeCategories = append(filter.ExcludeCategories, field.category)
		}
	}
	return filter
}

func getProgrammeQuery(r *http.Request) (programmeQuery, error) {
	var q programmeQuery
	values := r.URL.Query()
	for _, field := range []struct {
		name string
		into *programmeList
	}{
		{"ChannelIds", &q.ChannelIDs}, {"GenreIds", &q.GenreIDs}, {"Genres", &q.Genres},
		{"SortBy", &q.SortBy}, {"SortOrder", &q.SortOrder}, {"Fields", &q.Fields},
		{"EnableImageTypes", &q.EnableImageTypes},
	} {
		*field.into = route.Query(values, field.name)
	}
	for _, field := range []struct {
		name string
		into *string
	}{
		{"MinStartDate", &q.MinStartDate}, {"MaxStartDate", &q.MaxStartDate},
		{"MinEndDate", &q.MinEndDate}, {"MaxEndDate", &q.MaxEndDate},
		{"SeriesTimerId", &q.SeriesTimerID},
	} {
		value, _, valid := route.SingleQuery(values, field.name)
		if !valid {
			return q, frontend.ErrLiveGuideQuery
		}
		*field.into = value
	}
	for _, field := range []struct {
		name string
		into **int
	}{{"Limit", &q.Limit}, {"StartIndex", &q.StartIndex}, {"ImageTypeLimit", &q.ImageTypeLimit}} {
		value, present, valid := route.SingleQuery(values, field.name)
		if present {
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if !valid || err != nil {
				return q, frontend.ErrLiveGuideQuery
			}
			*field.into = &n
		}
	}
	fields := append(q.categoryFields(),
		programmeFlag{name: "IsAiring", flag: &q.IsAiring},
		programmeFlag{name: "HasAired", flag: &q.HasAired},
		programmeFlag{name: "EnableImages", flag: &q.EnableImages},
		programmeFlag{name: "EnableUserData", flag: &q.EnableUserData},
		programmeFlag{name: "EnableTotalRecordCount", flag: &q.EnableTotalRecordCount},
	)
	for _, field := range fields {
		value, present, valid := route.SingleQuery(values, field.name)
		if present {
			flag, err := strconv.ParseBool(strings.ToLower(strings.TrimSpace(value)))
			if !valid || err != nil {
				return q, frontend.ErrLiveGuideQuery
			}
			*field.flag = &flag
		}
	}
	return q, nil
}

func splitProgrammeList(values []string, separators string) []string {
	var result []string
	for _, value := range values {
		for _, part := range strings.FieldsFunc(value, func(r rune) bool { return strings.ContainsRune(separators, r) }) {
			if part = strings.TrimSpace(part); part != "" {
				result = append(result, part)
			}
		}
	}
	return result
}

func programmeQueryList(r *http.Request, name string) []string {
	return splitProgrammeList(route.Query(r.URL.Query(), name), ",")
}

func parseProgrammeDate(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t.UTC(), nil
	}
	// Jellyfin treats an ISO timestamp without an offset as UTC.
	return time.Parse("2006-01-02T15:04:05", value)
}

func guideCoverage(now time.Time) (time.Time, time.Time) {
	return now.Add(-mediaBrowserGuideHistory), now.Add(mediaBrowserGuideHorizon)
}

func guideQuery(r *http.Request, query *programmeQuery, now time.Time) (frontend.LiveGuidePageQuery, error) {
	f := query.categoryFilter()
	for _, date := range []struct {
		raw  string
		into *time.Time
	}{
		{query.MinStartDate, &f.MinStart}, {query.MaxStartDate, &f.MaxStart},
		{query.MinEndDate, &f.MinEnd}, {query.MaxEndDate, &f.MaxEnd},
	} {
		t, err := parseProgrammeDate(date.raw)
		if err != nil {
			return frontend.LiveGuidePageQuery{}, frontend.ErrLiveGuideQuery
		}
		*date.into = t
	}
	if (!f.MaxStart.IsZero() && f.MaxStart.Before(f.MinStart)) ||
		(!f.MaxEnd.IsZero() && f.MaxEnd.Before(f.MinEnd)) {
		return frontend.LiveGuidePageQuery{}, frontend.ErrLiveGuideQuery
	}
	f.AirTime, f.IsAiring, f.HasAired = now, query.IsAiring, query.HasAired
	f.Genres = splitProgrammeList(query.Genres, ",|")
	for _, id := range splitProgrammeList(query.GenreIDs, ",") {
		if f.GenreIDs == nil {
			f.GenreIDs = make(map[string]bool)
		}
		f.GenreIDs[strings.ToLower(strings.ReplaceAll(unbraceProgrammeGUID(id), "-", ""))] = true
	}

	from, until := guideScanRange(f, now)
	if until.Sub(from) > mediaBrowserGuideSpan+time.Millisecond {
		return frontend.LiveGuidePageQuery{}, frontend.ErrLiveGuideQuery
	}
	return frontend.LiveGuidePageQuery{
		LiveGuideQuery: frontend.LiveGuideQuery{From: from, Until: until, Device: device(r), SkipImages: !query.imagesEnabled()},
		Filter:         f,
	}, nil
}

func guideScanRange(f frontend.LiveGuideFilter, now time.Time) (time.Time, time.Time) {
	history, horizon := guideCoverage(now)
	from, until := f.MinStart, f.MaxStart
	// The host reads overlap windows using millisecond timestamps. Include
	// the boundary millisecond, then apply the exact inclusive predicates.
	minEnd, maxEnd := f.MinEnd, f.MaxEnd
	if f.HasAired != nil {
		if *f.HasAired {
			maxEnd = earlierBound(maxEnd, now)
		} else if now.After(minEnd) {
			minEnd = now
		}
	}
	if f.IsAiring != nil && *f.IsAiring {
		until = earlierBound(until, now)
		if now.After(minEnd) {
			minEnd = now
		}
	}
	if !minEnd.IsZero() && minEnd.Add(-time.Millisecond).After(from) {
		from = minEnd.Add(-time.Millisecond)
	}
	until = earlierBound(until, maxEnd)
	if from.IsZero() {
		switch {
		case !until.IsZero() && until.Before(history):
			from = until.Add(-mediaBrowserGuideHistory)
		case !until.IsZero():
			from, until = history, minTime(until, horizon)
		case f.IsAiring != nil && !*f.IsAiring:
			from = history
		default:
			from = now.Add(-time.Millisecond)
		}
	}
	if until.IsZero() {
		until = minTime(horizon, from.Add(mediaBrowserGuideSpan))
		if !from.Before(until) {
			// Explicit dates may target provider data beyond the default range.
			until = from.Add(mediaBrowserGuideHistory)
		}
	} else {
		until = until.Add(time.Nanosecond)
	}
	if !from.Before(until) {
		// An airing can start before MaxStart and end after MinEnd even when
		// those bounds cross. Every such airing overlaps this instant.
		until = from.Add(time.Millisecond)
	}
	return from, until
}

func earlierBound(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func unbraceProgrammeGUID(id string) string {
	if len(id) > 2 && id[0] == '{' && id[len(id)-1] == '}' {
		return id[1 : len(id)-1]
	}
	return id
}

func (p programmeProjection) imagesEnabled() bool {
	return (p.EnableImages == nil || *p.EnableImages) &&
		(p.ImageTypeLimit == nil || *p.ImageTypeLimit != 0) &&
		(p.wantsImage("Primary") || p.wantsImage("Backdrop"))
}

func (p programmeProjection) wantsImage(kind string) bool {
	types := splitProgrammeList(p.EnableImageTypes, ",")
	return len(types) == 0 || containsFold(types, kind)
}

func containsFold(values []string, key string) bool {
	return slices.ContainsFunc(values, func(value string) bool { return strings.EqualFold(value, key) })
}

func writeGuideQueryError(w http.ResponseWriter, err error) {
	if errors.Is(err, frontend.ErrLiveGuideQuery) {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	w.Header().Set("Retry-After", "1")
	http.Error(w, "Unavailable", http.StatusServiceUnavailable)
}

type programmeOrder struct {
	key        string
	descending bool
}

func programmeOrdering(query programmeQuery) []programmeOrder {
	keys, directions := splitProgrammeList(query.SortBy, ","), splitProgrammeList(query.SortOrder, ",")
	var ordering []programmeOrder
	for n, key := range keys {
		switch strings.ToLower(key) {
		case "startdate", "enddate", "name", "sortname", "channelnumber", "channelname", "runtime":
			descending := len(directions) > 0 && strings.EqualFold(directions[min(n, len(directions)-1)], "Descending")
			ordering = append(ordering, programmeOrder{strings.ToLower(key), descending})
		}
	}
	if len(ordering) == 1 && ordering[0] == (programmeOrder{key: "startdate"}) {
		return nil // The guide reader already emits this order.
	}
	return ordering
}

type programmeRow struct {
	frontend.LiveProgramme
	channel frontend.LiveChannel
}

func sortProgrammeRows(rows []programmeRow, ordering []programmeOrder) {
	slices.SortStableFunc(rows, func(a, b programmeRow) int {
		for _, order := range ordering {
			var result int
			switch order.key {
			case "startdate":
				result = a.Start.Compare(b.Start)
			case "enddate":
				result = a.End.Compare(b.End)
			case "name", "sortname":
				result = cmp.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
			case "channelname":
				result = cmp.Compare(strings.ToLower(a.channel.Name), strings.ToLower(b.channel.Name))
			case "channelnumber":
				result = cmp.Compare(a.channel.Number, b.channel.Number)
			case "runtime":
				result = cmp.Compare(a.End.Sub(a.Start), b.End.Sub(b.Start))
			}
			if result != 0 {
				if order.descending {
					return -result
				}
				return result
			}
		}
		return 0
	})
}

func rankAiringProgrammes(rows []programmeRow) {
	score := func(row programmeRow) int {
		points := 0
		if row.channel.Favorite {
			points += 3
		}
		if row.Live {
			points++
		}
		if row.Premiere && row.InCategory("series") {
			points++
		}
		return points
	}
	slices.SortStableFunc(rows, func(a, b programmeRow) int {
		if day := a.Start.UTC().Truncate(24 * time.Hour).Compare(b.Start.UTC().Truncate(24 * time.Hour)); day != 0 {
			return day
		}
		return cmp.Compare(score(b), score(a))
	})
}

// readProgrammePages traverses start-ordered overlap windows. The client
// offset and row budget can cross any number of host fetches.
func (i *instance) readProgrammePages(r *http.Request, viewer *frontend.Viewer, q frontend.LiveGuidePageQuery, offset, limit int, count bool, fetchSize int) ([]programmeRow, int, error) {
	pager, ok := i.host.LiveTV.(frontend.LiveGuidePager)
	if !ok {
		return nil, 0, frontend.ErrNotAvailable
	}
	var rows []programmeRow
	total, skip, remaining := 0, offset, limit
	countLimit := 0
	if count && limit >= 0 && limit <= fetchSize {
		// The count covers the requested page even beyond the first count
		// window. Ask for one extra match so clients can continue.
		countLimit = max(1025, min(offset, math.MaxInt-limit-1)+limit+1)
	}
	for from := q.From; from.Before(q.Until) && (remaining != 0 || count && (countLimit == 0 || total < countLimit)); {
		window := q
		window.From, window.Until = from, minTime(q.Until, from.Add(frontend.MaxLiveGuideSpan))
		if from.After(q.From) && from.After(window.Filter.MinStart) {
			// A programme spanning a split belongs to the first window.
			window.Filter.MinStart = from
		}
		window.Offset = skip
		window.CountOnly = remaining == 0
		if countLimit > 0 {
			window.CountLimit = countLimit - total
		}
		for {
			window.Limit = fetchSize
			if remaining > 0 {
				window.Limit = min(window.Limit, remaining)
			}
			window.StopAtLimit = !count && remaining > 0 && remaining <= fetchSize
			page, err := pager.GuidePage(r.Context(), viewer, window)
			if err != nil {
				return nil, 0, err
			}
			if window.Snapshot == "" {
				total += page.Total
				skip = max(0, skip-page.Total)
			}
			for _, p := range page.Items {
				rows = append(rows, programmeRow{p, page.Channels[p.ChannelID]})
			}
			if remaining > 0 {
				remaining -= len(page.Items)
			}
			if !page.More || remaining == 0 {
				break
			}
			if page.Snapshot == "" || len(page.Items) == 0 {
				return nil, 0, frontend.ErrLiveGuideStale
			}
			window.Offset += len(page.Items)
			window.Snapshot = page.Snapshot
		}
		from = window.Until
	}
	return rows, total, nil
}

func (i *instance) writeProgrammePages(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer, q frontend.LiveGuidePageQuery, query programmeQuery, ranked bool) {
	offset, limit := 0, -1
	if query.StartIndex != nil {
		offset = max(0, *query.StartIndex)
	}
	if query.Limit != nil {
		limit = max(-1, *query.Limit)
	}
	count := query.EnableTotalRecordCount == nil || *query.EnableTotalRecordCount
	order := programmeOrdering(query)
	reorder := limit != 0 && (ranked || len(order) > 0)
	readOffset, readLimit := offset, limit
	if reorder {
		readOffset, readLimit = 0, -1
	}
	rows, total, err := i.readProgrammePages(r, viewer, q, readOffset, readLimit, count, mediaBrowserGuidePageSize)
	if err != nil {
		writeGuideQueryError(w, err)
		return
	}
	if reorder {
		sortProgrammeRows(rows, order)
		if ranked {
			rankAiringProgrammes(rows)
		}
		rows = paging.Slice(rows, offset, limit)
	}
	items := make([]any, 0, len(rows))
	token := authhdr.MediaBrowserToken(r)
	for _, row := range rows {
		if item, ok := i.projectProgramme(r, token, row.LiveProgramme, row.channel, query.programmeProjection); ok {
			items = append(items, item)
		}
	}
	if !count {
		total = len(items)
	}
	jsonReply(w, i.queryResult(items, total, offset))
}
