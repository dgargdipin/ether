package localmedia

import (
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/localmedia/rootsql"
)

// RootNodeJoinSQL and RootOnlineSQL read a root's mount state for this node.
const (
	RootNodeJoinSQL = rootsql.NodeJoin
	RootOnlineSQL   = rootsql.Online
)

func (s *Service) applyNodeRootStatus(ctx context.Context, root Root, st RootStatus, start bool, epoch int64) (int64, error) {
	now := s.now().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// Lock the binding and retain the shared device check across nodes.
	var allocated, oldVolume int64
	device := ""
	if st.Online {
		device = st.Device
	}
	err = tx.QueryRowContext(ctx, `UPDATE local_roots SET scan_epoch=scan_epoch+?,
        device_id=CASE WHEN ?<>'' THEN ? ELSE device_id END
        WHERE id=? AND binding_generation=? AND binding_pending=0
        AND NOT EXISTS (SELECT 1 FROM libraries l WHERE l.id=local_roots.library_id AND l.deleted<>0)
        AND (?='' OR device_id=? OR device_id=?)
        RETURNING scan_epoch, file_key_volume`, b2i(start), device, device, root.ID, root.generation,
		device, device, st.PreviousDevice).Scan(&allocated, &oldVolume)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrRootOffline
	}
	if err != nil {
		return 0, err
	}
	var online, interrupted int
	var previousEpoch int64
	err = tx.QueryRowContext(ctx, `SELECT `+RootOnlineSQL+`, COALESCE(nr.scan_interrupted,0),
        COALESCE(nr.scan_epoch,0) FROM local_roots r`+RootNodeJoinSQL+` WHERE r.id=?`,
		s.nodeID, root.ID).Scan(&online, &interrupted, &previousEpoch)
	if err != nil {
		return 0, err
	}
	if epoch != 0 && (epoch != previousEpoch || (st.Online && (interrupted != 0 || epoch != allocated))) {
		return 0, ErrRootOffline
	}
	var started int64
	if start {
		epoch, started = allocated, now
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO local_node_roots
		(root_id, node_id, path, online, offline_reason, network,
		 dir_times_unreliable, scan_interrupted, last_scan_started, scan_epoch)
		SELECT id, ?, path, ?, ?,
			CASE WHEN ?<>0 THEN ? ELSE network END,
			CASE WHEN ?<>0 THEN 1 ELSE dir_times_unreliable END, ?, ?, ?
		FROM local_roots WHERE id=? AND path=?
		ON CONFLICT(root_id, node_id) DO UPDATE SET
			path=excluded.path, online=excluded.online, offline_reason=excluded.offline_reason,
			network=CASE WHEN local_node_roots.path<>excluded.path OR excluded.online<>0
				THEN excluded.network ELSE local_node_roots.network END,
			dir_times_unreliable=CASE WHEN local_node_roots.path<>excluded.path OR excluded.dir_times_unreliable<>0
				THEN excluded.dir_times_unreliable ELSE local_node_roots.dir_times_unreliable END,
			scan_interrupted=CASE WHEN excluded.online=0 THEN 1
				WHEN excluded.last_scan_started<>0 THEN 0 ELSE local_node_roots.scan_interrupted END,
			last_scan_started=CASE WHEN local_node_roots.path<>excluded.path OR excluded.last_scan_started<>0
				THEN excluded.last_scan_started ELSE local_node_roots.last_scan_started END,
			scan_epoch=CASE WHEN excluded.scan_epoch<>0 THEN excluded.scan_epoch ELSE local_node_roots.scan_epoch END,
            last_scan_finished=CASE WHEN local_node_roots.path<>excluded.path
				THEN 0 ELSE local_node_roots.last_scan_finished END`,
		s.nodeID, b2i(st.Online), st.Reason, b2i(st.Online), b2i(st.Network),
		b2i(st.DirTimesUnreliable), b2i(!st.Online), started, epoch, root.ID, root.Path)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return 0, ErrNotFound
	}
	if err := stampRootFileKeyVolume(ctx, tx, root.ID, st, oldVolume); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if (online != 0) != st.Online {
		s.notifyAvailabilityChanged(root.LibraryID)
	}
	return epoch, nil
}
