package app

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
)

func (a *App) clearProfileHistory(ctx context.Context, id int64) error {
	viewer, err := a.users.User(ctx, id)
	if err != nil {
		return err
	}
	if viewer == nil || a.state == nil {
		return core.ErrNotFound
	}
	return a.state.ClearWatchHistory(ctx, id, func(tx *sql.Tx) error {
		for _, query := range []string{
			`DELETE FROM stats_play_timeline WHERE play_id IN (SELECT id FROM stats_plays WHERE user_id=?)`,
			`DELETE FROM stats_plays WHERE user_id=?`,
			`DELETE FROM livetv_catchup_watch WHERE user_id=?`,
			`DELETE FROM plexwatch_remote WHERE user_id=?`,
			`DELETE FROM plexwatch_expand WHERE user_id=?`,
			`DELETE FROM plexwatch_pms_sent WHERE user_id=?`,
			`DELETE FROM plexwatch_pms_unmatched WHERE user_id=?`,
			`DELETE FROM trakt_progress_echo WHERE user_id=?`,
			`DELETE FROM trakt_progress_item WHERE user_id=?`,
			`DELETE FROM simkl_outbox WHERE user_id=?`,
		} {
			if _, err := tx.ExecContext(ctx, query, id); err != nil {
				return err
			}
		}
		return nil
	})
}
