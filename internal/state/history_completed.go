package state

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("state_completed_home_window", "state")
	store.Register("state_completed_home_window", 1, `CREATE INDEX state_history_completed_home_window
		ON state_history(user_id, viewed_at DESC, rating_key) WHERE completed=1;`)
}

// Walk the completion window in output order. A point/range lookup on
// the per-title index skips repeat plays, so a page can stop without
// grouping and sorting the viewer's entire window.
const completedBetweenQuery = `SELECT h.rating_key,h.viewed_at FROM `

// completedCountsQuery counts the distinct films and shows (an episode or
// season counts as its show) userID completed in the window, on the same
// covering index, answering one row.
var completedCountsQuery = `SELECT
 COUNT(DISTINCT CASE WHEN rating_key/1000000000000000=1 THEN rating_key END),
 COUNT(DISTINCT ` + store.CatalogShowKeySQL("rating_key", "a.show_key") + `)
 FROM state_history LEFT JOIN catalog_allocated_child a ON a.key=rating_key WHERE user_id=? AND completed=1 AND viewed_at>=? AND viewed_at<?`

// CompletedBetween lists the distinct keys of kinds (every kind when empty)
// userID completed in [from, to), most recently completed first, limit
// entries from offset (every entry when limit <= 0). Each entry carries the
// key and its latest completion in the window.
func (s *State) CompletedBetween(ctx context.Context, userID int64, from, to time.Time, kinds []core.KeyKind, offset, limit int) ([]core.HistoryEntry, error) {
	if userID <= 0 || !to.After(from) {
		return nil, nil
	}
	history, later := "state_history h", "state_history later"
	if store.DialectOf(s.db) == store.SQLite {
		history += " INDEXED BY state_history_completed_home_window"
		later += " INDEXED BY state_history_continue_series"
	}
	q := completedBetweenQuery + history + `
	WHERE h.user_id=? AND h.completed=1 AND h.viewed_at>=? AND h.viewed_at<?
	AND NOT EXISTS (SELECT 1 FROM ` + later + `
		WHERE later.user_id=h.user_id AND later.completed=1 AND later.rating_key=h.rating_key
		AND later.viewed_at<? AND (later.viewed_at,later.id)>(h.viewed_at,h.id) LIMIT 1 OFFSET 0)`
	args := []any{userID, from.UnixNano(), to.UnixNano(), to.UnixNano()}
	if len(kinds) > 0 {
		list := make([]string, len(kinds))
		for i, k := range kinds {
			list[i] = strconv.Itoa(int(k))
		}
		q += " AND " + store.RatingKeyKindSQL("h.rating_key") + " IN (" + strings.Join(list, ",") + ")"
	}
	q += " ORDER BY h.viewed_at DESC,h.rating_key"
	rows, err := s.queryWindow(ctx, q, args, offset, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.HistoryEntry
	for rows.Next() {
		var key, at int64
		if err := rows.Scan(&key, &at); err != nil {
			return nil, err
		}
		out = append(out, core.HistoryEntry{UserID: userID, Key: core.RatingKey(key), ViewedAt: time.Unix(0, at).UTC(), Completed: true})
	}
	return out, rows.Err()
}

// CompletedCounts reports how many distinct films and shows userID completed
// in [from, to), an episode or season counting as its show.
func (s *State) CompletedCounts(ctx context.Context, userID int64, from, to time.Time) (movies, shows int, err error) {
	if userID <= 0 || !to.After(from) {
		return 0, 0, nil
	}
	year := from.Year()
	if ready, err := store.Applied(ctx, s.db, completedYearBackfill, 1); err != nil {
		return 0, 0, err
	} else if !ready {
		err = s.db.QueryRowContext(ctx, completedCountsQuery, userID, from.UnixNano(), to.UnixNano()).Scan(&movies, &shows)
		return movies, shows, err
	}
	if from.Equal(time.Date(year, 1, 1, 0, 0, 0, 0, from.Location())) && to.Equal(from.AddDate(1, 0, 0)) {
		utc := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)
		utcEnd := utc.AddDate(1, 0, 0)
		if from.Equal(utc) && to.Equal(utcEnd) {
			err = s.db.QueryRowContext(ctx, `SELECT COALESCE(c.movies,0),COALESCE(c.shows,0)
FROM (SELECT 1) AS singleton LEFT JOIN state_completed_year_count c ON c.user_id=? AND c.year=?`,
				userID, year).Scan(&movies, &shows)
			return movies, shows, err
		}
		start, end, baseStart, baseEnd := from.UnixNano(), to.UnixNano(), utc.UnixNano(), utcEnd.UnixNano()
		err = s.db.QueryRowContext(ctx, completedLocalYearQuery,
			userID, min(start, baseStart), max(start, baseStart),
			userID, min(end, baseEnd), max(end, baseEnd),
			userID, start, end, userID, baseStart, baseEnd,
			userID, year, userID, year).Scan(&movies, &shows)
		return movies, shows, err
	}
	err = s.db.QueryRowContext(ctx, completedCountsQuery, userID, from.UnixNano(), to.UnixNano()).Scan(&movies, &shows)
	return movies, shows, err
}
