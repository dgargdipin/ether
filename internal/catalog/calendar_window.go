package catalog

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// CalendarTrendingKeys reads the same persisted weekly TMDB charts as the
// discovery rows. A calendar read never refreshes those charts synchronously.
func (c *Catalog) CalendarTrendingKeys(ctx context.Context) ([]core.RatingKey, error) {
	var keys []core.RatingKey
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		chart, err := c.readTrend(ctx, "trending_week", typ)
		if !chart.fetched.IsZero() && c.now().Sub(chart.fetched) > trendMaxAge {
			continue
		}
		if err != nil {
			c.log.WarnContext(ctx, "calendar trend read failed", "type", typ, "error", err)
			return nil, core.ErrNotAvailable
		}
		if chart.fetched.IsZero() {
			continue
		}
		for _, title := range chart.items {
			keys = append(keys, title.Key)
		}
	}
	return keys, nil
}

// CalendarWindow reads dated mirror entries using indexed date ranges.
// The limit is applied after interest and effective schedule selection.
func (c *Catalog) CalendarWindow(ctx context.Context, from, until time.Time, limit int, movieFallback bool, selectTitles func([]core.Title) ([]core.Title, error)) ([]ScheduleEntry, error) {
	return c.CalendarWindowSelected(ctx, from, until, limit, movieFallback, selectTitles, nil)
}

// CalendarWindowSelected also lets the caller filter hydrated, projected
// entries before they count toward the merged window's limit.
func (c *Catalog) CalendarWindowSelected(ctx context.Context, from, until time.Time, limit int, movieFallback bool, selectTitles func([]core.Title) ([]core.Title, error), selectEntries func([]ScheduleEntry) ([]ScheduleEntry, error)) ([]ScheduleEntry, error) {
	if !until.After(from) || limit <= 0 {
		return nil, nil
	}

	scans := []calendarDateScan{
		{c.calendarTitleWindow("episode", "catalog_titles_episode_date_asc", ""), core.TypeEpisode, false},
		{`SELECT ` + prefixedCols("t") + `,p.air_ts FROM catalog_episode_provider_air p
		  ` + c.calendarTitleJoin("p.key") + ` WHERE p.air_ts<>0
		  AND p.air_ts<? AND (p.air_ts,p.key)>(?,?) AND t.type='episode' AND t.adult=0
		  ORDER BY p.air_ts,p.key`, core.TypeEpisode, false},
		{c.calendarTitleWindow("season", "catalog_calendar_season_date", " AND t.season>0"), core.TypeSeason, false},
		{`SELECT ` + prefixedCols("t") + `,h.earliest_ts FROM catalog_home_release h
		  ` + c.calendarTitleJoin("h.key") + ` WHERE h.checked=1 AND h.earliest_ts>0
		  AND h.earliest_ts<? AND (h.earliest_ts,h.key)>(?,?) AND t.type='movie' AND t.adult=0
		  ORDER BY h.earliest_ts,h.key`, core.TypeMovie, false},
	}
	if movieFallback {
		scans = append(scans, calendarDateScan{c.calendarTitleWindow("movie", "catalog_calendar_movies", `
			AND NOT EXISTS (SELECT 1 FROM catalog_home_release h WHERE h.key=t.key AND h.checked=1 AND h.earliest_ts>0 LIMIT 1 OFFSET 0)`),
			core.TypeMovie, false})
	}
	if c.canProjectAlternateOrders() {
		scans = append(scans,
			calendarDateScan{c.calendarProviderWindow("catalog_order_episodes", "episode_key"), core.TypeEpisode, true},
			calendarDateScan{c.calendarProviderWindow("catalog_order_seasons", "season_key"), core.TypeSeason, true})
	}

	// Read each date source once. Applying the response limit here would
	// discard later matches when the viewer filters out earlier candidates.
	pages := make(map[core.MediaType][]calendarCandidate)
	var titles []core.Title
	seen := make(map[core.RatingKey]bool)
	done := core.MeasureSearch(ctx, "candidates")
	for _, scan := range scans {
		low, high := any(from.Unix()), any(until.Unix())
		if scan.provider {
			low, high = orderDateBound(from), orderDateBound(until)
		}
		page, err := c.calendarDateRows(ctx, scan.sql, low, high, scan.provider)
		if err != nil {
			done()
			return nil, err
		}
		pages[scan.kind] = append(pages[scan.kind], page...)
		for _, row := range page {
			if !seen[row.title.Key] {
				seen[row.title.Key] = true
				titles = append(titles, row.title)
			}
		}
	}
	done()
	if len(titles) == 0 {
		return nil, nil
	}
	entries, err := c.calendarWindowBatch(ctx, from, until, pages, titles, selectTitles)
	if err != nil {
		return nil, err
	}
	if selectEntries != nil && len(entries) > 0 {
		entries, err = selectEntries(entries)
		if err != nil {
			return nil, err
		}
	}
	return entries[:min(len(entries), limit)], nil
}

// CalendarRootsWindow reads the dated window of the given series and movies
// only. A viewer's own calendar starts from what that viewer follows, so the
// read grows with those interests and never with how many mirrored titles
// happen to have a date in the window. Series dates come straight from the
// effective schedule (chosen order, provider air times and date locks), the
// same rows the window path matches its candidates against.
func (c *Catalog) CalendarRootsWindow(ctx context.Context, from, until time.Time, limit int, movieFallback bool, roots []core.RatingKey, selectTitles func([]core.Title) ([]core.Title, error), selectEntries func([]ScheduleEntry) ([]ScheduleEntry, error)) ([]ScheduleEntry, error) {
	if !until.After(from) || limit <= 0 {
		return nil, nil
	}
	var shows, movies []core.RatingKey
	for _, key := range uniqueRatingKeys(roots) {
		switch key.Kind() {
		case core.KindShow:
			shows = append(shows, key)
		case core.KindMovie:
			movies = append(movies, key)
		}
	}
	if len(shows) == 0 && len(movies) == 0 {
		return nil, nil
	}
	done := core.MeasureSearch(ctx, "candidates")
	var candidates []scheduledTitle
	if len(shows) > 0 {
		scope, args, err := c.calendarEpisodeScope(ctx, shows)
		if err != nil {
			done()
			return nil, err
		}
		rows, err := c.effectiveScheduleRows(ctx, scope+scheduledEpisodesSQL+` AND e.air_ts>=? AND e.air_ts<?
			UNION ALL `+c.scheduledPremieresSQL(` AND air.air_ts>=? AND air.air_ts<?`),
			append(args, from.Unix(), until.Unix(), from.Unix(), until.Unix())...)
		if err != nil {
			done()
			return nil, err
		}
		candidates = append(candidates, rows...)
	}
	if len(movies) > 0 {
		rows, err := c.calendarRootMovies(ctx, movies, from, until, movieFallback)
		if err != nil {
			done()
			return nil, err
		}
		candidates = append(candidates, rows...)
	}
	done()
	if selectTitles != nil && len(candidates) > 0 {
		var titles []core.Title
		seen := make(map[core.RatingKey]bool, len(candidates))
		for _, row := range candidates {
			if !seen[row.title.Key] {
				seen[row.title.Key] = true
				titles = append(titles, row.title)
			}
		}
		selected, err := selectTitles(titles)
		if err != nil {
			return nil, err
		}
		keep := make(map[core.RatingKey]bool, len(selected))
		for _, title := range selected {
			keep[title.Key] = true
		}
		candidates = slices.DeleteFunc(candidates, func(row scheduledTitle) bool { return !keep[row.title.Key] })
	}
	entries, err := c.calendarScheduledEntries(ctx, candidates)
	if err != nil {
		return nil, err
	}
	if selectEntries != nil && len(entries) > 0 {
		entries, err = selectEntries(entries)
		if err != nil {
			return nil, err
		}
	}
	return entries[:min(len(entries), limit)], nil
}

// calendarRootMovies reads the given movies' calendar dates by primary key:
// the earliest checked home release, and with movieFallback the release
// date of a movie that has no home release date yet.
func (c *Catalog) calendarRootMovies(ctx context.Context, movies []core.RatingKey, from, until time.Time, movieFallback bool) ([]scheduledTitle, error) {
	home, args := c.keyMembership("h.key", false, movies)
	query := `SELECT ` + prefixedCols("t") + `,h.earliest_ts FROM catalog_home_release h` + c.calendarTitleJoin("h.key") + `
		WHERE ` + home + ` AND h.checked=1 AND h.earliest_ts>=? AND h.earliest_ts<? AND t.type='movie' AND t.adult=0`
	args = append(args, from.Unix(), until.Unix())
	if movieFallback {
		released, keyArgs := c.keyMembership("t.key", false, movies)
		query += `
		UNION ALL
		SELECT ` + prefixedCols("t") + `,t.released_ts FROM catalog_titles t
		WHERE ` + released + ` AND t.type='movie' AND t.release_known=1 AND t.adult=0
		AND t.released_ts>=? AND t.released_ts<?
		AND NOT EXISTS (SELECT 1 FROM catalog_home_release h WHERE h.key=t.key AND h.checked=1 AND h.earliest_ts>0 LIMIT 1 OFFSET 0)`
		args = append(append(args, keyArgs...), from.Unix(), until.Unix())
	}
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []scheduledTitle
	for rows.Next() {
		var row scheduledTitle
		t, err := scanTitle(rows, &row.air)
		if err != nil {
			return nil, err
		}
		row.title = t.t
		out = append(out, row)
	}
	return out, rows.Err()
}

type calendarDateScan struct {
	sql      string
	kind     core.MediaType
	provider bool
}

func (c *Catalog) calendarWindowBatch(ctx context.Context, from, until time.Time, pages map[core.MediaType][]calendarCandidate, titles []core.Title, selectTitles func([]core.Title) ([]core.Title, error)) ([]ScheduleEntry, error) {
	var err error
	if selectTitles != nil {
		titles, err = selectTitles(titles)
		if err != nil {
			return nil, err
		}
	}
	selected := make(map[core.MediaType][]core.Title)
	for _, title := range titles {
		selected[title.Type] = append(selected[title.Type], title)
	}
	var candidates []scheduledTitle
	for kind, titles := range selected {
		matched, err := c.calendarDateMatches(ctx, kind, pages[kind], titles, from, until)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, matched...)
	}
	return c.calendarScheduledEntries(ctx, candidates)
}

// calendarScheduledEntries orders the matched candidates by their effective
// date and hydrates them with batched reads.
func (c *Catalog) calendarScheduledEntries(ctx context.Context, candidates []scheduledTitle) ([]ScheduleEntry, error) {
	slices.SortFunc(candidates, compareScheduledTitles)
	candidates = slices.CompactFunc(candidates, func(a, b scheduledTitle) bool {
		return compareScheduledTitles(a, b) == 0
	})
	if len(candidates) == 0 {
		return nil, nil
	}
	hydrateDone := core.MeasureSearch(ctx, "hydrate")
	defer hydrateDone()
	entries, err := c.scheduleEffectiveEntries(ctx, candidates)
	if err != nil {
		return nil, err
	}
	if err := c.calendarHomeReleases(ctx, entries); err != nil {
		return nil, err
	}
	sizes, err := c.seasonSizes(ctx, entries)
	if err != nil {
		return nil, err
	}
	for n := range entries {
		entries[n].SeasonEpisodes = sizes[entries[n].Title.ParentKey]
	}
	return entries, nil
}

func (c *Catalog) calendarTitleWindow(kind, index, filter string) string {
	return `SELECT ` + prefixedCols("t") + `,t.released_ts FROM catalog_titles t` + c.indexedBy(index) + `
		WHERE t.type='` + kind + `' AND t.release_known=1 AND t.adult=0
		AND t.released_ts<? AND (t.released_ts,t.key)>(?,?)` + filter +
		` ORDER BY t.released_ts,t.key`
}

// Keep the date range on the outside of a title primary-key lookup.
func (c *Catalog) calendarTitleJoin(key string) string {
	if store.DialectOf(c.db) == store.Postgres {
		return " CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=" + key + " LIMIT 1) t"
	}
	return " CROSS JOIN catalog_titles t ON t.key=" + key
}

func (c *Catalog) calendarProviderWindow(table, key string) string {
	return `SELECT ` + prefixedCols("t") + `,p.air_date FROM (
		SELECT DISTINCT p.air_date,p.` + key + ` FROM ` + table + ` p
		WHERE p.season>0 AND p.air_date<>'' AND p.air_date<? AND (p.air_date,p.` + key + `)>(?,?)
		AND EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=p.` + key + ` AND t.adult=0 LIMIT 1 OFFSET 0)
		) p` + c.calendarTitleJoin("p."+key)
}

type calendarCandidate struct {
	title core.Title
	air   int64
}

func (c *Catalog) calendarDateRows(ctx context.Context, query string, from, until any, provider bool) ([]calendarCandidate, error) {
	rows, err := c.db.QueryContext(ctx, query, until, from, 0)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var page []calendarCandidate
	for rows.Next() {
		var row calendarCandidate
		var date string
		var dest any = &row.air
		if provider {
			dest = &date
		}
		t, err := scanTitle(rows, dest)
		if err != nil {
			return nil, err
		}
		row.title = t.t
		if provider {
			row.air = metadataDate(date).Unix()
		}
		page = append(page, row)
	}
	return page, rows.Err()
}

func (c *Catalog) calendarDateMatches(ctx context.Context, kind core.MediaType, page []calendarCandidate, selected []core.Title, from, until time.Time) ([]scheduledTitle, error) {
	matches := make(map[core.RatingKey]scheduledTitle, len(selected))
	if kind == core.TypeMovie {
		for _, title := range selected {
			matches[title.Key] = scheduledTitle{title: title}
		}
	} else {
		shows := make([]core.RatingKey, 0, len(selected))
		keys := make([]core.RatingKey, 0, len(selected))
		for _, title := range selected {
			shows = append(shows, title.ShowKey)
			keys = append(keys, title.Key)
		}
		shows = uniqueRatingKeys(shows)
		if len(shows) > 0 {
			scope, args, err := c.calendarEpisodeScope(ctx, shows)
			if err != nil {
				return nil, err
			}
			col := "e.key"
			if kind == core.TypeSeason {
				col = "air.key"
			}
			member, keyArgs := c.keyMembership(col, false, keys)
			query := scheduledEpisodesSQL + ` AND ` + member + ` AND e.air_ts>=? AND e.air_ts<?`
			if kind == core.TypeSeason {
				query = c.scheduledPremieresSQL(` AND `+member) + ` AND air.air_ts>=? AND air.air_ts<?`
			}
			rows, err := c.effectiveScheduleRows(ctx, scope+query, append(append(args, keyArgs...), from.Unix(), until.Unix())...)
			if err != nil {
				return nil, err
			}
			for _, row := range rows {
				matches[row.title.Key] = row
			}
		}
	}
	// Accept only the source row carrying the
	// effective date. Other orders may have dated rows for the same key.
	var out []scheduledTitle
	for _, candidate := range page {
		if row, ok := matches[candidate.title.Key]; ok {
			if kind == core.TypeMovie {
				row.air = candidate.air
			}
			if row.air == candidate.air {
				out = append(out, row)
			}
		}
	}
	return out, nil
}

func init() {
	store.RegisterAfter("catalog_calendar_home", "catalog")
	store.RegisterAfter("catalog_calendar_dates", "catalog")
	store.Register("catalog_calendar_dates", 3, `CREATE INDEX catalog_calendar_season_date
		ON catalog_titles(released_ts,key) WHERE type='season' AND release_known=1 AND adult=0 AND season>0;`)
	store.Register("catalog_calendar_dates", 2, `CREATE INDEX catalog_calendar_provider_air
		ON catalog_episode_provider_air(air_ts,key) WHERE air_ts<>0;`)
	store.Register("catalog_calendar_dates", 1, `CREATE INDEX catalog_calendar_order_episode_date
		ON catalog_order_episodes(air_date,episode_key) WHERE season>0 AND air_date<>'';
		CREATE INDEX catalog_calendar_order_season_date
		ON catalog_order_seasons(air_date,season_key) WHERE season>0 AND air_date<>'';`)
	store.Register("catalog_calendar_home", 3, `CREATE INDEX catalog_calendar_movie_popularity
		ON catalog_titles((released_ts/86400),popularity DESC,key,released_ts)
		WHERE type='movie' AND adult=0 AND release_known=1 AND popularity>0;`)
	store.Register("catalog_calendar_home", 2, `CREATE INDEX catalog_calendar_movies
		ON catalog_titles(released_ts,key) WHERE type='movie' AND release_known=1 AND adult=0;
		CREATE INDEX catalog_calendar_first_episode ON catalog_titles(show_key,season)
		WHERE type='episode' AND episode=1 AND release_known=1;`)
	store.Register("catalog_calendar_home", 1, `CREATE INDEX catalog_calendar_home_window
		ON catalog_home_release(earliest_ts,key) WHERE checked=1 AND earliest_ts>0`)
}

func (c *Catalog) calendarHomeReleases(ctx context.Context, entries []ScheduleEntry) error {
	positions := make(map[core.RatingKey][]int)
	var keys []core.RatingKey
	for n, entry := range entries {
		title := entry.Title
		if title.Type != core.TypeMovie || title.HomeReleased.IsZero() {
			continue
		}
		if len(positions[title.Key]) == 0 {
			keys = append(keys, title.Key)
		}
		positions[title.Key] = append(positions[title.Key], n)
	}
	if len(keys) == 0 {
		return nil
	}
	member, args := c.keyMembership("h.key", false, keys)
	rows, err := c.db.QueryContext(ctx, `SELECT h.key, COALESCE((
		SELECT MIN(d.kind) FROM catalog_home_release_dates d
		WHERE d.key=h.key AND d.released_ts=h.earliest_ts AND d.kind IN (4,5,6)
	),0) FROM catalog_home_release h WHERE `+member, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var kind int
		if err := rows.Scan(&key, &kind); err != nil {
			return err
		}
		for _, n := range positions[key] {
			entries[n].ReleaseKind = releaseKinds[kind]
		}
	}
	return rows.Err()
}

// CalendarCollectionMovies reads the date window via the catalogue index
// and a bounded taste sample via the collection membership index.
func (c *Catalog) CalendarCollectionMovies(ctx context.Context, id int64, from, until time.Time, tasteLimit int) ([]core.RatingKey, error) {
	rows, err := c.db.QueryContext(ctx, `WITH taste_seeds AS (
			SELECT DISTINCT m.key FROM collections_members m
			WHERE m.spec_id=? AND m.shared=1 AND m.key>=? AND m.key<?
			AND NOT EXISTS (SELECT 1 FROM collections_members x WHERE x.spec_id=m.spec_id AND x.key=m.key AND x.shared=0 LIMIT 1 OFFSET 0)
			ORDER BY m.key LIMIT ?
		)
		SELECT key FROM taste_seeds
		UNION
		SELECT t.key FROM catalog_titles t
			WHERE t.type='movie' AND t.adult=0 AND t.release_known=1
			AND t.released_ts>=? AND t.released_ts<?
			AND EXISTS (SELECT 1 FROM collections_members m WHERE m.spec_id=? AND m.key=t.key AND m.shared=1 LIMIT 1 OFFSET 0)
			AND NOT EXISTS (SELECT 1 FROM collections_members m WHERE m.spec_id=? AND m.key=t.key AND m.shared=0 LIMIT 1 OFFSET 0)
			`, id, core.MovieKey(0), core.ShowKey(0), tasteLimit, from.Unix(), until.Unix(), id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}
