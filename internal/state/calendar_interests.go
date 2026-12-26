package state

import (
	"context"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// CalendarInterests lists the shows and movies one viewer follows, so a
// personal calendar can read the dated window of those titles only: the
// watchlist, favorite titles (unless favorites are off), shows with their
// own watch activity, and shows with an episode watched or in progress.
//
// Episode activity is read with one ordered seek per series: after the
// first active episode of a series the walk jumps past that series' packed
// key range. The read grows with the number of series the viewer watches,
// not with their episode history or the size of the library.
func (s *State) CalendarInterests(ctx context.Context, userID int64, favorites bool) ([]core.RatingKey, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return nil, nil
	}
	const active = `(w.view_count>0 OR w.view_offset_ns>0)`
	firstEpisode, lastEpisode := core.EpisodeKey(1, 0, 0), core.EpisodeKey(100_000_000, 0, 0)
	// Show keys, allocated ones included, fill [ShowKey(0), SeasonKey base).
	firstShow, lastShow := core.ShowKey(0), core.ShowKey(0)+(core.ShowKey(0)-core.MovieKey(0))
	seek := `SELECT w.rating_key FROM state_watch w WHERE w.user_id=? AND w.rating_key>=%s AND w.rating_key<? AND ` + active + `
		ORDER BY w.rating_key LIMIT 1`
	query := `WITH RECURSIVE watched(k) AS (
		SELECT (` + fmt.Sprintf(seek, "?") + `)
		UNION ALL
		SELECT (` + fmt.Sprintf(seek, "x.k-x.k%10000000+10000000") + `) FROM watched x WHERE x.k IS NOT NULL
	)
	SELECT CAST(2000000000000000+(k%1000000000000000)/10000000 AS BIGINT), CAST('' AS TEXT) FROM watched WHERE k IS NOT NULL
	UNION
	SELECT CAST(a.show_key AS BIGINT), CAST('' AS TEXT) FROM state_watch w CROSS JOIN catalog_allocated_child a
	WHERE w.user_id=? AND w.rating_key>? AND w.rating_key<? AND a.key=w.rating_key AND a.kind=? AND ` + active + `
	UNION
	SELECT CAST(w.rating_key AS BIGINT), CAST('' AS TEXT) FROM state_watch w
	WHERE w.user_id=? AND w.rating_key>=? AND w.rating_key<? AND ` + active + `
	UNION
	SELECT CAST(item_key AS BIGINT), CAST('' AS TEXT) FROM watchlist_items WHERE user_id=?`
	args := []any{
		userID, firstEpisode, lastEpisode,
		userID, lastEpisode,
		userID, core.AllocatedEpisodeBase, core.AllocatedEpisodeBase + core.AllocatedKeyMaxSeq, core.KindEpisode,
		userID, firstShow, lastShow,
		userID,
	}
	if favorites {
		// Favorite subjects are stored as text; keys are parsed below so a
		// malformed subject cannot fail the read.
		query += `
	UNION
	SELECT CAST(0 AS BIGINT), subject_id FROM favorites_items WHERE viewer_id=? AND kind='title'`
		args = append(args, userID)
	}
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := make(map[core.RatingKey]bool)
	var out []core.RatingKey
	add := func(key core.RatingKey) {
		if (key.Kind() == core.KindShow || key.Kind() == core.KindMovie) && !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}
	for rows.Next() {
		var key int64
		var subject string
		if err := rows.Scan(&key, &subject); err != nil {
			return nil, err
		}
		if subject != "" {
			parsed, err := core.ParseRatingKey(subject)
			if err != nil {
				continue
			}
			add(parsed)
			continue
		}
		add(core.RatingKey(key))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Progress still waiting for the database counts as activity too.
	if s.pending != nil {
		for _, key := range s.pending.userKeys(userID) {
			if key.Kind() == core.KindEpisode && !key.Allocated() {
				key = core.ShowKey(key.TMDB())
			}
			add(key)
		}
	}
	return out, nil
}
