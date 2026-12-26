package keep

import (
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Lock order. A writer takes only the rows it needs, tables in this order:
//
//	titles -> jobs -> bindings -> holds -> routes -> dispatches -> cluster_leader
//
// and the rows of one table in ascending key order. Several jobs are locked
// only through lockIDs (ascending ID), and an update of several jobs then
// changes only the IDs it locked (byIDs). SQLite serializes writers at
// BEGIN.
func (s *Store) lockChoice(ctx context.Context, keepID int64, title core.RatingKey) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(hold_id,0) FROM keep_bindings WHERE keep_id=? AND title_key=?`+store.ForUpdate(store.DialectOf(s.pool)), keepID, title).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrStale
	}
	return id, err
}

func (s *Store) lockHolds(ctx context.Context, former, next int64) error {
	if store.DialectOf(s.pool) != store.Postgres {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `SELECT id FROM keep_holds WHERE id IN (?,?) ORDER BY id FOR UPDATE`, former, next)
	return err
}

// Serialize creation of the destination key too. A missing destination
// has no row to lock and can otherwise appear between lookup and upsert.
func (s *Store) lockContent(ctx context.Context, tx *sql.Tx, former int64, protocol, key string) error {
	d := store.DialectOf(s.pool)
	if d != store.Postgres {
		return nil
	}
	if err := store.LockKey(ctx, d, tx, "keep/hold/"+protocol+"/"+key); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `SELECT id FROM keep_holds WHERE id=? OR (protocol=? AND content_key=?) ORDER BY id FOR UPDATE`, former, protocol, key)
	return err
}

// lockRekey locks the titles bound to hold id, their permanent parks (whose
// IDs it returns), the bindings and the content key, in that order.
func (s *Store) lockRekey(ctx context.Context, tx *sql.Tx, id int64, key string) ([]int64, error) {
	pg := store.DialectOf(s.pool) == store.Postgres
	if pg {
		if _, err := tx.ExecContext(ctx, `SELECT id FROM keep_titles WHERE id IN (SELECT keep_id FROM keep_bindings WHERE hold_id=?) ORDER BY id FOR UPDATE`, id); err != nil {
			return nil, err
		}
	}
	parked, err := s.WithTx(tx).lockParked(ctx, releaseHold, id)
	if err != nil || !pg {
		return parked, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT keep_id FROM keep_bindings WHERE hold_id=? ORDER BY keep_id,title_key FOR UPDATE`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	locked := 0
	for rows.Next() {
		locked++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.lockContent(ctx, tx, id, "usenet", key); err != nil {
		return nil, err
	}
	// A new binding could have committed while we waited for the source.
	// Retry from the top instead of acquiring another binding out of order.
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_bindings WHERE hold_id=?`, id).Scan(&count); err != nil {
		return nil, err
	}
	if count != locked {
		return nil, ErrStale
	}
	return parked, nil
}
