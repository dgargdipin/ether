package store

import (
	"context"
	"database/sql"
	"time"
)

// PruneBatch is the row limit of one retention delete. One batch is a short
// write transaction, so a request writer waits at most one batch behind a
// prune instead of behind the whole backlog.
const PruneBatch = 1000

// pruneYield is the pause between batches, so writers queued on the write
// gate run before the next batch takes it.
const pruneYield = 5 * time.Millisecond

// PruneBatched runs a retention delete in batches until a batch removes
// fewer than PruneBatch rows or ctx ends, and reports the rows removed.
// Between batches it yields to queued writers and waits out WaitWALBudget
// (SQLite; PostgreSQL returns at once).
// del's last placeholder is the batch limit; the statement must pick its
// rows through an index, the same way on SQLite and PostgreSQL:
//
//	DELETE FROM t WHERE id IN (SELECT id FROM t WHERE created_at<? ORDER BY created_at LIMIT ?)
//
// Multi-column keys use a row value: (a,b) IN (SELECT a,b ...).
func PruneBatched(ctx context.Context, db *sql.DB, del string, args ...any) (int64, error) {
	if SQLiteBackgroundWriter(ctx) {
		ctx = BulkMaintenanceWrite(ctx)
	}
	args = append(args[:len(args):len(args)], PruneBatch)
	var total int64
	for {
		res, err := db.ExecContext(ctx, del, args...)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < PruneBatch {
			return total, nil
		}
		select {
		case <-ctx.Done():
			return total, ctx.Err()
		case <-time.After(pruneYield):
		}
		// A long read (integrity check, backup copy) pins the WAL; wait
		// for it rather than growing the WAL past its budget.
		if err := WaitWALBudget(ctx, db); err != nil {
			return total, err
		}
	}
}

// HasWork reports whether rows, a query for the rows a maintenance write
// would change ("SELECT 1 FROM t WHERE expires<=?"), finds one. Maintenance
// runs its write only when it does, so an idle server takes no writer turn.
func HasWork(ctx context.Context, db *sql.DB, rows string, args ...any) (bool, error) {
	var found bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(`+rows+`)`, args...).Scan(&found)
	return found, err
}

// MaintenanceWrite runs a maintenance write that has work as a background
// turn: request writers waiting for the SQLite writer go first, and on
// PostgreSQL work routed through WorkDB uses the background pool.
func MaintenanceWrite(ctx context.Context) context.Context {
	return WithBackgroundDB(ctx)
}

type bulkMaintenanceWriterKey struct{}

// BulkMaintenanceWrite marks independent retention and cleanup jobs. Their
// writer turns can pause while an upgrade snapshot prevents checkpoints.
func BulkMaintenanceWrite(ctx context.Context) context.Context {
	return MaintenanceWrite(context.WithValue(ctx, bulkMaintenanceWriterKey{}, true))
}

// PruneBatchedIfAny is PruneBatched for idle maintenance: it deletes only
// when rows (see HasWork) finds one, and then as a background turn.
func PruneBatchedIfAny(ctx context.Context, db *sql.DB, rows string, rowArgs []any, del string, args ...any) (int64, error) {
	if found, err := HasWork(ctx, db, rows, rowArgs...); err != nil || !found {
		return 0, err
	}
	return PruneBatched(MaintenanceWrite(ctx), db, del, args...)
}

// ExecIfAny runs one maintenance statement only when rows (see HasWork)
// finds one, as a background turn, and reports the rows it changed.
func ExecIfAny(ctx context.Context, db *sql.DB, rows string, rowArgs []any, write string, args ...any) (int64, error) {
	if found, err := HasWork(ctx, db, rows, rowArgs...); err != nil || !found {
		return 0, err
	}
	res, err := db.ExecContext(MaintenanceWrite(ctx), write, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
