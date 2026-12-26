package favorites

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("favorites_plex_channels", 1, `CREATE TABLE favorites_plex_channels (
		viewer_id BIGINT NOT NULL, channel_id TEXT NOT NULL,
		PRIMARY KEY(viewer_id,channel_id)
	);`)
	store.RegisterViewerTable("favorites_plex_channels", "favorites_plex_channels", "viewer_id", store.ViewerMergeMove, "channel_id")
}

// ChannelIDs reads membership for a known viewer. Callers must recheck
// channel admission before projecting a channel on any surface.
func ChannelIDs(ctx context.Context, db *sql.DB, viewerID int64, limit int) ([]string, error) {
	query := `SELECT subject_id FROM favorites_items WHERE viewer_id=? AND kind='channel' ORDER BY subject_id`
	args := []any{viewerID}
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SyncPlexChannels applies changes since this viewer's last Plex snapshot.
// Local changes survive an identical snapshot. The snapshot and effective
// stars commit together under the same viewer lock as other favorite writers.
func (s *Service) SyncPlexChannels(ctx context.Context, viewer *core.User, ids []string) error {
	if viewer == nil || viewer.ID <= 0 {
		return ErrForbidden
	}
	active, err := s.o.Active(ctx, viewer.ID)
	if err != nil || active == nil || active.ID != viewer.ID {
		return ErrForbidden
	}
	desired := make(map[string]bool, len(ids))
	for _, id := range ids {
		if valid(Subject{Kind: KindChannel, ID: id}) {
			desired[id] = true
		}
	}
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.o.DB), tx, fmt.Sprintf("favorites:viewer:%d", viewer.ID)); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT channel_id FROM favorites_plex_channels WHERE viewer_id=? ORDER BY channel_id`, viewer.ID)
	if err != nil {
		return err
	}
	var removed []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if desired[id] {
			delete(desired, id)
		} else {
			removed = append(removed, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var changed []string
	now := s.o.Now()
	for _, id := range removed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM favorites_plex_channels WHERE viewer_id=? AND channel_id=?`, viewer.ID, id); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM favorites_items WHERE viewer_id=? AND kind='channel' AND subject_id=?`, viewer.ID, id)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err == nil && n > 0 {
			changed = append(changed, id)
		}
	}
	var added []string
	for id := range desired {
		added = append(added, id)
	}
	slices.Sort(added)
	for _, id := range added {
		if _, err := tx.ExecContext(ctx, `INSERT INTO favorites_plex_channels(viewer_id,channel_id) VALUES(?,?)`, viewer.ID, id); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at)
			VALUES(?,'channel',?,?) ON CONFLICT(viewer_id,kind,subject_id) DO NOTHING`, viewer.ID, id, now.UnixNano())
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err == nil && n > 0 {
			changed = append(changed, id)
		}
	}
	if len(changed) != 0 {
		if err := advanceRevision(ctx, tx, viewer.ID, KindChannel, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(changed) != 0 {
		s.gen.Add(1)
		for _, id := range changed {
			s.o.Changed(ctx, viewer.ID, Subject{Kind: KindChannel, ID: id})
		}
	}
	return nil
}
