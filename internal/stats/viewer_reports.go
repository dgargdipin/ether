package stats

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const reportablePlayFilter = `attempt_ms IS NULL AND release_id<>'' AND channel_id='' AND channel_name=''
AND (bytes>0 OR watched_ms>0 OR start_failed=1 OR completed=1 OR error<>'')`

func init() {
	store.Register("stats", 25, `CREATE INDEX stats_reportable_plays ON stats_plays(user_id,started DESC) WHERE `+reportablePlayFilter)
}

const reportablePlays = `SELECT id,title,started,release_name,rating_key,release_id FROM stats_plays
WHERE user_id=? AND started>=? AND ` + reportablePlayFilter

func scanReportablePlay(row interface{ Scan(...any) error }) (core.ReportablePlay, error) {
	var play core.ReportablePlay
	err := row.Scan(&play.ID, &play.Title, &play.Started, &play.ReleaseName, &play.Key, &play.ReleaseID)
	return play, err
}

func (s *Service) ReportablePlays(ctx context.Context, viewerID int64) ([]core.ReportablePlay, error) {
	rows, err := s.db.QueryContext(ctx, reportablePlays+` ORDER BY started DESC LIMIT 10`,
		viewerID, s.opts.Now().Add(-30*24*time.Hour).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.ReportablePlay{}
	for rows.Next() {
		play, err := scanReportablePlay(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, play)
	}
	return out, rows.Err()
}

func (s *Service) ReportablePlay(ctx context.Context, viewerID int64, playID string) (core.ReportablePlay, error) {
	play, err := scanReportablePlay(s.db.QueryRowContext(ctx, reportablePlays+` AND id=?`,
		viewerID, s.opts.Now().Add(-30*24*time.Hour).Unix(), playID))
	if errors.Is(err, sql.ErrNoRows) {
		return play, core.ErrNotFound
	}
	return play, err
}
