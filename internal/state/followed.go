package state

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ShowActivity is a viewer's most recent watch activity on one show.
type ShowActivity struct {
	UserID     int64
	Show       core.RatingKey
	LastViewed time.Time
}

// FollowedShows lists, per viewer, the shows with an episode watched or in
// progress since the given time, most recently viewed first.
func (s *State) FollowedShows(ctx context.Context, since time.Time) ([]ShowActivity, error) {
	const (
		minEp = int64(core.KindEpisode) * 1_000_000_000_000_000
		maxEp = int64(core.KindEpisode+1)*1_000_000_000_000_000 - 1
	)
	// An episode key is 4e15 + show*1e7 + season*1e4 + episode.
	rows, err := s.db.QueryContext(ctx, `SELECT user_id, (rating_key-4000000000000000)/10000000 AS show_id, MAX(last_viewed_at) AS last_at FROM state_watch
		WHERE rating_key BETWEEN ? AND ? AND (view_count>0 OR view_offset_ns>0) AND last_viewed_at>=?
		GROUP BY user_id, show_id ORDER BY last_at DESC`,
		minEp, maxEp, since.UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShowActivity
	for rows.Next() {
		var a ShowActivity
		var show, last int64
		if err := rows.Scan(&a.UserID, &show, &last); err != nil {
			return nil, err
		}
		if show <= 0 {
			continue
		}
		a.Show = core.ShowKey(show)
		a.LastViewed = time.Unix(0, last).UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}

// CalendarFollowed checks watch activity for the dated candidates of one
// viewer. The range lookup uses state_watch's (user_id, rating_key) key.
func (s *State) CalendarFollowed(ctx context.Context, userID int64, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	out := make(map[core.RatingKey]bool)
	for start := 0; start < len(keys); start += 100 {
		batch := keys[start:min(start+100, len(keys))]
		query := ""
		var args []any
		for _, key := range batch {
			first, last := key, key
			if key.Kind() == core.KindShow {
				first = core.EpisodeKey(key.TMDB(), 1, 1) - 10_001
				last = first + 9_999_999
			}
			if query != "" {
				query += " UNION ALL "
			}
			query += "SELECT CAST(? AS BIGINT) WHERE EXISTS (SELECT 1 FROM state_watch WHERE user_id=? AND rating_key BETWEEN ? AND ? AND (view_count>0 OR view_offset_ns>0))"
			args = append(args, int64(key), userID, int64(first), int64(last))
		}
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key core.RatingKey
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return nil, err
			}
			out[key] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
