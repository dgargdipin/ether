package notify

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("viewer_alerts_retention", 2, `CREATE INDEX viewer_episode_alerts_viewer_detected ON viewer_episode_alerts(viewer_id, preference_generation, detected_at DESC, episode_key);`)
}

type ViewerEpisodeAlert struct {
	Episode   core.RatingKey
	CreatedAt time.Time
}

// RecentEpisodes reads the current opt-in generation of the existing alerts.
func (s *ViewerAlerts) RecentEpisodes(ctx context.Context, viewerID int64, episode core.RatingKey) ([]ViewerEpisodeAlert, error) {
	query := `SELECT a.episode_key, a.detected_at FROM viewer_episode_alerts a
JOIN viewer_alert_preferences p ON p.viewer_id=a.viewer_id AND p.enabled=1 AND p.enabled_at=a.preference_generation
WHERE a.viewer_id=? AND a.detected_at>=?`
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	args := []any{viewerID, now().Add(-viewerAlertRetention).Unix()}
	if episode != 0 {
		query += " AND a.episode_key=?"
		args = append(args, episode.String())
	}
	rows, err := s.DB.QueryContext(ctx, query+" ORDER BY a.detected_at DESC,a.episode_key LIMIT 25", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ViewerEpisodeAlert{}
	for rows.Next() {
		var key string
		var detected int64
		if err := rows.Scan(&key, &detected); err != nil {
			return nil, err
		}
		parsed, err := core.ParseRatingKey(key)
		if err == nil && parsed.Kind() == core.KindEpisode {
			out = append(out, ViewerEpisodeAlert{Episode: parsed, CreatedAt: time.Unix(detected, 0).UTC()})
		}
	}
	return out, rows.Err()
}
