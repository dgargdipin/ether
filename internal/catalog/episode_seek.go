package catalog

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func episodeSeekSpecs(q core.BrowseQuery) []core.SortSpec {
	if q.SortLastViewed || len(q.SecondarySorts) != 0 || len(q.SortTerms) != 0 {
		return nil
	}
	switch q.Sort {
	case core.SortEpisodeSequence:
		return []core.SortSpec{{}, {}}
	case core.SortContentRating:
		return []core.SortSpec{{}, {Desc: q.Desc}}
	case core.SortTitle, core.SortAdded, core.SortReleased, core.SortUpdated, core.SortRating, core.SortDuration, core.SortPopularity, core.SortYear:
		return []core.SortSpec{{Sort: q.Sort, Desc: q.Desc}}
	}
	return nil
}

func (c *Catalog) seekEpisodePage(ctx context.Context, q core.BrowseQuery, specs []core.SortSpec, after core.RatingKey, limit int) ([]core.Title, error) {
	column := browseSortColumn("e", core.TypeEpisode, specs[0].Sort)
	columns := []string{column}
	switch q.Sort {
	case core.SortEpisodeSequence:
		columns = []string{"e.season", "e.episode"}
	case core.SortContentRating:
		columns = []string{"(e.content_rating_rank = 0)", "e.content_rating_rank"}
	}
	return c.seekEpisodeOrder(ctx, q, specs, columns, c.episodeOrderIndexName(q), storedChildOrder("e", q)+browseKeyOrder("e", q), after, limit)
}

func (c *Catalog) seekEpisodeOrder(ctx context.Context, q core.BrowseQuery, specs []core.SortSpec, columns []string, index, order string, after core.RatingKey, limit int) ([]core.Title, error) {
	where, args, err := c.storedEpisodesProbeWhere(ctx, q.Filter)
	if err != nil {
		return nil, err
	}
	values := make([]any, len(columns))
	dest := make([]any, len(values))
	for i := range values {
		dest[i] = &values[i]
	}
	err = c.db.QueryRowContext(ctx, "SELECT "+strings.Join(columns, ", ")+" FROM catalog_titles e WHERE e.key=? AND "+where, append([]any{after}, args...)...).Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrSeekUnavailable
	}
	if err != nil {
		return nil, err
	}

	if q.Sort == core.SortReleased && len(q.SortTerms) == 0 {
		index = episodeParentOrderIndex(q.Filter, "catalog_titles_episode_date_desc")
		order = columns[0] + " DESC, e.key ASC"
		if !q.Desc {
			order = columns[0] + " ASC, e.key DESC"
		}
	}

	var ranges []consoleSeekRange
	if q.Sort == core.SortReleased {
		for _, span := range releaseRanges(columns, specs, values, "e.key", after) {
			ranges = append(ranges, span.consoleSeekRange)
		}
	} else {
		ranges = browseSeekRanges(columns, specs, values, "e.key", false, after)
		slices.Reverse(ranges)
	}
	return c.readEpisodeSeekRanges(ctx, "catalog_titles e"+c.indexedBy(index), where, args, order, ranges, limit, false)
}

// Read each disjoint range in index order and hydrate only the returned page.
func (c *Catalog) readEpisodeSeekRanges(ctx context.Context, from, where string, args []any, order string, ranges []consoleSeekRange, limit int, history bool) ([]core.Title, error) {
	return c.readEpisodeRanges(ctx, from, where, args, order, ranges, 0, limit, history)
}

func (c *Catalog) readEpisodeRanges(ctx context.Context, from, where string, args []any, order string, ranges []consoleSeekRange, offset, limit int, history bool) ([]core.Title, error) {
	query := c.db.QueryContext
	var tx *sql.Tx
	if store.DialectOf(c.db) == store.Postgres {
		var err error
		tx, err = c.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, "SET LOCAL enable_sort = off"); err != nil {
			return nil, err
		}
		query = tx.QueryContext
	}
	keys := make([]core.RatingKey, 0, limit)
	columns := "e.key"
	var viewed map[core.RatingKey]int64
	if history {
		columns += ", w.last_viewed_at"
		viewed = make(map[core.RatingKey]int64, limit)
	}
	for _, span := range ranges {
		a := append(append([]any{}, args...), span.args...)
		statement := "SELECT " + columns + " FROM " + from + " WHERE " + where + span.predicate + " ORDER BY " + order + " LIMIT ?"
		a = append(a, limit-len(keys))
		if offset != 0 {
			// Absolute offsets use a single ordered range. Contiguous
			// pages pass zero and seek inside the individual spans.
			statement += " OFFSET ?"
			a = append(a, offset)
		}
		rows, err := query(ctx, statement, a...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key core.RatingKey
			var at int64
			dest := []any{&key}
			if history {
				dest = append(dest, &at)
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				return nil, err
			}
			keys = append(keys, key)
			if history {
				viewed[key] = at
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if len(keys) == limit {
			break
		}
	}
	if tx != nil {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	}
	items, err := c.titlesInKeyOrder(ctx, keys)
	for i := range items {
		if history {
			items[i].LastViewedSortAt = viewed[items[i].Key]
		}
	}
	return items, err
}

func init() {
	store.Register("catalog_episode_seek", 1, `
CREATE INDEX catalog_episode_seek_popularity_asc ON catalog_titles(popularity, key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_episode_seek_popularity_desc ON catalog_titles(popularity DESC, key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_episode_seek_rating_asc ON catalog_titles(rating, key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_episode_seek_rating_desc ON catalog_titles(rating DESC, key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_episode_seek_runtime_sec_asc ON catalog_titles(runtime_sec, key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_episode_seek_runtime_sec_desc ON catalog_titles(runtime_sec DESC, key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_episode_seek_fetched_at_asc ON catalog_titles(fetched_at, key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_episode_seek_fetched_at_desc ON catalog_titles(fetched_at DESC, key) WHERE type='episode' AND adult=0;`)
	store.Register("catalog_episode_seek", 2, `CREATE INDEX catalog_episode_seek_sequence ON catalog_titles(season, episode, key) WHERE type='episode' AND adult=0;`)
	store.Register("catalog_episode_seek", 3, `
CREATE INDEX catalog_episode_seek_year_asc ON catalog_titles(year, key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_episode_seek_year_desc ON catalog_titles(year DESC, key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_season_popularity_asc ON catalog_titles(popularity, key) WHERE type='season' AND adult=0;
CREATE INDEX catalog_season_popularity_desc ON catalog_titles(popularity DESC, key) WHERE type='season' AND adult=0;
`)
}

// DatePlayed has two runs: dated watch rows and then unplayed catalogue rows
// in ascending title order. Each run has an independent indexed boundary.
func (c *Catalog) seekEpisodeHistory(ctx context.Context, q core.BrowseQuery, joinedWhere string, joinedArgs []any, after core.Title, limit int) ([]core.Title, error) {
	where, args, err := c.storedEpisodesProbeWhere(ctx, q.Filter)
	if err != nil {
		return nil, err
	}
	sqlite := store.DialectOf(c.db) == store.SQLite
	// Use the sort values from the page already sent to the client. An
	// ascending walk can otherwise meet the rewatched anchor again.
	viewed := after.LastViewedSortAt
	var items []core.Title
	if viewed > 0 {
		direction, index := " ASC", "state_watch_last_viewed_asc"
		if q.Desc {
			direction, index = " DESC", "state_watch_last_viewed"
		}
		spans := browseSeekRanges([]string{"w.last_viewed_at"}, []core.SortSpec{{Desc: q.Desc}}, []any{viewed}, "w.rating_key", false, after.Key)
		from := "state_watch w CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=w.rating_key LIMIT 1) e"
		watchWhere, watchArgs := where, args
		if sqlite {
			// Drive from the viewer/timestamp index and look up both
			// catalogue rows by rowid using the cold page's predicates.
			from = "state_watch w" + c.indexedBy(index) + " CROSS JOIN " + sqliteEpisodeHistoryTitles
			watchWhere = "e.key=w.rating_key AND " + joinedWhere
			watchArgs = joinedArgs
		}
		items, err = c.readEpisodeSeekRanges(ctx, from,
			"w.user_id=? AND w.last_viewed_at>0 AND w.rating_key<>? AND "+watchWhere, append([]any{q.SortViewerID, after.Key}, watchArgs...),
			"w.last_viewed_at"+direction+", w.rating_key ASC", []consoleSeekRange{spans[1], spans[0]}, limit, true)
		if err != nil || len(items) == limit {
			return items, err
		}
	}

	ranges := []consoleSeekRange{{}}
	if viewed == 0 {
		spans := browseSeekRanges([]string{"e.sort_title"}, []core.SortSpec{{}}, []any{after.SortTitle}, "e.key", false, after.Key)
		ranges = []consoleSeekRange{spans[1], spans[0]}
	}
	where += " AND e.key<>? AND NOT EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=e.key AND w.last_viewed_at>0)"
	unplayed, err := c.readEpisodeSeekRanges(ctx, "catalog_titles e"+c.episodeOrderIndex(core.BrowseQuery{Filter: q.Filter, Sort: core.SortTitle}),
		where, append(args, after.Key, q.SortViewerID), "e.sort_title ASC, e.key ASC", ranges, limit-len(items), false)
	return append(items, unplayed...), err
}
