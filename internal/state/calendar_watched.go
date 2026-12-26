package state

import (
	"context"
	"encoding/json"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// CalendarWatched checks only the viewer and title pairs in the calendar page.
// Pending playback uses the same reducer as ordinary watch-state reads.
func (s *State) CalendarWatched(ctx context.Context, requested map[int64][]core.RatingKey) (map[core.RatingKey][]int64, error) {
	type pair [2]int64
	var pairs []pair
	pending := make(map[int64]map[core.RatingKey]pendingWrite)
	for viewer, keys := range requested {
		if s.pending != nil {
			pending[viewer] = s.pending.snapshot(viewer, keys)
		}
	}
	seen := make(map[pair]bool)
	for viewer, keys := range requested {
		for _, key := range keys {
			p := pair{viewer, int64(key)}
			if !seen[p] {
				seen[p] = true
				pairs = append(pairs, p)
			}
		}
	}
	out := make(map[core.RatingKey][]int64)
	if len(pairs) == 0 {
		return out, nil
	}
	encoded, err := json.Marshal(pairs)
	if err != nil {
		return nil, err
	}
	source := `SELECT json_extract(value,'$[0]'),json_extract(value,'$[1]') FROM json_each(?)`
	join := `CROSS JOIN state_watch w ON w.user_id=r.user_id AND w.rating_key=r.rating_key`
	if store.DialectOf(s.db) == store.Postgres {
		source = `SELECT CAST(value->>0 AS BIGINT),CAST(value->>1 AS BIGINT) FROM json_array_elements(CAST(? AS JSON))`
		join = `CROSS JOIN LATERAL (SELECT * FROM state_watch WHERE user_id=r.user_id AND rating_key=r.rating_key LIMIT 1) w`
	}
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db), `
WITH requested(user_id,rating_key) AS (`+source+`)
SELECT r.user_id,r.rating_key,w.view_count,w.view_offset_ns,w.duration_ns,w.counted,w.watch_at,w.listening_completions
FROM requested r `+join, string(encoded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	resumeAfter := s.ResumeAfter()
	for rows.Next() {
		var viewer, offset, duration, watchAt int64
		var counted int
		var cur row
		if err := rows.Scan(&viewer, &cur.ws.Key, &cur.ws.ViewCount, &offset, &duration, &counted, &watchAt, &cur.listeningCompletions); err != nil {
			return nil, err
		}
		key := cur.ws.Key
		if w, ok := pending[viewer][key]; ok {
			cur.ws.ViewOffset, cur.ws.Duration = time.Duration(offset), time.Duration(duration)
			cur.counted, cur.watchAt = counted != 0, unixTime(watchAt)
			cur.ws = overlayWatchActions(cur, w, resumeAfter)
			delete(pending[viewer], key)
		}
		if cur.ws.ViewCount > 0 {
			out[key] = append(out[key], viewer)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for viewer, keys := range pending {
		for key, w := range keys {
			if overlayWatchActions(row{ws: core.WatchStatus{Key: key}}, w, resumeAfter).ViewCount > 0 {
				out[key] = append(out[key], viewer)
			}
		}
	}
	return out, nil
}
