package personalize

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/stats" // owns the playback history schema
)

// Stremio has no watch timeline. Playback history already distinguishes
// viewer delivery from encoder input and unplayed preparations. Older rows
// have only the product labels from the add-on's client detection.
const stremioDelivery = `ended>0 AND bytes>0 AND attempt_ms IS NULL AND channel_id='' AND rating_key>0
	AND (client_protocol='stremio' OR (client_protocol='' AND product IN ('Stremio','Nuvio')))`

type deliveryTotal struct {
	plays int
	last  time.Time
}

func (s *sqlStore) stremioTotals(ctx context.Context, since time.Time) (map[int64]deliveryTotal, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT user_id, COUNT(*), MAX(started)
		FROM stats_plays WHERE started>=? AND `+stremioDelivery+` GROUP BY user_id`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]deliveryTotal{}
	for rows.Next() {
		var id, last int64
		var plays int
		if err := rows.Scan(&id, &plays, &last); err != nil {
			return nil, err
		}
		out[id] = deliveryTotal{plays: plays, last: time.Unix(last, 0).UTC()}
	}
	return out, rows.Err()
}

type deliveredTitle struct {
	key core.RatingKey
	at  time.Time
}

func (s *sqlStore) recentStremioTitles(ctx context.Context, userID int64, limit int) ([]deliveredTitle, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT rating_key, MAX(started) AS last_play
		FROM stats_plays WHERE user_id=? AND `+stremioDelivery+`
		GROUP BY rating_key ORDER BY last_play DESC, rating_key LIMIT ?`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []deliveredTitle
	for rows.Next() {
		var key core.RatingKey
		var started int64
		if err := rows.Scan(&key, &started); err != nil {
			return nil, err
		}
		out = append(out, deliveredTitle{key: key, at: time.Unix(started, 0).UTC()})
	}
	return out, rows.Err()
}
