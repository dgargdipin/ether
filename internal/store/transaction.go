package store

import (
	"context"
	"database/sql"
)

const postgresReadWithoutJIT = `SET LOCAL jit = off`

// CustomPlanReader keeps PostgreSQL reads sensitive to their bound values.
// The cleanup ends the read-only transaction and resets its local setting.
// Defer it before querying, and close any rows before it runs.
func CustomPlanReader(ctx context.Context, db *sql.DB) (Querier, func(), error) {
	return localPostgresRead(ctx, db, `SET LOCAL plan_cache_mode = force_custom_plan`)
}

func localPostgresRead(ctx context.Context, db *sql.DB, setting string) (Querier, func(), error) {
	if DialectOf(db) != Postgres {
		return db, func() {}, nil
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, setting); err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}
	return tx, func() { _ = tx.Rollback() }, nil
}

// BeginJoinedTx holds a connection until rollback has returned it to the pool.
// On cancellation database/sql can start rolling back on its own goroutine.
// Tx.Rollback may then return ErrTxDone while that rollback is still running.
// Closing the pinned connection joins it before the worker exits. Defer the returned cleanup immediately.
func BeginJoinedTx(ctx context.Context, db *sql.DB) (*sql.Tx, func(), error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return tx, func() {
		_ = tx.Rollback()
		_ = conn.Close()
	}, nil
}
