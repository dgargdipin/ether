package state

import (
	"context"
	"encoding/json"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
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
	minPacked, maxPacked := core.EpisodeKey(1, 0, 0), core.EpisodeKey(100_000_000, 0, 0)
	sinceNS := since.UnixNano()
	rows, err := s.db.QueryContext(ctx, `WITH activity AS (
		SELECT w.user_id, `+store.CatalogShowKeySQL("w.rating_key", "NULL")+` AS show_key, w.last_viewed_at
		FROM state_watch w
		WHERE w.rating_key>=? AND w.rating_key<? AND (w.view_count>0 OR w.view_offset_ns>0) AND w.last_viewed_at>=?
		UNION ALL
		SELECT w.user_id, a.show_key, w.last_viewed_at
		FROM state_watch w JOIN catalog_allocated_child a ON a.key=w.rating_key
		WHERE w.rating_key>? AND w.rating_key<? AND a.kind=? AND w.last_viewed_at>=?
		AND (w.view_count>0 OR w.view_offset_ns>0)
	)
	SELECT user_id, show_key, MAX(last_viewed_at) AS last_at FROM activity
	GROUP BY user_id, show_key ORDER BY last_at DESC, user_id, show_key`,
		minPacked, maxPacked, sinceNS, core.AllocatedEpisodeBase, core.AllocatedEpisodeBase+core.AllocatedKeyMaxSeq, core.KindEpisode, sinceNS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShowActivity
	for rows.Next() {
		var a ShowActivity
		var last int64
		if err := rows.Scan(&a.UserID, &a.Show, &last); err != nil {
			return nil, err
		}
		a.LastViewed = time.Unix(0, last).UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}

// CalendarFollowed checks watch activity for the dated candidates of one
// viewer. The range lookup uses state_watch's (user_id, rating_key) key.
func (s *State) CalendarFollowed(ctx context.Context, userID int64, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	out := make(map[core.RatingKey]bool)
	if len(keys) == 0 {
		return out, nil
	}
	ranges := make([][3]core.RatingKey, 0, len(keys))
	for _, key := range keys {
		first, last := key, key
		if key.Kind() == core.KindShow && !key.Allocated() {
			first = core.EpisodeKey(key.TMDB(), 0, 0)
			last = first + 9_999_999
		} else if key.Kind() == core.KindShow {
			first, last = 1, 0
		}
		ranges = append(ranges, [3]core.RatingKey{key, first, last})
	}
	raw, err := json.Marshal(ranges)
	if err != nil {
		return nil, err
	}
	source := `SELECT json_extract(value,'$[0]'),json_extract(value,'$[1]'),json_extract(value,'$[2]') FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		source = `SELECT CAST(value->>0 AS BIGINT),CAST(value->>1 AS BIGINT),CAST(value->>2 AS BIGINT)
			FROM json_array_elements(CAST(? AS JSON))`
	}
	rows, err := s.db.QueryContext(ctx, `WITH candidate_ranges(key, first_key, last_key) AS (`+source+`)
		SELECT c.key FROM candidate_ranges c WHERE EXISTS (
			SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key BETWEEN c.first_key AND c.last_key
			  AND (w.view_count>0 OR w.view_offset_ns>0) LIMIT 1 OFFSET 0
		) OR EXISTS (
			SELECT 1 FROM catalog_allocated_child a CROSS JOIN state_watch w
			WHERE a.show_key=c.key AND a.kind=? AND w.user_id=? AND w.rating_key=a.key
			  AND (w.view_count>0 OR w.view_offset_ns>0) LIMIT 1 OFFSET 0
		)`, string(raw), userID, core.KindEpisode, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out[key] = true
	}
	return out, rows.Err()
}
