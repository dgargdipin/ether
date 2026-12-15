package watchlist

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
	"github.com/google/uuid"
)

func init() {
	store.Register("watchlist", 14, `CREATE TABLE watchlist_snapshot_order(
		user_id INTEGER NOT NULL,source TEXT NOT NULL,epoch TEXT NOT NULL,
		started INTEGER NOT NULL,applied INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(user_id,source));`)
	store.RegisterViewerTable("watchlist", "watchlist_snapshot_order", "user_id", store.ViewerMergeDrop)
}

type snapshotOrder struct {
	epoch    string
	sequence int64
}

// Reserve before fetching so the database orders concurrent attempts across
// nodes. The epoch prevents a fetch from surviving deletion of its viewer's row.
func (s *Service) startSnapshot(ctx context.Context, uid int64, source string) (snapshotOrder, error) {
	var order snapshotOrder
	err := s.db.QueryRowContext(ctx, `INSERT INTO watchlist_snapshot_order(user_id,source,epoch,started) VALUES(?,?,?,1)
		ON CONFLICT(user_id,source) DO UPDATE SET started=watchlist_snapshot_order.started+1
		RETURNING epoch,started`, uid, source, uuid.NewString()).Scan(&order.epoch, &order.sequence)
	return order, err
}

// Advance only with a successful replacement. A newer failed fetch leaves an
// earlier successful fetch eligible to commit.
func (o snapshotOrder) advance(ctx context.Context, tx *sql.Tx, uid int64, source string) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE watchlist_snapshot_order SET applied=?
		WHERE user_id=? AND source=? AND epoch=? AND applied<?`, o.sequence, uid, source, o.epoch, o.sequence)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
