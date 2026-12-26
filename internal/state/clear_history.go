package state

import (
	"context"
	"database/sql"
)

// ClearWatchHistory removes viewing events and progress in one transaction.
// The callback clears other watch data in the same database.
func (s *State) ClearWatchHistory(ctx context.Context, id int64, clearRelated func(*sql.Tx) error) error {
	reopen, err := s.FenceViewerWrites(ctx, id, 0)
	if err != nil {
		return err
	}
	defer reopen(false)
	if err := s.lockWrites(ctx); err != nil {
		return err
	}
	defer s.unlockWrites()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, query := range []string{
		`DELETE FROM state_history WHERE user_id=?`,
		`DELETE FROM state_watch WHERE user_id=? AND user_rating=0 AND reading_locator=''`,
		`UPDATE state_watch SET view_offset_ns=0, duration_ns=0, view_count=0, counted=0, last_viewed_at=0, watch_at=0, version=version+1 WHERE user_id=?`,
		`DELETE FROM state_watch_listing WHERE user_id=?`,
		`DELETE FROM state_continue_hidden WHERE user_id=?`,
		`DELETE FROM state_last_source WHERE user_id=?`,
		`DELETE FROM state_sync_journal WHERE user_id=? AND aspect IN ('watch','offset')`,
		`UPDATE state_history_rank SET
			lifetime_views=(SELECT COUNT(*) FROM state_lifetime_events l WHERE l.rating_key=state_history_rank.rating_key AND l.user_id<>target.id),
			last_lifetime=COALESCE((SELECT MAX(viewed_at) FROM state_lifetime_events l WHERE l.rating_key=state_history_rank.rating_key AND l.user_id<>target.id),0)
			FROM (SELECT CAST(? AS BIGINT) AS id) target
			WHERE state_history_rank.user_id=0 AND state_history_rank.rating_key IN (SELECT rating_key FROM state_lifetime_events WHERE user_id=target.id)`,
		`DELETE FROM state_lifetime_events WHERE user_id=?`,
		`DELETE FROM state_history_rank WHERE user_id=?`,
	} {
		if _, err := tx.ExecContext(ctx, query, id); err != nil {
			return err
		}
	}
	if clearRelated != nil {
		if err := clearRelated(tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.gen.Add(1)
	return nil
}
