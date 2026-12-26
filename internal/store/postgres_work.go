package store

import (
	"context"
	"database/sql"
	"sync"
	"time"
)

// PostgresStepWork is what one step of a PostgreSQL open's migration
// transaction did: the rows it read and wrote in the schema's tables, and how
// long it ran. Every lock the step takes is held until the transaction
// commits, so Held is how much a step adds to what writers wait for before
// the server listens.
type PostgresStepWork struct {
	Step string
	// Rows counts the rows the step read (sequential and index fetches,
	// index builds and table rewrites included) and wrote.
	Rows int64
	Held time.Duration
}

type postgresWorkKey struct{}

type postgresWork struct {
	mu    sync.Mutex
	steps []PostgresStepWork
}

// AccountPostgresWork makes the PostgreSQL opens given the returned context
// account their migration steps; steps returns what they did, in order.
// Tests use it to require that the work before listening does not follow
// the size of the data.
func AccountPostgresWork(ctx context.Context) (context.Context, func() []PostgresStepWork) {
	w := &postgresWork{}
	return context.WithValue(ctx, postgresWorkKey{}, w), func() []PostgresStepWork {
		w.mu.Lock()
		defer w.mu.Unlock()
		return append([]PostgresStepWork(nil), w.steps...)
	}
}

// postgresStepMeter measures one step of the migration transaction, when
// the open accounts its work.
type postgresStepMeter struct {
	w     *postgresWork
	rows  int64
	began time.Time
}

func startPostgresStep(ctx context.Context, tx *sql.Tx) (postgresStepMeter, error) {
	w, _ := ctx.Value(postgresWorkKey{}).(*postgresWork)
	if w == nil {
		return postgresStepMeter{}, nil
	}
	rows, err := postgresXactRows(ctx, tx)
	return postgresStepMeter{w: w, rows: rows, began: time.Now()}, err
}

func (m postgresStepMeter) finish(ctx context.Context, tx *sql.Tx, step string) error {
	if m.w == nil {
		return nil
	}
	held := time.Since(m.began)
	rows, err := postgresXactRows(ctx, tx)
	if err != nil {
		return err
	}
	m.w.mu.Lock()
	m.w.steps = append(m.w.steps, PostgresStepWork{Step: step, Rows: rows - m.rows, Held: held})
	m.w.mu.Unlock()
	return nil
}

// postgresXactRows is the rows the transaction has read and written in the
// current schema's tables so far (pg_stat_xact_user_tables counts them
// live, before the transaction ends).
func postgresXactRows(ctx context.Context, tx *sql.Tx) (int64, error) {
	var rows int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(COALESCE(seq_tup_read,0)+COALESCE(idx_tup_fetch,0)+n_tup_ins+n_tup_upd+n_tup_del),0)::bigint
		FROM pg_stat_xact_user_tables WHERE schemaname=current_schema()`).Scan(&rows)
	return rows, err
}
