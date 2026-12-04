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
func (c *Catalog) CalendarWindow(ctx context.Context, from, until time.Time, limit int, movieFallback bool) ([]ScheduleEntry, error) {
	queries := []string{
		`SELECT ` + prefixedCols("t") + ` FROM catalog_titles t
		  WHERE t.type='episode' AND t.release_known=1 AND t.adult=0 AND t.season>0
		  AND t.released_ts>=? AND t.released_ts<? ORDER BY t.released_ts,t.key LIMIT ?`,
		`SELECT ` + prefixedCols("t") + ` FROM catalog_titles t
		  WHERE t.type='season' AND t.release_known=1 AND t.adult=0 AND t.season>0
		  AND t.released_ts>=? AND t.released_ts<?
		  AND NOT EXISTS (SELECT 1 FROM catalog_titles e WHERE e.show_key=t.show_key
		    AND e.season=t.season AND e.type='episode' AND e.episode=1 AND e.release_known=1)
		  ORDER BY t.released_ts,t.key LIMIT ?`,
		`SELECT ` + prefixedCols("t") + ` FROM catalog_home_release h
		  JOIN catalog_titles t ON t.key=h.key WHERE h.checked=1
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
	var entries []ScheduleEntry
	for _, query := range queries {
		titles, err := c.scheduleRows(ctx, query, from.Unix(), until.Unix(), limit)
		if err != nil {
			return nil, err
		}
		batch, err := c.scheduleEntries(ctx, titles)
		if err != nil {
			return nil, err
		}
		if len(batch) > 0 && batch[0].Title.Type == core.TypeMovie && !batch[0].Title.HomeReleased.IsZero() {
			if err := c.calendarHomeReleases(ctx, batch); err != nil {
				return nil, err
			}
		}
		entries = append(entries, batch...)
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
	store.Register("catalog_calendar_home", 1, `CREATE INDEX catalog_calendar_home_window
		ON catalog_home_release(earliest_ts,key) WHERE checked=1 AND earliest_ts>0`)
}

func (c *Catalog) calendarHomeReleases(ctx context.Context, movies []ScheduleEntry) error {
	for start := 0; start < len(movies); start += scheduleBatch {
		batch := movies[start:min(start+scheduleBatch, len(movies))]
		byKey := make(map[core.RatingKey]int, len(batch))
		args := make([]any, 0, len(batch))
		for n := range batch {
			key := batch[n].Title.Key
			byKey[key] = n
			args = append(args, int64(key))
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
