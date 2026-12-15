package catalog

import (
	"cmp"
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

// CalendarWindow reads dated mirror entries using indexed date cursors.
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
		{calendarTitleWindow("episode", ""), core.TypeEpisode, false},
		{`SELECT ` + prefixedCols("t") + `,p.air_ts FROM catalog_episode_provider_air p
		  CROSS JOIN catalog_titles t WHERE t.key=p.key AND p.air_ts<>0
		  AND p.air_ts<? AND (p.air_ts,p.key)>(?,?) AND t.type='episode' AND t.adult=0
		  ORDER BY p.air_ts,p.key LIMIT ?`, core.TypeEpisode, false},
		{calendarTitleWindow("season", " AND t.season>0"), core.TypeSeason, false},
		{`SELECT ` + prefixedCols("t") + `,h.earliest_ts FROM catalog_home_release h
		  CROSS JOIN catalog_titles t WHERE t.key=h.key AND h.checked=1 AND h.earliest_ts>0
		  AND h.earliest_ts<? AND (h.earliest_ts,h.key)>(?,?) AND t.type='movie' AND t.adult=0
		  ORDER BY h.earliest_ts,h.key LIMIT ?`, core.TypeMovie, false},
	}
	if movieFallback {
		scans = append(scans, calendarDateScan{calendarTitleWindow("movie", `
			AND NOT EXISTS (SELECT 1 FROM catalog_home_release h WHERE h.key=t.key AND h.checked=1 AND h.earliest_ts>0 LIMIT 1 OFFSET 0)`),
			core.TypeMovie, false})
	}
	if c.canProjectAlternateOrders() {
		scans = append(scans,
			calendarDateScan{c.calendarProviderWindow("catalog_order_episodes", "episode_key"), core.TypeEpisode, true},
			calendarDateScan{c.calendarProviderWindow("catalog_order_seasons", "season_key"), core.TypeSeason, true})
	}

	pageSize := min(limit, 500)
	cursors := make([]calendarDateStream, len(scans))
	for i, scan := range scans {
		low, high := any(from.Unix()), any(until.Unix())
		if scan.provider {
			low, high = orderDateBound(from), orderDateBound(until)
		}
		cursors[i] = calendarDateStream{scan: scan, cursor: calendarCursor{date: low}, until: high}
	}

	var out []ScheduleEntry
	seen := make(map[core.RatingKey]bool)
	for len(out) < limit {
		pages := make(map[core.MediaType][]calendarCandidate)
		titles := make([]core.Title, 0, pageSize)
		inBatch := make(map[core.RatingKey]bool)
		done := core.MeasureSearch(ctx, "candidates")
		for count := 0; count < pageSize; {
			i, err := c.firstCalendarStream(ctx, cursors, pageSize)
			if err != nil {
				done()
				return nil, err
			}
			if i < 0 {
				break
			}
			stream := &cursors[i]
			row := stream.page[0]
			stream.page = stream.page[1:]
			if seen[row.title.Key] {
				continue
			}
			count++
			pages[stream.scan.kind] = append(pages[stream.scan.kind], row)
			if !inBatch[row.title.Key] {
				inBatch[row.title.Key] = true
				titles = append(titles, row.title)
			}
		}
		done()
		if len(titles) == 0 {
			break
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
		for _, entry := range entries[:min(len(entries), limit-len(out))] {
			seen[entry.Title.Key] = true
			out = append(out, entry)
		}
	}
	return out, nil
}

type calendarDateScan struct {
	sql      string
	kind     core.MediaType
	provider bool
}

type calendarDateStream struct {
	scan      calendarDateScan
	cursor    calendarCursor
	until     any
	page      []calendarCandidate
	exhausted bool
}

func (c *Catalog) firstCalendarStream(ctx context.Context, streams []calendarDateStream, pageSize int) (int, error) {
	first := -1
	for i := range streams {
		s := &streams[i]
		if len(s.page) == 0 && !s.exhausted {
			page, err := c.calendarDatePage(ctx, s.scan.sql, s.until, s.cursor, pageSize, s.scan.provider)
			if err != nil {
				return -1, err
			}
			s.exhausted = len(page) < pageSize
			if len(page) > 0 {
				s.cursor = page[len(page)-1].cursor
				s.page = page
			}
		}
		if len(s.page) > 0 && (first < 0 || compareCalendarCandidates(s.page[0], streams[first].page[0]) < 0) {
			first = i
		}
	}
	return first, nil
}

func compareCalendarCandidates(a, b calendarCandidate) int {
	if n := cmp.Compare(a.air, b.air); n != 0 {
		return n
	}
	return cmp.Compare(a.title.Key, b.title.Key)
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

func calendarTitleWindow(kind, filter string) string {
	return `SELECT ` + prefixedCols("t") + `,t.released_ts FROM catalog_titles t
		WHERE t.type='` + kind + `' AND t.release_known=1 AND t.adult=0
		AND t.released_ts<? AND (t.released_ts,t.key)>(?,?)` + filter +
		` ORDER BY t.released_ts,t.key LIMIT ?`
}

func (c *Catalog) calendarProviderWindow(table, key string) string {
	lookup := ` CROSS JOIN catalog_titles t WHERE t.key=p.` + key
	if store.DialectOf(c.db) == store.Postgres {
		lookup = ` CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=p.` + key + ` LIMIT 1) t`
	}
	return `SELECT ` + prefixedCols("t") + `,p.air_date FROM (
		SELECT DISTINCT p.air_date,p.` + key + ` FROM ` + table + ` p
		WHERE p.season>0 AND p.air_date<>'' AND p.air_date<? AND (p.air_date,p.` + key + `)>(?,?)
		AND EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=p.` + key + ` AND t.adult=0 LIMIT 1 OFFSET 0)
		ORDER BY p.air_date,p.` + key + ` LIMIT ?
	) p` + lookup + `
	ORDER BY p.air_date,p.` + key
}

type calendarCursor struct {
	date any
	key  core.RatingKey
}

type calendarCandidate struct {
	title  core.Title
	cursor calendarCursor
	air    int64
}

func (c *Catalog) calendarDatePage(ctx context.Context, query string, until any, cursor calendarCursor, limit int, provider bool) ([]calendarCandidate, error) {
	rows, err := c.db.QueryContext(ctx, query, until, cursor.date, cursor.key, limit)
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
		row.cursor = calendarCursor{row.air, t.t.Key}
		if provider {
			row.cursor.date = date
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
		for batch := range store.Chunks(selected, 150) {
			shows := make([]core.RatingKey, 0, len(batch))
			for _, title := range batch {
				shows = append(shows, title.ShowKey)
			}
			shows = uniqueRatingKeys(shows)
			if len(shows) == 0 {
				continue
			}
			scope, args, err := c.calendarEpisodeScope(ctx, shows)
			if err != nil {
				return nil, err
			}
			keyFilter := `.key IN (` + placeholders(len(batch)) + `)`
			for _, title := range batch {
				args = append(args, title.Key)
			}
			query := scheduledEpisodesSQL + ` AND e` + keyFilter + ` AND e.air_ts>=? AND e.air_ts<?`
			if kind == core.TypeSeason {
				query = c.scheduledPremieresSQL(` AND air`+keyFilter) + ` AND air.air_ts>=? AND air.air_ts<?`
			}
			rows, err := c.effectiveScheduleRows(ctx, scope+query, append(args, from.Unix(), until.Unix())...)
			if err != nil {
				return nil, err
			}
			for _, row := range rows {
				matches[row.title.Key] = row
			}
		}
	}
	// Keep the cursor order, and accept only the source row carrying the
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
	store.Register("catalog_calendar_dates", 2, `CREATE INDEX catalog_calendar_provider_air
		ON catalog_episode_provider_air(air_ts,key) WHERE air_ts<>0;`)
	store.Register("catalog_calendar_dates", 1, `CREATE INDEX catalog_calendar_order_episode_date
		ON catalog_order_episodes(air_date,episode_key) WHERE season>0 AND air_date<>'';
		CREATE INDEX catalog_calendar_order_season_date
		ON catalog_order_seasons(air_date,season_key) WHERE season>0 AND air_date<>'';`)
	store.Register("catalog_calendar_home", 2, `CREATE INDEX catalog_calendar_movies
		ON catalog_titles(released_ts,key) WHERE type='movie' AND release_known=1 AND adult=0;
		CREATE INDEX catalog_calendar_first_episode ON catalog_titles(show_key,season)
		WHERE type='episode' AND episode=1 AND release_known=1;`)
	store.Register("catalog_calendar_home", 1, `CREATE INDEX catalog_calendar_home_window
		ON catalog_home_release(earliest_ts,key) WHERE checked=1 AND earliest_ts>0`)
}

func (c *Catalog) calendarHomeReleases(ctx context.Context, entries []ScheduleEntry) error {
	for start := 0; start < len(entries); start += scheduleBatch {
		batch := entries[start:min(start+scheduleBatch, len(entries))]
		byKey := make(map[core.RatingKey]int, len(batch))
		args := make([]any, 0, len(batch))
		for n := range batch {
			title := batch[n].Title
			if title.Type != core.TypeMovie || title.HomeReleased.IsZero() {
				continue
			}
			key := title.Key
			byKey[key] = n
			args = append(args, int64(key))
		}
		if len(args) == 0 {
			continue
		}
		rows, err := c.db.QueryContext(ctx, `SELECT h.key, MIN(d.kind)
			FROM catalog_home_release h JOIN catalog_home_release_dates d
			ON d.key=h.key AND d.released_ts=h.earliest_ts
			WHERE d.kind IN (4,5,6) AND h.key IN (`+placeholders(len(args))+`) GROUP BY h.key`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var key core.RatingKey
			var kind int
			if err := rows.Scan(&key, &kind); err != nil {
				rows.Close()
				return err
			}
			batch[byKey[key]].ReleaseKind = releaseKinds[kind]
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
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
