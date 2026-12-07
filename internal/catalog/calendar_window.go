package catalog

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// CalendarTrendingKeys reads the same persisted weekly TMDB charts as the
// discovery rows. A calendar read never refreshes those charts synchronously.
func (c *Catalog) CalendarTrendingKeys(ctx context.Context) []core.RatingKey {
	var keys []core.RatingKey
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		chart := c.loadTrend(ctx, "trending_week", typ)
		if chart.fetched.IsZero() || c.now().Sub(chart.fetched) > trendMaxAge {
			continue
		}
		for _, title := range chart.items {
			keys = append(keys, title.Key)
		}
	}
	return keys
}

// CalendarWindow reads dated mirror entries, bounded by date indexes. Movies
// use the first known home release, with an optional theatrical fallback.
// selectTitles can narrow the dated results before policy and order hydration.
func (c *Catalog) CalendarWindow(ctx context.Context, from, until time.Time, limit int, movieFallback bool, selectTitles func([]core.Title) ([]core.Title, error)) ([]ScheduleEntry, error) {
	queries := []string{
		`SELECT ` + prefixedCols("t") + ` FROM catalog_titles t
		  WHERE t.type='episode' AND t.release_known=1 AND t.adult=0 AND t.season>0
		  AND t.released_ts>=? AND t.released_ts<? ORDER BY t.released_ts,t.key LIMIT ?`,
		`SELECT ` + prefixedCols("t") + ` FROM catalog_titles t
		  WHERE t.type='season' AND t.release_known=1 AND t.adult=0 AND t.season>0
		  AND t.released_ts>=? AND t.released_ts<?
		  AND NOT EXISTS (SELECT 1 FROM catalog_titles e WHERE e.show_key=t.show_key
		    AND e.season=t.season AND e.type='episode' AND e.episode=1 AND e.release_known=1 LIMIT 1 OFFSET 0)
		  ORDER BY t.released_ts,t.key LIMIT ?`,
		`SELECT ` + prefixedCols("t") + ` FROM catalog_home_release h
		  CROSS JOIN catalog_titles t WHERE t.key=h.key AND h.checked=1
		  AND h.earliest_ts>0 AND h.earliest_ts>=? AND h.earliest_ts<? AND t.type='movie' AND t.adult=0
		  ORDER BY h.earliest_ts,h.key LIMIT ?`,
	}
	if movieFallback {
		queries = append(queries, `SELECT `+prefixedCols("t")+` FROM catalog_titles t
		  WHERE t.type='movie' AND t.release_known=1 AND t.adult=0
		  AND t.released_ts>=? AND t.released_ts<?
		  AND NOT EXISTS (SELECT 1 FROM catalog_home_release h WHERE h.key=t.key AND h.checked=1 AND h.earliest_ts>0 LIMIT 1 OFFSET 0)
		  ORDER BY t.released_ts,t.key LIMIT ?`)
	}
	var candidates []core.Title
	candidatesDone := core.MeasureSearch(ctx, "candidates")
	for _, query := range queries {
		titles, err := c.scheduleRows(ctx, query, from.Unix(), until.Unix(), limit)
		if err != nil {
			candidatesDone()
			return nil, err
		}
		candidates = append(candidates, titles...)
	}
	candidatesDone()
	if selectTitles != nil {
		var err error
		candidates, err = selectTitles(candidates)
		if err != nil {
			return nil, err
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	hydrateDone := core.MeasureSearch(ctx, "hydrate")
	defer hydrateDone()
	entries, err := c.scheduleEntries(ctx, candidates)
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

func init() {
	store.RegisterAfter("catalog_calendar_home", "catalog")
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
			WHERE d.kind IN (4,5) AND h.key IN (`+placeholders(len(args))+`) GROUP BY h.key`, args...)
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
			batch[byKey[key]].ReleaseKind = "physical"
			if kind == 4 {
				batch[byKey[key]].ReleaseKind = "digital"
			}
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
